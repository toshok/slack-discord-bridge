package format

import (
	"reflect"
	"strings"
	"testing"
)

type fakeResolver struct{}

func (fakeResolver) SlackUser(id, label string) (string, string) {
	switch id {
	case "ULINKED":
		return "<@111111111111111111>", "111111111111111111"
	case "USTANDIN":
		return "<@&222222222222222222>", ""
	}
	return "@" + map[string]string{"UBOB": "bob"}[id], ""
}
func (fakeResolver) SlackChannel(id, label string) string {
	if id == "CBRIDGED" {
		return "<#333333333333333333>"
	}
	if label != "" {
		return "#" + label
	}
	return "#elsewhere"
}
func (fakeResolver) SlackUsergroup(id, label string) string {
	if label != "" {
		return label
	}
	return "@devs"
}
func (fakeResolver) DiscordMemberByName(name string) (string, bool) {
	if strings.EqualFold(name, "carol") {
		return "444444444444444444", true
	}
	return "", false
}
func (fakeResolver) DiscordEmoji(name string) (string, bool) {
	if name == "partyparrot" {
		return "<a:partyparrot:555555555555555555>", true
	}
	return "", false
}
func (fakeResolver) DiscordUser(id string) string {
	if id == "111111111111111111" {
		return "<@ULINKED>"
	}
	return "@dave"
}
func (fakeResolver) DiscordRole(id string) string {
	if id == "222222222222222222" {
		return "<@USTANDIN>"
	}
	return "@moderators"
}
func (fakeResolver) DiscordChannel(id string) string {
	if id == "333333333333333333" {
		return "<#CBRIDGED>"
	}
	return "#random"
}

func TestMrkdwnToDiscord(t *testing.T) {
	cases := []struct {
		name, in, want string
		pings          []string
	}{
		{"plain", "hello world", "hello world", nil},
		{"bold", "this is *bold* text", "this is **bold** text", nil},
		{"italic", "this is _italic_ text", "this is _italic_ text", nil},
		{"strike", "this is ~gone~ text", "this is ~~gone~~ text", nil},
		{"nested", "*bold _and italic_*", "**bold _and italic_**", nil},
		{"adjacent", "*a* *b*", "**a** **b**", nil},
		{"strike around bold", "~*x*~ and *~y~*", "~~**x**~~ and **~~y~~**", nil},
		{"not bold mid-word", "a*b*c and 2 * 3 * 4", `a\*b\*c and 2 \* 3 \* 4`, nil},
		{"link with label", "see <https://x.y/a?b=1&amp;c=2|the docs>", "see [the docs](https://x.y/a?b=1&c=2)", nil},
		{"bare link", "see <https://x.y/path_with_underscores>", "see https://x.y/path_with_underscores", nil},
		{"link label equal url", "<https://x.y|x.y>", "https://x.y", nil},
		{"mailto", "<mailto:a@b.c|a@b.c>", "a@b.c", nil},
		{"user unlinked", "hi <@UBOB>", "hi @bob", nil},
		{"user linked pings", "hi <@ULINKED|al>", "hi <@111111111111111111>", []string{"111111111111111111"}},
		{"user standin", "hi <@USTANDIN>", "hi <@&222222222222222222>", nil},
		{"channel bridged", "in <#CBRIDGED|general>", "in <#333333333333333333>", nil},
		{"channel elsewhere", "in <#COTHER|random>", "in #random", nil},
		{"usergroup", "<!subteam^S1|@devs> look", "@devs look", nil},
		{"broadcasts are text", "<!here> <!channel> <!everyone>", "@here @channel @everyone", nil},
		{"date", "<!date^1700000000^{date_short} at {time}|Nov 14>", "<t:1700000000:f>", nil},
		{"emoji", "nice :thumbsup: :+1::skin-tone-3:", "nice 👍 👍🏼", nil},
		{"custom emoji known", ":partyparrot:", "<a:partyparrot:555555555555555555>", nil},
		{"custom emoji unknown", ":shipit:", ":shipit:", nil},
		{"escapes", "a &lt; b &amp;&amp; c &gt; d", "a < b && c > d", nil},
		{"quote", "&gt; quoted\nnot", "> quoted\nnot", nil},
		{"inline code untouched", "run `*not bold* &lt;x&gt;` now", "run `*not bold* <x>` now", nil},
		{"fence untouched", "```\n*x* :smile: <@UBOB>\n```", "```\n*x* :smile: <@UBOB>\n```", nil},
		{"literal at-name matches discord member", "thanks @Carol!", "thanks <@444444444444444444>!", []string{"444444444444444444"}},
		{"literal at-name no match", "thanks @nobody", "thanks @nobody", nil},
		{"discord markdown neutralised", "# not a heading\n||x||", "\\# not a heading\n\\|\\|x\\|\\|", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := MrkdwnToDiscord(c.in, fakeResolver{})
			if got.Text != c.want {
				t.Errorf("\n in: %q\ngot: %q\nwant %q", c.in, got.Text, c.want)
			}
			if !reflect.DeepEqual(got.Pings, c.pings) {
				t.Errorf("pings %v want %v", got.Pings, c.pings)
			}
		})
	}
}

