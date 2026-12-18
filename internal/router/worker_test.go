package router

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"bridge/internal/config"
	"bridge/internal/event"
	"bridge/internal/store"
)

const (
	slackChan   = "CBRIDGED00"
	discordChan = "300000000000000000"
)

// --- fakes ---

type slackCall struct {
	Op, Channel, TS, Text, ThreadTS, Username, IconURL, Name string
}

type fakeSlack struct {
	mu        sync.Mutex
	calls     []slackCall
	nextTS    int
	messages  map[string]*event.Event // for FetchMessage
	failPosts int                     // fail this many posts with a retryable error
	landFail  int                     // post, then fail this many with an ambiguous error
	noDelete  bool
}

func newFakeSlack() *fakeSlack { return &fakeSlack{nextTS: 1000, messages: map[string]*event.Event{}} }

func (f *fakeSlack) ts() string { f.nextTS++; return fmt.Sprintf("1700000%03d.000100", f.nextTS) }

func (f *fakeSlack) PostMessage(ctx context.Context, ch string, m SlackPost) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failPosts > 0 {
		f.failPosts--
		return "", Retryable(errors.New("ratelimited"), time.Millisecond)
	}
	ts := f.ts()
	f.calls = append(f.calls, slackCall{Op: "post", Channel: ch, TS: ts, Text: m.Text, ThreadTS: m.ThreadTS, Username: m.Username, IconURL: m.IconURL})
	if f.landFail > 0 {
		f.landFail--
		return "", Ambiguous(errors.New("timeout"))
	}
	return ts, nil
}
func (f *fakeSlack) FindPosted(ctx context.Context, ch string, m SlackPost, since time.Time) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c.Op == "post" && c.Text == m.Text && c.ThreadTS == m.ThreadTS && c.Username == m.Username {
			return c.TS, true
		}
	}
	return "", false
}
func (f *fakeSlack) UpdateMessage(ctx context.Context, ch, ts, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, slackCall{Op: "update", Channel: ch, TS: ts, Text: text})
	return nil
}
func (f *fakeSlack) DeleteMessage(ctx context.Context, ch, ts string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.noDelete {
		return ErrCannotDelete
	}
	f.calls = append(f.calls, slackCall{Op: "delete", Channel: ch, TS: ts})
	return nil
}
func (f *fakeSlack) UploadFile(ctx context.Context, ch, threadTS string, u Upload, username, icon string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ts := f.ts()
	f.calls = append(f.calls, slackCall{Op: "upload", Channel: ch, TS: ts, ThreadTS: threadTS, Username: username, IconURL: icon, Name: u.Name, Text: string(u.Data)})
	return "F" + ts, ts, nil
}
func (f *fakeSlack) DeleteFile(ctx context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, slackCall{Op: "delete_file", Name: id})
	return nil
}
func (f *fakeSlack) AddReaction(ctx context.Context, ch, ts, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, slackCall{Op: "react", TS: ts, Name: name})
	return nil
}
func (f *fakeSlack) RemoveReaction(ctx context.Context, ch, ts, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, slackCall{Op: "unreact", TS: ts, Name: name})
	return nil
}
func (f *fakeSlack) Download(ctx context.Context, file event.File) ([]byte, error) {
	return []byte("slack-bytes:" + file.Name), nil
}
func (f *fakeSlack) FetchMessage(ctx context.Context, ch, ts string) (*event.Event, error) {
	if m, ok := f.messages[ts]; ok {
		return m, nil
	}
	return nil, ErrNotFound
}
func (f *fakeSlack) ops(op string) []slackCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []slackCall
	for _, c := range f.calls {
		if c.Op == op {
			out = append(out, c)
		}
	}
	return out
}

type discordCall struct {
	Op, ThreadID, MessageID, Text, Username, AvatarURL, Emoji, Channel, User string
	Pings                                                                    []string
	Files                                                                    []string
}

type fakeDiscord struct {
	mu        sync.Mutex
	calls     []discordCall
	nextID    int
	messages  map[string]*event.Event
	failPosts int
	landFail  int
}

func newFakeDiscord() *fakeDiscord {
	return &fakeDiscord{nextID: 500000000000000000, messages: map[string]*event.Event{}}
}

func (f *fakeDiscord) id() string { f.nextID++; return fmt.Sprint(f.nextID) }

