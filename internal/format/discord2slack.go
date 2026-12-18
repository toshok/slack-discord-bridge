package format

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ToSlack resolves Discord entities while rendering a message for Slack.
type ToSlack interface {
	// DiscordUser renders a mention of a Discord user: "<@U…>" when linked
	// to a Slack account, otherwise "@name".
	DiscordUser(id string) string
	// DiscordRole renders a role mention: "<@U…>" for a stand-in role,
	// otherwise "@rolename".
	DiscordRole(id string) string
	// DiscordChannel renders a channel mention: "<#C…>" for the bridged
	// channel, otherwise "#name".
	DiscordChannel(id string) string
}

// SlackText is a message rendered for Slack.
type SlackText struct {
	Text string
	// NoUnfurl is set when the Discord author suppressed link previews.
	NoUnfurl bool
}

var (
	discordEntity    = regexp.MustCompile(`<(@!?|@&|#)(\d+)>|<(a?):(\w+):(\d+)>|<t:(-?\d+)(?::([tTdDfFR]))?>|<(https?://[^\s<>]+)>`)
	discordMasked    = regexp.MustCompile(`\[((?:\\.|[^\[\]\n])+)\]\(<?(https?://[^\s<>()]+(?:\([^\s<>()]*\)[^\s<>()]*)*)>?(?:\s+"[^"]*")?\)`)
	discordBoldItal  = regexp.MustCompile(`\*\*\*([^\n*]+?)\*\*\*`)
	discordBold      = regexp.MustCompile(`\*\*([^\n]+?)\*\*`)
	discordUnderline = regexp.MustCompile(`__([^\n]+?)__`)
	discordItalicA   = regexp.MustCompile(`(^|[^\w*\\])\*([^\s*](?:[^*\n]*[^\s*\\])?)\*($|[^\w*])`)
	discordItalicU   = regexp.MustCompile(`(^|[^\w\\])_([^\s_](?:[^_\n]*[^\s_\\])?)_($|[^\w])`)
	discordStrike    = regexp.MustCompile(`~~([^\n]+?)~~`)
	discordHeading   = regexp.MustCompile(`(?m)^#{1,3} +(.+)$`)
	discordSubtext   = regexp.MustCompile(`(?m)^-# +(.+)$`)
	discordList      = regexp.MustCompile(`(?m)^( *)[-*] +`)
	discordEscape    = regexp.MustCompile(`\\([\\*_~` + "`" + `|>#\-\[\]()<:])`)
)

// DiscordToSlack renders Discord markdown for Slack mrkdwn. Every piece of
// user text is escaped so it can never form a Slack control sequence.
func DiscordToSlack(text string, r ToSlack) SlackText {
	var out SlackText
	var b strings.Builder
	text = quoteBlocks(text)
	for _, seg := range splitCode(text) {
		if seg.code {
			b.WriteString(codeToSlack(seg.text))
			continue
		}
		b.WriteString(discordPlainToSlack(seg.text, r, &out))
	}
	out.Text = strings.ReplaceAll(b.String(), "\uE004", "&gt; ")
	return out
}

// quoteBlocks rewrites Discord's ">>> " (quote the rest of the message) as a
// per-line marker, since Slack quotes line by line. Lines inside a code
// block never start a quote: ">>> " there is a Python prompt.
func quoteBlocks(s string) string {
	lines := strings.Split(s, "\n")
	rest, inFence := false, false
	for i, l := range lines {
		switch {
		case rest:
			lines[i] = "\uE004" + l
		case inFence:
		case strings.HasPrefix(l, ">>> "):
			rest = true
			lines[i] = "\uE004" + l[4:]
		case strings.HasPrefix(l, "> "):
			lines[i] = "\uE004" + l[2:]
		}
		if strings.Count(l, "```")%2 == 1 {
			inFence = !inFence
		}
	}
	return strings.Join(lines, "\n")
}

// trimURL splits trailing punctuation off a bare URL, as both platforms'
// own link detection does: "(see https://x.y/a)." links https://x.y/a.
func trimURL(u string) (link, trail string) {
	end := len(u)
	for end > 0 {
		c := u[end-1]
		switch {
		case strings.IndexByte(".,;:!?'\"*_~", c) >= 0:
			end--
			continue
		case c == ')' && strings.Count(u[:end], "(") < strings.Count(u[:end], ")"):
			end--
			continue
		case c == ']' && strings.Count(u[:end], "[") < strings.Count(u[:end], "]"):
			end--
			continue
		}
		break
	}
	return u[:end], u[end:]
}