func TestRichTextToDiscord(t *testing.T) {
	cases := []struct {
		name, blocks, want string
		pings              []string
	}{
		{"styles", `[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[
			{"type":"text","text":"plain "},
			{"type":"text","text":"bold ","style":{"bold":true}},
			{"type":"text","text":"both","style":{"bold":true,"italic":true}},
			{"type":"text","text":" "},
			{"type":"text","text":"gone","style":{"strike":true}},
			{"type":"text","text":" "},
			{"type":"text","text":"x*y","style":{"code":true}}]}]}]`,
			"plain **bold** ***both*** ~~gone~~ `x*y`", nil},
		{"literal markdown chars are escaped", `[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[
			{"type":"text","text":"2*3*4 and __init__ see https://x.y/a_b_c"}]}]}]`,
			`2\*3\*4 and \_\_init\_\_ see https://x.y/a_b_c`, nil},
		{"entities", `[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[
			{"type":"user","user_id":"ULINKED"},{"type":"text","text":" and "},
			{"type":"user","user_id":"UBOB"},{"type":"text","text":" in "},
			{"type":"channel","channel_id":"CBRIDGED"},{"type":"text","text":" "},
			{"type":"broadcast","range":"here"},{"type":"text","text":" "},
			{"type":"emoji","name":"wave","unicode":"1f44b"},
			{"type":"emoji","name":"thumbsup","skin_tone":2},
			{"type":"emoji","name":"partyparrot"},{"type":"text","text":" "},
			{"type":"link","url":"https://x.y","text":"docs"},{"type":"text","text":" "},
			{"type":"date","timestamp":1700000000,"format":"{time}","fallback":"x"}]}]}]`,
			"<@111111111111111111> and @bob in <#333333333333333333> @here 👋👍🏻<a:partyparrot:555555555555555555> [docs](https://x.y) <t:1700000000:t>",
			[]string{"111111111111111111"}},
		{"list quote code", `[{"type":"rich_text","elements":[
			{"type":"rich_text_section","elements":[{"type":"text","text":"intro\n"}]},
			{"type":"rich_text_list","style":"bullet","indent":0,"elements":[
				{"type":"rich_text_section","elements":[{"type":"text","text":"one"}]},
				{"type":"rich_text_section","elements":[{"type":"text","text":"two"}]}]},
			{"type":"rich_text_list","style":"ordered","indent":1,"elements":[
				{"type":"rich_text_section","elements":[{"type":"text","text":"sub"}]}]},
			{"type":"rich_text_quote","elements":[{"type":"text","text":"q1\nq2"}]},
			{"type":"rich_text_preformatted","elements":[{"type":"text","text":"x := *y\n"}]}]}]`,
			"intro\n- one\n- two\n  1. sub\n> q1\n> q2\n```\nx := *y\n```", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := SlackToDiscord("fallback text ignored", []byte(c.blocks), fakeResolver{})
			if got.Text != c.want {
				t.Errorf("\ngot: %q\nwant %q", got.Text, c.want)
			}
			if !reflect.DeepEqual(got.Pings, c.pings) {
				t.Errorf("pings %v want %v", got.Pings, c.pings)
			}
		})
	}
}

func TestSlackToDiscordFallsBackWithoutRichText(t *testing.T) {
	got := SlackToDiscord("*hi*", []byte(`[{"type":"section","text":{"type":"mrkdwn","text":"x"}}]`), fakeResolver{})
	if got.Text != "**hi**" {
		t.Fatalf("got %q", got.Text)
	}
}

