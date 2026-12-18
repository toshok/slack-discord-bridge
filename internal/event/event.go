// Package event defines the platform-neutral event that flows from a source
// adapter through the router to a pair worker.
package event

import "time"

// Platform names a side of the bridge.
type Platform string

const (
	Slack   Platform = "slack"
	Discord Platform = "discord"
)

// Other returns the opposite side.
func (p Platform) Other() Platform {
	if p == Slack {
		return Discord
	}
	return Slack
}

// Kind is what happened.
type Kind string

const (
	Message        Kind = "message"
	Edit           Kind = "edit"
	Delete         Kind = "delete"
	ReactionAdd    Kind = "reaction_add"
	ReactionRemove Kind = "reaction_remove"
)

// Author is who caused the event, as the source platform sees them.
type Author struct {
	ID        string // Slack user ID or Discord user ID
	Name      string // display name to show on the other side
	AvatarURL string
	IsBot     bool
}

// File is an attachment to copy across. URL needs the source platform's
// credentials (Slack) or is short-lived (Discord), so it is fetched by the
// source adapter's Download method, never linked.
type File struct {
	ID       string
	Name     string
	MimeType string
	Size     int64
	URL      string
}

// Event is one thing that happened on one side.
type Event struct {
	Kind   Kind
	Source Platform
	// SourceChannel is the bridged channel on the source side. The router
	// uses it to find the pair; for a Discord thread it is the thread's parent.
	SourceChannel string

	// MessageID is the Slack ts or Discord message ID the event is about.
	MessageID string
	// ThreadID is, on Slack, the thread_ts when the message is a thread reply
	// (and differs from ts); on Discord, the thread channel ID when the message
	// is inside a thread. Empty for top-level messages.
	ThreadID string
	// ThreadName is the Discord thread's name, used when the bridge must open a
	// Slack thread that has no bridged root.
	ThreadName string
	// ThreadOwner is the Discord user who created the thread.
	ThreadOwner *Author

	Author Author

	// Text is the message body in the source platform's own markup.
	Text string
	// SlackBlocks is the raw JSON of a Slack message's blocks, so the formatter
	// can build from rich_text instead of regex-parsing Text.
	SlackBlocks []byte
	Files       []File

	// ReplyTo is a Discord inline reply's referenced message (not thread).
	ReplyTo *Reference
	// Forwarded holds the content of a Discord forwarded message.
	Forwarded *Reference
	// Extra holds plain-text fallbacks for content that cannot be bridged
	// natively: Discord embeds, stickers, polls, Slack attachments.
	Extra []string

	// Broadcast marks a Slack thread reply also sent to the channel.
	Broadcast bool
	// Me marks a Slack /me message.
	Me bool

	// Emoji is the reaction for ReactionAdd/Remove: the Slack reaction name on
	// Slack, or the Unicode character or "name:id" custom emoji on Discord.
	Emoji string

	Time time.Time
	// DedupKey identifies a delivery, for platforms that redeliver (Slack's
	// event_id). Empty when not applicable.
	DedupKey string
	// Catchup marks an event replayed from history after downtime.
	Catchup bool
}

// Reference is another message an event quotes.
type Reference struct {
	MessageID  string
	AuthorID   string
	AuthorName string
	Text       string
}
