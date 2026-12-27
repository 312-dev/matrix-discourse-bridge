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
	"strings"
	"time"
)

type BasicInfo struct {
	Title             string `json:"title"`
	Description       string `json:"description"`
	LogoSmallURL      string `json:"logo_small_url"`
	AppleTouchIconURL string `json:"apple_touch_icon_url"`
	LoginRequired     bool   `json:"login_required"`
}

type User struct {
	ID             int64  `json:"id"`
	Username       string `json:"username"`
	Name           string `json:"name"`
	AvatarTemplate string `json:"avatar_template"`
}

// AvatarURL is the person's picture at the given size, still relative to the forum.
func (u *User) AvatarURL(size string) string {
	return strings.ReplaceAll(u.AvatarTemplate, "{size}", size)
}

type CurrentUser struct {
	User
	Admin                  bool    `json:"admin"`
	Moderator              bool    `json:"moderator"`
	CanSendPrivateMessages bool    `json:"can_send_private_messages"`
	CanCreateTopic         bool    `json:"can_create_topic"`
	HasChatEnabled         bool    `json:"has_chat_enabled"`
	CanChat                bool    `json:"can_chat"`
	CanDirectMessage       bool    `json:"can_direct_message"`
	WatchedCategoryIDs     []int64 `json:"watched_category_ids"`
	TrackedCategoryIDs     []int64 `json:"tracked_category_ids"`
}

type Category struct {
	ID               int64  `json:"id"`
	Name             string `json:"name"`
	Slug             string `json:"slug"`
	Color            string `json:"color"`
	ParentCategoryID int64  `json:"parent_category_id"`
	ReadRestricted   bool   `json:"read_restricted"`
	// Permission is 1 where the person may start topics, 2 where they may only
	// reply and 3 where they may only read. It is absent outside restricted ones.
	Permission *int `json:"permission"`
	// NotificationLevel is the person's own setting. Older forums may leave it out.
	NotificationLevel *int `json:"notification_level"`
	TopicCount        int  `json:"topic_count"`
	Position          int  `json:"position"`
}

// Site is the part of /site.json the bridge needs.
type Site struct {
	Categories []*Category `json:"categories"`
}

// Settings are the forum settings that Discourse sends to every visitor.
type Settings struct {
	ChatEnabled            bool   `json:"chat_enabled"`
	ChatMaxLength          int    `json:"chat_maximum_message_length"`
	ReactionsEnabled       bool   `json:"discourse_reactions_enabled"`
	ReactionForLike        string `json:"discourse_reactions_reaction_for_like"`
	EnabledReactions       string `json:"discourse_reactions_enabled_reactions"`
	AnyReaction            bool   `json:"discourse_reactions_allow_any_emoji"`
	PollEnabled            bool   `json:"poll_enabled"`
	MaxPostLength          int    `json:"max_post_length"`
	MinTitleLength         int    `json:"min_topic_title_length"`
	MaxTitleLength         int    `json:"max_topic_title_length"`
	MinMessageTitleLength  int    `json:"min_personal_message_title_length"`
	AuthorizedExtensions   string `json:"authorized_extensions"`
	MaxAttachmentSizeKB    int64  `json:"max_attachment_size_kb"`
	MaxImageSizeKB         int64  `json:"max_image_size_kb"`
	ThreadingEverywhere    bool   `json:"-"`
	AllowUncategorized     bool   `json:"allow_uncategorized_topics"`
	EnablePersonalMessages bool   `json:"-"`
}

// Notification levels of topics and categories.
const (
	LevelMuted    = 0
	LevelRegular  = 1
	LevelTracking = 2
	LevelWatching = 3
)

const ArchetypeMessage = "private_message"

// TopicSummary is a topic as it appears in lists.
type TopicSummary struct {
	ID                int64     `json:"id"`
	Title             string    `json:"title"`
	Slug              string    `json:"slug"`
	CategoryID        int64     `json:"category_id"`
	Archetype         string    `json:"archetype"`
	HighestPostNumber int       `json:"highest_post_number"`
	LastReadNumber    int       `json:"last_read_post_number"`
	NotificationLevel *int      `json:"notification_level"`
	BumpedAt          time.Time `json:"bumped_at"`
	LastPostedAt      time.Time `json:"last_posted_at"`
}

type topicListResponse struct {
	TopicList struct {
		Topics        []*TopicSummary `json:"topics"`
		MoreTopicsURL string          `json:"more_topics_url"`
	} `json:"topic_list"`
}