func TestDiscordToSlack(t *testing.T) {
	cases := []struct {
		name, in, want string
		noUnfurl       bool
	}{
		{"plain", "hello", "hello", false},
		{"bold", "this is **bold**", "this is *bold*", false},
		{"italic star", "this is *it* ok", "this is _it_ ok", false},
		{"italic underscore", "this is _it_ ok", "this is _it_ ok", false},
		{"bold italic", "***both***", "*_both_*", false},
		{"underline dropped", "__under__", "under", false},
		{"strike", "~~gone~~", "~gone~", false},
		{"snake case untouched", "call my_func_name now", "call my_func_name now", false},
		{"math untouched", "2 * 3 * 4", "2 * 3 * 4", false},
		{"masked link", "see [the docs](https://x.y/a?b=1&c=2)", "see <https://x.y/a?b=1&amp;c=2|the docs>", false},
		{"masked link angle", "[docs](<https://x.y>)", "<https://x.y|docs>", false},
		{"url in parens", "see the docs (https://example.com/a/b) for more", "see the docs (<https://example.com/a/b>) for more", false},
		{"url then period", "go to https://example.com/page.", "go to <https://example.com/page>.", false},
		{"url with balanced parens", "https://en.wikipedia.org/wiki/Go_(language)!", "<https://en.wikipedia.org/wiki/Go_(language)>!", false},
		{"python prompt in code", "```py\n>>> import os\n>>> os.getcwd()\n```\nthat was it", "```&gt;&gt;&gt; import os\n&gt;&gt;&gt; os.getcwd()\n```\nthat was it", false},
		{"quote after code", "```\nx\n```\n> quoted", "```x\n```\n&gt; quoted", false},
		{"bare link", "go to https://x.y/a_b_c now", "go to <https://x.y/a_b_c> now", false},
		{"suppressed link", "go to <https://x.y> now", "go to <https://x.y> now", true},
		{"user linked", "hi <@111111111111111111>", "hi <@ULINKED>", false},
		{"user nick form", "hi <@!999999999999999999>", "hi @dave", false},
		{"standin role", "hey <@&222222222222222222>", "hey <@USTANDIN>", false},
		{"other role", "hey <@&777777777777777777>", "hey @moderators", false},
		{"channel", "in <#333333333333333333> and <#888888888888888888>", "in <#CBRIDGED> and #random", false},
		{"custom emoji", "nice <:blob:123456789012345678> <a:spin:123456789012345678>", "nice :blob: :spin:", false},
		{"unicode emoji passes", "nice 👍", "nice 👍", false},
		{"timestamp", "at <t:1700000000:R>", "at <!date^1700000000^{ago}|Nov 14, 2023 22:13 UTC>", false},
		{"escape control chars", "a < b && c > d <!channel>", "a &lt; b &amp;&amp; c &gt; d &lt;!channel&gt;", false},
		{"everyone is text", "@everyone @here", "@everyone @here", false},
		{"heading", "# Title\n## Sub\nbody", "*Title*\n*Sub*\nbody", false},
		{"subtext", "-# small print", "_small print_", false},
		{"list", "- one\n* two\n  - nested", "• one\n• two\n  • nested", false},
		{"quote", "> quoted\nnot", "&gt; quoted\nnot", false},
		{"block quote", "intro\n>>> all\nof this", "intro\n&gt; all\n&gt; of this", false},
		{"spoiler passes", "||secret||", "||secret||", false},
		{"inline code", "run `**x** <y>` now", "run `**x** &lt;y&gt;` now", false},
		{"fence with lang", "```go\nfmt.Println(\"<hi>\")\n```", "```fmt.Println(\"&lt;hi&gt;\")\n```", false},
		{"backslash escapes", `\*not italic\* and \_x\_`, "*not italic* and _x_", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := DiscordToSlack(c.in, fakeResolver{})
			if got.Text != c.want {
				t.Errorf("\n in: %q\ngot: %q\nwant %q", c.in, got.Text, c.want)
			}
			if got.NoUnfurl != c.noUnfurl {
				t.Errorf("NoUnfurl=%v", got.NoUnfurl)
			}
		})
	}
}