func (f *fakeDiscord) Post(ctx context.Context, threadID string, m DiscordPost) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failPosts > 0 {
		f.failPosts--
		return "", Retryable(errors.New("429"), time.Millisecond)
	}
	id := f.id()
	var files []string
	for _, u := range m.Files {
		files = append(files, u.Name)
	}
	f.calls = append(f.calls, discordCall{Op: "post", ThreadID: threadID, MessageID: id, Text: m.Text, Username: m.Username, AvatarURL: m.AvatarURL, Pings: m.Pings, Files: files})
	if f.landFail > 0 {
		f.landFail--
		return "", Ambiguous(errors.New("502"))
	}
	return id, nil
}
func (f *fakeDiscord) FindPosted(ctx context.Context, threadID string, m DiscordPost, since time.Time) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c.Op == "post" && c.Text == m.Text && c.ThreadID == threadID && c.Username == m.Username {
			return c.MessageID, true
		}
	}
	return "", false
}
func (f *fakeDiscord) Edit(ctx context.Context, threadID, id, text string, pings []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, discordCall{Op: "edit", ThreadID: threadID, MessageID: id, Text: text, Pings: pings})
	return nil
}
func (f *fakeDiscord) Delete(ctx context.Context, threadID, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, discordCall{Op: "delete", ThreadID: threadID, MessageID: id})
	return nil
}
func (f *fakeDiscord) StartThread(ctx context.Context, id, name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, discordCall{Op: "thread", MessageID: id, Text: name})
	return id, nil
}
func (f *fakeDiscord) AddThreadMember(ctx context.Context, threadID, user string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, discordCall{Op: "member", ThreadID: threadID, User: user})
	return nil
}
func (f *fakeDiscord) AddReaction(ctx context.Context, ch, id, emoji string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, discordCall{Op: "react", Channel: ch, MessageID: id, Emoji: emoji})
	return nil
}
func (f *fakeDiscord) RemoveReaction(ctx context.Context, ch, id, emoji string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, discordCall{Op: "unreact", Channel: ch, MessageID: id, Emoji: emoji})
	return nil
}
func (f *fakeDiscord) Download(ctx context.Context, file event.File) ([]byte, error) {
	return []byte("discord-bytes:" + file.Name), nil
}
func (f *fakeDiscord) FetchMessage(ctx context.Context, ch, id string) (*event.Event, error) {
	if m, ok := f.messages[id]; ok {
		return m, nil
	}
	return nil, ErrNotFound
}
func (f *fakeDiscord) UploadLimit() int64 { return 100 }
func (f *fakeDiscord) ops(op string) []discordCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []discordCall
	for _, c := range f.calls {
		if c.Op == op {
			out = append(out, c)
		}
	}
	return out
}

type fakeResolver struct{}

func (fakeResolver) SlackUser(id, label string) (string, string) {
	if id == "ULINKED" {
		return "<@111111111111111111>", "111111111111111111"
	}
	return "@" + strings.ToLower(id), ""
}
func (fakeResolver) SlackChannel(id, label string) string           { return "#" + label }
func (fakeResolver) SlackUsergroup(id, label string) string         { return label }
func (fakeResolver) DiscordMemberByName(name string) (string, bool) { return "", false }
func (fakeResolver) DiscordEmoji(name string) (string, bool) {
	if name == "partyparrot" {
		return "<a:partyparrot:600000000000000000>", true
	}
	return "", false
}
func (fakeResolver) DiscordUser(id string) string {
	if id == "111111111111111111" {
		return "<@ULINKED>"
	}
	return "@d" + id[len(id)-2:]
}
func (fakeResolver) DiscordRole(id string) string    { return "@role" }
func (fakeResolver) DiscordChannel(id string) string { return "#chan" }
func (fakeResolver) SlackUserName(id string) string  { return strings.ToLower(id) }

type harness struct {
	t       *testing.T
	store   *store.Store
	slack   *fakeSlack
	discord *fakeDiscord
	w       *Worker
}

func newHarness(t *testing.T, mutate ...func(*config.Options)) *harness {
	t.Helper()
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h := &harness{t: t, store: st, slack: newFakeSlack(), discord: newFakeDiscord()}
	h.w = h.newWorker(mutate...)
	return h
}

// newWorker builds a fresh worker over the same store and fakes, as a
// restarted process would.
func (h *harness) newWorker(mutate ...func(*config.Options)) *Worker {
	opts := config.Defaults().Options
	for _, m := range mutate {
		m(&opts)
	}
	w := &Worker{
		Pair:     config.Pair{Name: "main", SlackChannel: slackChan, DiscordGuild: "100000000000000000", DiscordChannel: discordChan},
		Opts:     opts,
		Store:    h.store,
		Slack:    h.slack,
		Discord:  h.discord,
		Resolver: fakeResolver{},
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		Sleep:    func(context.Context, time.Duration) error { return nil },
	}
	w.MaxAttempts = 5
	return w
}

func (h *harness) handle(ev event.Event) {
	h.t.Helper()
	if ev.SourceChannel == "" {
		if ev.Source == event.Slack {
			ev.SourceChannel = slackChan
		} else {
			ev.SourceChannel = discordChan
		}
	}
	if ev.Kind == "" {
		ev.Kind = event.Message
	}
	h.w.Handle(context.Background(), ev)
}

func slackMsg(ts, user, text string) event.Event {
	return event.Event{Source: event.Slack, MessageID: ts, Author: event.Author{ID: user, Name: strings.ToLower(user), AvatarURL: "https://a/" + user}, Text: text}
}

func discordMsg(id, user, text string) event.Event {
	return event.Event{Source: event.Discord, MessageID: id, Author: event.Author{ID: user, Name: "d-" + user, AvatarURL: "https://cdn/" + user}, Text: text}
}

// --- tests ---