type Group struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type Topic struct {
	ID                int64      `json:"id"`
	Title             string     `json:"title"`
	UnicodeTitle      string     `json:"unicode_title"`
	Slug              string     `json:"slug"`
	Archetype         string     `json:"archetype"`
	CategoryID        int64      `json:"category_id"`
	Closed            bool       `json:"closed"`
	Archived          bool       `json:"archived"`
	HighestPostNumber int        `json:"highest_post_number"`
	LastReadNumber    int        `json:"last_read_post_number"`
	PostsCount        int        `json:"posts_count"`
	LastPostedAt      time.Time  `json:"last_posted_at"`
	DeletedAt         *time.Time `json:"deleted_at"`
	MessageBusLastID  int64      `json:"message_bus_last_id"`
	PostStream        PostStream `json:"post_stream"`
	Details           struct {
		NotificationLevel int      `json:"notification_level"`
		CanCreatePost     bool     `json:"can_create_post"`
		CanEdit           bool     `json:"can_edit"`
		AllowedUsers      []*User  `json:"allowed_users"`
		AllowedGroups     []*Group `json:"allowed_groups"`
		Participants      []*User  `json:"participants"`
		CreatedBy         *User    `json:"created_by"`
	} `json:"details"`
}

func (t *Topic) DisplayTitle() string {
	if t.UnicodeTitle != "" {
		return t.UnicodeTitle
	}
	return t.Title
}

type PostStream struct {
	Posts []*Post `json:"posts"`
	// Stream is the id of every visible post, in order.
	Stream []int64 `json:"stream"`
}

// Post types.
const (
	PostRegular     = 1
	PostModerator   = 2
	PostSmallAction = 3
	PostWhisper     = 4
)

const ActionLike = 2

