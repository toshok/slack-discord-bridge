// Package discordside is the bridge's Discord adapter: a gateway source that
// turns Discord events into bridge events, and a webhook/REST sink.
package discordside

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bwmarrin/discordgo"

	"bridge/internal/event"
	"bridge/internal/identity"
	"bridge/internal/router"
)

// WebhookName is the name of the webhook the bridge creates and reuses.
const WebhookName = "Slack bridge"

// Intents the bridge needs. Message Content and Guild Members are
// privileged and must be enabled in the developer portal.
const Intents = discordgo.IntentsGuilds | discordgo.IntentsGuildMessages | discordgo.IntentsGuildMessageReactions |
	discordgo.IntentsMessageContent | discordgo.IntentsGuildMembers

// Client is the Discord side of the bridge for one server.
type Client struct {
	S       *discordgo.Session
	GuildID string
	log     *slog.Logger
	http    *http.Client

	BotID           string
	AppID           string
	BridgeOtherBots bool

	connected atomic.Bool
	lostAt    time.Time // guarded by mu
	readyOnce bool      // guarded by mu

	// Reconnected is called when the gateway starts a new session after
	// losing one (a resume loses nothing), with the time it was lost.
	Reconnected func(lostAt time.Time)

	mu       sync.RWMutex
	webhooks map[string]*discordgo.Webhook // bridged channel -> webhook
	channels map[string]*discordgo.Channel // thread cache for REST lookups
}

// New builds a client. Call Open before use.
func New(token, guildID string, log *slog.Logger) (*Client, error) {
	s, err := discordgo.New("Bot " + token)
	if err != nil {
		return nil, err
	}
	s.Identify.Intents = Intents
	s.StateEnabled = true
	s.State.TrackMembers = true
	s.State.TrackRoles = true
	s.State.TrackChannels = true
	s.State.TrackThreads = true
	s.State.TrackEmojis = true
	s.State.MaxMessageCount = 0
	// Handlers run one at a time, in gateway order, so a reply can never
	// reach the router before the message it replies to.
	s.SyncEvents = true
	s.ShouldReconnectOnError = true
	s.ShouldRetryOnRateLimit = true
	// discordgo would resend a request after a 502, which for a webhook
	// post can duplicate a message. The worker retries instead, and checks
	// first whether the post landed.
	s.MaxRestRetries = 0
	s.Client = &http.Client{Timeout: 2 * time.Minute} // large uploads
	s.LogLevel = discordgo.LogError
	return &Client{
		S: s, GuildID: guildID, log: log.With("side", "discord"),
		http:     &http.Client{Timeout: 60 * time.Second},
		webhooks: map[string]*discordgo.Webhook{},
		channels: map[string]*discordgo.Channel{},
	}, nil
}

// Connected reports whether the gateway is connected.
func (c *Client) Connected() bool { return c.connected.Load() }

// Open connects to the gateway and waits until the server is in the cache.
func (c *Client) Open(ctx context.Context) error {
	ready := make(chan struct{}, 1)
	c.S.AddHandler(func(s *discordgo.Session, r *discordgo.Ready) {
		c.BotID = r.User.ID
		if r.Application != nil {
			c.AppID = r.Application.ID
		}
		// A Ready after the first means the old session could not be
		// resumed, and the events in between were lost.
		c.mu.Lock()
		again, lost := c.readyOnce, c.lostAt
		c.readyOnce = true
		c.mu.Unlock()
		if again && c.Reconnected != nil {
			if lost.IsZero() {
				lost = time.Now()
			}
			go c.Reconnected(lost)
		}
	})
	c.S.AddHandler(func(s *discordgo.Session, g *discordgo.GuildCreate) {
		if g.ID == c.GuildID {
			select {
			case ready <- struct{}{}:
			default:
			}
		}
	})
	c.S.AddHandler(func(s *discordgo.Session, e *discordgo.Connect) {
		c.connected.Store(true)
		c.log.Info("connection state", "state", "connected")
	})
	c.S.AddHandler(func(s *discordgo.Session, e *discordgo.Disconnect) {
		if c.connected.Swap(false) {
			c.mu.Lock()
			c.lostAt = time.Now()
			c.mu.Unlock()
		}
		c.log.Info("connection state", "state", "disconnected")
	})
	c.S.AddHandler(func(s *discordgo.Session, e *discordgo.Resumed) {
		c.connected.Store(true)
		c.log.Info("connection state", "state", "resumed")
	})
	if err := c.S.Open(); err != nil {
		return fmt.Errorf("discord gateway: %w", err)
	}
	select {
	case <-ready:
	case <-time.After(30 * time.Second):
		return fmt.Errorf("discord: server %s did not arrive; is the bot in it?", c.GuildID)
	case <-ctx.Done():
		return ctx.Err()
	}
	// Fill the member cache for name matching and display names.
	if err := c.S.RequestGuildMembers(c.GuildID, "", 0, "", false); err != nil {
		c.log.Warn("member list request failed", "err", err)
	}
	return nil
}