func TestSlackTopLevelMessageAndEcho(t *testing.T) {
	h := newHarness(t)
	h.handle(slackMsg("1.000001", "UALICE", "hello *world*"))
	posts := h.discord.ops("post")
	if len(posts) != 1 {
		t.Fatalf("posts %+v", posts)
	}
	p := posts[0]
	if p.Text != "hello **world**" || p.Username != "ualice" || p.AvatarURL != "https://a/UALICE" || p.ThreadID != "" {
		t.Fatalf("post %+v", p)
	}
	// Redelivery of the same Slack event does nothing.
	h.handle(slackMsg("1.000001", "UALICE", "hello *world*"))
	// Discord reports our own webhook post back: the echo check drops it.
	h.handle(discordMsg(p.MessageID, "999", "hello **world**"))
	if n := len(h.discord.ops("post")); n != 1 {
		t.Fatalf("duplicate discord posts: %d", n)
	}
	if n := len(h.slack.ops("post")); n != 0 {
		t.Fatalf("echo reached slack: %d", n)
	}
	c, _, _ := h.store.Cursor(context.Background(), "main")
	if c.SlackTS != "1.000001" {
		t.Fatalf("cursor %+v", c)
	}
}

func TestDiscordTopLevelMessage(t *testing.T) {
	h := newHarness(t, func(o *config.Options) { o.DiscordNameSuffix = " (Discord)" })
	h.handle(discordMsg("400000000000000001", "201", "hi **there** <@111111111111111111>"))
	posts := h.slack.ops("post")
	if len(posts) != 1 || posts[0].Text != "hi *there* <@ULINKED>" || posts[0].Username != "d-201 (Discord)" || posts[0].IconURL != "https://cdn/201" {
		t.Fatalf("posts %+v", posts)
	}
	// Slack's echo of our post is dropped.
	h.handle(slackMsg(posts[0].TS, "UBOT", "x"))
	if n := len(h.discord.ops("post")); n != 0 {
		t.Fatalf("echo reached discord")
	}
}

func TestSlackThreadReplyCreatesDiscordThreadAndSurvivesRestart(t *testing.T) {
	h := newHarness(t)
	h.slack.messages["1.000001"] = &event.Event{Text: "What do we think about *the plan*?"}
	h.handle(slackMsg("1.000001", "UALICE", "What do we think about *the plan*?"))
	root := h.discord.ops("post")[0]

	reply := slackMsg("1.000002", "UBOB", "looks good")
	reply.ThreadID = "1.000001"
	h.handle(reply)
	threads := h.discord.ops("thread")
	if len(threads) != 1 || threads[0].MessageID != root.MessageID || threads[0].Text != "What do we think about the plan?" {
		t.Fatalf("thread %+v", threads)
	}
	posts := h.discord.ops("post")
	if posts[1].ThreadID != root.MessageID {
		t.Fatalf("reply not in thread: %+v", posts[1])
	}
	// Slack-origin roots: nobody to add as a thread member.
	if len(h.discord.ops("member")) != 0 {
		t.Fatal("unexpected thread member add")
	}

	// Restart: a new worker over the same store still threads correctly.
	h.w = h.newWorker()
	reply2 := slackMsg("1.000003", "UCAROL", "agreed")
	reply2.ThreadID = "1.000001"
	h.handle(reply2)
	if len(h.discord.ops("thread")) != 1 {
		t.Fatal("thread recreated after restart")
	}
	if last := h.discord.ops("post")[2]; last.ThreadID != root.MessageID {
		t.Fatalf("post-restart reply not in thread: %+v", last)
	}
}

func TestSlackReplyToDiscordOriginRootAddsAuthorToThread(t *testing.T) {
	h := newHarness(t)
	h.discord.messages["400000000000000001"] = &event.Event{Text: "anyone around?"}
	h.handle(discordMsg("400000000000000001", "201", "anyone around?"))
	slackRoot := h.slack.ops("post")[0].TS

	reply := slackMsg("1.000009", "UBOB", "yes!")
	reply.ThreadID = slackRoot
	h.handle(reply)
	th := h.discord.ops("thread")
	if len(th) != 1 || th[0].MessageID != "400000000000000001" || th[0].Text != "anyone around?" {
		t.Fatalf("thread %+v", th)
	}
	m := h.discord.ops("member")
	if len(m) != 1 || m[0].User != "201" || m[0].ThreadID != "400000000000000001" {
		t.Fatalf("member %+v", m)
	}
}

func TestSlackReplyToUnknownRootBridgesRootFirst(t *testing.T) {
	h := newHarness(t)
	h.slack.messages["0.500000"] = &event.Event{Source: event.Slack, MessageID: "0.500000",
		Author: event.Author{ID: "UOLD", Name: "old", AvatarURL: "https://a/old"}, Text: "an old question"}
	reply := slackMsg("1.000001", "UBOB", "late answer")
	reply.ThreadID = "0.500000"
	h.handle(reply)
	posts := h.discord.ops("post")
	if len(posts) != 2 || posts[0].Text != "an old question" || posts[0].Username != "old" || posts[1].ThreadID != posts[0].MessageID {
		t.Fatalf("posts %+v", posts)
	}
	// The root is now mapped, so a Discord reaction on it reaches Slack.
	h.handle(event.Event{Kind: event.ReactionAdd, Source: event.Discord, MessageID: posts[0].MessageID, Emoji: "👍", Author: event.Author{ID: "201"}})
	if r := h.slack.ops("react"); len(r) != 1 || r[0].TS != "0.500000" || r[0].Name != "+1" {
		t.Fatalf("react %+v", r)
	}
}

