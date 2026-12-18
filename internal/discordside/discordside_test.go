package discordside

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"bridge/internal/event"
	"bridge/internal/router"
)

func TestSanitizeName(t *testing.T) {
	cases := map[string]string{
		"alice":                  "alice",
		"Discord-fan":            "Discоrd-fan",
		"my DISCORD account":     "my DISCоRD account",
		"clyde":                  "clydе",
		"  ":                     "Slack user",
		"everyone":               "\u200beveryone",
		strings.Repeat("x", 100): strings.Repeat("x", 80),
	}
	for in, want := range cases {
		got := SanitizeName(in)
		if got != want {
			t.Errorf("SanitizeName(%q) = %q want %q", in, got, want)
		}
		if strings.Contains(strings.ToLower(got), "discord") || strings.Contains(strings.ToLower(got), "clyde") {
			t.Errorf("banned word survived in %q", got)
		}
	}
}

func TestComputePermissions(t *testing.T) {
	const guild, bot, botRole, chanID = "1", "2", "3", "4"
	roles := []*discordgo.Role{
		{ID: guild, Permissions: discordgo.PermissionViewChannel | discordgo.PermissionSendMessages},
		{ID: botRole, Permissions: discordgo.PermissionManageRoles},
	}
	// Bot role denied View Channel everywhere else, allowed here.
	elsewhere := []*discordgo.PermissionOverwrite{{ID: botRole, Type: discordgo.PermissionOverwriteTypeRole, Deny: discordgo.PermissionViewChannel}}
	if p := ComputePermissions(guild, "owner", roles, bot, []string{botRole}, elsewhere); p&discordgo.PermissionViewChannel != 0 {
		t.Error("deny overwrite ignored")
	}
	all := int64(0)
	for _, p := range PermissionNames {
		all |= p.Bit
	}
	here := []*discordgo.PermissionOverwrite{
		{ID: guild, Type: discordgo.PermissionOverwriteTypeRole, Deny: discordgo.PermissionSendMessages},
		{ID: botRole, Type: discordgo.PermissionOverwriteTypeRole, Allow: all},
	}
	p := ComputePermissions(guild, "owner", roles, bot, []string{botRole}, here)
	if missing := MissingPermissions(p); len(missing) != 0 {
		t.Errorf("missing %v", missing)
	}
	// Member overwrite wins over role allow.
	here = append(here, &discordgo.PermissionOverwrite{ID: bot, Type: discordgo.PermissionOverwriteTypeMember, Deny: discordgo.PermissionManageWebhooks})
	p = ComputePermissions(guild, "owner", roles, bot, []string{botRole}, here)
	if missing := MissingPermissions(p); len(missing) != 1 || missing[0] != "Manage Webhooks" {
		t.Errorf("missing %v", missing)
	}
	if ComputePermissions(guild, bot, roles, bot, nil, elsewhere) != discordgo.PermissionAll {
		t.Error("owner should have everything")
	}
}

func TestSnowflakeAt(t *testing.T) {
	// Discord's documented example: 175928847299117063 was created 2016-04-30 11:18:25.796 UTC.
	ts := time.Date(2016, 4, 30, 11, 18, 25, 796e6, time.UTC)
	got := SnowflakeAt(ts)
	if got != "175928847298985984" { // same millisecond, zeroed worker/sequence bits
		t.Fatalf("got %s", got)
	}
}

