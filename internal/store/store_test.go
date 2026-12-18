package store

import (
	"context"
	"crypto/rand"
	"errors"
	"math/big"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestMigrationsAreIdempotentOnDisk(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "b.db")
	for i := 0; i < 2; i++ {
		s, err := Open(ctx, path)
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		if i == 0 {
			if err := s.SaveThread(ctx, Thread{"p", "1.1", "99"}); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, ok, _ := s.ThreadBySlack(ctx, "p", "1.1"); !ok {
				t.Fatal("thread lost across reopen")
			}
		}
		s.Close()
	}
}

func TestSlackOriginMultipartRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	parts := []Part{
		{PairID: "p", SlackTS: "100.000001", DiscordMessageID: "d1", DiscordChannelID: "c", PartIndex: 0, Origin: OriginSlack, OriginUserID: "U1", SrcHash: "h"},
		{PairID: "p", SlackTS: "100.000001", DiscordMessageID: "d2", DiscordChannelID: "c", PartIndex: 1, Origin: OriginSlack, OriginUserID: "U1", SrcHash: "h"},
	}
	if err := s.SaveParts(ctx, parts); err != nil {
		t.Fatal(err)
	}
	got, err := s.MessageByDiscord(ctx, "p", "d2")
	if err != nil || len(got) != 2 || got[0].DiscordMessageID != "d1" || got[1].DiscordMessageID != "d2" {
		t.Fatalf("by discord part: %v %+v", err, got)
	}
	got, _ = s.MessageBySlack(ctx, "p", "100.000001")
	if len(got) != 2 || got[0].OriginUserID != "U1" {
		t.Fatalf("by slack: %+v", got)
	}
	if ok, _ := s.KnownDiscord(ctx, "p", "d2"); !ok {
		t.Error("d2 should be known")
	}
	if ok, _ := s.KnownDiscord(ctx, "other", "d2"); ok {
		t.Error("pairs must not leak")
	}
	// Redelivery of the same source message must fail the unique index rather than duplicate.
	if err := s.SaveParts(ctx, parts[:1]); err == nil {
		t.Error("expected duplicate insert to fail")
	}
}

func TestDiscordOriginWithFilePart(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	parts := []Part{
		{PairID: "p", SlackTS: "200.1", DiscordMessageID: "m", DiscordChannelID: "c", PartIndex: 0, Origin: OriginDiscord, OriginUserID: "D1"},
		{PairID: "p", SlackFileID: "F1", DiscordMessageID: "m", DiscordChannelID: "c", PartIndex: 1, FilesOnly: true, Origin: OriginDiscord, OriginUserID: "D1"},
	}
	if err := s.SaveParts(ctx, parts); err != nil {
		t.Fatal(err)
	}
	got, _ := s.MessageBySlack(ctx, "p", "200.1")
	if len(got) != 2 || got[1].SlackFileID != "F1" || got[1].SlackTS != "" || !got[1].FilesOnly || got[0].FilesOnly {
		t.Fatalf("got %+v", got)
	}
	if err := s.DeleteParts(ctx, got); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.MessageByDiscord(ctx, "p", "m"); len(got) != 0 {
		t.Fatalf("not deleted: %+v", got)
	}
}

