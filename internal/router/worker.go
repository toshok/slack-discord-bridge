package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"bridge/internal/config"
	"bridge/internal/event"
	"bridge/internal/format"
	"bridge/internal/store"
)

// Resolver translates identities in both directions.
type Resolver interface {
	format.ToDiscord
	format.ToSlack
	// SlackUserName is a Slack user's display name, for plain-text places.
	SlackUserName(id string) string
}

// Worker handles one channel pair's events strictly one at a time.
type Worker struct {
	Pair     config.Pair
	Opts     config.Options
	Store    *store.Store
	Slack    SlackSink
	Discord  DiscordSink
	Resolver Resolver
	Log      *slog.Logger

	// MaxAttempts bounds retries of one platform call. Default 5.
	MaxAttempts int
	// Sleep is replaced in tests.
	Sleep func(context.Context, time.Duration) error

	queue chan event.Event
	done  chan struct{}
}

// Start begins processing. Events are accepted until Stop.
func (w *Worker) Start(ctx context.Context) {
	if w.MaxAttempts == 0 {
		w.MaxAttempts = 5
	}
	if w.Sleep == nil {
		w.Sleep = sleepCtx
	}
	if w.Log == nil {
		w.Log = slog.Default()
	}
	w.Log = w.Log.With("pair", w.Pair.Name)
	w.queue = make(chan event.Event, 1024)
	w.done = make(chan struct{})
	go func() {
		defer close(w.done)
		for ev := range w.queue {
			w.Handle(ctx, ev)
		}
	}()
}

// Enqueue adds an event to the queue.
func (w *Worker) Enqueue(ev event.Event) { w.queue <- ev }

// Stop stops accepting events and waits for the queue to drain.
func (w *Worker) Stop() {
	close(w.queue)
	<-w.done
}

// Handle processes one event synchronously. Exported for tests and for
// catch-up, which feeds events through the same path.
func (w *Worker) Handle(ctx context.Context, ev event.Event) {
	start := time.Now()
	dests, err := w.handle(ctx, ev)
	log := w.Log.With("direction", string(ev.Source)+"->"+string(ev.Source.Other()), "kind", string(ev.Kind),
		"source_id", ev.MessageID, "latency_ms", time.Since(start).Milliseconds())
	if ev.Catchup {
		log = log.With("catchup", true)
	}
	if err != nil {
		log.Error("event dropped", "err", err, "replay", replayInfo(ev))
		return
	}
	if dests == nil {
		log.Debug("event skipped")
		return
	}
	log.Info("bridged", "dest_ids", dests)
	if ev.Kind == event.Message {
		w.advanceCursor(ctx, ev)
	}
}

func replayInfo(ev event.Event) string {
	return fmt.Sprintf("source=%s channel=%s id=%s thread=%s author=%s", ev.Source, ev.SourceChannel, ev.MessageID, ev.ThreadID, ev.Author.ID)
}

func (w *Worker) advanceCursor(ctx context.Context, ev event.Event) {
	var err error
	if ev.Source == event.Slack {
		err = w.Store.AdvanceSlackCursor(ctx, w.Pair.Name, ev.MessageID)
	} else {
		err = w.Store.AdvanceDiscordCursor(ctx, w.Pair.Name, ev.MessageID)
	}
	if err != nil {
		w.Log.Warn("cursor not saved", "err", err)
	}
}

// handle returns the destination IDs it touched, nil when the event was
// deliberately skipped.
func (w *Worker) handle(ctx context.Context, ev event.Event) ([]string, error) {
	switch {
	case ev.Source == event.Slack && ev.Kind == event.Message:
		return w.slackMessage(ctx, ev)
	case ev.Source == event.Slack && ev.Kind == event.Edit:
		return w.slackEdit(ctx, ev)
	case ev.Source == event.Slack && ev.Kind == event.Delete:
		return w.slackDelete(ctx, ev)
	case ev.Source == event.Discord && ev.Kind == event.Message:
		return w.discordMessage(ctx, ev)
	case ev.Source == event.Discord && ev.Kind == event.Edit:
		return w.discordEdit(ctx, ev)
	case ev.Source == event.Discord && ev.Kind == event.Delete:
		return w.discordDelete(ctx, ev)
	case ev.Kind == event.ReactionAdd || ev.Kind == event.ReactionRemove:
		return w.reaction(ctx, ev)
	}
	return nil, nil
}

// retry runs a platform call, retrying retryable failures with backoff and
// honouring Retry-After.
func (w *Worker) retry(ctx context.Context, op string, f func() error) error {
	backoff := 500 * time.Millisecond
	var err error
	for attempt := 1; attempt <= w.MaxAttempts; attempt++ {
		if err = f(); err == nil {
			return nil
		}
		var re *RetryableError
		if !errors.As(err, &re) || attempt == w.MaxAttempts {
			break
		}
		wait := backoff
		if re.After > 0 {
			wait = re.After
		}
		w.Log.Warn("retrying", "op", op, "attempt", attempt, "wait", wait, "err", err)
		if serr := w.Sleep(ctx, wait); serr != nil {
			return serr
		}
		backoff = min(backoff*2, 30*time.Second)
	}
	return fmt.Errorf("%s: %w", op, err)
}

