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
	"encoding/json"
	"testing"
	"time"
)

func TestResolve(t *testing.T) {
	client := NewClient(NewHTTPClient(false), "https://forum.example:8443/sub", "", nil)
	for address, want := range map[string]string{
		"/uploads/a.png":                     "https://forum.example:8443/uploads/a.png",
		"//cdn.example/a.png":                "https://cdn.example/a.png",
		"http://forum.example/uploads/a.png": "https://forum.example:8443/uploads/a.png",
		"http://other.example:81/a.png":      "http://other.example:81/a.png",
	} {
		got, err := client.Resolve(address)
		if err != nil || got != want {
			t.Errorf("Resolve(%q) = %q, %v, want %q", address, got, err, want)
		}
	}
	if _, err := client.Resolve("javascript:alert(1)"); err == nil {
		t.Error("accepted a script address")
	}
}

func TestTime(t *testing.T) {
	want := time.Date(2026, 1, 31, 12, 0, 5, 0, time.UTC)
	for _, text := range []string{`"2026-01-31T12:00:05.000Z"`, `"2026-01-31 12:00:05 UTC"`} {
		var got Time
		if err := json.Unmarshal([]byte(text), &got); err != nil || !got.Equal(want) {
			t.Errorf("%s = %v, %v", text, got, err)
		}
	}
	var got Time
	if json.Unmarshal([]byte(`"yesterday"`), &got) == nil {
		t.Error("accepted a time that is none")
	}
}
