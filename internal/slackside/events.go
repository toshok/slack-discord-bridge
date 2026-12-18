// Package slackside is the bridge's Slack adapter: a Socket Mode source that
// turns Slack events into bridge events, and a Web API sink.
package slackside

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"bridge/internal/event"
	"bridge/internal/identity"
)

// rawMsg is a Slack message as it appears in events and history. It is
// parsed by hand so that blocks stay raw JSON for the formatter.
type rawMsg struct {
	Type            string          `json:"type"`
	Subtype         string          `json:"subtype"`
	Channel         string          `json:"channel"`
	User            string          `json:"user"`
	BotID           string          `json:"bot_id"`
	AppID           string          `json:"app_id"`
	Username        string          `json:"username"`
	Text            string          `json:"text"`
	TS              string          `json:"ts"`
	ThreadTS        string          `json:"thread_ts"`
	Blocks          json.RawMessage `json:"blocks"`
	Files           []rawFile       `json:"files"`
	Attachments     []rawAttachment `json:"attachments"`
	Message         *rawMsg         `json:"message"`
	PreviousMessage *rawMsg         `json:"previous_message"`
	DeletedTS       string          `json:"deleted_ts"`
	Hidden          bool            `json:"hidden"`
	ReplyCount      int             `json:"reply_count"`
	LatestReply     string          `json:"latest_reply"`
	Icons           *struct {
		Image48 string `json:"image_48"`
		Image72 string `json:"image_72"`
	} `json:"icons"`
	BotProfile *struct {
		Name  string `json:"name"`
		AppID string `json:"app_id"`
		Icons struct {
			Image72 string `json:"image_72"`
		} `json:"icons"`
	} `json:"bot_profile"`
}

type rawFile struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	Title              string `json:"title"`
	Mimetype           string `json:"mimetype"`
	Size               int64  `json:"size"`
	URLPrivate         string `json:"url_private"`
	URLPrivateDownload string `json:"url_private_download"`
	Mode               string `json:"mode"`
}

type rawAttachment struct {
	Fallback    string `json:"fallback"`
	Pretext     string `json:"pretext"`
	Title       string `json:"title"`
	TitleLink   string `json:"title_link"`
	Text        string `json:"text"`
	AuthorName  string `json:"author_name"`
	FromURL     string `json:"from_url"`
	IsShare     bool   `json:"is_share"`
	IsMsgUnfurl bool   `json:"is_msg_unfurl"`
}

type rawReaction struct {
	Type     string `json:"type"`
	User     string `json:"user"`
	Reaction string `json:"reaction"`
	Item     struct {
		Type    string `json:"type"`
		Channel string `json:"channel"`
		TS      string `json:"ts"`
	} `json:"item"`
	EventTS string `json:"event_ts"`
}

// Self identifies the bridge's own Slack app, so its posts are never bridged back.
type Self struct {
	UserID string // the bot user
	BotID  string
	AppID  string
}

func (s Self) owns(m *rawMsg) bool {
	if m == nil {
		return false
	}
	if s.BotID != "" && m.BotID == s.BotID {
		return true
	}
	if s.AppID != "" && (m.AppID == s.AppID || (m.BotProfile != nil && m.BotProfile.AppID == s.AppID)) {
		return true
	}
	return s.UserID != "" && m.User == s.UserID
}

// UserLookup resolves a Slack user's display identity.
type UserLookup func(ctx context.Context, id string) (identity.SlackUser, error)

// Translator turns raw Slack events into bridge events.
type Translator struct {
	Self            Self
	BridgeOtherBots bool
	Users           UserLookup
}

// bridgedSubtypes are the message subtypes that carry a message to bridge.
var bridgedSubtypes = map[string]bool{
	"": true, "file_share": true, "thread_broadcast": true, "me_message": true, "bot_message": true,
}

// Message translates a message event (any subtype). ok is false when the
// event is not bridged: our own post, a system message, an unfurl update.
func (t *Translator) Message(ctx context.Context, m *rawMsg) (event.Event, bool) {
	switch m.Subtype {
	case "message_changed":
		return t.changed(ctx, m)
	case "message_deleted":
		if t.Self.owns(m.PreviousMessage) {
			return event.Event{}, false
		}
		ts := m.DeletedTS
		if ts == "" && m.PreviousMessage != nil {
			ts = m.PreviousMessage.TS
		}
		return event.Event{Kind: event.Delete, Source: event.Slack, SourceChannel: m.Channel, MessageID: ts}, ts != ""
	}
	if !bridgedSubtypes[m.Subtype] || m.Hidden {
		return event.Event{}, false
	}
	return t.newMessage(ctx, m, event.Message)
}