func TestDiscordThreadMessageFindsSlackRoot(t *testing.T) {
	h := newHarness(t)
	h.handle(slackMsg("1.000001", "UALICE", "root"))
	starter := h.discord.ops("post")[0].MessageID

	// Discord users open a thread on the bridged message; its ID is the message's.
	msg := discordMsg("400000000000000005", "201", "in thread")
	msg.ThreadID = starter
	h.handle(msg)
	posts := h.slack.ops("post")
	if len(posts) != 1 || posts[0].ThreadTS != "1.000001" {
		t.Fatalf("posts %+v", posts)
	}
	if th, ok, _ := h.store.ThreadByDiscord(context.Background(), "main", starter); !ok || th.SlackThreadTS != "1.000001" {
		t.Fatal("thread mapping not stored")
	}
	// And a Slack reply in that thread goes back to the same Discord thread without creating one.
	reply := slackMsg("1.000002", "UBOB", "back")
	reply.ThreadID = "1.000001"
	h.handle(reply)
	if len(h.discord.ops("thread")) != 0 {
		t.Fatal("should reuse existing thread")
	}
	if p := h.discord.ops("post"); p[1].ThreadID != starter {
		t.Fatalf("reply %+v", p[1])
	}
}

func TestDiscordThreadWithoutStarter(t *testing.T) {
	h := newHarness(t)
	msg := discordMsg("400000000000000010", "202", "first post")
	msg.ThreadID = "400000000000000009"
	msg.ThreadName = "Release planning"
	msg.ThreadOwner = &event.Author{ID: "203", Name: "owner", AvatarURL: "https://cdn/owner"}
	h.handle(msg)
	posts := h.slack.ops("post")
	if len(posts) != 2 {
		t.Fatalf("posts %+v", posts)
	}
	if posts[0].Text != "*Release planning*" || posts[0].Username != "owner" || posts[0].ThreadTS != "" {
		t.Fatalf("root %+v", posts[0])
	}
	if posts[1].ThreadTS != posts[0].TS || posts[1].Text != "first post" {
		t.Fatalf("reply %+v", posts[1])
	}
}

func TestDiscordThreadOnUnbridgedStarterBridgesStarter(t *testing.T) {
	h := newHarness(t)
	h.discord.messages["400000000000000020"] = &event.Event{Source: event.Discord, MessageID: "400000000000000020",
		Author: event.Author{ID: "204", Name: "starter-author"}, Text: "old message"}
	msg := discordMsg("400000000000000021", "205", "reply")
	msg.ThreadID = "400000000000000020"
	h.handle(msg)
	posts := h.slack.ops("post")
	if len(posts) != 2 || posts[0].Text != "old message" || posts[0].Username != "starter-author" || posts[1].ThreadTS != posts[0].TS {
		t.Fatalf("posts %+v", posts)
	}
}

func TestDiscordInlineReplyQuoteMode(t *testing.T) {
	h := newHarness(t)
	h.handle(slackMsg("1.000001", "UALICE", "lunch at noon?"))
	target := h.discord.ops("post")[0]
	msg := discordMsg("400000000000000030", "201", "sure")
	msg.ReplyTo = &event.Reference{MessageID: target.MessageID, AuthorID: "999", AuthorName: "ualice", Text: "lunch at noon?"}
	h.handle(msg)
	p := h.slack.ops("post")[0]
	if p.Text != "&gt; <@UALICE>: lunch at noon?\nsure" || p.ThreadTS != "" {
		t.Fatalf("got %q thread %q", p.Text, p.ThreadTS)
	}
}

func TestDiscordInlineReplyThreadMode(t *testing.T) {
	h := newHarness(t, func(o *config.Options) { o.DiscordReplyMode = "thread" })
	h.handle(slackMsg("1.000001", "UALICE", "lunch at noon?"))
	target := h.discord.ops("post")[0]
	msg := discordMsg("400000000000000030", "201", "sure")
	msg.ReplyTo = &event.Reference{MessageID: target.MessageID, AuthorName: "ualice", Text: "lunch at noon?"}
	h.handle(msg)
	p := h.slack.ops("post")[0]
	if p.Text != "sure" || p.ThreadTS != "1.000001" {
		t.Fatalf("got %+v", p)
	}
	// A reply to a message the bridge never saw falls back to a quote.
	msg2 := discordMsg("400000000000000031", "201", "what?")
	msg2.ReplyTo = &event.Reference{MessageID: "1", AuthorID: "207", AuthorName: "someone", Text: "old"}
	h.handle(msg2)
	if p := h.slack.ops("post")[1]; p.Text != "&gt; *someone*: old\nwhat?" || p.ThreadTS != "" {
		t.Fatalf("fallback %+v", p)
	}
}

