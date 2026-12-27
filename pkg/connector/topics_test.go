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

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"

	"github.com/312-dev/matrix-discourse-bridge/pkg/discourse"
)

func TestIsMuted(t *testing.T) {
	var site discourse.Site
	err := json.Unmarshal([]byte(`{"categories": [
		{"id": 1, "notification_level": 1}, {"id": 2, "notification_level": 0},
		{"id": 3}, {"id": 4, "notification_level": 0}]}`), &site)
	if err != nil {
		t.Fatal(err)
	}
	c := &DiscourseClient{
		UserLogin: &bridgev2.UserLogin{UserLogin: &database.UserLogin{
			Metadata: &UserLoginMetadata{AllCategories: []int64{4}, AddedTopics: []int64{77}},
		}},
		categories: map[int64]*discourse.Category{},
	}
	for _, category := range site.Categories {
		c.categories[category.ID] = category
	}
	for name, tc := range map[string]struct {
		topic string
		via   bool
		muted bool
	}{
		"ordinary category":   {`{"id": 5, "category_id": 1, "notification_level": 1}`, false, false},
		"muted category":      {`{"id": 5, "category_id": 2, "notification_level": 1}`, false, true},
		"without its level":   {`{"id": 5, "category_id": 2}`, false, true},
		"tracked topic":       {`{"id": 5, "category_id": 2, "notification_level": 2}`, false, false},
		"watched topic":       {`{"id": 5, "category_id": 2, "notification_level": 3}`, false, false},
		"added by link":       {`{"id": 77, "category_id": 2, "notification_level": 1}`, false, false},
		"category unsaid":     {`{"id": 5, "category_id": 3, "notification_level": 1}`, false, false},
		"category unknown":    {`{"id": 5, "category_id": 9, "notification_level": 1}`, false, false},
		"all of the category": {`{"id": 5, "category_id": 4, "notification_level": 1}`, false, false},
		"found by category":   {`{"id": 5, "category_id": 2, "notification_level": 1}`, true, false},
		"a personal message":  {`{"id": 5, "archetype": "private_message", "notification_level": 1}`, false, false},
		"message in no list":  {`{"id": 5, "archetype": "private_message", "category_id": 2}`, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			var topic discourse.TopicSummary
			if err := json.Unmarshal([]byte(tc.topic), &topic); err != nil {
				t.Fatal(err)
			}
			if got := c.isMuted(&foundTopic{TopicSummary: &topic, viaCategory: tc.via}); got != tc.muted {
				t.Errorf("muted: %t, want %t", got, tc.muted)
			}
		})
	}
}
