package discordside

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"bridge/internal/event"
	"bridge/internal/store"
)

// Handlers receive what the Discord source sees.
type Handlers struct {
	Dispatch func(event.Event)
	Allowed  func(channel string) bool
	// Link completes account linking for /link and returns the reply text.
	Link func(ctx context.Context, code, discordUserID string) string
}

// Run installs the gateway handlers. Call before Open so nothing is missed.
func (c *Client) Run(ctx context.Context, h Handlers) {
	c.S.AddHandler(func(s *discordgo.Session, m *discordgo.MessageCreate) {
		c.onMessage(m.Message, event.Message, h)
	})
	c.S.AddHandler(func(s *discordgo.Session, m *discordgo.MessageUpdate) {
		// Updates without an edit timestamp are embeds resolving, a thread
		// being started, and similar: not edits.
		if m.Message == nil || m.Author == nil || m.EditedTimestamp == nil {
			return
		}
		c.onMessage(m.Message, event.Edit, h)
	})
	c.S.AddHandler(func(s *discordgo.Session, m *discordgo.MessageDelete) {
		c.onDelete(m.ChannelID, m.ID, h)
	})
	c.S.AddHandler(func(s *discordgo.Session, m *discordgo.MessageDeleteBulk) {
		for _, id := range m.Messages {
			c.onDelete(m.ChannelID, id, h)
		}
	})
	c.S.AddHandler(func(s *discordgo.Session, r *discordgo.MessageReactionAdd) {
		c.onReaction(r.MessageReaction, event.ReactionAdd, h)
	})
	c.S.AddHandler(func(s *discordgo.Session, r *discordgo.MessageReactionRemove) {
		c.onReaction(r.MessageReaction, event.ReactionRemove, h)
	})
	c.S.AddHandler(func(s *discordgo.Session, i *discordgo.InteractionCreate) {
		c.onInteraction(ctx, i, h)
	})
}

// place finds where a channel ID sits relative to the bridged channels:
// the bridged parent and, for a thread under it, the thread.
func (c *Client) place(channelID string, allowed func(string) bool) (parent string, thread *discordgo.Channel, ok bool) {
	if allowed(channelID) {
		return channelID, nil, true
	}
	ch, err := c.channel(channelID)
	if err != nil || !ch.IsThread() || !allowed(ch.ParentID) {
		return "", nil, false
	}
	return ch.ParentID, ch, true
}

func (c *Client) onMessage(m *discordgo.Message, kind event.Kind, h Handlers) {
	if m.GuildID != "" && m.GuildID != c.GuildID {
		return
	}
	parent, thread, ok := c.place(m.ChannelID, h.Allowed)
	if !ok {
		return
	}
	if m.GuildID == "" {
		m.GuildID = c.GuildID
	}
	// Edits may omit the replied-to message; without it the quote line
	// would vanish from the Slack copy.
	if ref := m.MessageReference; kind == event.Edit && ref != nil && ref.Type == discordgo.MessageReferenceTypeDefault && m.ReferencedMessage == nil {
		refChannel := ref.ChannelID
		if refChannel == "" {
			refChannel = m.ChannelID
		}
		if rm, err := c.S.ChannelMessage(refChannel, ref.MessageID); err == nil {
			m.ReferencedMessage = rm
		}
	}
	ev, ok := c.translate(m, parent, kind)
	if !ok {
		return
	}
	c.addThread(&ev, thread)
	h.Dispatch(ev)
}

func (c *Client) addThread(ev *event.Event, thread *discordgo.Channel) {
	if thread == nil {
		return
	}
	ev.ThreadID = thread.ID
	ev.ThreadName = thread.Name
	if thread.OwnerID != "" {
		if m, ok := c.Member(thread.OwnerID); ok {
			ev.ThreadOwner = &event.Author{ID: m.ID, Name: m.DisplayName(), AvatarURL: m.AvatarURL, IsBot: m.IsBot}
		}
	}
}

func (c *Client) onDelete(channelID, id string, h Handlers) {
	parent, thread, ok := c.place(channelID, h.Allowed)
	if !ok {
		return
	}
	ev := event.Event{Kind: event.Delete, Source: event.Discord, SourceChannel: parent, MessageID: id}
	if thread != nil {
		ev.ThreadID = thread.ID
	}
	h.Dispatch(ev)
}

