package slackside

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"bridge/internal/event"
	"bridge/internal/identity"
	"bridge/internal/router"
)

func users(ctx context.Context, id string) (identity.SlackUser, error) {
	if id == "UALICE" {
		return identity.SlackUser{ID: id, Name: "Alice", AvatarURL: "https://avatars/alice"}, nil
	}
	return identity.SlackUser{}, errors.New("unknown")
}

func translator() *Translator {
	return &Translator{Self: Self{UserID: "UBRIDGE", BotID: "BBRIDGE", AppID: "ABRIDGE"}, BridgeOtherBots: true, Users: users}
}

func parse(t *testing.T, s string) *rawMsg {
	t.Helper()
	var m rawMsg
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return &m
}

func TestTranslateMessages(t *testing.T) {
	tr := translator()
	ctx := context.Background()
	cases := []struct {
		name  string
		raw   string
		ok    bool
		check func(t *testing.T, ev event.Event)
	}{
		{"plain with blocks", `{"type":"message","channel":"C1","user":"UALICE","text":"hi","ts":"1.000001",
			"blocks":[{"type":"rich_text","elements":[]}]}`, true, func(t *testing.T, ev event.Event) {
			if ev.Kind != event.Message || ev.Author.Name != "Alice" || ev.Author.AvatarURL != "https://avatars/alice" || ev.SlackBlocks == nil || ev.ThreadID != "" {
				t.Fatalf("%+v", ev)
			}
		}},
		{"thread reply", `{"type":"message","channel":"C1","user":"UALICE","text":"r","ts":"1.000002","thread_ts":"1.000001"}`, true,
			func(t *testing.T, ev event.Event) {
				if ev.ThreadID != "1.000001" {
					t.Fatalf("%+v", ev)
				}
			}},
		{"thread root has thread_ts equal ts", `{"type":"message","channel":"C1","user":"UALICE","text":"r","ts":"1.000001","thread_ts":"1.000001"}`, true,
			func(t *testing.T, ev event.Event) {
				if ev.ThreadID != "" {
					t.Fatalf("%+v", ev)
				}
			}},
		{"broadcast", `{"type":"message","subtype":"thread_broadcast","channel":"C1","user":"UALICE","text":"b","ts":"1.3","thread_ts":"1.1"}`, true,
			func(t *testing.T, ev event.Event) {
				if !ev.Broadcast || ev.ThreadID != "1.1" {
					t.Fatalf("%+v", ev)
				}
			}},
		{"me", `{"type":"message","subtype":"me_message","channel":"C1","user":"UALICE","text":"waves","ts":"1.4"}`, true,
			func(t *testing.T, ev event.Event) {
				if !ev.Me {
					t.Fatalf("%+v", ev)
				}
			}},
		{"file share", `{"type":"message","subtype":"file_share","channel":"C1","user":"UALICE","text":"","ts":"1.5",
			"files":[{"id":"F1","name":"cat.png","mimetype":"image/png","size":12,"url_private_download":"https://files.slack.com/x"},
			         {"id":"F2","mode":"tombstone"}]}`, true,
			func(t *testing.T, ev event.Event) {
				if len(ev.Files) != 1 || ev.Files[0].URL != "https://files.slack.com/x" || ev.Files[0].Name != "cat.png" {
					t.Fatalf("%+v", ev.Files)
				}
			}},
		{"own bot by bot_id", `{"type":"message","channel":"C1","bot_id":"BBRIDGE","text":"echo","ts":"1.6"}`, false, nil},
		{"own bot by app", `{"type":"message","subtype":"bot_message","channel":"C1","bot_id":"BOTHER","bot_profile":{"app_id":"ABRIDGE"},"text":"echo","ts":"1.6"}`, false, nil},
		{"other bot bridged", `{"type":"message","subtype":"bot_message","channel":"C1","bot_id":"BX","username":"CI","icons":{"image_72":"https://i/ci"},"text":"build ok","ts":"1.7"}`, true,
			func(t *testing.T, ev event.Event) {
				if ev.Author.Name != "CI" || ev.Author.AvatarURL != "https://i/ci" || !ev.Author.IsBot {
					t.Fatalf("%+v", ev.Author)
				}
			}},
		{"join ignored", `{"type":"message","subtype":"channel_join","channel":"C1","user":"UALICE","text":"joined","ts":"1.8"}`, false, nil},
		{"real edit", `{"type":"message","subtype":"message_changed","channel":"C1",
			"message":{"type":"message","user":"UALICE","text":"new","ts":"1.1","edited":{"user":"UALICE","ts":"1.9"}},
			"previous_message":{"type":"message","user":"UALICE","text":"old","ts":"1.1"}}`, true,
			func(t *testing.T, ev event.Event) {
				if ev.Kind != event.Edit || ev.MessageID != "1.1" || ev.Text != "new" || ev.SourceChannel != "C1" {
					t.Fatalf("%+v", ev)
				}
			}},
		{"unfurl is not an edit", `{"type":"message","subtype":"message_changed","channel":"C1",
			"message":{"type":"message","user":"UALICE","text":"see https://x.y","ts":"1.1","attachments":[{"from_url":"https://x.y","title":"X"}]},
			"previous_message":{"type":"message","user":"UALICE","text":"see https://x.y","ts":"1.1"}}`, false, nil},
		{"edit of own post ignored", `{"type":"message","subtype":"message_changed","channel":"C1",
			"message":{"type":"message","bot_id":"BBRIDGE","text":"new","ts":"1.1"},"previous_message":{"text":"old","ts":"1.1"}}`, false, nil},
		{"tombstone is delete", `{"type":"message","subtype":"message_changed","channel":"C1",
			"message":{"type":"message","subtype":"tombstone","text":"This message was deleted.","ts":"1.1"},"previous_message":{"text":"x","ts":"1.1"}}`, true,
			func(t *testing.T, ev event.Event) {
				if ev.Kind != event.Delete || ev.MessageID != "1.1" {
					t.Fatalf("%+v", ev)
				}
			}},
		{"delete", `{"type":"message","subtype":"message_deleted","channel":"C1","deleted_ts":"1.1","previous_message":{"user":"UALICE","ts":"1.1"}}`, true,
			func(t *testing.T, ev event.Event) {
				if ev.Kind != event.Delete || ev.MessageID != "1.1" {
					t.Fatalf("%+v", ev)
				}
			}},
		{"delete of own post ignored", `{"type":"message","subtype":"message_deleted","channel":"C1","deleted_ts":"1.1","previous_message":{"bot_id":"BBRIDGE","ts":"1.1"}}`, false, nil},
		{"shared message attachment", `{"type":"message","channel":"C1","user":"UALICE","text":"look","ts":"2.1",
			"attachments":[{"is_share":true,"author_name":"Bob","text":"original words"},{"from_url":"https://x.y","title":"unfurl"}]}`, true,
			func(t *testing.T, ev event.Event) {
				if len(ev.Extra) != 1 || ev.Extra[0] != "> **Bob**\n> original words" {
					t.Fatalf("%q", ev.Extra)
				}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ev, ok := tr.Message(ctx, parse(t, c.raw))
			if ok != c.ok {
				t.Fatalf("ok=%v want %v (%+v)", ok, c.ok, ev)
			}
			if ok && c.check != nil {
				c.check(t, ev)
			}
		})
	}
}