func TestEmojiTable(t *testing.T) {
	for name, want := range map[string]string{"thumbsup": "👍", "+1": "👍", "heart": "❤️", "+1::skin-tone-6": "👍🏿", ":smile:": "😄"} {
		if got, ok := ShortcodeToEmoji(name); !ok || got != want {
			t.Errorf("ShortcodeToEmoji(%q) = %q %v", name, got, ok)
		}
	}
	for e, want := range map[string]string{"👍": "+1", "❤": "heart", "❤️": "heart", "👍🏽": "+1::skin-tone-4"} {
		if got, ok := EmojiToShortcode(e); !ok || got != want {
			t.Errorf("EmojiToShortcode(%q) = %q %v want %q", e, got, ok, want)
		}
	}
	if _, ok := ShortcodeToEmoji("partyparrot"); ok {
		t.Error("custom emoji should not resolve")
	}
}

func TestSplit(t *testing.T) {
	t.Run("short", func(t *testing.T) {
		if got := Split("hi", 10); len(got) != 1 || got[0] != "hi" {
			t.Fatal(got)
		}
	})
	t.Run("paragraph boundary", func(t *testing.T) {
		got := Split("aaaa aaaa\n\nbbbb bbbb", 16)
		want := []string{"aaaa aaaa", "bbbb bbbb"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%q", got)
		}
	})
	t.Run("line boundary", func(t *testing.T) {
		got := Split("aaaa aaaa\nbbbb bbbb", 16)
		want := []string{"aaaa aaaa", "bbbb bbbb"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%q", got)
		}
	})
	t.Run("word boundary", func(t *testing.T) {
		got := Split("one two three four five six", 14)
		for _, p := range got {
			if Len(p) > 14 || strings.HasPrefix(p, " ") || strings.HasSuffix(p, " ") {
				t.Fatalf("bad part %q in %q", p, got)
			}
		}
		if strings.Join(got, " ") != "one two three four five six" {
			t.Fatalf("lost words: %q", got)
		}
	})
	t.Run("hard cut keeps runes whole", func(t *testing.T) {
		got := Split(strings.Repeat("é", 30), 12)
		if strings.Join(got, "") != strings.Repeat("é", 30) {
			t.Fatalf("%q", got)
		}
		for _, p := range got {
			if Len(p) > 12 {
				t.Fatalf("too long %q", p)
			}
		}
	})
	t.Run("emoji count as utf16", func(t *testing.T) {
		got := Split(strings.Repeat("👍", 10), 8)
		for _, p := range got {
			if Len(p) > 8 {
				t.Fatalf("too long %q (%d)", p, Len(p))
			}
		}
	})
	t.Run("code fence reopened", func(t *testing.T) {
		code := "```go\n" + strings.Repeat("line of code\n", 10) + "```\nafter"
		got := Split(code, 60)
		if len(got) < 2 {
			t.Fatalf("expected split: %q", got)
		}
		for i, p := range got {
			if Len(p) > 60 {
				t.Fatalf("part %d too long: %d", i, Len(p))
			}
			if strings.Count(p, "```")%2 != 0 {
				t.Fatalf("part %d has unbalanced fence: %q", i, p)
			}
		}
		if !strings.HasPrefix(got[1], "```go\n") {
			t.Fatalf("fence not reopened with lang: %q", got[1])
		}
	})
	t.Run("discord limit", func(t *testing.T) {
		long := strings.Repeat("word ", 1000)
		for _, p := range Split(long, DiscordLimit) {
			if Len(p) > DiscordLimit {
				t.Fatal("over limit")
			}
		}
	})
}

func TestSplitNeverBreaksLinks(t *testing.T) {
	label := strings.Repeat("word ", 30)
	slackText := strings.Repeat("a", 3950) + " <https://example.com|" + label + ">"
	for _, p := range Split(slackText, SlackLimit) {
		if strings.Count(p, "<") != strings.Count(p, ">") {
			t.Fatalf("slack link split: ...%q", p[max(0, len(p)-60):])
		}
	}
	discordText := strings.Repeat("b", 1950) + " [" + label + "](https://example.com/x)"
	for _, p := range Split(discordText, DiscordLimit) {
		if strings.Count(p, "[") != strings.Count(p, "](") {
			t.Fatalf("discord link split: ...%q", p[max(0, len(p)-60):])
		}
	}
}