func (c *Client) onReaction(r *discordgo.MessageReaction, kind event.Kind, h Handlers) {
	if r.UserID == c.BotID || (r.GuildID != "" && r.GuildID != c.GuildID) {
		return
	}
	parent, _, ok := c.place(r.ChannelID, h.Allowed)
	if !ok {
		return
	}
	emoji := r.Emoji.Name
	if r.Emoji.ID != "" {
		emoji = r.Emoji.Name + ":" + r.Emoji.ID
	}
	h.Dispatch(event.Event{Kind: kind, Source: event.Discord, SourceChannel: parent, MessageID: r.MessageID,
		Emoji: emoji, Author: event.Author{ID: r.UserID}})
}

// bridgedTypes are the message types that carry user content.
var bridgedTypes = map[discordgo.MessageType]bool{
	discordgo.MessageTypeDefault:            true,
	discordgo.MessageTypeReply:              true,
	discordgo.MessageTypeChatInputCommand:   true,
	discordgo.MessageTypeContextMenuCommand: true,
}

// translate turns a Discord message into a bridge event. ok is false for the
// bridge's own posts, system messages, and (optionally) other bots.
func (c *Client) translate(m *discordgo.Message, parent string, kind event.Kind) (event.Event, bool) {
	if m.Author == nil || c.isOurWebhook(m.WebhookID) || m.Author.ID == c.BotID {
		return event.Event{}, false
	}
	if !c.BridgeOtherBots && (m.Author.Bot || m.WebhookID != "") {
		return event.Event{}, false
	}
	if !bridgedTypes[m.Type] {
		return event.Event{}, false
	}
	ev := event.Event{
		Kind: kind, Source: event.Discord, SourceChannel: parent, MessageID: m.ID,
		Author: c.author(m), Text: m.Content, Time: m.Timestamp,
	}
	ev.Files = attachments(m.Attachments)
	ev.Extra = extras(m)
	if ref := m.MessageReference; ref != nil {
		switch {
		case ref.Type == discordgo.MessageReferenceTypeForward && len(m.MessageSnapshots) > 0 && m.MessageSnapshots[0].Message != nil:
			snap := m.MessageSnapshots[0].Message
			ev.Forwarded = &event.Reference{MessageID: ref.MessageID, Text: snap.Content}
			ev.Files = append(ev.Files, attachments(snap.Attachments)...)
			ev.Extra = append(ev.Extra, extras(snap)...)
		case ref.Type == discordgo.MessageReferenceTypeDefault && m.ReferencedMessage != nil:
			rm := m.ReferencedMessage
			name := ""
			if rm.Author != nil {
				name = c.author(rm).Name
			}
			ev.ReplyTo = &event.Reference{MessageID: rm.ID, AuthorName: name, Text: rm.Content}
			if rm.Author != nil {
				ev.ReplyTo.AuthorID = rm.Author.ID
			}
			if ev.ReplyTo.Text == "" && len(rm.Attachments) > 0 {
				ev.ReplyTo.Text = "📎 " + rm.Attachments[0].Filename
			}
		}
	}
	if ev.Text == "" && len(ev.Files) == 0 && len(ev.Extra) == 0 && ev.Forwarded == nil {
		return event.Event{}, false
	}
	return ev, true
}

// author is the name and avatar Discord shows for a message's sender.
func (c *Client) author(m *discordgo.Message) event.Author {
	u := m.Author
	a := event.Author{ID: u.ID, IsBot: u.Bot || m.WebhookID != ""}
	member := m.Member
	if member == nil && m.WebhookID == "" {
		if sm, err := c.S.State.Member(c.GuildID, u.ID); err == nil {
			member = sm
		}
	}
	switch {
	case m.WebhookID != "":
		a.Name = u.Username // a webhook's per-message name
	case member != nil && member.Nick != "":
		a.Name = member.Nick
	default:
		a.Name = u.DisplayName()
	}
	if member != nil && member.Avatar != "" {
		mm := *member
		mm.User, mm.GuildID = u, c.GuildID
		a.AvatarURL = mm.AvatarURL("128")
	} else {
		a.AvatarURL = u.AvatarURL("128")
	}
	return a
}

