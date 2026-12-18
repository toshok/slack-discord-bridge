// Package router sends each event to its channel pair's worker, which
// handles events one at a time: translate, resolve through the store, post,
// record the mapping, then take the next event.
package router

import (
	"context"
	"errors"
	"fmt"
	"time"

	"bridge/internal/event"
)

// Upload is a downloaded file ready to post.
type Upload struct {
	Name     string
	MimeType string
	Data     []byte
}

// SlackPost is a message to post to Slack as someone.
type SlackPost struct {
	Text      string
	ThreadTS  string
	Username  string
	IconURL   string
	Broadcast bool
	NoUnfurl  bool
}

// SlackSink is everything the worker needs to do on Slack.
type SlackSink interface {
	PostMessage(ctx context.Context, channel string, m SlackPost) (ts string, err error)
	UpdateMessage(ctx context.Context, channel, ts, text string) error
	// DeleteMessage returns ErrCannotDelete if Slack refuses.
	DeleteMessage(ctx context.Context, channel, ts string) error
	// UploadFile shares a file in the channel (or thread) under the given
	// name and icon. ts is the share message's ts, or "" if Slack did not
	// report it in time.
	UploadFile(ctx context.Context, channel, threadTS string, f Upload, username, iconURL string) (fileID, ts string, err error)
	DeleteFile(ctx context.Context, fileID string) error
	AddReaction(ctx context.Context, channel, ts, name string) error
	RemoveReaction(ctx context.Context, channel, ts, name string) error
	// Download fetches a Slack file using the bot token.
	Download(ctx context.Context, f event.File) ([]byte, error)
	// FetchMessage reads one message (used for thread roots the bridge
	// never saw), returning it as a Message event. It returns ErrNotFound
	// for the bridge's own posts: those are never a root to re-bridge.
	FetchMessage(ctx context.Context, channel, ts string) (*event.Event, error)
	// FindPosted looks for a post the bridge just made that matches m,
	// after a failure that may have happened after Slack accepted it.
	FindPosted(ctx context.Context, channel string, m SlackPost, since time.Time) (ts string, ok bool)
}

// DiscordPost is a message to post to Discord as someone, through the
// bridge's webhook.
type DiscordPost struct {
	Text      string
	Username  string
	AvatarURL string
	// Pings are the only user IDs the message may notify.
	Pings []string
	Files []Upload
}

// DiscordSink is everything the worker needs to do on Discord. threadID is
// "" for the bridged channel itself.
type DiscordSink interface {
	Post(ctx context.Context, threadID string, m DiscordPost) (messageID string, err error)
	Edit(ctx context.Context, threadID, messageID, text string, pings []string) error
	Delete(ctx context.Context, threadID, messageID string) error
	// StartThread opens a thread on a message in the bridged channel. The
	// thread's ID is the message's ID.
	StartThread(ctx context.Context, messageID, name string) (threadID string, err error)
	AddThreadMember(ctx context.Context, threadID, userID string) error
	// AddReaction and RemoveReaction take a Unicode emoji or "name:id".
	AddReaction(ctx context.Context, channelID, messageID, emoji string) error
	RemoveReaction(ctx context.Context, channelID, messageID, emoji string) error
	Download(ctx context.Context, f event.File) ([]byte, error)
	// FetchMessage reads one message, returning it as a Message event, or
	// ErrNotFound.
	FetchMessage(ctx context.Context, channelID, messageID string) (*event.Event, error)
	// UploadLimit is the largest file Discord accepts from the webhook.
	UploadLimit() int64
	// FindPosted looks for a webhook post the bridge just made that matches
	// m, after a failure that may have happened after Discord accepted it.
	FindPosted(ctx context.Context, threadID string, m DiscordPost, since time.Time) (messageID string, ok bool)
}

// ErrCannotDelete is returned by SlackSink.DeleteMessage when Slack will not
// let the bot delete a message.
var ErrCannotDelete = errors.New("platform refused to delete the message")

// ErrNotFound is returned when a message does not exist.
var ErrNotFound = errors.New("not found")

// RetryableError marks a failure worth retrying, such as a rate limit or a
// server error.
type RetryableError struct {
	Err   error
	After time.Duration // zero means use backoff
	// Ambiguous marks a failure (timeout, server error) that may have come
	// after the platform acted. A post is checked for before it is retried.
	Ambiguous bool
}

func (e *RetryableError) Error() string {
	if e.After > 0 {
		return fmt.Sprintf("%v (retry after %s)", e.Err, e.After)
	}
	return e.Err.Error()
}

func (e *RetryableError) Unwrap() error { return e.Err }

// Retryable wraps err as retryable: the platform did not act (a rate limit).
func Retryable(err error, after time.Duration) error {
	if err == nil {
		return nil
	}
	return &RetryableError{Err: err, After: after}
}

// Ambiguous wraps err as retryable, but the platform may have acted.
func Ambiguous(err error) error {
	if err == nil {
		return nil
	}
	return &RetryableError{Err: err, Ambiguous: true}
}
