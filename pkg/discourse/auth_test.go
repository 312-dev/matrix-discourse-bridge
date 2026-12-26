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
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestFinish(t *testing.T) {
	auth, err := NewAuthorization(NewClient(NewHTTPClient(false), "https://forum.example", "", nil), "client", "Matrix")
	if err != nil {
		t.Fatal(err)
	}
	seal := func(nonce string, oaep bool) string {
		plain, _ := json.Marshal(map[string]any{"key": "the key", "nonce": nonce, "push": false, "api": 4})
		var sealed []byte
		if oaep {
			sealed, err = rsa.EncryptOAEP(sha1.New(), rand.Reader, &auth.private.PublicKey, plain, nil)
		} else {
			sealed, err = rsa.EncryptPKCS1v15(rand.Reader, &auth.private.PublicKey, plain)
		}
		if err != nil {
			t.Fatal(err)
		}
		text := base64.StdEncoding.EncodeToString(sealed)
		var lines []string
		for len(text) > 60 {
			lines, text = append(lines, text[:60]), text[60:]
		}
		return strings.Join(append(lines, text), "\n") + "\n"
	}
	for _, oaep := range []bool{true, false} {
		code := seal(auth.nonce, oaep)
		for _, pasted := range []string{code, strings.ReplaceAll(code, "\n", " "), " " + strings.ReplaceAll(code, "\n", "")} {
			if key, err := auth.Finish(pasted); err != nil || key != "the key" {
				t.Errorf("oaep %v: %q, %v", oaep, key, err)
			}
		}
	}
	for name, code := range map[string]string{
		"another sign-in's": seal("other", true), "not a code": "hello there", "empty": "", "cut off": seal(auth.nonce, true)[:80],
	} {
		if _, err := auth.Finish(code); !errors.Is(err, ErrBadPayload) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