func attachments(atts []*discordgo.MessageAttachment) []event.File {
	var out []event.File
	for _, a := range atts {
		out = append(out, event.File{ID: a.ID, Name: a.Filename, MimeType: a.ContentType, Size: int64(a.Size), URL: a.URL})
	}
	return out
}

// extras renders content Slack cannot show natively as short plain text.
// Link previews are skipped: Slack makes its own from the URL.
func extras(m *discordgo.Message) []string {
	var out []string
	for _, e := range m.Embeds {
		if e.Type != discordgo.EmbedTypeRich {
			continue
		}
		var parts []string
		if e.Author != nil && e.Author.Name != "" {
			parts = append(parts, e.Author.Name)
		}
		if e.Title != "" {
			t := "**" + e.Title + "**"
			if e.URL != "" {
				t = "[" + e.Title + "](" + e.URL + ")"
			}
			parts = append(parts, t)
		}
		if e.Description != "" {
			parts = append(parts, e.Description)
		}
		for _, f := range e.Fields {
			parts = append(parts, "**"+f.Name+"**: "+f.Value)
		}
		if len(parts) > 0 {
			out = append(out, strings.Join(parts, "\n"))
		}
	}
	for _, s := range m.StickerItems {
		out = append(out, "[sticker: "+s.Name+"]")
	}
	if p := m.Poll; p != nil {
		lines := []string{"📊 " + p.Question.Text}
		for _, a := range p.Answers {
			if a.Media != nil {
				lines = append(lines, "• "+a.Media.Text)
			}
		}
		out = append(out, strings.Join(lines, "\n"))
	}
	return out
}

// =====================================================================
// Slash command
// =====================================================================

// RegisterCommands installs /link in the server.
func (c *Client) RegisterCommands(ctx context.Context) error {
	_, err := c.S.ApplicationCommandBulkOverwrite(c.AppID, c.GuildID, []*discordgo.ApplicationCommand{{
		Name:        "link",
		Description: "Link your Discord account to your Slack account",
		Options: []*discordgo.ApplicationCommandOption{{
			Type: discordgo.ApplicationCommandOptionString, Name: "code", Required: true,
			Description: "The code /bridge-link gave you in Slack",
		}},
	}}, discordgo.WithContext(ctx))
	return err
}

func (c *Client) onInteraction(ctx context.Context, i *discordgo.InteractionCreate, h Handlers) {
	if i.Type != discordgo.InteractionApplicationCommand || h.Link == nil {
		return
	}
	data := i.ApplicationCommandData()
	if data.Name != "link" {
		return
	}
	code := ""
	for _, o := range data.Options {
		if o.Name == "code" {
			code = o.StringValue()
		}
	}
	user := i.User
	if i.Member != nil && i.Member.User != nil {
		user = i.Member.User
	}
	reply := "Could not tell who you are."
	if user != nil {
		reply = h.Link(ctx, code, user.ID)
	}
	err := c.S.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Content: reply, Flags: discordgo.MessageFlagsEphemeral},
	})
	if err != nil {
		c.log.Warn("interaction reply failed", "err", classify(err))
	}
}

// =====================================================================
// Catch-up
// =====================================================================

const discordEpochMS = 1420070400000

// SnowflakeAt is the smallest snowflake at time t.
func SnowflakeAt(t time.Time) string {
	ms := t.UnixMilli() - discordEpochMS
	if ms < 0 {
		ms = 0
	}
	return strconv.FormatUint(uint64(ms)<<22, 10)
}