func codeToSlack(code string) string {
	if strings.HasPrefix(code, "```") {
		body := strings.TrimSuffix(strings.TrimPrefix(code, "```"), "```")
		// Discord puts the language name on the fence line; Slack would show it as code.
		if nl := strings.IndexByte(body, '\n'); nl >= 0 && isLangTag(body[:nl]) {
			body = body[nl+1:]
		}
		return "```" + escapeSlack(body) + "```"
	}
	return escapeSlack(code)
}

func isLangTag(s string) bool {
	if s == "" {
		return true
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '+' || r == '-' || r == '#' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

func discordPlainToSlack(s string, r ToSlack, out *SlackText) string {
	var ents []string
	keep := func(rendered string) string {
		ents = append(ents, rendered)
		return placeholder(len(ents) - 1)
	}
	// Backslash escapes: the escaped character is literal text.
	s = discordEscape.ReplaceAllStringFunc(s, func(m string) string { return keep(escapeSlack(m[1:])) })
	s = discordMasked.ReplaceAllStringFunc(s, func(m string) string {
		sub := discordMasked.FindStringSubmatch(m)
		label := discordEscape.ReplaceAllString(sub[1], "$1")
		return keep("<" + escapeSlack(sub[2]) + "|" + strings.ReplaceAll(escapeSlack(label), "|", "¦") + ">")
	})
	s = discordEntity.ReplaceAllStringFunc(s, func(m string) string {
		sub := discordEntity.FindStringSubmatch(m)
		switch {
		case sub[1] == "@" || sub[1] == "@!":
			return keep(r.DiscordUser(sub[2]))
		case sub[1] == "@&":
			return keep(r.DiscordRole(sub[2]))
		case sub[1] == "#":
			return keep(r.DiscordChannel(sub[2]))
		case sub[4] != "":
			return keep(":" + sub[4] + ":")
		case sub[6] != "":
			return keep(slackDate(sub[6], sub[7]))
		case sub[8] != "":
			out.NoUnfurl = true
			return keep("<" + escapeSlack(sub[8]) + ">")
		}
		return m
	})
	s = urlRe.ReplaceAllStringFunc(s, func(m string) string {
		link, trail := trimURL(m)
		return keep("<"+escapeSlack(link)+">") + trail
	})
	s = escapeSlack(s)
	s = discordHeading.ReplaceAllString(s, "\uE010${1}\uE010")
	s = discordSubtext.ReplaceAllString(s, "\uE011${1}\uE011")
	s = discordList.ReplaceAllString(s, "${1}• ")
	s = discordBoldItal.ReplaceAllString(s, "\uE010\uE011${1}\uE011\uE010")
	s = discordBold.ReplaceAllString(s, "\uE010${1}\uE010")
	s = discordUnderline.ReplaceAllString(s, "$1")
	s = applyRepeated(discordItalicA, s, "$1\uE011$2\uE011$3")
	s = applyRepeated(discordItalicU, s, "$1\uE011$2\uE011$3")
	s = discordStrike.ReplaceAllString(s, "~$1~")
	s = strings.NewReplacer("\uE010", "*", "\uE011", "_").Replace(s)
	for i := len(ents) - 1; i >= 0; i-- {
		s = strings.Replace(s, placeholder(i), ents[i], 1)
	}
	return s
}

// escapeSlack escapes the three characters Slack treats as control.
func escapeSlack(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// EscapeSlack is escapeSlack for other packages.
func EscapeSlack(s string) string { return escapeSlack(s) }

// slackDate renders a Discord timestamp as Slack's <!date>, which, like
// Discord's, shows each reader their own timezone.
func slackDate(tsStr, style string) string {
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return tsStr
	}
	tokens := map[string]string{
		"t": "{time}",
		"T": "{time_secs}",
		"d": "{date_num}",
		"D": "{date_long}",
		"f": "{date_long} {time}",
		"F": "{date_long_pretty} {time}",
		"R": "{ago}",
		"":  "{date_long} {time}",
	}
	return "<!date^" + tsStr + "^" + tokens[style] + "|" + FormatTime(time.Unix(ts, 0)) + ">"
}
