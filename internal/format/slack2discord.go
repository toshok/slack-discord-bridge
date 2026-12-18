// Package format translates message markup between Slack mrkdwn (and Slack
// rich_text blocks) and Discord markdown, and splits long messages.
package format

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ToDiscord resolves Slack entities while rendering a message for Discord.
type ToDiscord interface {
	// SlackUser renders a mention of a Slack user. When the mention should
	// notify someone on Discord, ping is that Discord user's ID.
	SlackUser(slackID, label string) (text, ping string)
	// SlackChannel renders a Slack channel mention.
	SlackChannel(id, label string) string
	// SlackUsergroup renders a Slack user group mention.
	SlackUsergroup(id, label string) string
	// DiscordMemberByName finds the one Discord member whose nickname, display
	// name or username equals name, ignoring case.
	DiscordMemberByName(name string) (id string, ok bool)
	// DiscordEmoji finds a custom emoji of that name in the Discord server,
	// rendered as "<:name:id>".
	DiscordEmoji(name string) (string, bool)
}

// DiscordText is a message rendered for Discord.
type DiscordText struct {
	Text string
	// Pings are the Discord user IDs the message may notify. Every other
	// mention, including @everyone and roles, is suppressed.
	Pings []string
}

func (d *DiscordText) addPing(id string) {
	for _, p := range d.Pings {
		if p == id {
			return
		}
	}
	d.Pings = append(d.Pings, id)
}

// SlackToDiscord renders a Slack message for Discord, preferring its
// rich_text blocks and falling back to the mrkdwn text.
func SlackToDiscord(text string, blocksJSON []byte, r ToDiscord) DiscordText {
	if out, ok := richTextToDiscord(blocksJSON, r); ok {
		return out
	}
	return MrkdwnToDiscord(text, r)
}

// --- rich_text blocks ---

type rtBlock struct {
	Type     string      `json:"type"`
	Elements []rtElement `json:"elements"`
}

type rtElement struct {
	Type     string      `json:"type"`
	Elements []rtElement `json:"elements"`
	// list
	Style  json.RawMessage `json:"style"`
	Indent int             `json:"indent"`
	Offset int             `json:"offset"`
	// leaf
	Text        string `json:"text"`
	URL         string `json:"url"`
	UserID      string `json:"user_id"`
	ChannelID   string `json:"channel_id"`
	UsergroupID string `json:"usergroup_id"`
	Name        string `json:"name"`
	Unicode     string `json:"unicode"`
	SkinTone    int    `json:"skin_tone"`
	Range       string `json:"range"`
	Timestamp   int64  `json:"timestamp"`
	Format      string `json:"format"`
	Fallback    string `json:"fallback"`
	Value       string `json:"value"`
}

type rtStyle struct {
	Bold   bool `json:"bold"`
	Italic bool `json:"italic"`
	Strike bool `json:"strike"`
	Code   bool `json:"code"`
}

func (e rtElement) textStyle() rtStyle {
	var s rtStyle
	if len(e.Style) > 0 && e.Style[0] == '{' {
		json.Unmarshal(e.Style, &s)
	}
	return s
}

func (e rtElement) listStyle() string {
	var s string
	if len(e.Style) > 0 && e.Style[0] == '"' {
		json.Unmarshal(e.Style, &s)
	}
	return s
}

func richTextToDiscord(blocksJSON []byte, r ToDiscord) (DiscordText, bool) {
	var out DiscordText
	if len(blocksJSON) == 0 {
		return out, false
	}
	var blocks []rtBlock
	if err := json.Unmarshal(blocksJSON, &blocks); err != nil {
		return out, false
	}
	var b strings.Builder
	found := false
	for _, blk := range blocks {
		if blk.Type != "rich_text" {
			continue
		}
		found = true
		for _, el := range blk.Elements {
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteString("\n")
			}
			renderRTBlockElement(&b, el, r, &out)
		}
	}
	if !found {
		return out, false
	}
	out.Text = strings.TrimRight(b.String(), "\n")
	return out, true
}