// Close disconnects.
func (c *Client) Close() error { return c.S.Close() }

// EnsureWebhook finds or creates the bridge's webhook in a channel.
func (c *Client) EnsureWebhook(ctx context.Context, channelID string) (*discordgo.Webhook, error) {
	hooks, err := c.S.ChannelWebhooks(channelID, discordgo.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("listing webhooks (needs Manage Webhooks): %w", err)
	}
	var hook *discordgo.Webhook
	for _, h := range hooks {
		if h.Type == discordgo.WebhookTypeIncoming && h.Token != "" && h.User != nil && h.User.ID == c.BotID && h.Name == WebhookName {
			hook = h
			break
		}
	}
	if hook == nil {
		hook, err = c.S.WebhookCreate(channelID, WebhookName, "", discordgo.WithContext(ctx))
		if err != nil {
			return nil, fmt.Errorf("creating webhook: %w", err)
		}
		c.log.Info("created webhook", "channel", channelID)
	}
	c.mu.Lock()
	c.webhooks[channelID] = hook
	c.mu.Unlock()
	return hook, nil
}

func (c *Client) isOurWebhook(id string) bool {
	if id == "" {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, h := range c.webhooks {
		if h.ID == id {
			return true
		}
	}
	return false
}

// UploadLimit is the largest file Discord accepts, by boost tier.
func (c *Client) UploadLimit() int64 {
	limit := int64(20 << 20)
	if g, err := c.S.State.Guild(c.GuildID); err == nil {
		switch g.PremiumTier {
		case discordgo.PremiumTier2:
			limit = 50 << 20
		case discordgo.PremiumTier3:
			limit = 100 << 20
		}
	}
	return limit
}

// =====================================================================
// Sink, bound to one bridged channel
// =====================================================================

// Sink posts into one bridged channel and its threads.
type Sink struct {
	C         *Client
	ChannelID string
}

func (s Sink) hook() (*discordgo.Webhook, error) {
	s.C.mu.RLock()
	h := s.C.webhooks[s.ChannelID]
	s.C.mu.RUnlock()
	if h == nil {
		return nil, errors.New("no webhook for channel")
	}
	return h, nil
}

// UploadLimit is the largest file Discord accepts from the webhook.
func (s Sink) UploadLimit() int64 { return s.C.UploadLimit() }

// withThread adds thread_id to a webhook message request, which discordgo
// does not do for edits and deletes.
func withThread(threadID string) discordgo.RequestOption {
	return func(cfg *discordgo.RequestConfig) {
		if threadID == "" {
			return
		}
		q := cfg.Request.URL.Query()
		q.Set("thread_id", threadID)
		cfg.Request.URL.RawQuery = q.Encode()
	}
}

func allowed(pings []string) *discordgo.MessageAllowedMentions {
	// An empty parse list stops @everyone, @here and role pings; only the
	// users the bridge resolved may be notified.
	return &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}, Users: pings}
}

// Post executes the webhook as the sender.
func (s Sink) Post(ctx context.Context, threadID string, m router.DiscordPost) (string, error) {
	h, err := s.hook()
	if err != nil {
		return "", err
	}
	params := &discordgo.WebhookParams{
		Content:         m.Text,
		Username:        SanitizeName(m.Username),
		AvatarURL:       m.AvatarURL,
		AllowedMentions: allowed(m.Pings),
	}
	for _, f := range m.Files {
		params.Files = append(params.Files, &discordgo.File{Name: f.Name, ContentType: f.MimeType, Reader: bytes.NewReader(f.Data)})
	}
	msg, err := s.C.S.WebhookThreadExecute(h.ID, h.Token, true, threadID, params, discordgo.WithContext(ctx))
	if err != nil {
		return "", classify(err)
	}
	return msg.ID, nil
}

