package format

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// Snippet returns the first non-empty line of s, cut at a word boundary to
// at most n characters, with an ellipsis when it was cut. It never cuts
// inside a <...> entity.
func Snippet(s string, n int) string {
	line := ""
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			line = strings.TrimSpace(l)
			break
		}
	}
	cut := line != strings.TrimSpace(s)
	if utf8.RuneCountInString(line) <= n {
		if cut {
			return line + " …"
		}
		return line
	}
	// Byte offset of rune n.
	end := 0
	for i := range line {
		if utf8.RuneCountInString(line[:i]) >= n {
			end = i
			break
		}
	}
	head := line[:end]
	if i := strings.LastIndexByte(head, ' '); i > len(head)/2 {
		head = head[:i]
	}
	// Do not leave a half entity behind.
	if open := strings.LastIndexByte(head, '<'); open > strings.LastIndexByte(head, '>') {
		head = strings.TrimSpace(head[:open])
	}
	return strings.TrimRight(head, " ,.;:") + "…"
}

var (
	plainMarkers = regexp.MustCompile("\\*\\*|__|~~|\\|\\||`+")
	plainLead    = regexp.MustCompile(`(?m)^(?:>>> |> |#{1,3} |-# )`)
	plainEscape  = regexp.MustCompile(`\\([\\*_~` + "`" + `|>#\-\[\]()<:])`)
	plainMasked  = regexp.MustCompile(`\[([^\]\n]+)\]\(<?https?://[^)\s]+>?\)`)
)

// PlainDiscord strips Discord markdown for places that show plain text,
// such as thread names.
func PlainDiscord(s string) string {
	s = plainMasked.ReplaceAllString(s, "$1")
	s = plainLead.ReplaceAllString(s, "")
	s = plainMarkers.ReplaceAllString(s, "")
	s = plainEscape.ReplaceAllString(s, "$1")
	return strings.TrimSpace(s)
}