func TestSlackEditChangesPartCount(t *testing.T) {
	h := newHarness(t)
	short := "short"
	h.handle(slackMsg("1.000001", "UALICE", short))
	first := h.discord.ops("post")[0].MessageID

	long := strings.Repeat("word ", 1000) // ~5000 chars -> 3 parts
	edit := slackMsg("1.000001", "UALICE", long)
	edit.Kind = event.Edit
	h.handle(edit)
	if e := h.discord.ops("edit"); len(e) != 1 || e[0].MessageID != first {
		t.Fatalf("edits %+v", e)
	}
	posts := h.discord.ops("post")
	if len(posts) != 3 {
		t.Fatalf("expected 2 extra posts, got %d", len(posts)-1)
	}
	parts, _ := h.store.MessageBySlack(context.Background(), "main", "1.000001")
	if len(parts) != 3 {
		t.Fatalf("parts %+v", parts)
	}

	// The same edit delivered again (or an unfurl update) is a no-op.
	h.handle(edit)
	if len(h.discord.ops("edit")) != 1 {
		t.Fatal("no-op edit was applied")
	}

	// Shrink back to one part: surplus parts are deleted.
	edit2 := slackMsg("1.000001", "UALICE", "short again")
	edit2.Kind = event.Edit
	h.handle(edit2)
	if d := h.discord.ops("delete"); len(d) != 2 {
		t.Fatalf("deletes %+v", d)
	}
	parts, _ = h.store.MessageBySlack(context.Background(), "main", "1.000001")
	if len(parts) != 1 || parts[0].DiscordMessageID != first {
		t.Fatalf("parts after shrink %+v", parts)
	}
}

func TestSlackEditInsideThread(t *testing.T) {
	h := newHarness(t)
	h.handle(slackMsg("1.000001", "UALICE", "root"))
	reply := slackMsg("1.000002", "UBOB", "reply")
	reply.ThreadID = "1.000001"
	h.handle(reply)
	threadID := h.discord.ops("thread")[0].MessageID
	edit := reply
	edit.Kind = event.Edit
	edit.Text = "reply, edited"
	h.handle(edit)
	e := h.discord.ops("edit")
	if len(e) != 1 || e[0].ThreadID != threadID || e[0].Text != "reply, edited" {
		t.Fatalf("edit %+v", e)
	}
	del := reply
	del.Kind = event.Delete
	h.handle(del)
	if d := h.discord.ops("delete"); len(d) != 1 || d[0].ThreadID != threadID {
		t.Fatalf("delete %+v", d)
	}
}

func TestDiscordEditAndDelete(t *testing.T) {
	h := newHarness(t)
	h.handle(discordMsg("400000000000000001", "201", "teh typo"))
	ts := h.slack.ops("post")[0].TS
	// Discord sends an update when embeds resolve: same content, ignored.
	same := discordMsg("400000000000000001", "201", "teh typo")
	same.Kind = event.Edit
	h.handle(same)
	if len(h.slack.ops("update")) != 0 {
		t.Fatal("no-op update applied")
	}
	ed := discordMsg("400000000000000001", "201", "the typo")
	ed.Kind = event.Edit
	h.handle(ed)
	if u := h.slack.ops("update"); len(u) != 1 || u[0].TS != ts || u[0].Text != "the typo" {
		t.Fatalf("update %+v", u)
	}
	del := discordMsg("400000000000000001", "201", "")
	del.Kind = event.Delete
	h.handle(del)
	if d := h.slack.ops("delete"); len(d) != 1 || d[0].TS != ts {
		t.Fatalf("delete %+v", d)
	}
	if known, _ := h.store.KnownDiscord(context.Background(), "main", "400000000000000001"); known {
		t.Fatal("mapping kept after delete")
	}
}

func TestDiscordDeleteFallsBackToTombstone(t *testing.T) {
	h := newHarness(t)
	h.slack.noDelete = true
	h.handle(discordMsg("400000000000000001", "201", "oops"))
	del := discordMsg("400000000000000001", "201", "")
	del.Kind = event.Delete
	h.handle(del)
	if u := h.slack.ops("update"); len(u) != 1 || u[0].Text != "_This message was deleted._" {
		t.Fatalf("update %+v", u)
	}
}

