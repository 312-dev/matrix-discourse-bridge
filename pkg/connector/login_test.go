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


package connector

import (
	"errors"
	"testing"

	"github.com/312-dev/matrix-discourse-bridge/pkg/discourse"
)

func TestAskAgain(t *testing.T) {
	fl := &forumLogin{}
	if text := fl.askAddress().Instructions.Text; text != "" {
		t.Errorf("the first question has instructions: %q", text)
	}
	step, err := askAgain(fl.askAddress(), describeLoginError(discourse.ErrNotDiscourse))
	want := "There is no Discourse forum at that address. Check the spelling and try again."
	if err != nil || step.Instructions.Text != want || step.StepID != stepAddress {
		t.Errorf("after a wrong address: %+v, %v", step, err)
	}
	other := errors.New("database is gone")
	if _, err = askAgain(fl.askAddress(), other); !errors.Is(err, other) {
		t.Errorf("an error that is not the person's: %v", err)
	}
}