// CatchUp returns messages posted after the cursor in the bridged channel and
// its active threads, oldest first, within the caps.
func (c *Client) CatchUp(ctx context.Context, channelID, afterID string, maxAge time.Duration, maxN int) ([]event.Event, bool, error) {
	after := afterID
	if floor := SnowflakeAt(time.Now().Add(-maxAge)); store.CompareSnowflake(floor, after) > 0 {
		after = floor
	}
	allowed := func(id string) bool { return id == channelID }
	var out []event.Event
	collect := func(chID string, thread *discordgo.Channel) error {
		cursor := after
		for page := 0; page < 20; page++ {
			msgs, err := c.S.ChannelMessages(chID, 100, "", cursor, "", discordgo.WithContext(ctx))
			if err != nil {
				return classify(err)
			}
			if len(msgs) == 0 {
				return nil
			}
			for _, m := range msgs {
				if store.CompareSnowflake(m.ID, cursor) > 0 {
					cursor = m.ID
				}
				m.GuildID = c.GuildID
				ev, ok := c.translate(m, channelID, event.Message)
				if !ok {
					continue
				}
				c.addThread(&ev, thread)
				ev.Catchup = true
				out = append(out, ev)
			}
			if len(msgs) < 100 {
				return nil
			}
		}
		return nil
	}
	if err := collect(channelID, nil); err != nil {
		return nil, false, err
	}
	threads, err := c.S.GuildThreadsActive(c.GuildID, discordgo.WithContext(ctx))
	if err != nil {
		c.log.Warn("catch-up: active threads not listed", "err", classify(err))
	} else {
		for _, th := range threads.Threads {
			if !allowed(th.ParentID) || store.CompareSnowflake(th.LastMessageID, after) <= 0 {
				continue
			}
			if err := collect(th.ID, th); err != nil {
				c.log.Warn("catch-up: thread not read", "thread", th.ID, "err", err)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return store.CompareSnowflake(out[i].MessageID, out[j].MessageID) < 0 })
	truncated := false
	if len(out) > maxN {
		out, truncated = out[len(out)-maxN:], true
	}
	return out, truncated, nil
}

// PermissionNames maps the permissions the bridge needs to their names.
var PermissionNames = []struct {
	Bit  int64
	Name string
}{
	{discordgo.PermissionViewChannel, "View Channel"},
	{discordgo.PermissionSendMessages, "Send Messages"},
	{discordgo.PermissionSendMessagesInThreads, "Send Messages in Threads"},
	{discordgo.PermissionCreatePublicThreads, "Create Public Threads"},
	{discordgo.PermissionReadMessageHistory, "Read Message History"},
	{discordgo.PermissionManageWebhooks, "Manage Webhooks"},
	{discordgo.PermissionAddReactions, "Add Reactions"},
	{discordgo.PermissionAttachFiles, "Attach Files"},
	{discordgo.PermissionEmbedLinks, "Embed Links"},
}

// ComputePermissions applies Discord's permission algorithm: base role
// permissions, then the channel's @everyone, role and member overwrites.
func ComputePermissions(guildID, ownerID string, roles []*discordgo.Role, memberID string, memberRoles []string, overwrites []*discordgo.PermissionOverwrite) int64 {
	if memberID == ownerID {
		return discordgo.PermissionAll
	}
	byID := map[string]*discordgo.Role{}
	for _, r := range roles {
		byID[r.ID] = r
	}
	var perms int64
	if r := byID[guildID]; r != nil {
		perms = r.Permissions
	}
	for _, id := range memberRoles {
		if r := byID[id]; r != nil {
			perms |= r.Permissions
		}
	}
	if perms&discordgo.PermissionAdministrator != 0 {
		return discordgo.PermissionAll
	}
	var allow, deny int64
	for _, o := range overwrites {
		if o.Type == discordgo.PermissionOverwriteTypeRole && o.ID == guildID {
			perms &^= o.Deny
			perms |= o.Allow
		}
	}
	isMine := map[string]bool{}
	for _, id := range memberRoles {
		isMine[id] = true
	}
	for _, o := range overwrites {
		if o.Type == discordgo.PermissionOverwriteTypeRole && isMine[o.ID] {
			allow |= o.Allow
			deny |= o.Deny
		}
	}
	perms &^= deny
	perms |= allow
	for _, o := range overwrites {
		if o.Type == discordgo.PermissionOverwriteTypeMember && o.ID == memberID {
			perms &^= o.Deny
			perms |= o.Allow
		}
	}
	return perms
}

// MissingPermissions names the required permissions absent from perms.
func MissingPermissions(perms int64) []string {
	var missing []string
	for _, p := range PermissionNames {
		if perms&p.Bit == 0 {
			missing = append(missing, p.Name)
		}
	}
	return missing
}