func TestReactionsCountPerPlatform(t *testing.T) {
	h := newHarness(t)
	h.handle(slackMsg("1.000001", "UALICE", "vote"))
	msgID := h.discord.ops("post")[0].MessageID
	react := func(kind event.Kind, user, emoji string) {
		h.handle(event.Event{Kind: kind, Source: event.Discord, MessageID: msgID, Emoji: emoji, Author: event.Author{ID: user}})
	}
	react(event.ReactionAdd, "201", "👍")
	react(event.ReactionAdd, "202", "👍")
	react(event.ReactionAdd, "202", "👍") // redelivery
	if r := h.slack.ops("react"); len(r) != 1 || r[0].Name != "+1" || r[0].TS != "1.000001" {
		t.Fatalf("react %+v", r)
	}
	react(event.ReactionRemove, "201", "👍")
	if len(h.slack.ops("unreact")) != 0 {
		t.Fatal("removed while another Discord user still reacts")
	}
	react(event.ReactionRemove, "202", "👍")
	if u := h.slack.ops("unreact"); len(u) != 1 || u[0].Name != "+1" {
		t.Fatalf("unreact %+v", u)
	}

	// Slack -> Discord, with a skin tone and a custom emoji Discord has.
	h.handle(event.Event{Kind: event.ReactionAdd, Source: event.Slack, MessageID: "1.000001", Emoji: "wave::skin-tone-3", Author: event.Author{ID: "UBOB"}})
	h.handle(event.Event{Kind: event.ReactionAdd, Source: event.Slack, MessageID: "1.000001", Emoji: "partyparrot", Author: event.Author{ID: "UBOB"}})
	h.handle(event.Event{Kind: event.ReactionAdd, Source: event.Slack, MessageID: "1.000001", Emoji: "shipit", Author: event.Author{ID: "UBOB"}})
	r := h.discord.ops("react")
	if len(r) != 2 || r[0].Emoji != "👋🏼" || r[1].Emoji != "partyparrot:600000000000000000" || r[0].MessageID != msgID {
		t.Fatalf("discord react %+v", r)
	}
}

func TestRetriesRateLimitedPosts(t *testing.T) {
	h := newHarness(t)
	h.discord.failPosts = 2
	h.handle(slackMsg("1.000001", "UALICE", "eventually"))
	if len(h.discord.ops("post")) != 1 {
		t.Fatal("not posted after retries")
	}
	h.slack.failPosts = 10 // more than MaxAttempts: dropped, not stored
	h.handle(discordMsg("400000000000000001", "201", "never"))
	if known, _ := h.store.KnownDiscord(context.Background(), "main", "400000000000000001"); known {
		t.Fatal("dropped event recorded as bridged")
	}
}

func TestSlackFilesRideOnFirstPart(t *testing.T) {
	h := newHarness(t)
	m := slackMsg("1.000001", "UALICE", "look")
	m.Files = []event.File{{Name: "cat.png", Size: 10}, {Name: "huge.mov", Size: 500}}
	h.handle(m)
	p := h.discord.ops("post")
	if len(p) != 1 || len(p[0].Files) != 1 || p[0].Files[0] != "cat.png" {
		t.Fatalf("post %+v", p)
	}
	if !strings.Contains(p[0].Text, "huge.mov (500 B) is too large to bridge to Discord") {
		t.Fatalf("missing too-large note: %q", p[0].Text)
	}
}

func TestDiscordFilesUploadUnderSenderName(t *testing.T) {
	h := newHarness(t)
	m := discordMsg("400000000000000001", "201", "")
	m.Files = []event.File{{Name: "a.png"}, {Name: "b.pdf"}}
	h.handle(m)
	up := h.slack.ops("upload")
	if len(up) != 2 || up[0].Username != "d-201" || up[0].IconURL != "https://cdn/201" || up[0].Text != "discord-bytes:a.png" {
		t.Fatalf("uploads %+v", up)
	}
	if len(h.slack.ops("post")) != 0 {
		t.Fatal("empty text should not post a message")
	}
	del := discordMsg("400000000000000001", "201", "")
	del.Kind = event.Delete
	h.handle(del)
	if d := h.slack.ops("delete_file"); len(d) != 2 {
		t.Fatalf("delete files %+v", d)
	}
}

func TestBroadcastModes(t *testing.T) {
	for _, mode := range []string{"thread", "thread_and_channel"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, func(o *config.Options) { o.SlackBroadcastMode = mode })
			h.handle(slackMsg("1.000001", "UALICE", "root"))
			b := slackMsg("1.000002", "UBOB", "also to channel")
			b.ThreadID, b.Broadcast = "1.000001", true
			h.handle(b)
			posts := h.discord.ops("post")
			want := 2
			if mode == "thread_and_channel" {
				want = 3
			}
			if len(posts) != want {
				t.Fatalf("posts %d want %d", len(posts), want)
			}
			if mode == "thread_and_channel" {
				if posts[2].ThreadID != "" {
					t.Fatal("channel copy posted in thread")
				}
				// An edit updates both copies.
				ed := b
				ed.Kind, ed.Text = event.Edit, "edited"
				h.handle(ed)
				if e := h.discord.ops("edit"); len(e) != 2 {
					t.Fatalf("edits %+v", e)
				}
			}
		})
	}
}

func TestMentionPingsArePassedThrough(t *testing.T) {
	h := newHarness(t)
	h.handle(slackMsg("1.000001", "UALICE", "hey <@ULINKED> and <@UOTHER>"))
	p := h.discord.ops("post")[0]
	if p.Text != "hey <@111111111111111111> and @uother" || len(p.Pings) != 1 || p.Pings[0] != "111111111111111111" {
		t.Fatalf("post %+v", p)
	}
}