func TestOtherBotsCanBeDropped(t *testing.T) {
	tr := translator()
	tr.BridgeOtherBots = false
	if _, ok := tr.Message(context.Background(), parse(t, `{"type":"message","subtype":"bot_message","bot_id":"BX","text":"x","ts":"1.1"}`)); ok {
		t.Fatal("bot message bridged with bridge_other_bots=false")
	}
}

func TestTranslateReactions(t *testing.T) {
	tr := translator()
	var r rawReaction
	json.Unmarshal([]byte(`{"type":"reaction_removed","user":"UALICE","reaction":"+1","item":{"type":"message","channel":"C1","ts":"1.1"}}`), &r)
	ev, ok := tr.Reaction(&r)
	if !ok || ev.Kind != event.ReactionRemove || ev.Emoji != "+1" || ev.MessageID != "1.1" || ev.SourceChannel != "C1" {
		t.Fatalf("%+v", ev)
	}
	r.User = "UBRIDGE"
	if _, ok := tr.Reaction(&r); ok {
		t.Fatal("own reaction mirrored back")
	}
}

func TestRecentDedup(t *testing.T) {
	r := newRecent(2)
	if !r.add("a") || r.add("a") || !r.add("b") || !r.add("c") || !r.add("a") {
		t.Fatal("dedup window wrong")
	}
}

// fakeSlackAPI serves the Web API methods the sink calls.
type fakeSlackAPI struct {
	mu    sync.Mutex
	calls []string
	forms map[string][]map[string]string
	t     *testing.T
	srv   *httptest.Server
}