func newTestClient(t *testing.T) *Client {
	t.Helper()
	c, err := New("tok", "100", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	c.BotID = "900"
	c.BridgeOtherBots = true
	c.webhooks["200"] = &discordgo.Webhook{ID: "777", Token: "hooktoken"}
	g := &discordgo.Guild{ID: "100"}
	c.S.State.GuildAdd(g)
	c.S.State.MemberAdd(&discordgo.Member{GuildID: "100", Nick: "Nicky", User: &discordgo.User{ID: "301", Username: "nick_u"}})
	return c
}

func TestTranslate(t *testing.T) {
	c := newTestClient(t)
	user := &discordgo.User{ID: "301", Username: "nick_u", GlobalName: "Nick G", Avatar: "abc"}
	cases := []struct {
		name  string
		m     *discordgo.Message
		ok    bool
		check func(t *testing.T, ev event.Event)
	}{
		{"plain uses nickname", &discordgo.Message{ID: "1", Author: user, Content: "hi"}, true, func(t *testing.T, ev event.Event) {
			if ev.Author.Name != "Nicky" || !strings.Contains(ev.Author.AvatarURL, "avatars/301/abc") || ev.Text != "hi" {
				t.Fatalf("%+v", ev.Author)
			}
		}},
		{"guild avatar wins", &discordgo.Message{ID: "1", Author: user, Content: "hi", Member: &discordgo.Member{Avatar: "gav"}}, true,
			func(t *testing.T, ev event.Event) {
				if !strings.Contains(ev.Author.AvatarURL, "guilds/100/users/301/avatars/gav") || ev.Author.Name != "Nick G" {
					t.Fatalf("%+v", ev.Author)
				}
			}},
		{"own webhook dropped", &discordgo.Message{ID: "1", Author: &discordgo.User{ID: "777", Username: "alice"}, WebhookID: "777", Content: "echo"}, false, nil},
		{"own bot dropped", &discordgo.Message{ID: "1", Author: &discordgo.User{ID: "900"}, Content: "x"}, false, nil},
		{"other webhook bridged under its name", &discordgo.Message{ID: "1", Author: &discordgo.User{ID: "555", Username: "GitHub"}, WebhookID: "555", Content: "push"}, true,
			func(t *testing.T, ev event.Event) {
				if ev.Author.Name != "GitHub" || !ev.Author.IsBot {
					t.Fatalf("%+v", ev.Author)
				}
			}},
		{"join message dropped", &discordgo.Message{ID: "1", Author: user, Type: discordgo.MessageTypeGuildMemberJoin}, false, nil},
		{"thread starter dropped", &discordgo.Message{ID: "1", Author: user, Type: discordgo.MessageTypeThreadStarterMessage}, false, nil},
		{"reply", &discordgo.Message{ID: "2", Author: user, Type: discordgo.MessageTypeReply, Content: "yes",
			MessageReference:  &discordgo.MessageReference{MessageID: "1"},
			ReferencedMessage: &discordgo.Message{ID: "1", Author: &discordgo.User{ID: "777", Username: "alice"}, WebhookID: "777", Content: "lunch?"}}, true,
			func(t *testing.T, ev event.Event) {
				if ev.ReplyTo == nil || ev.ReplyTo.MessageID != "1" || ev.ReplyTo.AuthorName != "alice" || ev.ReplyTo.Text != "lunch?" {
					t.Fatalf("%+v", ev.ReplyTo)
				}
			}},
		{"forward", &discordgo.Message{ID: "3", Author: user,
			MessageReference: &discordgo.MessageReference{Type: discordgo.MessageReferenceTypeForward, MessageID: "9"},
			MessageSnapshots: []discordgo.MessageSnapshot{{Message: &discordgo.Message{Content: "forwarded words",
				Attachments: []*discordgo.MessageAttachment{{ID: "a", Filename: "f.png", URL: "https://cdn/f.png", Size: 3}}}}}}, true,
			func(t *testing.T, ev event.Event) {
				if ev.Forwarded == nil || ev.Forwarded.Text != "forwarded words" || len(ev.Files) != 1 {
					t.Fatalf("%+v", ev)
				}
			}},
		{"embeds stickers poll", &discordgo.Message{ID: "4", Author: user,
			Embeds:       []*discordgo.MessageEmbed{{Type: discordgo.EmbedTypeLink, URL: "https://x"}, {Type: discordgo.EmbedTypeRich, Title: "Build", Description: "passed"}},
			StickerItems: []*discordgo.StickerItem{{Name: "wave"}},
			Poll:         &discordgo.Poll{Question: discordgo.PollMedia{Text: "Lunch?"}, Answers: []discordgo.PollAnswer{{Media: &discordgo.PollMedia{Text: "Tacos"}}}}}, true,
			func(t *testing.T, ev event.Event) {
				want := []string{"**Build**\npassed", "[sticker: wave]", "📊 Lunch?\n• Tacos"}
				if strings.Join(ev.Extra, "|") != strings.Join(want, "|") {
					t.Fatalf("%q", ev.Extra)
				}
			}},
		{"empty dropped", &discordgo.Message{ID: "5", Author: user}, false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev, ok := c.translate(tc.m, "200", event.Message)
			if ok != tc.ok {
				t.Fatalf("ok=%v want %v", ok, tc.ok)
			}
			if ok && tc.check != nil {
				tc.check(t, ev)
			}
		})
	}
	c.BridgeOtherBots = false
	if _, ok := c.translate(&discordgo.Message{ID: "1", Author: &discordgo.User{ID: "555", Bot: true}, Content: "x"}, "200", event.Message); ok {
		t.Fatal("bot bridged with bridge_other_bots=false")
	}
}