func TestRouterDropsOtherChannels(t *testing.T) {
	h := newHarness(t)
	r := New(slog.New(slog.NewTextHandler(io.Discard, nil)), h.w)
	ctx := context.Background()
	r.Start(ctx)
	r.Dispatch(event.Event{Kind: event.Message, Source: event.Slack, SourceChannel: "COTHER", MessageID: "1.1", Text: "x"})
	r.Dispatch(event.Event{Kind: event.Message, Source: event.Discord, SourceChannel: "1", MessageID: "2", Text: "x"})
	r.Dispatch(event.Event{Kind: event.Message, Source: event.Slack, SourceChannel: slackChan, MessageID: "1.2", Text: "ok", Author: event.Author{ID: "U", Name: "u"}})
	r.Stop()
	if p := h.discord.ops("post"); len(p) != 1 || p[0].Text != "ok" {
		t.Fatalf("posts %+v", p)
	}
	if r.Allowed(event.Slack, "COTHER") || !r.Allowed(event.Discord, discordChan) {
		t.Fatal("Allowed wrong")
	}
}

func TestSerialOrderingThroughQueue(t *testing.T) {
	h := newHarness(t)
	r := New(slog.New(slog.NewTextHandler(io.Discard, nil)), h.w)
	r.Start(context.Background())
	r.Dispatch(event.Event{Kind: event.Message, Source: event.Slack, SourceChannel: slackChan, MessageID: "1.000001", Text: "root", Author: event.Author{ID: "U"}})
	for i := 2; i < 20; i++ {
		r.Dispatch(event.Event{Kind: event.Message, Source: event.Slack, SourceChannel: slackChan, MessageID: fmt.Sprintf("1.%06d", i), ThreadID: "1.000001", Text: "r", Author: event.Author{ID: "U"}})
	}
	r.Stop()
	if n := len(h.discord.ops("thread")); n != 1 {
		t.Fatalf("threads created: %d", n)
	}
	for _, p := range h.discord.ops("post")[1:] {
		if p.ThreadID == "" {
			t.Fatal("reply overtook its root")
		}
	}
}

func TestCatchUpReplayIsExactlyOnce(t *testing.T) {
	h := newHarness(t)
	// Bridged live before the restart.
	h.handle(slackMsg("1.000001", "UALICE", "before"))
	h.handle(discordMsg("400000000000000001", "201", "before too"))
	// After the restart, catch-up replays overlapping history from both sides.
	h.w = h.newWorker()
	for _, ev := range []event.Event{
		slackMsg("1.000001", "UALICE", "before"),
		slackMsg("1.000002", "UALICE", "missed on slack"),
		discordMsg("400000000000000001", "201", "before too"),
		discordMsg("400000000000000002", "201", "missed on discord"),
	} {
		ev.Catchup = true
		h.handle(ev)
	}
	if n := len(h.discord.ops("post")); n != 2 {
		t.Fatalf("discord posts %d, want 2", n)
	}
	if n := len(h.slack.ops("post")); n != 2 {
		t.Fatalf("slack posts %d, want 2", n)
	}
	c, _, _ := h.store.Cursor(context.Background(), "main")
	if c.SlackTS != "1.000002" || c.DiscordMessageID != "400000000000000002" {
		t.Fatalf("cursor %+v", c)
	}
}

func TestAmbiguousFailureDoesNotDuplicate(t *testing.T) {
	h := newHarness(t)
	h.discord.landFail = 1
	h.handle(slackMsg("1.000001", "UALICE", "hello"))
	if p := h.discord.ops("post"); len(p) != 1 {
		t.Fatalf("discord posts %+v", p)
	}
	if parts, _ := h.store.MessageBySlack(context.Background(), "main", "1.000001"); len(parts) != 1 || parts[0].DiscordMessageID == "" {
		t.Fatalf("mapping %+v", parts)
	}
	h.slack.landFail = 1
	h.handle(discordMsg("400000000000000001", "201", "hi"))
	if p := h.slack.ops("post"); len(p) != 1 {
		t.Fatalf("slack posts %+v", p)
	}
	// A plain rate limit is retried without looking first.
	h.slack.failPosts = 1
	h.handle(discordMsg("400000000000000002", "201", "again"))
	if p := h.slack.ops("post"); len(p) != 2 {
		t.Fatalf("slack posts %+v", p)
	}
}