func renderRTBlockElement(b *strings.Builder, el rtElement, r ToDiscord, out *DiscordText) {
	switch el.Type {
	case "rich_text_section":
		b.WriteString(renderRTInline(el.Elements, r, out, true))
	case "rich_text_list":
		ordered := el.listStyle() == "ordered"
		indent := strings.Repeat("  ", el.Indent)
		for i, item := range el.Elements {
			marker := "- "
			if ordered {
				marker = strconv.Itoa(el.Offset+i+1) + ". "
			}
			line := renderRTInline(item.Elements, r, out, true)
			b.WriteString(indent + marker + strings.ReplaceAll(strings.TrimRight(line, "\n"), "\n", "\n"+indent+"  ") + "\n")
		}
	case "rich_text_quote":
		body := strings.TrimRight(renderRTInline(el.Elements, r, out, true), "\n")
		for _, line := range strings.Split(body, "\n") {
			b.WriteString("> " + line + "\n")
		}
	case "rich_text_preformatted":
		var raw strings.Builder
		for _, leaf := range el.Elements {
			switch leaf.Type {
			case "link":
				if leaf.Text != "" {
					raw.WriteString(leaf.Text)
				} else {
					raw.WriteString(leaf.URL)
				}
			default:
				raw.WriteString(leaf.Text)
			}
		}
		code := strings.TrimRight(raw.String(), "\n")
		b.WriteString("```\n" + strings.ReplaceAll(code, "```", "``\u200b`") + "\n```\n")
	default:
		// Unknown container: keep any text it has.
		b.WriteString(renderRTInline(el.Elements, r, out, true))
	}
}

func renderRTInline(els []rtElement, r ToDiscord, out *DiscordText, matchNames bool) string {
	var b strings.Builder
	// Merge adjacent text elements with identical style so "**a****b**" never happens.
	var merged []rtElement
	for _, el := range els {
		if n := len(merged); n > 0 && el.Type == "text" && merged[n-1].Type == "text" && el.textStyle() == merged[n-1].textStyle() {
			merged[n-1].Text += el.Text
			continue
		}
		merged = append(merged, el)
	}
	for _, el := range merged {
		st := el.textStyle()
		switch el.Type {
		case "text":
			if st.Code {
				b.WriteString(wrapStyled(inlineCode(el.Text), st, true))
				continue
			}
			text := escapeDiscord(el.Text)
			if matchNames {
				text = matchAtNames(text, r, out)
			}
			b.WriteString(wrapStyled(text, st, false))
		case "link":
			label := el.Text
			var s string
			if label == "" || label == el.URL {
				s = el.URL
			} else {
				s = "[" + escapeLinkLabel(label) + "](" + el.URL + ")"
			}
			b.WriteString(wrapStyled(s, st, false))
		case "user":
			text, ping := r.SlackUser(el.UserID, "")
			if ping != "" {
				out.addPing(ping)
			}
			b.WriteString(text)
		case "channel":
			b.WriteString(r.SlackChannel(el.ChannelID, ""))
		case "usergroup":
			b.WriteString(r.SlackUsergroup(el.UsergroupID, ""))
		case "broadcast":
			b.WriteString("@" + el.Range)
		case "emoji":
			b.WriteString(renderSlackEmoji(el, r))
		case "date":
			b.WriteString(discordTimestamp(el.Timestamp, el.Format))
		case "color":
			b.WriteString(el.Value)
		case "team":
			b.WriteString("@team")
		default:
			if el.Text != "" {
				b.WriteString(escapeDiscord(el.Text))
			} else if el.Fallback != "" {
				b.WriteString(escapeDiscord(el.Fallback))
			}
		}
	}
	return b.String()
}

var skinToneNames = map[int]string{2: "skin-tone-2", 3: "skin-tone-3", 4: "skin-tone-4", 5: "skin-tone-5", 6: "skin-tone-6"}

func renderSlackEmoji(el rtElement, r ToDiscord) string {
	if el.Unicode != "" {
		if e, ok := EmojiFromHex(el.Unicode); ok {
			return e
		}
	}
	name := el.Name
	if t, ok := skinToneNames[el.SkinTone]; ok {
		name += "::" + t
	}
	return emojiForDiscord(name, r)
}

func emojiForDiscord(name string, r ToDiscord) string {
	if e, ok := ShortcodeToEmoji(name); ok {
		return e
	}
	if e, ok := r.DiscordEmoji(name); ok {
		return e
	}
	return ":" + name + ":"
}

// wrapStyled applies Discord markers, hoisting surrounding whitespace outside
// them: Discord does not close "*x *".
func wrapStyled(s string, st rtStyle, alreadyCode bool) string {
	if s == "" || (!st.Bold && !st.Italic && !st.Strike) {
		return s
	}
	core := strings.TrimSpace(s)
	if core == "" {
		return s
	}
	lead := s[:strings.Index(s, core)]
	trail := s[len(lead)+len(core):]
	open, close := "", ""
	if st.Strike {
		open, close = "~~"+open, close+"~~"
	}
	if st.Bold {
		open, close = open+"**", "**"+close
	}
	if st.Italic {
		open, close = open+"*", "*"+close
	}
	return lead + open + core + close + trail
}

func inlineCode(s string) string {
	if !strings.Contains(s, "`") {
		return "`" + s + "`"
	}
	return "`` " + s + " ``"
}