func (t *Translator) newMessage(ctx context.Context, m *rawMsg, kind event.Kind) (event.Event, bool) {
	if t.Self.owns(m) {
		return event.Event{}, false
	}
	isBot := m.BotID != "" || m.Subtype == "bot_message"
	if isBot && !t.BridgeOtherBots {
		return event.Event{}, false
	}
	ev := event.Event{
		Kind:          kind,
		Source:        event.Slack,
		SourceChannel: m.Channel,
		MessageID:     m.TS,
		Text:          m.Text,
		Broadcast:     m.Subtype == "thread_broadcast",
		Me:            m.Subtype == "me_message",
		Time:          tsTime(m.TS),
	}
	if m.ThreadTS != "" && m.ThreadTS != m.TS {
		ev.ThreadID = m.ThreadTS
	}
	if len(m.Blocks) > 0 && !bytes.Equal(m.Blocks, []byte("null")) {
		ev.SlackBlocks = m.Blocks
	}
	ev.Author = t.author(ctx, m, isBot)
	for _, f := range m.Files {
		if f.Mode == "tombstone" || f.Mode == "hidden_by_limit" || f.ID == "" {
			continue
		}
		url := f.URLPrivateDownload
		if url == "" {
			url = f.URLPrivate
		}
		name := f.Name
		if name == "" {
			name = f.Title
		}
		ev.Files = append(ev.Files, event.File{ID: f.ID, Name: name, MimeType: f.Mimetype, Size: f.Size, URL: url})
	}
	for _, a := range m.Attachments {
		if x := attachmentText(a); x != "" {
			ev.Extra = append(ev.Extra, x)
		}
	}
	if ev.Text == "" && len(ev.Files) == 0 && len(ev.Extra) == 0 && ev.SlackBlocks == nil {
		return event.Event{}, false
	}
	return ev, true
}

func (t *Translator) author(ctx context.Context, m *rawMsg, isBot bool) event.Author {
	if isBot {
		a := event.Author{ID: m.BotID, IsBot: true, Name: m.Username}
		if m.BotProfile != nil {
			if a.Name == "" {
				a.Name = m.BotProfile.Name
			}
			a.AvatarURL = m.BotProfile.Icons.Image72
		}
		if m.Icons != nil && m.Icons.Image72 != "" {
			a.AvatarURL = m.Icons.Image72
		} else if m.Icons != nil && m.Icons.Image48 != "" {
			a.AvatarURL = m.Icons.Image48
		}
		if m.User != "" && a.Name == "" {
			if u, err := t.Users(ctx, m.User); err == nil {
				a.Name, a.AvatarURL = u.Name, u.AvatarURL
			}
		}
		if a.Name == "" {
			a.Name = "bot"
		}
		return a
	}
	a := event.Author{ID: m.User, Name: m.User}
	if u, err := t.Users(ctx, m.User); err == nil {
		a.Name, a.AvatarURL, a.IsBot = u.Name, u.AvatarURL, u.IsBot
	}
	return a
}

// attachmentText renders a legacy attachment worth bridging: a shared
// message, or a bot's own attachment. Link unfurls are skipped, since Discord
// makes its own preview from the URL.
func attachmentText(a rawAttachment) string {
	if a.FromURL != "" && !a.IsShare && !a.IsMsgUnfurl {
		return ""
	}
	body := a.Text
	if body == "" {
		body = a.Fallback
	}
	if a.IsShare || a.IsMsgUnfurl {
		lines := []string{}
		for _, l := range strings.Split(strings.TrimSpace(body), "\n") {
			lines = append(lines, "> "+l)
		}
		head := "> "
		if a.AuthorName != "" {
			head += "**" + a.AuthorName + "**"
		}
		return strings.TrimSpace(head + "\n" + strings.Join(lines, "\n"))
	}
	var parts []string
	if a.Pretext != "" {
		parts = append(parts, a.Pretext)
	}
	if a.Title != "" {
		if a.TitleLink != "" {
			parts = append(parts, "**"+a.Title+"** "+a.TitleLink)
		} else {
			parts = append(parts, "**"+a.Title+"**")
		}
	}
	if body != "" {
		parts = append(parts, body)
	}
	return strings.Join(parts, "\n")
}

func (t *Translator) changed(ctx context.Context, m *rawMsg) (event.Event, bool) {
	inner := m.Message
	if inner == nil || t.Self.owns(inner) {
		return event.Event{}, false
	}
	if inner.Channel == "" {
		inner.Channel = m.Channel
	}
	// A root with replies is "deleted" by turning it into a tombstone.
	if inner.Subtype == "tombstone" {
		return event.Event{Kind: event.Delete, Source: event.Slack, SourceChannel: m.Channel, MessageID: inner.TS}, true
	}
	// Unfurls and reply-count changes arrive as message_changed with the
	// same text: not an edit.
	if prev := m.PreviousMessage; prev != nil && prev.Text == inner.Text && bytes.Equal(prev.Blocks, inner.Blocks) {
		return event.Event{}, false
	}
	return t.newMessage(ctx, inner, event.Edit)
}

// Reaction translates reaction_added/removed.
func (t *Translator) Reaction(r *rawReaction) (event.Event, bool) {
	if r.Item.Type != "message" || r.User == t.Self.UserID {
		return event.Event{}, false
	}
	kind := event.ReactionAdd
	if r.Type == "reaction_removed" {
		kind = event.ReactionRemove
	}
	return event.Event{
		Kind: kind, Source: event.Slack, SourceChannel: r.Item.Channel, MessageID: r.Item.TS,
		Emoji: r.Reaction, Author: event.Author{ID: r.User},
	}, true
}

func tsTime(ts string) time.Time {
	sec, _, _ := strings.Cut(ts, ".")
	n, err := strconv.ParseInt(sec, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(n, 0)
}