func TestReplacePartsForEdit(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	one := []Part{{PairID: "p", SlackTS: "1.1", DiscordMessageID: "a", DiscordChannelID: "c", Origin: OriginSlack, OriginUserID: "U"}}
	if err := s.SaveParts(ctx, one); err != nil {
		t.Fatal(err)
	}
	two := []Part{one[0], {PairID: "p", SlackTS: "1.1", DiscordMessageID: "b", DiscordChannelID: "c", PartIndex: 1, Origin: OriginSlack, OriginUserID: "U"}}
	if err := s.ReplaceParts(ctx, one, two); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.MessageBySlack(ctx, "p", "1.1"); len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	if err := s.UpdateHash(ctx, two, "new"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.MessageByDiscord(ctx, "p", "b"); got[0].SrcHash != "new" || got[1].SrcHash != "new" {
		t.Fatalf("hash not updated: %+v", got)
	}
}

func TestReactionCounting(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	r := Reaction{PairID: "p", SlackTS: "1.1", Emoji: "👍", SourcePlatform: "discord", SourceUserID: "a"}
	added, n, _ := s.AddReaction(ctx, r)
	if !added || n != 1 {
		t.Fatalf("first add: %v %d", added, n)
	}
	added, n, _ = s.AddReaction(ctx, r)
	if added || n != 1 {
		t.Fatalf("repeat add: %v %d", added, n)
	}
	r2 := r
	r2.SourceUserID = "b"
	if _, n, _ = s.AddReaction(ctx, r2); n != 2 {
		t.Fatalf("second user: %d", n)
	}
	other := r
	other.SourcePlatform = "slack"
	if _, n, _ = s.AddReaction(ctx, other); n != 1 {
		t.Fatalf("platforms are counted separately: %d", n)
	}
	if _, left, _ := s.RemoveReaction(ctx, r); left != 1 {
		t.Fatalf("after first remove: %d", left)
	}
	removed, left, _ := s.RemoveReaction(ctx, r2)
	if !removed || left != 0 {
		t.Fatalf("after last remove: %v %d", removed, left)
	}
}

func TestLinkCodes(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	now := time.Unix(1_000_000, 0)
	s.now = func() time.Time { return now }
	code, err := s.NewLinkCode(ctx, "U1", 10*time.Minute, func(max *big.Int) (*big.Int, error) { return rand.Int(rand.Reader, max) })
	if err != nil || len(code) != 6 {
		t.Fatalf("code %q %v", code, err)
	}
	if id, err := s.RedeemLinkCode(ctx, " "+lower(code)+" "); err != nil || id != "U1" {
		t.Fatalf("redeem: %q %v", id, err)
	}
	if _, err := s.RedeemLinkCode(ctx, code); !errors.Is(err, ErrCodeInvalid) {
		t.Fatalf("second redeem should fail: %v", err)
	}
	code, _ = s.NewLinkCode(ctx, "U1", 10*time.Minute, func(max *big.Int) (*big.Int, error) { return rand.Int(rand.Reader, max) })
	now = now.Add(11 * time.Minute)
	if _, err := s.RedeemLinkCode(ctx, code); !errors.Is(err, ErrCodeInvalid) {
		t.Fatalf("expired code accepted: %v", err)
	}

	if err := s.SaveLink(ctx, "U1", "D1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveLink(ctx, "U2", "D1"); err != nil { // D1 relinks to another Slack account
		t.Fatal(err)
	}
	links, _ := s.Links(ctx)
	if len(links) != 1 || links[0].SlackUserID != "U2" {
		t.Fatalf("links %+v", links)
	}
	if ok, _ := s.RemoveLink(ctx, "U2"); !ok {
		t.Fatal("remove failed")
	}
}

func TestCursorsOnlyMoveForward(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	if _, ok, _ := s.Cursor(ctx, "p"); ok {
		t.Fatal("no cursor expected")
	}
	s.AdvanceSlackCursor(ctx, "p", "1700000000.000200")
	s.AdvanceSlackCursor(ctx, "p", "1700000000.000100")
	s.AdvanceDiscordCursor(ctx, "p", "1000000000000000099")
	s.AdvanceDiscordCursor(ctx, "p", "999999999999999999")
	c, ok, _ := s.Cursor(ctx, "p")
	if !ok || c.SlackTS != "1700000000.000200" || c.DiscordMessageID != "1000000000000000099" {
		t.Fatalf("cursor %+v", c)
	}
}

func TestCompareSlackTS(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.1", "1.10", 0},
		{"1.000002", "1.000010", -1},
		{"10.0", "9.9", 1},
		{"", "1.0", -1},
	}
	for _, c := range cases {
		if got := CompareSlackTS(c.a, c.b); got != c.want {
			t.Errorf("CompareSlackTS(%q,%q)=%d want %d", c.a, c.b, got, c.want)
		}
	}
}

func lower(s string) string { return strings.ToLower(s) }

func TestSeveralSlackThreadsFeedOneDiscordThread(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	s.SaveThread(ctx, Thread{"p", "1.000002", "D"}) // replies under the file part first
	s.SaveThread(ctx, Thread{"p", "1.000001", "D"}) // then under the text part
	if th, ok, _ := s.ThreadBySlack(ctx, "p", "1.000002"); !ok || th.DiscordThreadID != "D" {
		t.Fatal("second slack thread not mapped")
	}
	if th, _, _ := s.ThreadByDiscord(ctx, "p", "D"); th.SlackThreadTS != "1.000001" {
		t.Fatalf("discord replies should go to the earliest part, got %s", th.SlackThreadTS)
	}
}

func TestSetFileShareTS(t *testing.T) {
	ctx := context.Background()
	s := open(t)
	s.SaveParts(ctx, []Part{{PairID: "p", SlackFileID: "F1", DiscordMessageID: "m", DiscordChannelID: "c", FilesOnly: true, Origin: OriginDiscord, OriginUserID: "u"}})
	if ok, err := s.SetFileShareTS(ctx, "F1", "5.5"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, _ := s.SetFileShareTS(ctx, "F1", "6.6"); ok {
		t.Fatal("a known ts must not be overwritten")
	}
	if got, _ := s.MessageBySlack(ctx, "p", "5.5"); len(got) != 1 {
		t.Fatalf("%+v", got)
	}
}
