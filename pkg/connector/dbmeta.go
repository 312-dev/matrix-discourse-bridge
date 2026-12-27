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
	"crypto/sha256"
	"encoding/hex"
	"slices"

	"maunium.net/go/mautrix/bridgev2/database"
)

// UserLoginMetadata holds the person's key to the forum. It is stored nowhere
// else, so the bridge's database has to be protected accordingly.
type UserLoginMetadata struct {
	BaseURL    string `json:"base_url"`
	Key        string `json:"key"`
	ClientID   string `json:"client_id"`
	ForumTitle string `json:"forum_title"`
	IconURL    string `json:"icon_url,omitempty"`
	Username   string `json:"username"`

	// AllCategories are the categories of which every topic is followed.
	AllCategories []int64 `json:"all_categories,omitempty"`
	// HiddenTopics are those whose room the person deleted.
	HiddenTopics []int64 `json:"hidden_topics,omitempty"`
	// AddedTopics are those the person added by link. They stay when their
	// category is muted.
	AddedTopics []int64 `json:"added_topics,omitempty"`

	// Positions is the last live update seen on each channel, and Usage the
	// number of requests made per hour.
	Positions map[string]int64 `json:"positions,omitempty"`
	Usage     map[int64]int    `json:"usage,omitempty"`
}

var _ database.MetaMerger = (*UserLoginMetadata)(nil)

// CopyFrom applies a new sign-in and keeps the person's choices.
func (m *UserLoginMetadata) CopyFrom(other any) {
	from, ok := other.(*UserLoginMetadata)
	if !ok || from == m {
		return
	}
	m.BaseURL, m.Key, m.ClientID = from.BaseURL, from.Key, from.ClientID
	m.ForumTitle, m.IconURL, m.Username = from.ForumTitle, from.IconURL, from.Username
}

type GhostMetadata struct {
	Username string `json:"username,omitempty"`
}

// Draft is what a new topic or message needs once its first post is written.
type Draft struct {
	Title      string   `json:"title,omitempty"`
	CategoryID int64    `json:"category_id,omitempty"`
	Recipients []string `json:"recipients,omitempty"`
}

type PortalMetadata struct {
	URL string `json:"url,omitempty"`
	// Private marks a personal message.
	Private    bool  `json:"private,omitempty"`
	CategoryID int64 `json:"category_id,omitempty"`
	// CheckedPost is the highest post number the bridge has looked at. It can
	// be above the newest message, as deleted posts count too.
	CheckedPost int `json:"checked_post,omitempty"`
	// ViaCategory marks a topic that is only here because its whole category
	// is followed.
	ViaCategory bool `json:"via_category,omitempty"`
	ReadOnly    bool `json:"read_only,omitempty"`

	Threading bool `json:"threading,omitempty"`

	Draft *Draft `json:"draft,omitempty"`
}

type MessageMetadata struct {
	PostID   int64 `json:"post_id,omitempty"`
	ThreadID int64 `json:"thread_id,omitempty"`
	// CookedHash and RawHash tell a real edit from a post that was only
	// rendered again, which happens whenever a link preview is ready.
	CookedHash string `json:"cooked_hash,omitempty"`
	RawHash    string `json:"raw_hash,omitempty"`
	// UploadIDs and UploadMarkup are the files sent with a message. An edit
	// has to repeat them or the forum drops them.
	UploadIDs    []int64 `json:"upload_ids,omitempty"`
	UploadMarkup string  `json:"upload_markup,omitempty"`
	// Poll is set on the part that holds a poll.
	Poll *PollMetadata `json:"poll,omitempty"`
}

type PollMetadata struct {
	Name string `json:"name"`
	// Options maps the answer IDs of a poll made on Matrix to the forum's.
	Options map[string]string `json:"options,omitempty"`
}

func (m *MessageMetadata) CopyFrom(other any) {
	from, ok := other.(*MessageMetadata)
	if !ok || from == m {
		return
	}
	keep := *m
	*m = *from
	if m.UploadIDs == nil {
		m.UploadIDs, m.UploadMarkup = slices.Clone(keep.UploadIDs), keep.UploadMarkup
	}
	if m.ThreadID == 0 {
		m.ThreadID = keep.ThreadID
	}
	if m.Poll != nil && m.Poll.Options == nil && keep.Poll != nil {
		m.Poll.Options = keep.Poll.Options
	}
}

func hashText(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:8])
}
