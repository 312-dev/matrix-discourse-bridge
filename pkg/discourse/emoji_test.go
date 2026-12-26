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

import "testing"

func TestEmoji(t *testing.T) {
	for name, char := range map[string]string{
		"heart": "❤️", "+1": "👍️", "thumbsup": "👍️", "+1:t3": "👍🏼", ":tada:": "🎉",
	} {
		got, ok := EmojiChar(name)
		want, _ := EmojiName(char)
		back, _ := EmojiName(got)
		if !ok || back != want {
			t.Errorf("%s: got %q (%s), want %q (%s)", name, got, back, char, want)
		}
	}
	if name, _ := EmojiName("👍🏼"); name != "+1:t3" {
		t.Errorf("toned thumb is %q", name)
	}
	if name, _ := EmojiName("❤"); name != "heart" {
		t.Errorf("a bare heart is %q", name)
	}
	if _, ok := EmojiChar("our_own_logo"); ok {
		t.Error("a forum's own emoji has no character")
	}
}

func TestLimitsFor(t *testing.T) {
	for version, want := range map[string]Limits{
		"2026.11.0-latest.2": DefaultLimits, "2027.1.0-latest": DefaultLimits, "2026.9.0": DefaultLimits,
		"2026.7.0": OldLimits, "3.5.0": OldLimits, "": OldLimits,
	} {
		if got := LimitsFor(version); got != want {
			t.Errorf("%q: %v", version, got)
		}
	}
}
