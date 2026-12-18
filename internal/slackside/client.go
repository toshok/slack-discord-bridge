package slackside

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"

	"bridge/internal/event"
	"bridge/internal/identity"
	"bridge/internal/router"
	"bridge/internal/store"
)

// Client is the Slack side of the bridge.
type Client struct {
	api      *slack.Client
	botToken string
	http     *http.Client
	apiURL   string
	log      *slog.Logger

	Self       Self
	Translator *Translator

	connected atomic.Bool
	dedup     *recent

	mu         sync.Mutex
	lostAt     time.Time         // when the connection last dropped
	everUp     bool              // connected at least once
	fileShares map[string]string // file ID -> ts of our share, from our own events
}

// HTTPTimeout bounds every Web API call, so one stalled request cannot hold
// up a pair's queue. It is long enough for the largest file transfer.
const HTTPTimeout = 2 * time.Minute

// New builds a client. apiURL is "" except in tests. Call Init before use.
func New(botToken, appToken, apiURL string, log *slog.Logger) *Client {
	hc := &http.Client{Timeout: HTTPTimeout}
	opts := []slack.Option{slack.OptionAppLevelToken(appToken), slack.OptionHTTPClient(hc)}
	if apiURL == "" {
		apiURL = slack.APIURL
	} else {
		opts = append(opts, slack.OptionAPIURL(apiURL))
	}
	return &Client{
		api:        slack.New(botToken, opts...),
		botToken:   botToken,
		http:       hc,
		apiURL:     apiURL,
		log:        log.With("side", "slack"),
		dedup:      newRecent(10000),
		fileShares: map[string]string{},
	}
}

// API exposes the underlying client for the check and selftest commands.
func (c *Client) API() *slack.Client { return c.api }

// Init learns the bridge's own identity.
func (c *Client) Init(ctx context.Context, users UserLookup, bridgeOtherBots bool) error {
	resp, err := c.api.AuthTestContext(ctx)
	if err != nil {
		return fmt.Errorf("slack auth.test: %w", err)
	}
	c.Self = Self{UserID: resp.UserID, BotID: resp.BotID}
	if bot, err := c.api.GetBotInfoContext(ctx, slack.GetBotInfoParameters{Bot: resp.BotID}); err == nil {
		c.Self.AppID = bot.AppID
	}
	c.Translator = &Translator{Self: c.Self, BridgeOtherBots: bridgeOtherBots, Users: users}
	return nil
}

// Connected reports whether Socket Mode is connected.
func (c *Client) Connected() bool { return c.connected.Load() }

// Handlers receive what the Slack source sees.
type Handlers struct {
	Dispatch       func(event.Event)
	Allowed        func(channel string) bool
	MembersChanged func(channel string)
	UserChanged    func(identity.SlackUser)
	// SlashCommand returns the ephemeral reply text.
	SlashCommand func(ctx context.Context, cmd slack.SlashCommand) string
	// FileShared reports the ts at which one of the bridge's own uploads
	// was shared, in case the upload call could not learn it in time.
	FileShared func(fileID, ts string)
	// Reconnected is called after the connection comes back, with the time
	// it was lost, so events missed in between can be fetched.
	Reconnected func(lostAt time.Time)
}

// Run connects with Socket Mode and handles events until ctx ends.
func (c *Client) Run(ctx context.Context, h Handlers) error {
	sm := socketmode.New(c.api)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case evt, ok := <-sm.Events:
				if !ok {
					return
				}
				c.handle(ctx, sm, evt, h)
			}
		}
	}()
	err := sm.RunContext(ctx)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func (c *Client) setConnected(v bool, state string) {
	was := c.connected.Swap(v)
	if was && !v {
		c.mu.Lock()
		c.lostAt = time.Now()
		c.mu.Unlock()
	}
	c.log.Info("connection state", "state", state)
}