// fakeTransport answers Discord REST calls.
type fakeTransport struct {
	mu       sync.Mutex
	requests []*recorded
	respond  func(r *recorded) (int, any)
}

type recorded struct {
	Method, Path, Query string
	Body                []byte
}

func (f *fakeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	rec := &recorded{Method: req.Method, Path: req.URL.Path, Query: req.URL.RawQuery, Body: body}
	f.mu.Lock()
	f.requests = append(f.requests, rec)
	f.mu.Unlock()
	status, payload := f.respond(rec)
	var b []byte
	if payload != nil {
		b, _ = json.Marshal(payload)
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(bytes.NewReader(b)), Request: req}, nil
}

func TestSinkWebhookCalls(t *testing.T) {
	c := newTestClient(t)
	archivedOnce := true
	ft := &fakeTransport{respond: func(r *recorded) (int, any) {
		switch {
		case r.Method == "POST" && strings.HasPrefix(r.Path, "/api/v9/webhooks/777/hooktoken"):
			return 200, map[string]any{"id": "5001", "channel_id": "200"}
		case r.Method == "PATCH" && strings.Contains(r.Path, "/webhooks/777/hooktoken/messages/5001"):
			if archivedOnce && strings.Contains(r.Query, "thread_id=6000") {
				archivedOnce = false
				return 400, map[string]any{"code": 50083, "message": "Thread is archived"}
			}
			return 200, map[string]any{"id": "5001"}
		case r.Method == "PATCH" && r.Path == "/api/v9/channels/6000":
			return 200, map[string]any{"id": "6000"}
		case r.Method == "DELETE":
			return 204, nil
		case r.Method == "POST" && strings.HasSuffix(r.Path, "/threads"):
			return 400, map[string]any{"code": 160004, "message": "A thread has already been created for this message"}
		}
		return 404, map[string]any{"code": 0, "message": "unexpected " + r.Method + " " + r.Path}
	}}
	c.S.Client = &http.Client{Transport: ft}
	s := Sink{C: c, ChannelID: "200"}
	ctx := context.Background()

	id, err := s.Post(ctx, "6000", router.DiscordPost{Text: "hi @everyone", Username: "discord-fan", AvatarURL: "https://a/x", Pings: []string{"42"}})
	if err != nil || id != "5001" {
		t.Fatalf("post: %q %v", id, err)
	}
	post := ft.requests[0]
	if !strings.Contains(post.Query, "thread_id=6000") || !strings.Contains(post.Query, "wait=true") {
		t.Fatalf("post query %q", post.Query)
	}
	var body map[string]any
	json.Unmarshal(post.Body, &body)
	am, _ := body["allowed_mentions"].(map[string]any)
	if body["username"] != "discоrd-fan" || am == nil || len(am["parse"].([]any)) != 0 || am["users"].([]any)[0] != "42" {
		t.Fatalf("post body %s", post.Body)
	}

	// Edit in an archived thread: unarchive, then retry.
	if err := s.Edit(ctx, "6000", "5001", "new", nil); err != nil {
		t.Fatalf("edit: %v", err)
	}
	var paths []string
	for _, r := range ft.requests[1:] {
		paths = append(paths, r.Method+" "+r.Path+"?"+r.Query)
	}
	want := []string{
		"PATCH /api/v9/webhooks/777/hooktoken/messages/5001?thread_id=6000",
		"PATCH /api/v9/channels/6000?",
		"PATCH /api/v9/webhooks/777/hooktoken/messages/5001?thread_id=6000",
	}
	if strings.Join(paths, "\n") != strings.Join(want, "\n") {
		t.Fatalf("edit calls:\n%s", strings.Join(paths, "\n"))
	}

	if err := s.Delete(ctx, "6000", "5001"); err != nil {
		t.Fatal(err)
	}
	if last := ft.requests[len(ft.requests)-1]; last.Method != "DELETE" || last.Query != "thread_id=6000" {
		t.Fatalf("delete %+v", last)
	}

	// Starting a thread that already exists yields the message's ID.
	if th, err := s.StartThread(ctx, "5001", "name"); err != nil || th != "5001" {
		t.Fatalf("start thread: %q %v", th, err)
	}
}