// A Discord message with text and a file is two Slack messages. Slack
// replies under either of them must end up in one Discord thread, and
// Discord replies must go to one Slack thread.
func TestSlackRepliesUnderEitherPartShareOneDiscordThread(t *testing.T) {
	h := newHarness(t)
	m := discordMsg("400000000000000001", "201", "photo:")
	m.Files = []event.File{{Name: "a.png"}}
	h.handle(m)
	textTS := h.slack.ops("post")[0].TS
	fileTS := h.slack.ops("upload")[0].TS

	r1 := slackMsg("1700009000.000001", "UBOB", "nice pic")
	r1.ThreadID = fileTS
	h.handle(r1)
	r2 := slackMsg("1700009000.000002", "UCAROL", "where is that?")
	r2.ThreadID = textTS
	h.handle(r2)

	if th := h.discord.ops("thread"); len(th) != 1 || th[0].MessageID != "400000000000000001" {
		t.Fatalf("threads %+v", th)
	}
	if mem := h.discord.ops("member"); len(mem) != 1 {
		t.Fatalf("members %+v", mem)
	}
	posts := h.discord.ops("post")
	if len(posts) != 2 || posts[0].ThreadID != "400000000000000001" || posts[1].ThreadID != "400000000000000001" {
		t.Fatalf("posts %+v", posts)
	}
	reply := discordMsg("400000000000000009", "201", "the beach")
	reply.ThreadID = "400000000000000001"
	h.handle(reply)
	got := h.slack.ops("post")
	if last := got[len(got)-1]; last.ThreadTS != textTS {
		t.Fatalf("discord reply went to %s, want the text part %s", last.ThreadTS, textTS)
	}
}

// When Slack cannot fetch a root (it is one of the bridge's own posts it
// has no record of, or gone), the reply still arrives, at top level, and
// the root is never re-bridged.
func TestSlackReplyUnderUnfetchableRoot(t *testing.T) {
	h := newHarness(t)
	r := slackMsg("1.000002", "UBOB", "reply")
	r.ThreadID = "1.000001"
	h.handle(r)
	p := h.discord.ops("post")
	if len(p) != 1 || p[0].Text != "reply" || p[0].ThreadID != "" {
		t.Fatalf("posts %+v", p)
	}
}

func TestSlackEditAddsCaptionToImageOnlyPost(t *testing.T) {
	h := newHarness(t)
	m := slackMsg("1.000001", "UALICE", "")
	m.Files = []event.File{{Name: "cat.png", Size: 10}}
	h.handle(m)
	post := h.discord.ops("post")[0]
	ed := m
	ed.Kind = event.Edit
	ed.Text = "my cat"
	h.handle(ed)
	e := h.discord.ops("edit")
	if len(e) != 1 || e[0].MessageID != post.MessageID || e[0].Text != "my cat" {
		t.Fatalf("edits %+v", e)
	}
	if n := len(h.discord.ops("post")); n != 1 {
		t.Fatalf("caption should edit, not post: %d posts", n)
	}
	// Removing the caption again clears it; the image stays.
	ed2 := m
	ed2.Kind = event.Edit
	h.handle(ed2)
	e = h.discord.ops("edit")
	if len(e) != 2 || e[1].Text != "" || len(h.discord.ops("delete")) != 0 {
		t.Fatalf("edits %+v deletes %+v", e, h.discord.ops("delete"))
	}
}

func TestDiscordEditAddsAndRemovesTextAroundFiles(t *testing.T) {
	h := newHarness(t)
	m := discordMsg("400000000000000001", "201", "")
	m.Files = []event.File{{Name: "a.png"}}
	h.handle(m)
	ed := m
	ed.Kind = event.Edit
	ed.Text = "caption"
	h.handle(ed)
	posts := h.slack.ops("post")
	if len(posts) != 1 || posts[0].Text != "caption" || posts[0].Username != "d-201" {
		t.Fatalf("posts %+v", posts)
	}
	ed2 := m
	ed2.Kind = event.Edit
	h.handle(ed2)
	if u := h.slack.ops("update"); len(u) != 0 {
		t.Fatalf("Slack rejects empty updates: %+v", u)
	}
	if d := h.slack.ops("delete"); len(d) != 1 || d[0].TS != posts[0].TS {
		t.Fatalf("deletes %+v", d)
	}
	if d := h.slack.ops("delete_file"); len(d) != 0 {
		t.Fatalf("file removed: %+v", d)
	}
}

func TestDiscordReplyToSlackBotQuotesName(t *testing.T) {
	h := newHarness(t)
	bot := slackMsg("1.000001", "B0123", "deploy done")
	bot.Author.Name = "ci"
	h.handle(bot)
	target := h.discord.ops("post")[0]
	msg := discordMsg("400000000000000030", "201", "thanks")
	msg.ReplyTo = &event.Reference{MessageID: target.MessageID, AuthorName: "ci", Text: "deploy done"}
	h.handle(msg)
	if p := h.slack.ops("post")[0]; p.Text != "&gt; *ci*: deploy done\nthanks" {
		t.Fatalf("got %q", p.Text)
	}
}

func TestThreadModeReplyEditStaysInThread(t *testing.T) {
	h := newHarness(t, func(o *config.Options) { o.DiscordReplyMode = "thread" })
	h.handle(slackMsg("1.000001", "UALICE", "question"))
	target := h.discord.ops("post")[0]
	msg := discordMsg("400000000000000030", "201", "short")
	msg.ReplyTo = &event.Reference{MessageID: target.MessageID, AuthorName: "ualice", Text: "question"}
	h.handle(msg)
	ed := msg
	ed.Kind = event.Edit
	ed.Text = strings.Repeat("word ", 1000)
	h.handle(ed)
	for _, p := range h.slack.ops("post") {
		if p.ThreadTS != "1.000001" {
			t.Fatalf("part outside thread: %+v", p)
		}
	}
}
