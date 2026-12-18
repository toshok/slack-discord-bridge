package main

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/slack-go/slack"

	"bridge/internal/config"
	"bridge/internal/event"
	"bridge/internal/identity"
	"bridge/internal/router"
	"bridge/internal/store"
)

func TestGateHoldsLiveEventsUntilOpenAndDropsAfterClose(t *testing.T) {
	var got []string
	w := &router.Worker{Pair: config.Pair{Name: "p", SlackChannel: "C1"}}
	rt := router.New(slog.New(slog.NewTextHandler(io.Discard, nil)), w)
	g := &gate{rt: rt}
	g.Dispatch(event.Event{Source: event.Slack, SourceChannel: "C1", MessageID: "live-1"})
	if len(g.buf) != 1 {
		t.Fatalf("not buffered: %d", len(g.buf))
	}
	for _, ev := range g.buf {
		got = append(got, ev.MessageID)
	}
	g.Close()
	g.Dispatch(event.Event{Source: event.Slack, SourceChannel: "C1", MessageID: "late"})
	if len(g.buf) != 1 || strings.Join(got, ",") != "live-1" {
		t.Fatalf("buf %v", g.buf)
	}
}

func TestSlashCommandReplies(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := config.Defaults()
	dir := identity.New(cfg, st, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	h := slashCommand(dir)
	reply := h(ctx, slack.SlashCommand{Command: "/bridge-link", UserID: "U1"})
	if !strings.Contains(reply, "/link code:") {
		t.Fatalf("reply %q", reply)
	}
	code := strings.Split(strings.Split(reply, "*")[1], "*")[0]
	if r := linkReply(dir)(ctx, "WRONG1", "D1"); !strings.Contains(r, "invalid or has expired") {
		t.Fatalf("bad code reply %q", r)
	}
	if r := h(ctx, slack.SlashCommand{Command: "/bridge-link", Text: "remove", UserID: "U1"}); !strings.Contains(r, "isn't linked") {
		t.Fatalf("unlink-before-link reply %q", r)
	}
	if r := linkReply(dir)(ctx, code, "D1"); !strings.Contains(r, "Linked to Slack user **U1**") {
		t.Fatalf("link reply %q", r)
	}
	if r := h(ctx, slack.SlashCommand{Command: "/bridge-link", Text: "remove", UserID: "U1"}); !strings.Contains(r, "no longer linked") {
		t.Fatalf("unlink reply %q", r)
	}
	if r := h(ctx, slack.SlashCommand{Command: "/bridge-link", Text: "bogus", UserID: "U1"}); !strings.HasPrefix(r, "Usage") {
		t.Fatalf("usage reply %q", r)
	}
}