type Post struct {
	ID                int64     `json:"id"`
	TopicID           int64     `json:"topic_id"`
	PostNumber        int       `json:"post_number"`
	PostType          int       `json:"post_type"`
	UserID            int64     `json:"user_id"`
	Username          string    `json:"username"`
	Name              string    `json:"name"`
	AvatarTemplate    string    `json:"avatar_template"`
	Cooked            string    `json:"cooked"`
	Raw               string    `json:"raw"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	Version           int       `json:"version"`
	ReplyToPostNumber int       `json:"reply_to_post_number"`
	Hidden            bool      `json:"hidden"`
	UserDeleted       bool      `json:"user_deleted"`
	ActionCode        string    `json:"action_code"`
	ActionCodeWho     string    `json:"action_code_who"`

	DeletedAt *time.Time `json:"deleted_at"`

	ActionsSummary []struct {
		ID    int  `json:"id"`
		Count int  `json:"count"`
		Acted bool `json:"acted"`
	} `json:"actions_summary"`

	Reactions []struct {
		ID    string `json:"id"`
		Count int    `json:"count"`
	} `json:"reactions"`
	CurrentUserReaction *struct {
		ID string `json:"id"`
	} `json:"current_user_reaction"`

	Polls      []*Poll                    `json:"polls"`
	PollsVotes map[string]json.RawMessage `json:"polls_votes"`

	MentionedUsers []*User `json:"mentioned_users"`
}

func (p *Post) Author() *User {
	return &User{ID: p.UserID, Username: p.Username, Name: p.Name, AvatarTemplate: p.AvatarTemplate}
}

func (p *Post) Likes() (count int, mine bool) {
	for _, a := range p.ActionsSummary {
		if a.ID == ActionLike {
			return a.Count, a.Acted
		}
	}
	return 0, false
}

func (p *Post) HasReactions() bool {
	count, _ := p.Likes()
	return count > 0 || len(p.Reactions) > 0
}

type Poll struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Type    string `json:"type"`
	Status  string `json:"status"`
	Results string `json:"results"`
	Public  bool   `json:"public"`
	Min     int    `json:"min"`
	Max     int    `json:"max"`
	Voters  int    `json:"voters"`
	Options []struct {
		ID    string `json:"id"`
		HTML  string `json:"html"`
		Votes *int   `json:"votes"`
	} `json:"options"`
}

// Votes are the option ids the person has chosen in a poll. Ranked polls
// answer with objects, which are not options to show as chosen.
func (p *Post) Votes(poll string) []string {
	var ids []string
	_ = json.Unmarshal(p.PollsVotes[poll], &ids)
	return ids
}

type Upload struct {
	ID               int64  `json:"id"`
	URL              string `json:"url"`
	ShortURL         string `json:"short_url"`
	OriginalFilename string `json:"original_filename"`
	Filesize         int64  `json:"filesize"`
	Width            int    `json:"width"`
	Height           int    `json:"height"`
	Extension        string `json:"extension"`
}

// Time reads both ways chat writes a time. Live updates may have
// "2026-01-31 12:00:00 UTC" where everything else has ISO 8601.
type Time struct{ time.Time }

func (t *Time) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil || text == "" {
		return err
	}
	parsed, err := time.Parse(time.RFC3339, text)
	if err != nil {
		parsed, err = time.Parse("2006-01-02 15:04:05 MST", text)
	}
	t.Time = parsed
	return err
}

type ChatChannel struct {
	ID               int64           `json:"id"`
	Title            string          `json:"title"`
	UnicodeTitle     string          `json:"unicode_title"`
	Slug             string          `json:"slug"`
	Description      string          `json:"description"`
	Status           string          `json:"status"`
	ChatableType     string          `json:"chatable_type"`
	Chatable         json.RawMessage `json:"chatable"`
	ThreadingEnabled bool            `json:"threading_enabled"`
	MembershipsCount int             `json:"memberships_count"`
	Membership       *struct {
		Following         bool  `json:"following"`
		Muted             bool  `json:"muted"`
		LastReadMessageID int64 `json:"last_read_message_id"`
	} `json:"current_user_membership"`
	LastMessage *struct {
		ID        int64 `json:"id"`
		CreatedAt Time  `json:"created_at"`
	} `json:"last_message"`
	Meta struct {
		// LastIDs are 0 in a chat nothing has happened in yet.
		LastIDs struct {
			Channel     *int64 `json:"channel_message_bus_last_id"`
			NewMessages *int64 `json:"new_messages"`
		} `json:"message_bus_last_ids"`
	} `json:"meta"`
}

const ChatableDirect = "DirectMessage"

func (c *ChatChannel) IsDirect() bool { return c.ChatableType == ChatableDirect }

func (c *ChatChannel) DisplayTitle() string {
	if c.UnicodeTitle != "" {
		return c.UnicodeTitle
	}
	return c.Title
}

// DirectUsers are the other people in a direct message, and whether it is a group.
func (c *ChatChannel) DirectUsers() (users []*User, group bool) {
	var direct struct {
		Group bool    `json:"group"`
		Users []*User `json:"users"`
	}
	if c.IsDirect() {
		_ = json.Unmarshal(c.Chatable, &direct)
	}
	return direct.Users, direct.Group
}

type ChatChannels struct {
	Public []*ChatChannel `json:"public_channels"`
	Direct []*ChatChannel `json:"direct_message_channels"`
}

type ChatThread struct {
	ID              int64        `json:"id"`
	Title           string       `json:"title"`
	ChannelID       int64        `json:"channel_id"`
	ReplyCount      int          `json:"reply_count"`
	LastMessageID   int64        `json:"last_message_id"`
	OriginalMessage *ChatMessage `json:"original_message"`
	Preview         *struct {
		ReplyCount  int   `json:"reply_count"`
		LastReplyID int64 `json:"last_reply_id"`
	} `json:"preview"`
}

type ChatReaction struct {
	Emoji   string  `json:"emoji"`
	Count   int     `json:"count"`
	Users   []*User `json:"users"`
	Reacted bool    `json:"reacted"`
}

type ChatMessage struct {
	ID        int64           `json:"id"`
	Message   string          `json:"message"`
	Cooked    string          `json:"cooked"`
	CreatedAt Time            `json:"created_at"`
	DeletedAt *Time           `json:"deleted_at"`
	ChannelID int64           `json:"chat_channel_id"`
	ThreadID  int64           `json:"thread_id"`
	User      *User           `json:"user"`
	Edited    bool            `json:"edited"`
	Streaming bool            `json:"streaming"`
	IsAction  bool            `json:"is_action"`
	Reactions []*ChatReaction `json:"reactions"`
	Uploads   []*Upload       `json:"uploads"`
	Mentioned []*User         `json:"mentioned_users"`
	Thread    *ChatThread     `json:"thread"`
	InReplyTo *struct {
		ID int64 `json:"id"`
	} `json:"in_reply_to"`
	Webhook *struct {
		Username string `json:"username"`
		Emoji    string `json:"emoji"`
	} `json:"chat_webhook_event"`
}