func TestErrorsDoNotLeakWebhookToken(t *testing.T) {
	c := newTestClient(t)
	c.S.Client = &http.Client{Transport: &fakeTransport{respond: func(r *recorded) (int, any) {
		return 400, map[string]any{"code": 50035, "message": "Invalid Form Body"}
	}}}
	_, err := Sink{C: c, ChannelID: "200"}.Post(context.Background(), "", router.DiscordPost{Text: "x"})
	if err == nil || strings.Contains(err.Error(), "hooktoken") {
		t.Fatalf("err %v", err)
	}
	var re *router.RetryableError
	if errors.As(err, &re) {
		t.Fatal("400 should not be retryable")
	}
}

func TestBadGatewayIsNotResentByLibrary(t *testing.T) {
	c := newTestClient(t)
	ft := &fakeTransport{respond: func(r *recorded) (int, any) { return 502, nil }}
	c.S.Client = &http.Client{Transport: ft}
	_, err := Sink{C: c, ChannelID: "200"}.Post(context.Background(), "", router.DiscordPost{Text: "x"})
	var re *router.RetryableError
	if !errors.As(err, &re) || !re.Ambiguous {
		t.Fatalf("502 may have posted; want ambiguous, got %#v", err)
	}
	if n := len(ft.requests); n != 1 {
		t.Fatalf("library resent the post %d times", n)
	}
}

func TestFindPostedMatchesOwnWebhookPost(t *testing.T) {
	c := newTestClient(t)
	ft := &fakeTransport{respond: func(r *recorded) (int, any) {
		if r.Method == "GET" && r.Path == "/api/v9/channels/6000/messages" {
			return 200, []any{
				map[string]any{"id": "7001", "content": "hello", "webhook_id": "999", "author": map[string]any{"id": "999", "username": "Dave"}},
				map[string]any{"id": "7002", "content": "hello", "webhook_id": "777", "author": map[string]any{"id": "777", "username": "Eve"}},
				map[string]any{"id": "7003", "content": "hello", "webhook_id": "777", "author": map[string]any{"id": "777", "username": "Dave"}},
			}
		}
		return 404, map[string]any{"code": 0, "message": "unexpected " + r.Method + " " + r.Path}
	}}
	c.S.Client = &http.Client{Transport: ft}
	id, ok := Sink{C: c, ChannelID: "200"}.FindPosted(context.Background(), "6000", router.DiscordPost{Text: "hello", Username: "Dave"}, time.Now())
	if !ok || id != "7003" {
		t.Fatalf("got %q %v", id, ok)
	}
	if q := ft.requests[0].Query; !strings.Contains(q, "after=") {
		t.Fatalf("query %q", q)
	}
}