// FindPosted looks for a webhook post matching m made since the given time,
// after a failure that may have come after Discord accepted it.
func (s Sink) FindPosted(ctx context.Context, threadID string, m router.DiscordPost, since time.Time) (string, bool) {
	ch := s.ChannelID
	if threadID != "" {
		ch = threadID
	}
	msgs, err := s.C.S.ChannelMessages(ch, 50, "", SnowflakeAt(since), "", discordgo.WithContext(ctx))
	if err != nil {
		s.C.log.Warn("could not check for an earlier post", "err", classify(err))
		return "", false
	}
	name := SanitizeName(m.Username)
	for _, msg := range msgs {
		if s.C.isOurWebhook(msg.WebhookID) && msg.Content == m.Text && msg.Author != nil && msg.Author.Username == name &&
			len(msg.Attachments) == len(m.Files) {
			return msg.ID, true
		}
	}
	return "", false
}

// Edit edits a webhook message, unarchiving its thread if needed.
func (s Sink) Edit(ctx context.Context, threadID, messageID, text string, pings []string) error {
	h, err := s.hook()
	if err != nil {
		return err
	}
	edit := func() error {
		_, err := s.C.S.WebhookMessageEdit(h.ID, h.Token, messageID, &discordgo.WebhookEdit{Content: &text, AllowedMentions: allowed(pings)},
			discordgo.WithContext(ctx), withThread(threadID))
		return err
	}
	err = edit()
	if threadID != "" && isCode(err, discordgo.ErrCodePerformedOperationOnArchivedThread) {
		if uerr := s.unarchive(ctx, threadID); uerr == nil {
			err = edit()
		}
	}
	return classify(err)
}

func (s Sink) unarchive(ctx context.Context, threadID string) error {
	f := false
	_, err := s.C.S.ChannelEditComplex(threadID, &discordgo.ChannelEdit{Archived: &f}, discordgo.WithContext(ctx))
	return err
}

// Delete deletes a webhook message.
func (s Sink) Delete(ctx context.Context, threadID, messageID string) error {
	h, err := s.hook()
	if err != nil {
		return err
	}
	return classify(s.C.S.WebhookMessageDelete(h.ID, h.Token, messageID, discordgo.WithContext(ctx), withThread(threadID)))
}

// StartThread opens a public thread on a message in the bridged channel.
func (s Sink) StartThread(ctx context.Context, messageID, name string) (string, error) {
	ch, err := s.C.S.MessageThreadStartComplex(s.ChannelID, messageID, &discordgo.ThreadStart{
		Name: truncateRunes(name, 100), AutoArchiveDuration: 10080, Type: discordgo.ChannelTypeGuildPublicThread,
	}, discordgo.WithContext(ctx))
	if isCode(err, discordgo.ErrCodeThreadAlreadyCreatedForThisMessage) {
		return messageID, nil // the thread's ID is the message's
	}
	if err != nil {
		return "", classify(err)
	}
	return ch.ID, nil
}

// AddThreadMember adds a user to a thread so they are notified of it.
func (s Sink) AddThreadMember(ctx context.Context, threadID, userID string) error {
	return classify(s.C.S.ThreadMemberAdd(threadID, userID, discordgo.WithContext(ctx)))
}

// AddReaction adds the bot's reaction.
func (s Sink) AddReaction(ctx context.Context, channelID, messageID, emoji string) error {
	err := s.C.S.MessageReactionAdd(channelID, messageID, emoji, discordgo.WithContext(ctx))
	if isCode(err, discordgo.ErrCodePerformedOperationOnArchivedThread) && channelID != s.ChannelID {
		if s.unarchive(ctx, channelID) == nil {
			err = s.C.S.MessageReactionAdd(channelID, messageID, emoji, discordgo.WithContext(ctx))
		}
	}
	return classify(err)
}

// RemoveReaction removes the bot's reaction.
func (s Sink) RemoveReaction(ctx context.Context, channelID, messageID, emoji string) error {
	err := s.C.S.MessageReactionRemove(channelID, messageID, emoji, "@me", discordgo.WithContext(ctx))
	if isCode(err, discordgo.ErrCodePerformedOperationOnArchivedThread) && channelID != s.ChannelID {
		if s.unarchive(ctx, channelID) == nil {
			err = s.C.S.MessageReactionRemove(channelID, messageID, emoji, "@me", discordgo.WithContext(ctx))
		}
	}
	return classify(err)
}

// Download fetches an attachment from Discord's CDN.
func (s Sink) Download(ctx context.Context, f event.File) ([]byte, error) {
	return s.C.download(ctx, f.URL)
}

