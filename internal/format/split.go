package format

import (
	"regexp"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Platform message limits, counted in UTF-16 code units, which is at least
// as strict as either platform's own count.
const (
	DiscordLimit = 2000
	// SlackLimit is Slack's recommended maximum: longer text "may be split
	// into multiple messages" by Slack itself, which the bridge could not map.
	SlackLimit = 4000
)

// Len is the length the platforms count.
func Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// Split breaks text into parts no longer than limit, preferring paragraph,
// then line, then word boundaries. A code fence cut in two is closed at the
// end of one part and reopened at the start of the next.
func Split(text string, limit int) []string {
	if Len(text) <= limit {
		return []string{text}
	}
	var parts []string
	reopen := ""
	for text != "" {
		budget := limit - Len(reopen)
		if Len(text) <= budget {
			parts = append(parts, reopen+text)
			break
		}
		// Leave room to close a fence we might end inside.
		cut := cutPoint(text, budget-4)
		chunk := text[:cut]
		rest := strings.TrimLeft(text[cut:], " ")
		full := reopen + chunk
		open, lang := openFence(full)
		if open {
			full = strings.TrimRight(full, "\n") + "\n```"
			reopen = "```" + lang + "\n"
			rest = strings.TrimLeft(rest, "\n")
		} else {
			reopen = ""
			rest = strings.TrimLeft(rest, "\n")
		}
		parts = append(parts, strings.TrimRight(full, " \n"))
		text = rest
	}
	return parts
}

// cutPoint returns a byte offset at most budget UTF-16 units into s, at the
// best boundary available.
func cutPoint(s string, budget int) int {
	if budget < 1 {
		budget = 1
	}
	// Find the byte offset of the budget.
	max, units := 0, 0
	for i, r := range s {
		u := utf16.RuneLen(r)
		if units+u > budget {
			break
		}
		units += u
		max = i + utf8.RuneLen(r)
	}
	window := s[:max]
	spans := unbreakable.FindAllStringIndex(s, -1)
	inside := func(i int) bool {
		for _, sp := range spans {
			if i > sp[0] && i < sp[1] {
				return true
			}
		}
		return false
	}
	for _, sep := range []string{"\n\n", "\n", " "} {
		w := window
		for {
			i := strings.LastIndex(w, sep)
			if i <= max/3 {
				break
			}
			if !inside(i) {
				return i + len(sep)
			}
			w = w[:i]
		}
	}
	if max == 0 {
		_, size := utf8.DecodeRuneInString(s)
		return size
	}
	// A hard cut: still avoid breaking a link or mention when possible.
	for _, sp := range spans {
		if max > sp[0] && max < sp[1] && sp[0] > max/3 {
			return sp[0]
		}
	}
	return max
}

// unbreakable matches what must not be split across messages: Slack
// <links|labels> and <@mentions>, and Discord [labels](links).
var unbreakable = regexp.MustCompile(`<[^<>\n]{1,500}>|\[[^\[\]\n]{0,500}\]\([^()\s]+\)`)

// openFence reports whether s ends inside a ``` code block, and the
// language tag that block was opened with.
func openFence(s string) (bool, string) {
	open, lang := false, ""
	for {
		i := strings.Index(s, "```")
		if i < 0 {
			return open, lang
		}
		s = s[i+3:]
		if !open {
			nl := strings.IndexByte(s, '\n')
			if nl >= 0 && isLangTag(s[:nl]) && !strings.Contains(s[:nl], "`") {
				lang = s[:nl]
			} else {
				lang = ""
			}
		}
		open = !open
	}
}