func (c *Client) handle(ctx context.Context, sm *socketmode.Client, evt socketmode.Event, h Handlers) {
	switch evt.Type {
	case socketmode.EventTypeConnecting:
		c.setConnected(false, "connecting")
	case socketmode.EventTypeConnected:
		c.setConnected(true, "connected")
		c.mu.Lock()
		lost, again := c.lostAt, c.everUp
		c.everUp = true
		c.mu.Unlock()
		if again && h.Reconnected != nil {
			if lost.IsZero() {
				lost = time.Now()
			}
			go h.Reconnected(lost)
		}
	case socketmode.EventTypeErrorBadMessage:
		// slack-go could not parse an envelope into its own types. The
		// bridge parses events itself, so recover the envelope, ack it and
		// handle it rather than let Slack retry and then drop it.
		bad, ok := evt.Data.(*socketmode.ErrorBadMessage)
		if !ok {
			return
		}
		var env struct {
			EnvelopeID string          `json:"envelope_id"`
			Type       string          `json:"type"`
			Payload    json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(bad.Message, &env) != nil || env.EnvelopeID == "" {
			c.log.Warn("unreadable socket message", "err", bad.Cause)
			return
		}
		sm.Ack(socketmode.Request{EnvelopeID: env.EnvelopeID})
		if env.Type == "events_api" {
			c.log.Info("handling event slack-go could not parse", "cause", bad.Cause)
			c.handleEventsAPI(ctx, env.Payload, h)
		}
	case socketmode.EventTypeConnectionError:
		c.setConnected(false, "connection_error")
	case socketmode.EventTypeDisconnect:
		c.setConnected(false, "disconnected")
	case socketmode.EventTypeInvalidAuth:
		c.setConnected(false, "invalid_auth")
	case socketmode.EventTypeHello:
		c.setConnected(true, "hello")
	case socketmode.EventTypeEventsAPI:
		// Acknowledge first, so Slack does not redeliver while we work.
		sm.Ack(*evt.Request)
		c.handleEventsAPI(ctx, evt.Request.Payload, h)
	case socketmode.EventTypeSlashCommand:
		cmd, ok := evt.Data.(slack.SlashCommand)
		if !ok || h.SlashCommand == nil {
			sm.Ack(*evt.Request)
			return
		}
		text := h.SlashCommand(ctx, cmd)
		sm.Ack(*evt.Request, map[string]any{"response_type": "ephemeral", "text": text})
	case socketmode.EventTypeInteractive:
		sm.Ack(*evt.Request)
	}
}

type envelope struct {
	EventID string          `json:"event_id"`
	Event   json.RawMessage `json:"event"`
}

type typeOnly struct {
	Type    string `json:"type"`
	Channel string `json:"channel"`
}

func (c *Client) handleEventsAPI(ctx context.Context, payload json.RawMessage, h Handlers) {
	var env envelope
	if err := json.Unmarshal(payload, &env); err != nil {
		c.log.Warn("unparseable event", "err", err)
		return
	}
	if env.EventID != "" && !c.dedup.add(env.EventID) {
		c.log.Debug("duplicate delivery dropped", "event_id", env.EventID)
		return
	}
	var t typeOnly
	json.Unmarshal(env.Event, &t)
	switch t.Type {
	case "message":
		var m rawMsg
		if err := json.Unmarshal(env.Event, &m); err != nil {
			c.log.Warn("unparseable message", "err", err)
			return
		}
		if !h.Allowed(m.Channel) {
			return
		}
		if m.Subtype == "file_share" && c.Self.owns(&m) {
			c.noteFileShare(&m, h)
			return
		}
		if ev, ok := c.Translator.Message(ctx, &m); ok {
			ev.DedupKey = env.EventID
			h.Dispatch(ev)
		}
	case "reaction_added", "reaction_removed":
		var r rawReaction
		if err := json.Unmarshal(env.Event, &r); err != nil {
			return
		}
		if !h.Allowed(r.Item.Channel) {
			return
		}
		if ev, ok := c.Translator.Reaction(&r); ok {
			h.Dispatch(ev)
		}
	case "member_joined_channel", "member_left_channel":
		if h.Allowed(t.Channel) && h.MembersChanged != nil {
			h.MembersChanged(t.Channel)
		}
	case "user_change", "user_profile_changed":
		var u struct {
			User json.RawMessage `json:"user"`
		}
		json.Unmarshal(env.Event, &u)
		var su slack.User
		if json.Unmarshal(u.User, &su) == nil && su.ID != "" && h.UserChanged != nil {
			h.UserChanged(toIdentity(su))
		}
	}
}

// noteFileShare records where one of the bridge's own uploads was shared.
func (c *Client) noteFileShare(m *rawMsg, h Handlers) {
	c.mu.Lock()
	for _, f := range m.Files {
		c.fileShares[f.ID] = m.TS
	}
	if len(c.fileShares) > 1000 {
		clear(c.fileShares)
	}
	c.mu.Unlock()
	if h.FileShared != nil {
		for _, f := range m.Files {
			h.FileShared(f.ID, m.TS)
		}
	}
}

func (c *Client) sharedAt(fileID string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fileShares[fileID]
}

// =====================================================================
// Directory
// =====================================================================

// User looks up a Slack user.
func (c *Client) User(ctx context.Context, id string) (identity.SlackUser, error) {
	u, err := c.api.GetUserInfoContext(ctx, id)
	if err != nil {
		return identity.SlackUser{}, classify(err)
	}
	return toIdentity(*u), nil
}

func toIdentity(u slack.User) identity.SlackUser {
	name := u.Profile.DisplayName
	if name == "" {
		name = u.Profile.RealName
	}
	if name == "" {
		name = u.RealName
	}
	if name == "" {
		name = u.Name
	}
	avatar := u.Profile.Image192
	if avatar == "" {
		avatar = u.Profile.Image72
	}
	return identity.SlackUser{
		ID: u.ID, Name: name, AvatarURL: avatar,
		IsBot: u.IsBot || u.ID == "USLACKBOT", Deleted: u.Deleted,
	}
}

// ChannelMembers lists a channel's members.
func (c *Client) ChannelMembers(ctx context.Context, channel string) ([]string, error) {
	var all []string
	cursor := ""
	for {
		ids, next, err := c.api.GetUsersInConversationContext(ctx, &slack.GetUsersInConversationParameters{ChannelID: channel, Cursor: cursor, Limit: 1000})
		if err != nil {
			return nil, classify(err)
		}
		all = append(all, ids...)
		if next == "" {
			return all, nil
		}
		cursor = next
	}
}

// =====================================================================
// Sink
// =====================================================================

// PostMessage posts as someone else's name and icon.
func (c *Client) PostMessage(ctx context.Context, channel string, m router.SlackPost) (string, error) {
	opts := []slack.MsgOption{slack.MsgOptionText(m.Text, false)}
	if m.Username != "" {
		opts = append(opts, slack.MsgOptionUsername(m.Username))
	}
	if m.IconURL != "" {
		opts = append(opts, slack.MsgOptionIconURL(m.IconURL))
	}
	if m.ThreadTS != "" {
		opts = append(opts, slack.MsgOptionTS(m.ThreadTS))
		if m.Broadcast {
			opts = append(opts, slack.MsgOptionBroadcast())
		}
	}
	if m.NoUnfurl {
		opts = append(opts, slack.MsgOptionDisableLinkUnfurl(), slack.MsgOptionDisableMediaUnfurl())
	}
	_, ts, err := c.api.PostMessageContext(ctx, channel, opts...)
	return ts, classify(err)
}

// UpdateMessage replaces a message's text.
func (c *Client) UpdateMessage(ctx context.Context, channel, ts, text string) error {
	_, _, _, err := c.api.UpdateMessageContext(ctx, channel, ts, slack.MsgOptionText(text, false))
	return classify(err)
}

// DeleteMessage deletes a message.
func (c *Client) DeleteMessage(ctx context.Context, channel, ts string) error {
	_, _, err := c.api.DeleteMessageContext(ctx, channel, ts)
	return classify(err)
}

// UploadFile uploads a file and shares it in the channel or thread under the
// sender's name, using the external upload flow.
func (c *Client) UploadFile(ctx context.Context, channel, threadTS string, f router.Upload, username, iconURL string) (string, string, error) {
	up, err := c.api.GetUploadURLExternalContext(ctx, slack.GetUploadURLExternalParameters{FileName: f.Name, FileSize: len(f.Data)})
	if err != nil {
		return "", "", classify(err)
	}
	if err := c.api.UploadToURL(ctx, slack.UploadToURLParameters{UploadURL: up.UploadURL, Reader: bytes.NewReader(f.Data), Filename: f.Name}); err != nil {
		return "", "", classify(err)
	}
	// slack-go's CompleteUploadExternal has no username/icon_url, which the
	// method now accepts (with chat:write.customize), so call it directly.
	files, _ := json.Marshal([]map[string]string{{"id": up.FileID, "title": f.Name}})
	form := url.Values{"files": {string(files)}, "channel_id": {channel}}
	if threadTS != "" {
		form.Set("thread_ts", threadTS)
	}
	if username != "" {
		form.Set("username", username)
	}
	if iconURL != "" {
		form.Set("icon_url", iconURL)
	}
	if err := c.callForm(ctx, "files.completeUploadExternal", form, nil); err != nil {
		return up.FileID, "", err
	}
	return up.FileID, c.shareTS(ctx, up.FileID, channel), nil
}

// shareTS waits for the ts of the message that shares a file. Slack processes
// uploads asynchronously, so it may take a moment to appear: in files.info,
// or as the bridge's own file_share event.
func (c *Client) shareTS(ctx context.Context, fileID, channel string) string {
	for i := 0; i < 8; i++ {
		if ts := c.sharedAt(fileID); ts != "" {
			return ts
		}
		f, _, _, err := c.api.GetFileInfoContext(ctx, fileID, 0, 0)
		if err == nil {
			for _, shares := range []map[string][]slack.ShareFileInfo{f.Shares.Public, f.Shares.Private} {
				if s := shares[channel]; len(s) > 0 {
					return s[0].Ts
				}
			}
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(time.Duration(250*(i+1)) * time.Millisecond):
		}
	}
	if ts := c.sharedAt(fileID); ts != "" {
		return ts
	}
	c.log.Warn("upload share ts not reported in time; will record it when the share event arrives", "file", fileID)
	return ""
}

// DeleteFile deletes an uploaded file, which also removes its share.
func (c *Client) DeleteFile(ctx context.Context, fileID string) error {
	return classify(c.api.DeleteFileContext(ctx, fileID))
}

// AddReaction adds the bot's reaction.
func (c *Client) AddReaction(ctx context.Context, channel, ts, name string) error {
	err := classify(c.api.AddReactionContext(ctx, name, slack.NewRefToMessage(channel, ts)))
	if isSlackErr(err, "already_reacted") || isSlackErr(err, "invalid_name") {
		return nil
	}
	return err
}

// RemoveReaction removes the bot's reaction.
func (c *Client) RemoveReaction(ctx context.Context, channel, ts, name string) error {
	err := classify(c.api.RemoveReactionContext(ctx, name, slack.NewRefToMessage(channel, ts)))
	if isSlackErr(err, "no_reaction") || isSlackErr(err, "invalid_name") {
		return nil
	}
	return err
}

// Download fetches a Slack file with the bot token.
func (c *Client) Download(ctx context.Context, f event.File) ([]byte, error) {
	var buf bytes.Buffer
	if err := c.api.GetFileContext(ctx, f.URL, &buf); err != nil {
		return nil, classify(err)
	}
	return buf.Bytes(), nil
}

// FetchMessage reads one message.
func (c *Client) FetchMessage(ctx context.Context, channel, ts string) (*event.Event, error) {
	msgs, err := c.history(ctx, "conversations.history", url.Values{
		"channel": {channel}, "latest": {ts}, "oldest": {ts}, "inclusive": {"true"}, "limit": {"1"},
	})
	if err == nil && len(msgs) == 0 {
		msgs, err = c.history(ctx, "conversations.replies", url.Values{
			"channel": {channel}, "ts": {ts}, "latest": {ts}, "inclusive": {"true"}, "limit": {"1"},
		})
	}
	if err != nil {
		return nil, err
	}
	for _, m := range msgs {
		if m.TS == ts {
			if c.Self.owns(&m) {
				// One of the bridge's own posts that it has no record of.
				// Never treat it as a root to bridge: that would echo it.
				return nil, fmt.Errorf("%w: own post %s", router.ErrNotFound, ts)
			}
			m.Channel = channel
			ev, ok := c.Translator.newMessage(ctx, &m, event.Message)
			if !ok {
				// Still usable as a thread root (e.g. our own post or a system message).
				ev = event.Event{Kind: event.Message, Source: event.Slack, SourceChannel: channel, MessageID: ts, Text: m.Text,
					Author: c.Translator.author(ctx, &m, m.BotID != "")}
			}
			return &ev, nil
		}
	}
	return nil, router.ErrNotFound
}

// FindPosted looks for a post of the bridge's that matches p, made since the
// given time, after a failure that may have come after Slack accepted it.
func (c *Client) FindPosted(ctx context.Context, channel string, p router.SlackPost, since time.Time) (string, bool) {
	form := url.Values{"channel": {channel}, "oldest": {fmt.Sprintf("%d.000000", since.Unix())}, "limit": {"50"}}
	method := "conversations.history"
	if p.ThreadTS != "" {
		method = "conversations.replies"
		form.Set("ts", p.ThreadTS)
	}
	msgs, err := c.history(ctx, method, form)
	if err != nil {
		c.log.Warn("could not check for an earlier post", "err", err)
		return "", false
	}
	for _, m := range msgs {
		if c.Self.owns(&m) && m.Text == p.Text && (p.Username == "" || m.Username == p.Username) && m.TS != p.ThreadTS {
			return m.TS, true
		}
	}
	return "", false
}

func (c *Client) history(ctx context.Context, method string, form url.Values) ([]rawMsg, error) {
	var resp struct {
		Messages []rawMsg `json:"messages"`
		HasMore  bool     `json:"has_more"`
		Meta     struct {
			NextCursor string `json:"next_cursor"`
		} `json:"response_metadata"`
	}
	if err := c.callForm(ctx, method, form, &resp); err != nil {
		return nil, err
	}
	return resp.Messages, nil
}

// CatchUp returns the messages posted since the cursor, oldest first, within
// the age and count caps, as Message events.
func (c *Client) CatchUp(ctx context.Context, channel, sinceTS string, maxAge time.Duration, maxN int) ([]event.Event, bool, error) {
	oldest := sinceTS
	if floor := fmt.Sprintf("%d.000000", time.Now().Add(-maxAge).Unix()); store.CompareSlackTS(floor, oldest) > 0 {
		oldest = floor
	}
	var all []rawMsg
	cursor := ""
	for page := 0; page < 20; page++ {
		form := url.Values{"channel": {channel}, "oldest": {oldest}, "limit": {"200"}}
		if cursor != "" {
			form.Set("cursor", cursor)
		}
		var resp struct {
			Messages []rawMsg `json:"messages"`
			Meta     struct {
				NextCursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := c.callForm(ctx, "conversations.history", form, &resp); err != nil {
			return nil, false, err
		}
		all = append(all, resp.Messages...)
		if resp.Meta.NextCursor == "" {
			break
		}
		cursor = resp.Meta.NextCursor
	}
	// Replies live in threads, which history does not return.
	var threads []rawMsg
	for _, m := range all {
		if m.ReplyCount > 0 && store.CompareSlackTS(m.LatestReply, oldest) > 0 {
			threads = append(threads, m)
		}
	}
	// Threads whose root is older than the window can still have new replies;
	// history only reports roots inside the window, so those are caught when
	// the next live reply arrives.
	for _, root := range threads {
		replies, err := c.history(ctx, "conversations.replies", url.Values{"channel": {channel}, "ts": {root.TS}, "oldest": {oldest}, "limit": {"200"}})
		if err != nil {
			c.log.Warn("catch-up: thread replies not fetched", "thread", root.TS, "err", err)
			continue
		}
		for _, r := range replies {
			if r.TS != root.TS {
				all = append(all, r)
			}
		}
	}
	sort.Slice(all, func(i, j int) bool { return store.CompareSlackTS(all[i].TS, all[j].TS) < 0 })
	seen := map[string]bool{}
	var out []event.Event
	for i := range all {
		m := &all[i]
		if seen[m.TS] || store.CompareSlackTS(m.TS, oldest) <= 0 {
			continue
		}
		seen[m.TS] = true
		m.Channel = channel
		if ev, ok := c.Translator.Message(ctx, m); ok && ev.Kind == event.Message {
			ev.Catchup = true
			out = append(out, ev)
		}
	}
	truncated := false
	if len(out) > maxN {
		out, truncated = out[len(out)-maxN:], true
	}
	return out, truncated, nil
}

// callForm calls a Web API method directly. The token travels only in the
// Authorization header and never appears in errors.
func (c *Client) callForm(ctx context.Context, method string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiURL+method, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+c.botToken)
	resp, err := c.http.Do(req)
	if err != nil {
		return router.Ambiguous(fmt.Errorf("slack %s: %w", method, scrub(err)))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode == http.StatusTooManyRequests {
		after, _ := time.ParseDuration(resp.Header.Get("Retry-After") + "s")
		return router.Retryable(fmt.Errorf("slack %s: rate limited", method), after)
	}
	if resp.StatusCode >= 500 {
		return router.Ambiguous(fmt.Errorf("slack %s: HTTP %d", method, resp.StatusCode))
	}
	var base struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &base); err != nil {
		return fmt.Errorf("slack %s: bad response (HTTP %d)", method, resp.StatusCode)
	}
	if !base.OK {
		return slack.SlackErrorResponse{Err: base.Error}
	}
	if out != nil {
		return json.Unmarshal(body, out)
	}
	return nil
}

// classify maps slack-go errors onto the router's retry and sentinel errors.
func classify(err error) error {
	if err == nil {
		return nil
	}
	var rl *slack.RateLimitedError
	if errors.As(err, &rl) {
		return router.Retryable(err, rl.RetryAfter)
	}
	// Server errors and network failures may come after Slack acted, so
	// a post is looked for before it is sent again.
	var sc slack.StatusCodeError
	if errors.As(err, &sc) && sc.Code >= 500 {
		return router.Ambiguous(err)
	}
	var ne net.Error
	if errors.As(err, &ne) || errors.Is(err, context.DeadlineExceeded) {
		return router.Ambiguous(scrub(err))
	}
	switch {
	case isSlackErr(err, "cant_delete_message"), isSlackErr(err, "cant_update_message"):
		return fmt.Errorf("%w: %v", router.ErrCannotDelete, err)
	case isSlackErr(err, "message_not_found"), isSlackErr(err, "file_not_found"), isSlackErr(err, "file_deleted"):
		return fmt.Errorf("%w: %v", router.ErrNotFound, err)
	case isSlackErr(err, "internal_error"), isSlackErr(err, "service_unavailable"), isSlackErr(err, "fatal_error"):
		return router.Ambiguous(err)
	}
	return err
}

func isSlackErr(err error, code string) bool {
	if err == nil {
		return false
	}
	var se slack.SlackErrorResponse
	if errors.As(err, &se) {
		return se.Err == code
	}
	return strings.Contains(err.Error(), code)
}

// scrub drops URLs from transport errors so query strings never reach logs.
func scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s request failed: %w", ue.Op, ue.Err)
	}
	return err
}

// recent remembers the last n keys, for dropping redelivered events.
type recent struct {
	mu   sync.Mutex
	n    int
	set  map[string]struct{}
	ring []string
}

func newRecent(n int) *recent { return &recent{n: n, set: map[string]struct{}{}} }

// add records key and reports whether it was new.
func (r *recent) add(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.set[key]; ok {
		return false
	}
	r.set[key] = struct{}{}
	r.ring = append(r.ring, key)
	if len(r.ring) > r.n {
		delete(r.set, r.ring[0])
		r.ring = r.ring[1:]
	}
	return true
}