var discordSpecial = regexp.MustCompile("[\\\\*_~`|]|^[>#]|^-#|(?m:^[>#])|(?m:^-#)")
var urlRe = regexp.MustCompile(`https?://[^\s<>]+`)

// escapeDiscord escapes text that Discord would otherwise read as markdown,
// leaving URLs intact so they still auto-link.
func escapeDiscord(s string) string {
	locs := urlRe.FindAllStringIndex(s, -1)
	var b strings.Builder
	prev := 0
	for _, loc := range locs {
		b.WriteString(escapeDiscordPlain(s[prev:loc[0]]))
		b.WriteString(s[loc[0]:loc[1]])
		prev = loc[1]
	}
	b.WriteString(escapeDiscordPlain(s[prev:]))
	return b.String()
}

func escapeDiscordPlain(s string) string {
	return discordSpecial.ReplaceAllStringFunc(s, func(m string) string { return `\` + m })
}

func escapeLinkLabel(s string) string {
	return strings.NewReplacer("[", `\[`, "]", `\]`).Replace(s)
}

var atNameRe = regexp.MustCompile(`(^|[\s(])@([\p{L}\p{N}][\p{L}\p{N}._\-]*)`)

// matchAtNames turns literal "@name" text that matches exactly one Discord
// member into a real mention. Slack's autocomplete cannot offer Discord
// users, so this is how Slack people address them.
func matchAtNames(s string, r ToDiscord, out *DiscordText) string {
	return atNameRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := atNameRe.FindStringSubmatch(m)
		name := strings.ReplaceAll(sub[2], `\_`, "_")
		name = strings.TrimRight(name, ".-")
		id, ok := r.DiscordMemberByName(name)
		if !ok {
			return m
		}
		out.addPing(id)
		rest := strings.TrimPrefix(sub[2], strings.ReplaceAll(name, "_", `\_`))
		return sub[1] + "<@" + id + ">" + rest
	})
}

// discordTimestamp renders a time so each Discord reader sees it in their
// own timezone, as Slack's <!date> does.
func discordTimestamp(ts int64, slackFormat string) string {
	style := "f"
	switch {
	case slackFormat == "{time}":
		style = "t"
	case slackFormat == "{time_secs}":
		style = "T"
	case slackFormat == "{ago}":
		style = "R"
	case strings.Contains(slackFormat, "{time"):
		style = "f"
	case strings.Contains(slackFormat, "{date_num}") || strings.Contains(slackFormat, "{date_short}"):
		style = "d"
	case strings.Contains(slackFormat, "{date"):
		style = "D"
	}
	return fmt.Sprintf("<t:%d:%s>", ts, style)
}

// --- mrkdwn text fallback ---

var (
	slackEntity = regexp.MustCompile(`<([^<>\n]+)>`)
	slackBold   = regexp.MustCompile(`(^|[\s(\[{"'>~_\x{E012}])\*([^*\n]*[^*\s\n])\*($|[\s.,!?;:)\]}"'<~_\x{E012}])`)
	slackStrike = regexp.MustCompile(`(^|[\s(\[{"'>*_])~([^~\n]*[^~\s\n])~($|[\s.,!?;:)\]}"'<*_])`)
	slackEmoji  = regexp.MustCompile(`:([a-z0-9_+\-']+(?:::skin-tone-[2-6])?):`)
	slackQuote  = regexp.MustCompile(`(?m)(^)> ?`)
)

// MrkdwnToDiscord renders Slack mrkdwn text for Discord.
func MrkdwnToDiscord(text string, r ToDiscord) DiscordText {
	var out DiscordText
	var b strings.Builder
	for _, seg := range splitCode(text) {
		if seg.code {
			b.WriteString(unescapeSlack(seg.text))
			continue
		}
		b.WriteString(mrkdwnPlainToDiscord(seg.text, r, &out))
	}
	out.Text = b.String()
	return out
}

func mrkdwnPlainToDiscord(s string, r ToDiscord, out *DiscordText) string {
	// Pull out <...> entities first so their contents are not restyled.
	var ents []string
	s = slackEntity.ReplaceAllStringFunc(s, func(m string) string {
		ents = append(ents, renderSlackEntity(m[1:len(m)-1], r, out))
		return placeholder(len(ents) - 1)
	})
	s = unescapeSlack(s)
	// Slack's "&gt;" quote marker means the same as Discord's "> ".
	s = slackQuote.ReplaceAllString(s, "$1\uE004")
	// Protect bare URLs before escaping.
	var urls []string
	s = urlRe.ReplaceAllStringFunc(s, func(m string) string {
		urls = append(urls, m)
		return urlPlaceholder(len(urls) - 1)
	})
	s = escapeDiscordPlain(s)
	// Undo escaping of the markers we are about to translate.
	s = strings.NewReplacer(`\*`, "*", `\_`, "_", `\~`, "~").Replace(s)
	s = applyRepeated(slackStrike, s, "${1}\uE012${2}\uE012${3}")
	s = applyRepeated(slackBold, s, "${1}\uE010${2}\uE010${3}")
	// Any '*' or '~' left is literal in Slack but would be markup in Discord.
	// '_' needs no escape: both platforms ignore it inside words.
	s = strings.NewReplacer("*", `\*`, "~", `\~`).Replace(s)
	s = strings.NewReplacer("\uE010", "**", "\uE012", "~~").Replace(s)
	s = slackEmoji.ReplaceAllStringFunc(s, func(m string) string { return emojiForDiscord(m[1:len(m)-1], r) })
	s = matchAtNames(s, r, out)
	s = strings.ReplaceAll(s, "\uE004", "> ")
	for i, u := range urls {
		s = strings.Replace(s, urlPlaceholder(i), u, 1)
	}
	for i, e := range ents {
		s = strings.Replace(s, placeholder(i), e, 1)
	}
	return s
}

// applyRepeated runs a boundary-sensitive regexp until it stops matching,
// because adjacent matches share their boundary character.
func applyRepeated(re *regexp.Regexp, s, repl string) string {
	for i := 0; i < 8; i++ {
		next := re.ReplaceAllString(s, repl)
		if next == s {
			break
		}
		s = next
	}
	return s
}

func renderSlackEntity(inner string, r ToDiscord, out *DiscordText) string {
	target, label, _ := strings.Cut(inner, "|")
	switch {
	case strings.HasPrefix(target, "@U") || strings.HasPrefix(target, "@W") || strings.HasPrefix(target, "@B"):
		text, ping := r.SlackUser(target[1:], label)
		if ping != "" {
			out.addPing(ping)
		}
		return text
	case strings.HasPrefix(target, "#C") || strings.HasPrefix(target, "#G"):
		return r.SlackChannel(target[1:], label)
	case strings.HasPrefix(target, "!subteam^"):
		return r.SlackUsergroup(strings.TrimPrefix(target, "!subteam^"), label)
	case target == "!here" || target == "!channel" || target == "!everyone":
		return "@" + target[1:]
	case strings.HasPrefix(target, "!date^"):
		f := strings.Split(target, "^")
		ts, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil {
			return unescapeSlack(label)
		}
		format := ""
		if len(f) > 2 {
			format = f[2]
		}
		return discordTimestamp(ts, format)
	case strings.HasPrefix(target, "!"):
		if label != "" {
			return escapeDiscordPlain(unescapeSlack(label))
		}
		return ""
	default:
		url := unescapeSlack(target)
		if strings.HasPrefix(url, "mailto:") && label != "" {
			return escapeDiscordPlain(unescapeSlack(label))
		}
		if label == "" || unescapeSlack(label) == url || unescapeSlack(label) == strings.TrimPrefix(strings.TrimPrefix(url, "https://"), "http://") {
			return url
		}
		return "[" + escapeLinkLabel(unescapeSlack(label)) + "](" + url + ")"
	}
}

func unescapeSlack(s string) string {
	return strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&").Replace(s)
}

// Placeholders use Unicode private-use characters that never appear in chat.
func placeholder(i int) string    { return "\uE000" + strconv.Itoa(i) + "\uE001" }
func urlPlaceholder(i int) string { return "\uE002" + strconv.Itoa(i) + "\uE003" }

// --- code segmentation, shared by both directions ---

type segment struct {
	text string
	code bool
}

// splitCode separates fenced and inline code from prose. Code segments keep
// their backticks.
func splitCode(s string) []segment {
	var segs []segment
	for len(s) > 0 {
		i := strings.IndexByte(s, '`')
		if i < 0 {
			segs = append(segs, segment{text: s})
			break
		}
		if i > 0 {
			segs = append(segs, segment{text: s[:i]})
			s = s[i:]
		}
		if strings.HasPrefix(s, "```") {
			if end := strings.Index(s[3:], "```"); end >= 0 {
				segs = append(segs, segment{text: s[:end+6], code: true})
				s = s[end+6:]
				continue
			}
			segs = append(segs, segment{text: s[:3]})
			s = s[3:]
			continue
		}
		run := len(s) - len(strings.TrimLeft(s, "`"))
		fence := s[:run]
		if end := strings.Index(s[run:], fence); end > 0 {
			segs = append(segs, segment{text: s[:run+end+run], code: true})
			s = s[run+end+run:]
			continue
		}
		segs = append(segs, segment{text: fence})
		s = s[run:]
	}
	return segs
}

// FormatTime renders a time for plain-text fallbacks.
func FormatTime(t time.Time) string { return t.UTC().Format("Jan 2, 2006 15:04 UTC") }