// retryPost is retry for calls that create a message. After an ambiguous
// failure the message may already exist, so it looks before posting again:
// a retry must never produce a duplicate.
func (w *Worker) retryPost(ctx context.Context, op string, post func() (string, error), find func(since time.Time) (string, bool)) (string, error) {
	since := time.Now().Add(-5 * time.Second)
	var id string
	checked := false
	err := w.retry(ctx, op, func() error {
		if checked {
			if found, ok := find(since); ok {
				id = found
				return nil
			}
		}
		var err error
		id, err = post()
		var re *RetryableError
		checked = errors.As(err, &re) && re.Ambiguous
		return err
	})
	return id, err
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// =====================================================================
// Slack -> Discord
// =====================================================================

func (w *Worker) slackMessage(ctx context.Context, ev event.Event) ([]string, error) {
	if known, err := w.Store.KnownSlack(ctx, w.Pair.Name, ev.MessageID); err != nil || known {
		return nil, err // echo of our own post, or a redelivery
	}
	threadID := ""
	if ev.ThreadID != "" && ev.ThreadID != ev.MessageID {
		var err error
		threadID, err = w.discordThreadFor(ctx, ev.ThreadID)
		if err != nil {
			return nil, err
		}
	}
	parts, err := w.postSlackToDiscord(ctx, ev, threadID, 0)
	if err != nil {
		return nil, err
	}
	if ev.Broadcast && threadID != "" && w.Opts.SlackBroadcastMode == "thread_and_channel" {
		more, err := w.postSlackToDiscord(ctx, ev, "", len(parts))
		if err != nil {
			w.Log.Warn("broadcast copy not posted", "err", err)
		}
		parts = append(parts, more...)
	}
	if err := w.Store.SaveParts(ctx, parts); err != nil {
		return nil, err
	}
	return discordIDs(parts), nil
}

func (w *Worker) renderForDiscord(ev event.Event) format.DiscordText {
	out := format.SlackToDiscord(ev.Text, ev.SlackBlocks, w.Resolver)
	if ev.Me && out.Text != "" {
		out.Text = "*" + out.Text + "*"
	}
	for _, x := range ev.Extra {
		if out.Text != "" {
			out.Text += "\n"
		}
		out.Text += x
	}
	return out
}

func slackHash(ev event.Event) string { return store.Hash(ev.Text, string(ev.SlackBlocks)) }

// postSlackToDiscord posts a Slack message's text and files to Discord and
// returns the parts to record, numbered from firstIndex.
func (w *Worker) postSlackToDiscord(ctx context.Context, ev event.Event, threadID string, firstIndex int) ([]store.Part, error) {
	rendered := w.renderForDiscord(ev)
	batches, notes := w.downloadSlackFiles(ctx, ev.Files)
	text := rendered.Text
	for _, n := range notes {
		if text != "" {
			text += "\n"
		}
		text += n
	}
	texts := format.Split(text, format.DiscordLimit)
	if text == "" {
		texts = nil
	}
	post := DiscordPost{
		Username:  w.discordName(ev.Author.Name),
		AvatarURL: ev.Author.AvatarURL,
		Pings:     rendered.Pings,
	}
	channelID := w.Pair.DiscordChannel
	if threadID != "" {
		channelID = threadID
	}
	var parts []store.Part
	record := func(id string, filesOnly bool) {
		parts = append(parts, store.Part{
			PairID: w.Pair.Name, SlackTS: ev.MessageID, DiscordMessageID: id, DiscordChannelID: channelID,
			PartIndex: firstIndex + len(parts), FilesOnly: filesOnly, Origin: store.OriginSlack,
			OriginUserID: ev.Author.ID, SrcHash: slackHash(ev),
		})
	}
	// Attachments ride on the first text part, as they do in a native post.
	for i := 0; i < len(texts) || (i == 0 && len(batches) > 0); i++ {
		p := post
		if i < len(texts) {
			p.Text = texts[i]
		}
		if i == 0 && len(batches) > 0 {
			p.Files = batches[0]
		}
		id, err := w.postDiscord(ctx, "discord post", threadID, p)
		if err != nil {
			if len(parts) > 0 {
				w.Log.Error("message partly bridged", "posted_parts", len(parts), "err", err)
				return parts, nil
			}
			return nil, err
		}
		record(id, i >= len(texts))
	}
	for _, batch := range batchesAfterFirst(batches) {
		p := post
		p.Files = batch
		p.Pings = nil
		id, err := w.postDiscord(ctx, "discord post files", threadID, p)
		if err != nil {
			w.Log.Error("attachments not bridged", "err", err)
			break
		}
		record(id, true)
	}
	return parts, nil
}

func (w *Worker) postDiscord(ctx context.Context, op, threadID string, p DiscordPost) (string, error) {
	return w.retryPost(ctx, op,
		func() (string, error) { return w.Discord.Post(ctx, threadID, p) },
		func(since time.Time) (string, bool) { return w.Discord.FindPosted(ctx, threadID, p, since) })
}

func (w *Worker) postSlack(ctx context.Context, op string, p SlackPost) (string, error) {
	return w.retryPost(ctx, op,
		func() (string, error) { return w.Slack.PostMessage(ctx, w.Pair.SlackChannel, p) },
		func(since time.Time) (string, bool) { return w.Slack.FindPosted(ctx, w.Pair.SlackChannel, p, since) })
}

func batchesAfterFirst(b [][]Upload) [][]Upload {
	if len(b) <= 1 {
		return nil
	}
	return b[1:]
}

// Discord allows 10 attachments per message and about 25 MiB per request.
const (
	discordMaxFiles    = 10
	discordMaxRequest  = 24 << 20
	slackMaxUploadSize = 1 << 30
)

// downloadSlackFiles fetches files and groups them into Discord-sized
// batches. Files too large to bridge become notes.
func (w *Worker) downloadSlackFiles(ctx context.Context, files []event.File) (batches [][]Upload, notes []string) {
	limit := w.Discord.UploadLimit()
	var cur []Upload
	var curSize int64
	for _, f := range files {
		if f.Size > limit {
			notes = append(notes, tooLarge(f, "Discord"))
			continue
		}
		var data []byte
		err := w.retry(ctx, "slack download", func() (err error) { data, err = w.Slack.Download(ctx, f); return })
		if err != nil {
			w.Log.Error("file not bridged", "file", f.Name, "err", err)
			notes = append(notes, fmt.Sprintf("📎 _%s could not be bridged_", format.PlainDiscord(f.Name)))
			continue
		}
		if int64(len(data)) > limit {
			notes = append(notes, tooLarge(f, "Discord"))
			continue
		}
		if len(cur) == discordMaxFiles || curSize+int64(len(data)) > discordMaxRequest {
			batches = append(batches, cur)
			cur, curSize = nil, 0
		}
		cur = append(cur, Upload{Name: f.Name, MimeType: f.MimeType, Data: data})
		curSize += int64(len(data))
	}
	if len(cur) > 0 {
		batches = append(batches, cur)
	}
	return batches, notes
}

func tooLarge(f event.File, to string) string {
	return fmt.Sprintf("📎 %s (%s) is too large to bridge to %s", f.Name, humanSize(f.Size), to)
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// discordThreadFor finds or opens the Discord thread for a Slack thread.
func (w *Worker) discordThreadFor(ctx context.Context, slackThreadTS string) (string, error) {
	if t, ok, err := w.Store.ThreadBySlack(ctx, w.Pair.Name, slackThreadTS); err != nil || ok {
		return t.DiscordThreadID, err
	}
	root, err := w.Store.MessageBySlack(ctx, w.Pair.Name, slackThreadTS)
	if err != nil {
		return "", err
	}
	var rootEv *event.Event
	if len(root) == 0 {
		// The root predates the bridge (or was missed): bridge it now, under
		// its author's name, so the whole conversation threads on Discord.
		err := w.retry(ctx, "slack fetch root", func() (err error) {
			rootEv, err = w.Slack.FetchMessage(ctx, w.Pair.SlackChannel, slackThreadTS)
			return
		})
		if errors.Is(err, ErrNotFound) {
			// Gone, or one of the bridge's own posts it has no record of:
			// never re-bridge it. The reply still arrives, at top level.
			w.Log.Warn("thread root unavailable; reply posted at top level", "thread", slackThreadTS)
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("thread root %s: %w", slackThreadTS, err)
		}
		root, err = w.postSlackToDiscord(ctx, *rootEv, "", 0)
		if err != nil {
			return "", err
		}
		if len(root) == 0 {
			w.Log.Warn("thread root had nothing to bridge; reply posted at top level", "thread", slackThreadTS)
			return "", nil
		}
		if err := w.Store.SaveParts(ctx, root); err != nil {
			return "", err
		}
	}
	starter := root[0]
	if starter.DiscordChannelID != w.Pair.DiscordChannel {
		// The root's Discord side is itself inside a thread; Discord cannot
		// nest threads, so keep replies in that thread.
		return starter.DiscordChannelID, nil
	}
	// The message may already have a Discord thread, opened from a reply
	// under another of its Slack parts (a Discord post's text and its file
	// are separate Slack messages). Join it rather than open another.
	if t, ok, err := w.Store.ThreadByDiscord(ctx, w.Pair.Name, starter.DiscordMessageID); err != nil {
		return "", err
	} else if ok {
		return t.DiscordThreadID, w.Store.SaveThread(ctx, store.Thread{PairID: w.Pair.Name, SlackThreadTS: slackThreadTS, DiscordThreadID: t.DiscordThreadID})
	}
	name := w.threadName(ctx, rootEv, slackThreadTS, starter)
	var threadID string
	err = w.retry(ctx, "discord start thread", func() (err error) {
		threadID, err = w.Discord.StartThread(ctx, starter.DiscordMessageID, name)
		return
	})
	if err != nil {
		return "", err
	}
	if err := w.Store.SaveThread(ctx, store.Thread{PairID: w.Pair.Name, SlackThreadTS: slackThreadTS, DiscordThreadID: threadID}); err != nil {
		return "", err
	}
	// On Slack, the author of a message hears about replies to it. Give a
	// Discord author the same by adding them to the new thread.
	if starter.Origin == store.OriginDiscord && w.Opts.AddThreadMembers {
		if err := w.Discord.AddThreadMember(ctx, threadID, starter.OriginUserID); err != nil {
			w.Log.Warn("could not add root author to thread", "err", err)
		}
	}
	return threadID, nil
}

func (w *Worker) threadName(ctx context.Context, rootEv *event.Event, ts string, starter store.Part) string {
	text := ""
	if rootEv != nil {
		text = rootEv.Text
	} else if starter.Origin == store.OriginDiscord {
		if m, err := w.Discord.FetchMessage(ctx, w.Pair.DiscordChannel, starter.DiscordMessageID); err == nil {
			text = m.Text
		}
	} else if m, err := w.Slack.FetchMessage(ctx, w.Pair.SlackChannel, ts); err == nil {
		text = format.MrkdwnToDiscord(m.Text, plainNames{w.Resolver}).Text
	}
	name := format.Snippet(format.PlainDiscord(text), 80)
	name = strings.TrimSuffix(strings.TrimSuffix(name, " …"), "…")
	if name == "" {
		name = "Thread"
	}
	return name
}

// plainNames renders Slack mentions as plain "@name" for thread names.
type plainNames struct{ Resolver }

func (p plainNames) SlackUser(id, label string) (string, string) {
	return "@" + p.Resolver.SlackUserName(id), ""
}
func (p plainNames) DiscordMemberByName(string) (string, bool) { return "", false }

func (w *Worker) discordName(name string) string {
	return name + w.Opts.SlackNameSuffix
}

func (w *Worker) slackName(name string) string {
	return name + w.Opts.DiscordNameSuffix
}

func (w *Worker) slackEdit(ctx context.Context, ev event.Event) ([]string, error) {
	parts, err := w.Store.MessageBySlack(ctx, w.Pair.Name, ev.MessageID)
	if err != nil || len(parts) == 0 || parts[0].Origin != store.OriginSlack {
		return nil, err
	}
	hash := slackHash(ev)
	if parts[0].SrcHash == hash {
		return nil, nil // unfurl or other no-op update
	}
	rendered := w.renderForDiscord(ev)
	texts := format.Split(rendered.Text, format.DiscordLimit)
	if rendered.Text == "" {
		texts = nil
	}
	newParts, ids, err := w.applyEdit(ctx, parts, texts, true, len(ev.Files) > 0,
		func(p store.Part, text string) error {
			return w.Discord.Edit(ctx, w.threadOf(p), p.DiscordMessageID, text, rendered.Pings)
		},
		func(p store.Part, text string) (store.Part, error) {
			id, err := w.postDiscord(ctx, "discord post extra part", w.threadOf(p), DiscordPost{
				Text: text, Username: w.discordName(ev.Author.Name), AvatarURL: ev.Author.AvatarURL, Pings: rendered.Pings,
			})
			p.DiscordMessageID = id
			return p, err
		},
		func(p store.Part) error { return w.Discord.Delete(ctx, w.threadOf(p), p.DiscordMessageID) },
		func(p store.Part) string { return p.DiscordChannelID },
	)
	if err != nil {
		return nil, err
	}
	for i := range newParts {
		newParts[i].SrcHash = hash
	}
	if err := w.Store.ReplaceParts(ctx, parts, newParts); err != nil {
		return nil, err
	}
	return ids, nil
}

// applyEdit rewrites a message's text parts after an edit, separately for
// each place the message was posted (a thread, and possibly a broadcast
// copy in the channel). It edits what exists, posts extra parts, and deletes
// parts no longer needed.
//
// inline says whether attachments live inside a message that can also carry
// text (Discord) rather than in separate file shares (Slack). Inline, an
// attachments-only message takes added text, and removing all text clears
// that message rather than deleting it. Otherwise text parts are posted or
// deleted around the file parts, which are left alone. withFiles says the
// edited message still has attachments.
func (w *Worker) applyEdit(ctx context.Context, parts []store.Part, texts []string, inline, withFiles bool,
	edit func(store.Part, string) error,
	post func(store.Part, string) (store.Part, error),
	del func(store.Part) error,
	place func(store.Part) string,
) ([]store.Part, []string, error) {
	var out []store.Part
	var ids []string
	var order []string
	seen := map[string]bool{}
	textParts := map[string][]store.Part{}
	fileParts := map[string][]store.Part{}
	nextIndex := 0
	for _, p := range parts {
		nextIndex = max(nextIndex, p.PartIndex+1)
		k := place(p)
		if !seen[k] {
			seen[k] = true
			order = append(order, k)
		}
		if p.FilesOnly {
			fileParts[k] = append(fileParts[k], p)
		} else {
			textParts[k] = append(textParts[k], p)
		}
	}
	doEdit := func(p store.Part, text string) error {
		if err := w.retry(ctx, "edit", func() error { return edit(p, text) }); err != nil {
			return err
		}
		ids = append(ids, partID(p))
		return nil
	}
	doDelete := func(p store.Part) {
		if err := w.retry(ctx, "delete surplus part", func() error { return del(p) }); err != nil && !errors.Is(err, ErrNotFound) {
			w.Log.Warn("surplus part not deleted", "err", err)
		}
	}
	for _, k := range order {
		g, files := textParts[k], fileParts[k]
		if inline && len(g) == 0 && len(files) > 0 && len(texts) > 0 {
			g, files = files[:1], files[1:] // the attachments' message takes the new text
		}
		out = append(out, files...)
		if len(texts) == 0 {
			start := 0
			if inline && withFiles && len(g) > 0 {
				// Keep the first message with its attachments, without text.
				if err := doEdit(g[0], ""); err != nil {
					return nil, nil, err
				}
				p := g[0]
				p.FilesOnly = true
				out = append(out, p)
				start = 1
			} else if len(g) > 0 && len(files) == 0 {
				// Nothing else is left at this place: keep the first part so
				// threads and reactions stay anchored.
				out = append(out, g[0])
				start = len(g)
			}
			for _, p := range g[start:] {
				doDelete(p)
			}
			continue
		}
		for i, text := range texts {
			if i < len(g) {
				if err := doEdit(g[i], text); err != nil {
					return nil, nil, err
				}
				p := g[i]
				p.FilesOnly = false
				out = append(out, p)
				continue
			}
			var tmpl store.Part
			switch {
			case len(g) > 0:
				tmpl = g[len(g)-1]
			case len(files) > 0:
				tmpl = files[0]
			default:
				tmpl = parts[0]
			}
			tmpl.PartIndex, tmpl.FilesOnly, tmpl.SlackFileID = nextIndex, false, ""
			nextIndex++
			np, err := post(tmpl, text)
			if err != nil {
				return nil, nil, err
			}
			out = append(out, np)
			ids = append(ids, partID(np))
		}
		for i := len(texts); i < len(g); i++ {
			doDelete(g[i])
		}
	}
	return out, ids, nil
}

func partID(p store.Part) string {
	if p.Origin == store.OriginSlack {
		return p.DiscordMessageID
	}
	return p.SlackTS
}

// threadOf returns the Discord thread a part lives in, or "".
func (w *Worker) threadOf(p store.Part) string {
	if p.DiscordChannelID == w.Pair.DiscordChannel {
		return ""
	}
	return p.DiscordChannelID
}

func (w *Worker) slackDelete(ctx context.Context, ev event.Event) ([]string, error) {
	parts, err := w.Store.MessageBySlack(ctx, w.Pair.Name, ev.MessageID)
	if err != nil || len(parts) == 0 || parts[0].Origin != store.OriginSlack {
		// A Slack admin removing a bridged Discord post does not delete the
		// Discord author's original.
		return nil, err
	}
	var ids []string
	for _, p := range parts {
		err := w.retry(ctx, "discord delete", func() error { return w.Discord.Delete(ctx, w.threadOf(p), p.DiscordMessageID) })
		if err != nil && !errors.Is(err, ErrNotFound) {
			w.Log.Warn("part not deleted", "id", p.DiscordMessageID, "err", err)
		}
		ids = append(ids, p.DiscordMessageID)
	}
	return ids, w.Store.DeleteParts(ctx, parts)
}

// =====================================================================
// Discord -> Slack
// =====================================================================

func (w *Worker) discordMessage(ctx context.Context, ev event.Event) ([]string, error) {
	if known, err := w.Store.KnownDiscord(ctx, w.Pair.Name, ev.MessageID); err != nil || known {
		return nil, err
	}
	threadTS := ""
	if ev.ThreadID != "" {
		var err error
		threadTS, err = w.slackThreadFor(ctx, ev)
		if err != nil {
			return nil, err
		}
	}
	if threadTS == "" && ev.ReplyTo != nil && w.Opts.DiscordReplyMode == "thread" {
		threadTS = w.slackThreadOfDiscordMessage(ctx, ev.ReplyTo.MessageID)
	}
	parts, err := w.postDiscordToSlack(ctx, ev, threadTS)
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		return nil, nil
	}
	if err := w.Store.SaveParts(ctx, parts); err != nil {
		return nil, err
	}
	return slackIDs(parts), nil
}

// slackThreadOfDiscordMessage returns the Slack thread a reply to a Discord
// message belongs in, or "" if that message was never bridged.
func (w *Worker) slackThreadOfDiscordMessage(ctx context.Context, id string) string {
	parts, err := w.Store.MessageByDiscord(ctx, w.Pair.Name, id)
	if err != nil || len(parts) == 0 {
		return ""
	}
	if parts[0].DiscordChannelID != w.Pair.DiscordChannel {
		if t, ok, _ := w.Store.ThreadByDiscord(ctx, w.Pair.Name, parts[0].DiscordChannelID); ok {
			return t.SlackThreadTS
		}
	}
	return firstSlackTS(parts)
}

func firstSlackTS(parts []store.Part) string {
	for _, p := range parts {
		if p.SlackTS != "" {
			return p.SlackTS
		}
	}
	return ""
}

func (w *Worker) renderForSlack(ctx context.Context, ev event.Event) format.SlackText {
	out := format.DiscordToSlack(ev.Text, w.Resolver)
	var pre []string
	if ev.ReplyTo != nil && (w.Opts.DiscordReplyMode != "thread" || ev.ThreadID != "") {
		pre = append(pre, w.quoteLine(ctx, ev.ReplyTo))
	} else if ev.ReplyTo != nil && w.slackThreadOfDiscordMessage(ctx, ev.ReplyTo.MessageID) == "" {
		pre = append(pre, w.quoteLine(ctx, ev.ReplyTo))
	}
	if ev.Forwarded != nil {
		fwd := format.DiscordToSlack(ev.Forwarded.Text, w.Resolver).Text
		lines := []string{"&gt; _Forwarded_"}
		for _, l := range strings.Split(fwd, "\n") {
			lines = append(lines, "&gt; "+strings.TrimPrefix(l, "&gt; "))
		}
		pre = append(pre, strings.Join(lines, "\n"))
	}
	text := strings.Join(append(pre, out.Text), "\n")
	for _, x := range ev.Extra {
		text = strings.TrimRight(text, "\n") + "\n" + format.EscapeSlack(x)
	}
	out.Text = strings.Trim(text, "\n")
	return out
}

var quoteMention = regexp.MustCompile(`^<@[UW][A-Z0-9]+>$`)

// quoteLine renders the one-line quote that stands in for a Discord inline
// reply. When the quoted message came from Slack, its author is mentioned
// so they get the notification a Discord reply would have given them.
func (w *Worker) quoteLine(ctx context.Context, ref *event.Reference) string {
	who := "*" + format.EscapeSlack(ref.AuthorName) + "*"
	if parts, err := w.Store.MessageByDiscord(ctx, w.Pair.Name, ref.MessageID); err == nil && len(parts) > 0 &&
		parts[0].Origin == store.OriginSlack && isSlackUserID(parts[0].OriginUserID) {
		who = "<@" + parts[0].OriginUserID + ">"
	} else if ref.AuthorID != "" {
		if m := w.Resolver.DiscordUser(ref.AuthorID); quoteMention.MatchString(m) {
			who = m // a linked Discord user is pinged on Slack too
		}
	}
	snippet := format.Snippet(ref.Text, 100)
	if snippet == "" {
		snippet = "_attachment_"
	} else {
		snippet = format.DiscordToSlack(snippet, w.Resolver).Text
	}
	return "&gt; " + who + ": " + strings.ReplaceAll(snippet, "\n", " ")
}

// isSlackUserID reports whether id is a person (U…/W…), not a bot (B…),
// which cannot be mentioned.
func isSlackUserID(id string) bool {
	return strings.HasPrefix(id, "U") || strings.HasPrefix(id, "W")
}

func discordHash(ev event.Event) string {
	ref := ""
	if ev.ReplyTo != nil {
		ref = ev.ReplyTo.MessageID
	}
	return store.Hash(ev.Text, ref, strings.Join(ev.Extra, "\n"))
}

func (w *Worker) postDiscordToSlack(ctx context.Context, ev event.Event, threadTS string) ([]store.Part, error) {
	rendered := w.renderForSlack(ctx, ev)
	texts := format.Split(rendered.Text, format.SlackLimit)
	if rendered.Text == "" {
		texts = nil
	}
	username, icon := w.slackName(ev.Author.Name), ev.Author.AvatarURL
	channelID := w.Pair.DiscordChannel
	if ev.ThreadID != "" {
		channelID = ev.ThreadID
	}
	var parts []store.Part
	record := func(ts, fileID string, filesOnly bool) {
		parts = append(parts, store.Part{
			PairID: w.Pair.Name, SlackTS: ts, SlackFileID: fileID, DiscordMessageID: ev.MessageID,
			DiscordChannelID: channelID, PartIndex: len(parts), FilesOnly: filesOnly,
			Origin: store.OriginDiscord, OriginUserID: ev.Author.ID, SrcHash: discordHash(ev),
		})
	}
	for _, t := range texts {
		ts, err := w.postSlack(ctx, "slack post", SlackPost{
			Text: t, ThreadTS: threadTS, Username: username, IconURL: icon, NoUnfurl: rendered.NoUnfurl,
		})
		if err != nil {
			if len(parts) > 0 {
				w.Log.Error("message partly bridged", "posted_parts", len(parts), "err", err)
				return parts, nil
			}
			return nil, err
		}
		record(ts, "", false)
	}
	// Files follow the text, under the same name and icon, as a native
	// Slack upload would.
	for _, f := range ev.Files {
		var data []byte
		err := w.retry(ctx, "discord download", func() (err error) { data, err = w.Discord.Download(ctx, f); return })
		if err == nil && int64(len(data)) > slackMaxUploadSize {
			err = errors.New("too large")
		}
		var fileID, ts string
		if err == nil {
			err = w.retry(ctx, "slack upload", func() (err error) {
				fileID, ts, err = w.Slack.UploadFile(ctx, w.Pair.SlackChannel, threadTS, Upload{Name: f.Name, MimeType: f.MimeType, Data: data}, username, icon)
				return
			})
		}
		if err != nil {
			w.Log.Error("file not bridged", "file", f.Name, "err", err)
			continue
		}
		record(ts, fileID, true)
	}
	return parts, nil
}

// slackThreadFor finds or opens the Slack thread for a Discord thread.
func (w *Worker) slackThreadFor(ctx context.Context, ev event.Event) (string, error) {
	if t, ok, err := w.Store.ThreadByDiscord(ctx, w.Pair.Name, ev.ThreadID); err != nil || ok {
		return t.SlackThreadTS, err
	}
	save := func(ts string) (string, error) {
		return ts, w.Store.SaveThread(ctx, store.Thread{PairID: w.Pair.Name, SlackThreadTS: ts, DiscordThreadID: ev.ThreadID})
	}
	// A thread started from a message has that message's ID.
	if parts, err := w.Store.MessageByDiscord(ctx, w.Pair.Name, ev.ThreadID); err != nil {
		return "", err
	} else if ts := firstSlackTS(parts); ts != "" {
		return save(ts)
	}
	// The starter was never bridged. If it exists, bridge it now so the
	// thread hangs off it in Slack too.
	var starter *event.Event
	err := w.retry(ctx, "discord fetch starter", func() (err error) {
		starter, err = w.Discord.FetchMessage(ctx, w.Pair.DiscordChannel, ev.ThreadID)
		if errors.Is(err, ErrNotFound) {
			starter, err = nil, nil
		}
		return
	})
	if err != nil {
		return "", err
	}
	var root event.Event
	if starter != nil {
		root = *starter
	} else {
		// A thread with no starter message: open the Slack thread with its
		// name, under the name of whoever created it.
		owner := ev.Author
		if ev.ThreadOwner != nil {
			owner = *ev.ThreadOwner
		}
		name := ev.ThreadName
		if name == "" {
			name = "Thread"
		}
		root = event.Event{Source: event.Discord, MessageID: ev.ThreadID, Author: owner, Text: "**" + name + "**"}
	}
	parts, err := w.postDiscordToSlack(ctx, root, "")
	if err != nil {
		return "", err
	}
	if len(parts) == 0 || firstSlackTS(parts) == "" {
		return "", errors.New("thread root could not be posted to Slack")
	}
	for i := range parts {
		parts[i].DiscordChannelID = w.Pair.DiscordChannel
	}
	if err := w.Store.SaveParts(ctx, parts); err != nil {
		return "", err
	}
	return save(firstSlackTS(parts))
}

func (w *Worker) discordEdit(ctx context.Context, ev event.Event) ([]string, error) {
	parts, err := w.Store.MessageByDiscord(ctx, w.Pair.Name, ev.MessageID)
	if err != nil || len(parts) == 0 || parts[0].Origin != store.OriginDiscord {
		return nil, err
	}
	hash := discordHash(ev)
	if parts[0].SrcHash == hash {
		return nil, nil // embeds resolved, thread started, or another non-edit
	}
	rendered := w.renderForSlack(ctx, ev)
	texts := format.Split(rendered.Text, format.SlackLimit)
	if rendered.Text == "" {
		texts = nil
	}
	threadTS := ""
	if parts[0].DiscordChannelID != w.Pair.DiscordChannel {
		if t, ok, _ := w.Store.ThreadByDiscord(ctx, w.Pair.Name, parts[0].DiscordChannelID); ok {
			threadTS = t.SlackThreadTS
		}
	} else if ev.ReplyTo != nil && w.Opts.DiscordReplyMode == "thread" {
		threadTS = w.slackThreadOfDiscordMessage(ctx, ev.ReplyTo.MessageID)
	}
	newParts, ids, err := w.applyEdit(ctx, parts, texts, false, len(ev.Files) > 0,
		func(p store.Part, text string) error {
			return w.Slack.UpdateMessage(ctx, w.Pair.SlackChannel, p.SlackTS, text)
		},
		func(p store.Part, text string) (store.Part, error) {
			ts, err := w.postSlack(ctx, "slack post extra part", SlackPost{
				Text: text, ThreadTS: threadTS, Username: w.slackName(ev.Author.Name), IconURL: ev.Author.AvatarURL, NoUnfurl: rendered.NoUnfurl,
			})
			p.SlackTS = ts
			return p, err
		},
		func(p store.Part) error { return w.deleteSlackPart(ctx, p) },
		func(store.Part) string { return "" },
	)
	if err != nil {
		return nil, err
	}
	for i := range newParts {
		newParts[i].SrcHash = hash
	}
	if err := w.Store.ReplaceParts(ctx, parts, newParts); err != nil {
		return nil, err
	}
	return ids, nil
}

func (w *Worker) deleteSlackPart(ctx context.Context, p store.Part) error {
	if p.FilesOnly && p.SlackFileID != "" {
		return w.retry(ctx, "slack delete file", func() error { return w.Slack.DeleteFile(ctx, p.SlackFileID) })
	}
	err := w.retry(ctx, "slack delete", func() error { return w.Slack.DeleteMessage(ctx, w.Pair.SlackChannel, p.SlackTS) })
	if errors.Is(err, ErrCannotDelete) {
		// Slack's own wording for a deleted message, so it reads naturally.
		return w.retry(ctx, "slack tombstone", func() error {
			return w.Slack.UpdateMessage(ctx, w.Pair.SlackChannel, p.SlackTS, "_This message was deleted._")
		})
	}
	return err
}

func (w *Worker) discordDelete(ctx context.Context, ev event.Event) ([]string, error) {
	parts, err := w.Store.MessageByDiscord(ctx, w.Pair.Name, ev.MessageID)
	if err != nil || len(parts) == 0 || parts[0].Origin != store.OriginDiscord {
		return nil, err
	}
	var ids []string
	for _, p := range parts {
		if err := w.deleteSlackPart(ctx, p); err != nil && !errors.Is(err, ErrNotFound) {
			w.Log.Warn("part not deleted", "ts", p.SlackTS, "file", p.SlackFileID, "err", err)
		}
		ids = append(ids, partID(p))
	}
	return ids, w.Store.DeleteParts(ctx, parts)
}

// =====================================================================
// Reactions, both directions
// =====================================================================

func (w *Worker) reaction(ctx context.Context, ev event.Event) ([]string, error) {
	var parts []store.Part
	var err error
	if ev.Source == event.Slack {
		parts, err = w.Store.MessageBySlack(ctx, w.Pair.Name, ev.MessageID)
	} else {
		parts, err = w.Store.MessageByDiscord(ctx, w.Pair.Name, ev.MessageID)
	}
	if err != nil || len(parts) == 0 {
		return nil, err
	}
	key := firstSlackTS(parts)
	if key == "" {
		return nil, nil
	}
	var canonical, slackName, discordEmoji string
	if ev.Source == event.Slack {
		slackName = ev.Emoji
		if u, ok := format.ShortcodeToEmoji(ev.Emoji); ok {
			canonical, discordEmoji = stripVS(u), u
		} else if custom, ok := w.Resolver.DiscordEmoji(ev.Emoji); ok {
			canonical, discordEmoji = ":"+ev.Emoji+":", customReactionID(custom)
		} else {
			return nil, nil // a Slack custom emoji Discord does not have
		}
	} else {
		discordEmoji = ev.Emoji
		if name, id, custom := strings.Cut(ev.Emoji, ":"); custom && id != "" {
			canonical, slackName = ":"+name+":", name
		} else if name, ok := format.EmojiToShortcode(ev.Emoji); ok {
			canonical, slackName = stripVS(ev.Emoji), name
		} else {
			return nil, nil
		}
	}
	r := store.Reaction{PairID: w.Pair.Name, SlackTS: key, Emoji: canonical, SourcePlatform: string(ev.Source), SourceUserID: ev.Author.ID}
	discordMsg, discordChan := parts[0].DiscordMessageID, parts[0].DiscordChannelID
	if ev.Kind == event.ReactionAdd {
		added, count, err := w.Store.AddReaction(ctx, r)
		if err != nil || !added || count != 1 {
			return nil, err
		}
		if ev.Source == event.Slack {
			err = w.retry(ctx, "discord react", func() error { return w.Discord.AddReaction(ctx, discordChan, discordMsg, discordEmoji) })
			return []string{discordMsg}, err
		}
		err = w.retry(ctx, "slack react", func() error { return w.Slack.AddReaction(ctx, w.Pair.SlackChannel, key, slackName) })
		return []string{key}, err
	}
	removed, remaining, err := w.Store.RemoveReaction(ctx, r)
	if err != nil || !removed || remaining != 0 {
		return nil, err
	}
	if ev.Source == event.Slack {
		err = w.retry(ctx, "discord unreact", func() error { return w.Discord.RemoveReaction(ctx, discordChan, discordMsg, discordEmoji) })
		return []string{discordMsg}, err
	}
	err = w.retry(ctx, "slack unreact", func() error { return w.Slack.RemoveReaction(ctx, w.Pair.SlackChannel, key, slackName) })
	return []string{key}, err
}

func stripVS(s string) string { return strings.ReplaceAll(s, "\uFE0F", "") }

// customReactionID turns "<:name:id>" or "<a:name:id>" into "name:id".
func customReactionID(s string) string {
	s = strings.Trim(s, "<>")
	s = strings.TrimPrefix(s, "a:")
	return strings.TrimPrefix(s, ":")
}

func discordIDs(parts []store.Part) []string {
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = p.DiscordMessageID
	}
	return out
}

func slackIDs(parts []store.Part) []string {
	var out []string
	for _, p := range parts {
		if p.SlackTS != "" {
			out = append(out, p.SlackTS)
		} else {
			out = append(out, p.SlackFileID)
		}
	}
	return out
}
