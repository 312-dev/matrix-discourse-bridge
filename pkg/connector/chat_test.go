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
	"encoding/json"
	"testing"

	"github.com/312-dev/matrix-discourse-bridge/pkg/discourse"
)

func TestChatPositions(t *testing.T) {
	for name, tc := range map[string]struct {
		meta              string
		chat, newMessages int64
	}{
		"in use":       {`{"message_bus_last_ids": {"channel_message_bus_last_id": 37, "new_messages": 15}}`, 37, 15},
		"just started": {`{"message_bus_last_ids": {"channel_message_bus_last_id": 0, "new_messages": 0}}`, 0, 0},
		"unsaid":       {`{}`, -1, -1},
	} {
		t.Run(name, func(t *testing.T) {
			var channel discourse.ChatChannel
			if err := json.Unmarshal([]byte(`{"id": 3, "meta": `+tc.meta+`}`), &channel); err != nil {
				t.Fatal(err)
			}
			c := &DiscourseClient{channels: map[int64]*discourse.ChatChannel{}, Bus: discourse.NewBus(nil, "", nil)}
			c.addChannel(&channel)
			positions := c.Bus.Positions()
			if got := positions["/chat/3"]; got != tc.chat {
				t.Errorf("chat from %d, want %d", got, tc.chat)
			}
			if got := positions["/chat/3/new-messages"]; got != tc.newMessages {
				t.Errorf("new messages from %d, want %d", got, tc.newMessages)
			}
		})
	}
}
