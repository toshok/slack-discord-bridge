// Command genemoji turns iamcal/emoji-data's emoji.json (the table Slack's
// shortcodes come from) into the compact TSV embedded by internal/format.
//
//	curl -sSLo /tmp/emoji.json https://raw.githubusercontent.com/iamcal/emoji-data/master/emoji.json
//	go run ./tools/genemoji /tmp/emoji.json > internal/format/emoji.tsv
//
// Each output line is "shortname<TAB>emoji<TAB>canonical", where canonical is
// "1" for the name Slack itself uses for that emoji (iamcal's short_name) and
// "0" for aliases. Skin-tone variants are emitted as
// "shortname::skin-tone-N", which is how Slack names them in reactions and text.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
)

type entry struct {
	Unified        string                              `json:"unified"`
	ShortName      string                              `json:"short_name"`
	ShortNames     []string                            `json:"short_names"`
	SkinVariations map[string]struct{ Unified string } `json:"skin_variations"`
}

var skinTones = map[string]int{"1F3FB": 2, "1F3FC": 3, "1F3FD": 4, "1F3FE": 5, "1F3FF": 6}

func decode(hex string) string {
	var b strings.Builder
	for _, cp := range strings.Split(hex, "-") {
		n, err := strconv.ParseUint(cp, 16, 32)
		if err != nil {
			panic(err)
		}
		b.WriteRune(rune(n))
	}
	return b.String()
}

func main() {
	raw, err := os.ReadFile(os.Args[1])
	if err != nil {
		panic(err)
	}
	var entries []entry
	if err := json.Unmarshal(raw, &entries); err != nil {
		panic(err)
	}
	var lines []string
	for _, e := range entries {
		for _, name := range e.ShortNames {
			canon := "0"
			if name == e.ShortName {
				canon = "1"
			}
			lines = append(lines, name+"\t"+decode(e.Unified)+"\t"+canon)
			for key, v := range e.SkinVariations {
				tone, ok := skinTones[key]
				if !ok {
					continue // multi-person mixed tones; Slack has no shortcode for these
				}
				lines = append(lines, fmt.Sprintf("%s::skin-tone-%d\t%s\t%s", name, tone, decode(v.Unified), canon))
			}
		}
	}
	sort.Strings(lines)
	fmt.Println(strings.Join(lines, "\n"))
}