func (c *Client) download(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, router.Retryable(scrub(err), 0)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 || resp.StatusCode == 429 {
		return nil, router.Retryable(fmt.Errorf("download: HTTP %d", resp.StatusCode), 0)
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("download: HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<30))
}

// FetchMessage reads one message of the bridged channel or one of its threads.
func (s Sink) FetchMessage(ctx context.Context, channelID, messageID string) (*event.Event, error) {
	m, err := s.C.S.ChannelMessage(channelID, messageID, discordgo.WithContext(ctx))
	if err != nil {
		return nil, classify(err)
	}
	if m.GuildID == "" {
		m.GuildID = s.C.GuildID
	}
	ev, ok := s.C.translate(m, s.ChannelID, event.Message)
	if !ok {
		// Usable as a thread root even if it would not be bridged itself.
		ev = event.Event{Kind: event.Message, Source: event.Discord, SourceChannel: s.ChannelID, MessageID: m.ID, Text: m.Content,
			Author: s.C.author(m)}
	}
	return &ev, nil
}

// =====================================================================
// Directory and stand-in role API (identity interfaces)
// =====================================================================

// Member returns a member from the cache, falling back to REST.
func (c *Client) Member(id string) (identity.DiscordMember, bool) {
	m, err := c.S.State.Member(c.GuildID, id)
	if err != nil {
		m, err = c.S.GuildMember(c.GuildID, id)
		if err != nil {
			return identity.DiscordMember{}, false
		}
		m.GuildID = c.GuildID
		c.S.State.MemberAdd(m)
	}
	return toMember(c.GuildID, m), true
}

// Members returns every cached member.
func (c *Client) Members() []identity.DiscordMember {
	g, err := c.S.State.Guild(c.GuildID)
	if err != nil {
		return nil
	}
	c.S.State.RLock()
	defer c.S.State.RUnlock()
	out := make([]identity.DiscordMember, 0, len(g.Members))
	for _, m := range g.Members {
		out = append(out, toMember(c.GuildID, m))
	}
	return out
}

func toMember(guildID string, m *discordgo.Member) identity.DiscordMember {
	if m.User == nil {
		return identity.DiscordMember{}
	}
	// Work on a copy: m may be shared with discordgo's state, and the
	// guild avatar URL needs the guild ID set.
	cp := *m
	if cp.GuildID == "" {
		cp.GuildID = guildID
	}
	return identity.DiscordMember{
		ID: m.User.ID, Nick: m.Nick, GlobalName: m.User.GlobalName, Username: m.User.Username,
		AvatarURL: cp.AvatarURL("128"), IsBot: m.User.Bot,
	}
}

// RoleName returns a role's name.
func (c *Client) RoleName(id string) (string, bool) {
	r, err := c.S.State.Role(c.GuildID, id)
	if err != nil {
		return "", false
	}
	return r.Name, true
}

// ChannelName returns a channel's name.
func (c *Client) ChannelName(id string) (string, bool) {
	ch, err := c.channel(id)
	if err != nil {
		return "", false
	}
	return ch.Name, true
}

// Emoji finds a custom emoji of the server by name.
func (c *Client) Emoji(name string) (string, bool) {
	g, err := c.S.State.Guild(c.GuildID)
	if err != nil {
		return "", false
	}
	c.S.State.RLock()
	defer c.S.State.RUnlock()
	for _, e := range g.Emojis {
		if e.Name == name && e.Available {
			if e.Animated {
				return "<a:" + e.Name + ":" + e.ID + ">", true
			}
			return "<:" + e.Name + ":" + e.ID + ">", true
		}
	}
	return "", false
}

// CreateRole creates a mentionable stand-in role with no permissions.
func (c *Client) CreateRole(ctx context.Context, name string) (string, error) {
	t, perms := true, int64(0)
	r, err := c.S.GuildRoleCreate(c.GuildID, &discordgo.RoleParams{Name: name, Mentionable: &t, Permissions: &perms},
		discordgo.WithContext(ctx), discordgo.WithAuditLogReason("Slack bridge stand-in role"))
	if err != nil {
		return "", classify(err)
	}
	return r.ID, nil
}

// RenameRole renames a stand-in role.
func (c *Client) RenameRole(ctx context.Context, id, name string) error {
	_, err := c.S.GuildRoleEdit(c.GuildID, id, &discordgo.RoleParams{Name: name}, discordgo.WithContext(ctx))
	return classify(err)
}

// DeleteRole deletes a stand-in role.
func (c *Client) DeleteRole(ctx context.Context, id string) error {
	err := c.S.GuildRoleDelete(c.GuildID, id, discordgo.WithContext(ctx))
	if isCode(err, discordgo.ErrCodeUnknownRole) {
		return nil
	}
	return classify(err)
}

// RoleCount counts the server's roles.
func (c *Client) RoleCount(ctx context.Context) (int, error) {
	roles, err := c.S.GuildRoles(c.GuildID, discordgo.WithContext(ctx))
	if err != nil {
		return 0, classify(err)
	}
	return len(roles), nil
}

// RoleExists reports whether a role is still in the server. The cache can
// lag just after the bridge creates a role, so a miss is confirmed over REST
// rather than trusted: trusting it would delete and recreate the role.
func (c *Client) RoleExists(id string) bool {
	if _, err := c.S.State.Role(c.GuildID, id); err == nil {
		return true
	}
	roles, err := c.S.GuildRoles(c.GuildID)
	if err != nil {
		return true // unknown: assume it exists rather than recreate it
	}
	for _, r := range roles {
		if r.ID == id {
			c.S.State.RoleAdd(c.GuildID, r)
			return true
		}
	}
	return false
}

// channel looks a channel or thread up in the cache, then over REST.
func (c *Client) channel(id string) (*discordgo.Channel, error) {
	if ch, err := c.S.State.Channel(id); err == nil {
		return ch, nil
	}
	c.mu.RLock()
	ch := c.channels[id]
	c.mu.RUnlock()
	if ch != nil {
		return ch, nil
	}
	ch, err := c.S.Channel(id)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.channels[id] = ch
	c.mu.Unlock()
	return ch, nil
}

// =====================================================================
// Errors
// =====================================================================

func isCode(err error, code int) bool {
	var re *discordgo.RESTError
	return errors.As(err, &re) && re.Message != nil && re.Message.Code == code
}

func classify(err error) error {
	if err == nil {
		return nil
	}
	var re *discordgo.RESTError
	if errors.As(err, &re) {
		if re.Response != nil && re.Response.StatusCode == 429 {
			return router.Retryable(cleanREST(re), 0)
		}
		if re.Response != nil && re.Response.StatusCode >= 500 {
			return router.Ambiguous(cleanREST(re)) // may have acted
		}
		if re.Message != nil && (re.Message.Code == discordgo.ErrCodeUnknownMessage || re.Message.Code == discordgo.ErrCodeUnknownChannel) {
			return fmt.Errorf("%w: %v", router.ErrNotFound, cleanREST(re))
		}
		return cleanREST(re)
	}
	var ne net.Error
	if errors.As(err, &ne) || errors.Is(err, context.DeadlineExceeded) {
		return router.Ambiguous(scrub(err))
	}
	// discordgo reports a 502 as a plain string error (with the body).
	if strings.HasPrefix(err.Error(), "Exceeded Max retries HTTP") {
		return router.Ambiguous(errors.New("discord: HTTP 502 bad gateway"))
	}
	return scrub(err)
}

// cleanREST renders a REST error without the request URL, which for
// webhooks contains the webhook token.
func cleanREST(re *discordgo.RESTError) error {
	status := 0
	if re.Response != nil {
		status = re.Response.StatusCode
	}
	if re.Message != nil {
		return fmt.Errorf("discord: HTTP %d, code %d: %s", status, re.Message.Code, re.Message.Message)
	}
	return fmt.Errorf("discord: HTTP %d", status)
}

func scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s request failed: %w", ue.Op, ue.Err)
	}
	return err
}

// SanitizeName makes a sender name acceptable as a webhook username:
// Discord rejects names containing "discord" or "clyde", and names must be
// 1 to 80 characters. Look-alike letters keep the name reading the same.
func SanitizeName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "Slack user"
	}
	name = replaceFold(name, "discord", func(s string) string { return s[:4] + "\u043E" + s[5:] }) // Cyrillic о
	name = replaceFold(name, "clyde", func(s string) string { return s[:4] + "\u0435" })           // Cyrillic е
	if strings.EqualFold(name, "everyone") || strings.EqualFold(name, "here") {
		name = "\u200B" + name
	}
	return truncateRunes(name, 80)
}

// replaceFold replaces every case-insensitive occurrence of word in s.
func replaceFold(s, word string, repl func(string) string) string {
	lower := strings.ToLower(s)
	if len(lower) != len(s) {
		// Case folding changed byte lengths; fall back to a simple replace.
		return strings.ReplaceAll(s, word, repl(word))
	}
	var b strings.Builder
	for {
		i := strings.Index(lower, word)
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:i])
		b.WriteString(repl(s[i : i+len(word)]))
		s, lower = s[i+len(word):], lower[i+len(word):]
	}
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