func newFakeAPI(t *testing.T, handlers map[string]func(form map[string]string) any) *fakeSlackAPI {
	f := &fakeSlackAPI{t: t, forms: map[string][]map[string]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/upload" {
			io.Copy(io.Discard, r.Body)
			w.WriteHeader(200)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer xoxb-test" && r.FormValue("token") != "xoxb-test" {
			t.Errorf("%s: missing bot token", r.URL.Path)
		}
		r.ParseMultipartForm(1 << 20)
		r.ParseForm()
		method := strings.TrimPrefix(r.URL.Path, "/")
		form := map[string]string{}
		for k, v := range r.Form {
			form[k] = v[0]
		}
		f.mu.Lock()
		f.calls = append(f.calls, method)
		f.forms[method] = append(f.forms[method], form)
		f.mu.Unlock()
		h, ok := handlers[method]
		if !ok {
			t.Errorf("unexpected call %s", method)
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "unknown_method"})
			return
		}
		resp := h(form)
		if status, ok := resp.(int); ok {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(status)
			return
		}
		json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSlackAPI) client() *Client {
	c := New("xoxb-test", "xapp-test", f.srv.URL+"/", slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.Translator = translator()
	return c
}

func TestUploadFileSharesUnderSenderName(t *testing.T) {
	var api *fakeSlackAPI
	api = newFakeAPI(t, map[string]func(map[string]string) any{
		"files.getUploadURLExternal": func(f map[string]string) any {
			return map[string]any{"ok": true, "upload_url": api.srv.URL + "/upload", "file_id": "F123"}
		},
		"files.completeUploadExternal": func(f map[string]string) any { return map[string]any{"ok": true, "files": []any{}} },
		"files.info": func(f map[string]string) any {
			return map[string]any{"ok": true, "file": map[string]any{"id": "F123", "shares": map[string]any{
				"public": map[string]any{"CBR": []any{map[string]any{"ts": "1700000000.000500"}}}}}}
		},
	})
	c := api.client()
	id, ts, err := c.UploadFile(context.Background(), "CBR", "1.000001", router.Upload{Name: "a.png", Data: []byte("png")}, "Dave", "https://cdn/dave")
	if err != nil || id != "F123" || ts != "1700000000.000500" {
		t.Fatalf("%q %q %v", id, ts, err)
	}
	form := api.forms["files.completeUploadExternal"][0]
	if form["username"] != "Dave" || form["icon_url"] != "https://cdn/dave" || form["channel_id"] != "CBR" || form["thread_ts"] != "1.000001" {
		t.Fatalf("complete form %v", form)
	}
}

func TestErrorClassification(t *testing.T) {
	api := newFakeAPI(t, map[string]func(map[string]string) any{
		"chat.delete":      func(map[string]string) any { return map[string]any{"ok": false, "error": "cant_delete_message"} },
		"chat.postMessage": func(map[string]string) any { return 429 },
		"reactions.add":    func(map[string]string) any { return map[string]any{"ok": false, "error": "already_reacted"} },
	})
	c := api.client()
	ctx := context.Background()
	if err := c.DeleteMessage(ctx, "C", "1.1"); !errors.Is(err, router.ErrCannotDelete) {
		t.Fatalf("delete: %v", err)
	}
	_, err := c.PostMessage(ctx, "C", router.SlackPost{Text: "x"})
	var re *router.RetryableError
	if !errors.As(err, &re) || re.After != 7*time.Second {
		t.Fatalf("post: %v", err)
	}
	if err := c.AddReaction(ctx, "C", "1.1", "+1"); err != nil {
		t.Fatalf("already_reacted should be fine: %v", err)
	}
	if strings.Contains(fmt.Sprint(err), "xoxb-test") {
		t.Fatal("token leaked into error")
	}
}

func TestPostMessageSendsIdentity(t *testing.T) {
	api := newFakeAPI(t, map[string]func(map[string]string) any{
		"chat.postMessage": func(map[string]string) any { return map[string]any{"ok": true, "channel": "C", "ts": "9.9"} },
	})
	c := api.client()
	ts, err := c.PostMessage(context.Background(), "C", router.SlackPost{Text: "hi", Username: "Dave", IconURL: "https://cdn/d", ThreadTS: "1.1", NoUnfurl: true})
	if err != nil || ts != "9.9" {
		t.Fatal(ts, err)
	}
	f := api.forms["chat.postMessage"][0]
	if f["username"] != "Dave" || f["icon_url"] != "https://cdn/d" || f["thread_ts"] != "1.1" || f["unfurl_links"] != "false" || f["text"] != "hi" {
		t.Fatalf("form %v", f)
	}
}

func TestCatchUpOrdersCapsAndIncludesReplies(t *testing.T) {
	now := time.Now().Unix()
	ts := func(off int) string { return fmt.Sprintf("%d.000100", now-int64(off)) }
	cursor := ts(600)
	api := newFakeAPI(t, map[string]func(map[string]string) any{
		"conversations.history": func(f map[string]string) any {
			return map[string]any{"ok": true, "messages": []any{
				map[string]any{"type": "message", "user": "UALICE", "text": "newest", "ts": ts(10)},
				map[string]any{"type": "message", "bot_id": "BBRIDGE", "text": "our own", "ts": ts(20)},
				map[string]any{"type": "message", "user": "UALICE", "text": "root", "ts": ts(300), "reply_count": 2, "latest_reply": ts(5)},
			}}
		},
		"conversations.replies": func(f map[string]string) any {
			return map[string]any{"ok": true, "messages": []any{
				map[string]any{"type": "message", "user": "UALICE", "text": "root", "ts": ts(300), "thread_ts": ts(300)},
				map[string]any{"type": "message", "user": "UALICE", "text": "reply", "ts": ts(5), "thread_ts": ts(300)},
			}}
		},
	})
	c := api.client()
	evs, truncated, err := c.CatchUp(context.Background(), "C", cursor, 24*time.Hour, 200)
	if err != nil || truncated {
		t.Fatal(err, truncated)
	}
	var texts []string
	for _, e := range evs {
		texts = append(texts, e.Text)
		if !e.Catchup {
			t.Fatal("not marked catchup")
		}
	}
	if strings.Join(texts, ",") != "root,newest,reply" {
		t.Fatalf("order %v", texts)
	}
	if api.forms["conversations.history"][0]["oldest"] != cursor {
		t.Fatalf("oldest %v", api.forms["conversations.history"][0])
	}
	evs, truncated, _ = c.CatchUp(context.Background(), "C", cursor, 24*time.Hour, 2)
	if !truncated || len(evs) != 2 || evs[1].Text != "reply" {
		t.Fatalf("cap kept the wrong end: %+v", evs)
	}
}

func TestFetchMessageRefusesOwnPosts(t *testing.T) {
	api := newFakeAPI(t, map[string]func(map[string]string) any{
		"conversations.history": func(map[string]string) any {
			return map[string]any{"ok": true, "messages": []any{map[string]any{"type": "message", "ts": "5.5", "bot_id": "BSELF", "username": "Dave", "text": ""}}}
		},
	})
	c := api.client()
	c.Self = Self{UserID: "USELF", BotID: "BSELF"}
	if _, err := c.FetchMessage(context.Background(), "C", "5.5"); !errors.Is(err, router.ErrNotFound) {
		t.Fatalf("own post must not be a bridgeable root: %v", err)
	}
}

func TestFindPostedMatchesOnlyOwnIdenticalPost(t *testing.T) {
	api := newFakeAPI(t, map[string]func(map[string]string) any{
		"conversations.replies": func(f map[string]string) any {
			return map[string]any{"ok": true, "messages": []any{
				map[string]any{"type": "message", "ts": "1.1", "user": "UROOT", "text": "root"},
				map[string]any{"type": "message", "ts": "1.2", "user": "UBOB", "text": "hello"},
				map[string]any{"type": "message", "ts": "1.3", "bot_id": "BSELF", "username": "Eve", "text": "hello"},
				map[string]any{"type": "message", "ts": "1.4", "bot_id": "BSELF", "username": "Dave", "text": "hello"},
			}}
		},
	})
	c := api.client()
	c.Self = Self{UserID: "USELF", BotID: "BSELF"}
	ts, ok := c.FindPosted(context.Background(), "C", router.SlackPost{Text: "hello", Username: "Dave", ThreadTS: "1.1"}, time.Now())
	if !ok || ts != "1.4" {
		t.Fatalf("got %q %v", ts, ok)
	}
	if f := api.forms["conversations.replies"][0]; f["ts"] != "1.1" || f["oldest"] == "" {
		t.Fatalf("form %v", f)
	}
}

func TestServerErrorsAreAmbiguous(t *testing.T) {
	api := newFakeAPI(t, map[string]func(map[string]string) any{
		"chat.postMessage": func(map[string]string) any { return 503 },
	})
	c := api.client()
	_, err := c.PostMessage(context.Background(), "C", router.SlackPost{Text: "x"})
	var re *router.RetryableError
	if !errors.As(err, &re) || !re.Ambiguous {
		t.Fatalf("a 5xx may have posted; it must be checked before a retry: %#v", err)
	}
}

func TestOwnFileShareEventRecordsTS(t *testing.T) {
	c := (&fakeSlackAPI{}).clientNoServer()
	c.Self = Self{UserID: "USELF", BotID: "BSELF"}
	var gotID, gotTS string
	h := Handlers{
		Allowed:    func(string) bool { return true },
		Dispatch:   func(event.Event) { t.Fatal("own share must not be bridged") },
		FileShared: func(id, ts string) { gotID, gotTS = id, ts },
	}
	payload := `{"event_id":"Ev1","event":{"type":"message","subtype":"file_share","channel":"C","bot_id":"BSELF","ts":"7.7","files":[{"id":"F9"}]}}`
	c.handleEventsAPI(context.Background(), []byte(payload), h)
	if gotID != "F9" || gotTS != "7.7" || c.sharedAt("F9") != "7.7" {
		t.Fatalf("got %q %q", gotID, gotTS)
	}
}

func (f *fakeSlackAPI) clientNoServer() *Client {
	c := New("xoxb-test", "xapp-test", "http://127.0.0.1:1/", slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.Translator = translator()
	return c
}
