// matrix-discourse-bridge - A Matrix-Discourse puppeting bridge.
// Copyright (C) 2026 Grayson Adams
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package discourse

import (
	_ "embed"
	"encoding/json"
	"strings"
	"sync"

	"go.mau.fi/util/variationselector"
)

// emoji.json is Discourse's own list of emoji names, from the MIT-licensed
// discourse-emojis gem 1.0.48.
//
//go:embed emoji.json
var emojiJSON []byte

type emojiTable struct {
	byName    map[string]string
	byUnicode map[string]string
	tonable   map[string]bool
}

var emojis = sync.OnceValue(func() *emojiTable {
	var raw struct {
		Names   map[string]string   `json:"names"`
		Aliases map[string][]string `json:"aliases"`
		Tonable []string            `json:"tonable"`
	}
	if err := json.Unmarshal(emojiJSON, &raw); err != nil {
		panic(err)
	}
	t := &emojiTable{byName: map[string]string{}, byUnicode: map[string]string{}, tonable: map[string]bool{}}
	for name, char := range raw.Names {
		char = variationselector.Remove(char)
		t.byName[name] = char
		t.byUnicode[char] = name
	}
	for name, aliases := range raw.Aliases {
		for _, alias := range aliases {
			if _, taken := t.byName[alias]; !taken && t.byName[name] != "" {
				t.byName[alias] = t.byName[name]
			}
		}
	}
	for _, name := range raw.Tonable {
		t.tonable[name] = true
	}
	return t
})

const firstTone = '\U0001F3FB'

// EmojiChar returns the character for a name such as "heart" or "+1:t3". Emoji
// a forum added itself have none.
func EmojiChar(name string) (string, bool) {
	name = strings.Trim(name, ":")
	base, tone, _ := strings.Cut(name, ":t")
	char, ok := emojis().byName[base]
	if !ok {
		return "", false
	}
	if len(tone) == 1 && tone[0] >= '2' && tone[0] <= '6' {
		runes := []rune(char)
		char = string(runes[0]) + string(firstTone+rune(tone[0]-'2')) + string(runes[1:])
	}
	return variationselector.FullyQualify(char), true
}

// EmojiName is the reverse of EmojiChar.
func EmojiName(char string) (string, bool) {
	char = variationselector.Remove(strings.TrimSpace(char))
	if name, ok := emojis().byUnicode[char]; ok {
		return name, true
	}
	tone := ""
	plain := strings.Map(func(r rune) rune {
		if r >= firstTone && r <= firstTone+4 {
			tone = ":t" + string('2'+r-firstTone)
			return -1
		}
		return r
	}, char)
	name, ok := emojis().byUnicode[plain]
	if !ok || !emojis().tonable[name] {
		return "", false
	}
	return name + tone, true
}
