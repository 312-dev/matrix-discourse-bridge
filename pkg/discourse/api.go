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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

func id(n int64) string { return strconv.FormatInt(n, 10) }

func (c *Client) CurrentUser(ctx context.Context) (*CurrentUser, error) {
	var out struct {
		User *CurrentUser `json:"current_user"`
	}
	if err := c.get(ctx, PriorityUser, "/session/current.json", nil, &out); err != nil {
		return nil, err
	}
	if out.User == nil || out.User.ID == 0 {
		return nil, &APIError{Status: http.StatusForbidden, Type: "not_logged_in"}
	}
	return out.User, nil
}

func (c *Client) Site(ctx context.Context) (*Site, error) {
	var out Site
	return &out, c.get(ctx, PriorityLive, "/site.json", nil, &out)
}

func (c *Client) Settings(ctx context.Context) (*Settings, error) {
	// Some settings change type with the forum's version, so one that does not
	// fit is left at its zero value rather than failing the rest.
	var raw map[string]json.RawMessage
	if err := c.get(ctx, PriorityLive, "/site/settings.json", nil, &raw); err != nil {
		return nil, err
	}
	var out Settings
	for name, value := range raw {
		one, _ := json.Marshal(map[string]json.RawMessage{name: value})
		_ = json.Unmarshal(one, &out)
	}
	return &out, nil
}

// Version is the forum's Discourse version, or "" where it is not public.
func (c *Client) Version(ctx context.Context) (string, error) {
	var out struct {
		About struct {
			Version string `json:"version"`
		} `json:"about"`
	}
	err := c.get(ctx, PriorityLive, "/about.json", nil, &out)
	return out.About.Version, err
}

// ---- topics ----

// TopicQuery is a topic list. State is a notification level by name.
type TopicQuery struct {
	State      string
	Tracked    bool
	Posted     bool
	CategoryID int64
}

// Topics lists topics by last activity, newest first, until more returns false
// for one of them or the list ends.
func (c *Client) Topics(ctx context.Context, q TopicQuery, more func(*TopicSummary) bool) error {
	path, query := "/latest.json", url.Values{"no_definitions": {"true"}}
	switch {
	case q.Posted:
		path = "/posted.json"
	case q.State != "":
		query.Set("state", q.State)
	case q.Tracked:
		query.Set("f", "tracked")
	case q.CategoryID != 0:
		query.Set("category", id(q.CategoryID))
		query.Set("no_subcategories", "true")
	}
	return c.topicList(ctx, path, query, more)
}

// Messages lists the topics of the person's inbox or, with sent, those they wrote in.
func (c *Client) Messages(ctx context.Context, username string, sent bool, more func(*TopicSummary) bool) error {
	list := "private-messages"
	if sent {
		list = "private-messages-sent"
	}
	return c.topicList(ctx, "/topics/"+list+"/"+url.PathEscape(username)+".json", url.Values{}, more)
}

func (c *Client) topicList(ctx context.Context, path string, query url.Values, more func(*TopicSummary) bool) error {
	for page := 0; page < 20; page++ {
		if page > 0 {
			query.Set("page", strconv.Itoa(page))
		}
		var out topicListResponse
		if err := c.get(ctx, PriorityBackground, path, query, &out); err != nil {
			return err
		}
		for _, t := range out.TopicList.Topics {
			if !more(t) {
				return nil
			}
		}
		if out.TopicList.MoreTopicsURL == "" || len(out.TopicList.Topics) == 0 {
			return nil
		}
	}
	return nil
}

// PostsPerRequest is how many posts the forum returns at once.
const PostsPerRequest = 20

// Topic fetches a topic with the posts around postNumber, or its first posts when that is 0.
func (c *Client) Topic(ctx context.Context, p Priority, topicID int64, postNumber int) (*Topic, error) {
	path := "/t/" + id(topicID)
	if postNumber > 1 {
		path += "/" + strconv.Itoa(postNumber)
	}
	var out Topic
	if err := c.get(ctx, p, path+".json", url.Values{"include_raw": {"true"}}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Posts fetches posts of one topic by id, in topic order.
func (c *Client) Posts(ctx context.Context, p Priority, topicID int64, ids []int64) ([]*Post, error) {
	var posts []*Post
	for len(ids) > 0 {
		n := min(len(ids), PostsPerRequest)
		query := url.Values{"include_raw": {"true"}}
		for _, postID := range ids[:n] {
			query.Add("post_ids[]", id(postID))
		}
		ids = ids[n:]
		var out struct {
			PostStream PostStream `json:"post_stream"`
		}
		if err := c.get(ctx, p, "/t/"+id(topicID)+"/posts.json", query, &out); err != nil {
			return nil, err
		}
		posts = append(posts, out.PostStream.Posts...)
	}
	return posts, nil
}

// NewPost is a reply when TopicID is set, a personal message when Recipients
// is, and otherwise a new topic.
type NewPost struct {
	Raw               string `json:"raw"`
	TopicID           int64  `json:"topic_id,omitempty"`
	ReplyToPostNumber int    `json:"reply_to_post_number,omitempty"`
	Title             string `json:"title,omitempty"`
	CategoryID        int64  `json:"category,omitempty"`
	Recipients        string `json:"target_recipients,omitempty"`
	Archetype         string `json:"archetype,omitempty"`
	// NestedPost asks for the answer that can say a post waits for approval.
	NestedPost bool `json:"nested_post"`
}

// ErrNeedsApproval means the forum holds the post until a moderator accepts it.
var ErrNeedsApproval = errors.New("the forum's moderators need to approve this post before it appears")

func (c *Client) CreatePost(ctx context.Context, post *NewPost) (*Post, error) {
	post.NestedPost = true
	var out struct {
		Action string `json:"action"`
		Post   *Post  `json:"post"`
	}
	if err := c.send(ctx, PriorityUser, http.MethodPost, "/posts.json", post, &out); err != nil {
		return nil, err
	}
	if out.Action == "enqueued" {
		return nil, ErrNeedsApproval
	}
	if out.Post == nil || out.Post.ID == 0 {
		return nil, errors.New("the forum did not say which post it created")
	}
	return out.Post, nil
}

func (c *Client) EditPost(ctx context.Context, postID int64, raw string) error {
	return c.send(ctx, PriorityUser, http.MethodPut, "/posts/"+id(postID)+".json",
		map[string]any{"post": map[string]string{"raw": raw}}, nil)
}

func (c *Client) DeletePost(ctx context.Context, postID int64) error {
	return c.send(ctx, PriorityUser, http.MethodDelete, "/posts/"+id(postID)+".json", nil, nil)
}

func (c *Client) RenameTopic(ctx context.Context, topicID int64, title string) error {
	return c.send(ctx, PriorityUser, http.MethodPut, "/t/-/"+id(topicID)+".json", map[string]string{"title": title}, nil)
}

func (c *Client) Like(ctx context.Context, postID int64) error {
	return c.send(ctx, PriorityUser, http.MethodPost, "/post_actions.json",
		map[string]any{"id": postID, "post_action_type_id": ActionLike}, nil)
}

func (c *Client) Unlike(ctx context.Context, postID int64) error {
	return c.send(ctx, PriorityUser, http.MethodDelete,
		fmt.Sprintf("/post_actions/%d.json?post_action_type_id=%d", postID, ActionLike), nil, nil)
}

// ToggleReaction sets, changes or removes the person's one reaction to a post,
// on forums with the reactions plugin.
func (c *Client) ToggleReaction(ctx context.Context, postID int64, reaction string) error {
	return c.send(ctx, PriorityUser, http.MethodPut,
		fmt.Sprintf("/discourse-reactions/posts/%d/custom-reactions/%s/toggle.json", postID, url.PathEscape(reaction)), nil, nil)
}

// ReactionUsers are the people who left one reaction.
type ReactionUsers struct {
	Reaction string
	Users    []*User
	Complete bool
}

func (c *Client) Likers(ctx context.Context, p Priority, postID int64) (*ReactionUsers, error) {
	var out struct {
		Users []*User `json:"post_action_users"`
		Total int     `json:"total_rows_post_action_users"`
	}
	err := c.get(ctx, p, "/post_action_users.json", url.Values{
		"id": {id(postID)}, "post_action_type_id": {strconv.Itoa(ActionLike)},
	}, &out)
	if err != nil {
		return nil, err
	}
	return &ReactionUsers{Users: out.Users, Complete: out.Total <= len(out.Users)}, nil
}

func (c *Client) ReactionUsers(ctx context.Context, p Priority, postID int64) ([]*ReactionUsers, error) {
	var out struct {
		Reactions []struct {
			ID    string  `json:"id"`
			Count int     `json:"count"`
			Users []*User `json:"users"`
		} `json:"reaction_users"`
	}
	err := c.get(ctx, p, fmt.Sprintf("/discourse-reactions/posts/%d/reactions-users.json", postID), nil, &out)
	if err != nil {
		return nil, err
	}
	var all []*ReactionUsers
	for _, r := range out.Reactions {
		all = append(all, &ReactionUsers{Reaction: r.ID, Users: r.Users, Complete: r.Count <= len(r.Users)})
	}
	return all, nil
}

// MarkTopicRead tells the forum the person has read up to postNumber.
func (c *Client) MarkTopicRead(ctx context.Context, topicID int64, from, postNumber int) error {
	timings := map[string]int{}
	for n := max(from, postNumber-50, 1); n <= postNumber; n++ {
		timings[strconv.Itoa(n)] = 1000
	}
	return c.send(ctx, PriorityUser, http.MethodPost, "/topics/timings.json", map[string]any{
		"topic_id": topicID, "topic_time": 1000, "timings": timings,
	}, nil)
}

func (c *Client) SetTopicLevel(ctx context.Context, topicID int64, level int) error {
	return c.send(ctx, PriorityUser, http.MethodPost, "/t/"+id(topicID)+"/notifications.json",
		map[string]int{"notification_level": level}, nil)
}

func (c *Client) ArchiveMessage(ctx context.Context, topicID int64) error {
	return c.send(ctx, PriorityUser, http.MethodPut, "/t/"+id(topicID)+"/archive-message.json", nil, nil)
}

func (c *Client) Vote(ctx context.Context, postID int64, poll string, options []string) error {
	body := map[string]any{"post_id": postID, "poll_name": poll}
	if len(options) == 0 {
		return c.send(ctx, PriorityUser, http.MethodDelete, "/polls/vote.json", body, nil)
	}
	body["options"] = options
	return c.send(ctx, PriorityUser, http.MethodPut, "/polls/vote.json", body, nil)
}

func (c *Client) SearchUsers(ctx context.Context, term string, limit int) ([]*User, error) {
	var out struct {
		Users []*User `json:"users"`
	}
	err := c.get(ctx, PriorityUser, "/u/search/users.json", url.Values{
		"term": {term}, "limit": {strconv.Itoa(limit)}, "include_groups": {"false"},
	}, &out)
	return out.Users, err
}

func (c *Client) User(ctx context.Context, username string) (*User, error) {
	var out struct {
		User *User `json:"user"`
	}
	if err := c.get(ctx, PriorityUser, "/u/"+url.PathEscape(username)+".json", nil, &out); err != nil {
		return nil, err
	}
	if out.User == nil {
		return nil, &APIError{Status: http.StatusNotFound}
	}
	return out.User, nil
}

// ---- chat ----

// ChatChannels lists the channels and direct messages the person follows.
func (c *Client) ChatChannels(ctx context.Context) (*ChatChannels, error) {
	var out ChatChannels
	return &out, c.get(ctx, PriorityLive, "/chat/api/me/channels.json", nil, &out)
}

func (c *Client) ChatChannel(ctx context.Context, p Priority, channelID int64) (*ChatChannel, error) {
	var out struct {
		Channel *ChatChannel `json:"channel"`
	}
	if err := c.get(ctx, p, "/chat/api/channels/"+id(channelID)+".json", nil, &out); err != nil {
		return nil, err
	}
	if out.Channel == nil {
		return nil, &APIError{Status: http.StatusNotFound}
	}
	return out.Channel, nil
}

// ChatPage says which messages to list: the newest when Target is 0, else those
// before or after it.
type ChatPage struct {
	Target int64
	After  bool
	Size   int
}

func (c *Client) ChatMessages(ctx context.Context, p Priority, channelID, threadID int64, page ChatPage) (messages []*ChatMessage, more bool, err error) {
	path := "/chat/api/channels/" + id(channelID)
	if threadID != 0 {
		path += "/threads/" + id(threadID)
	}
	query := url.Values{"page_size": {strconv.Itoa(max(1, min(page.Size, 50)))}}
	if page.Target != 0 {
		query.Set("target_message_id", id(page.Target))
		query.Set("direction", "past")
		if page.After {
			query.Set("direction", "future")
		}
	} else if threadID != 0 {
		query.Set("fetch_from_last_message", "true")
		query.Set("direction", "past")
	}
	var out struct {
		Messages []*ChatMessage `json:"messages"`
		Meta     struct {
			Past   bool `json:"can_load_more_past"`
			Future bool `json:"can_load_more_future"`
		} `json:"meta"`
	}
	if err = c.get(ctx, p, path+"/messages.json", query, &out); err != nil {
		return nil, false, err
	}
	if page.After {
		return out.Messages, out.Meta.Future, nil
	}
	return out.Messages, out.Meta.Past, nil
}

func (c *Client) ChatThreads(ctx context.Context, channelID int64) ([]*ChatThread, error) {
	var out struct {
		Threads []*ChatThread `json:"threads"`
	}
	err := c.get(ctx, PriorityBackground, "/chat/api/channels/"+id(channelID)+"/threads.json", nil, &out)
	return out.Threads, err
}

func (c *Client) ChatThread(ctx context.Context, channelID, threadID int64) (*ChatThread, error) {
	var out struct {
		Thread *ChatThread `json:"thread"`
	}
	err := c.get(ctx, PriorityLive, "/chat/api/channels/"+id(channelID)+"/threads/"+id(threadID)+".json", nil, &out)
	if err != nil {
		return nil, err
	}
	if out.Thread == nil {
		return nil, &APIError{Status: http.StatusNotFound}
	}
	return out.Thread, nil
}

func (c *Client) CreateChatThread(ctx context.Context, channelID, originalMessageID int64) (int64, error) {
	var out struct {
		ID     int64       `json:"id"`
		Thread *ChatThread `json:"thread"`
	}
	err := c.send(ctx, PriorityUser, http.MethodPost, "/chat/api/channels/"+id(channelID)+"/threads.json",
		map[string]any{"original_message_id": originalMessageID}, &out)
	if err == nil && out.ID == 0 && out.Thread != nil {
		out.ID = out.Thread.ID
	}
	if err == nil && out.ID == 0 {
		err = errors.New("the forum did not say which thread it created")
	}
	return out.ID, err
}

type NewChatMessage struct {
	Message   string  `json:"message"`
	InReplyTo int64   `json:"in_reply_to_id,omitempty"`
	ThreadID  int64   `json:"thread_id,omitempty"`
	UploadIDs []int64 `json:"upload_ids,omitempty"`
	StagedID  string  `json:"staged_id,omitempty"`
}

func (c *Client) SendChat(ctx context.Context, channelID int64, msg *NewChatMessage) (int64, error) {
	var out struct {
		MessageID int64 `json:"message_id"`
	}
	err := c.send(ctx, PriorityUser, http.MethodPost, "/chat/"+id(channelID)+".json", msg, &out)
	if err == nil && out.MessageID == 0 {
		err = errors.New("the forum did not say which message it created")
	}
	return out.MessageID, err
}

func (c *Client) EditChat(ctx context.Context, channelID, messageID int64, text string, uploadIDs []int64) error {
	body := map[string]any{"message": text}
	if len(uploadIDs) > 0 {
		body["upload_ids"] = uploadIDs
	}
	return c.send(ctx, PriorityUser, http.MethodPut,
		fmt.Sprintf("/chat/api/channels/%d/messages/%d.json", channelID, messageID), body, nil)
}

func (c *Client) DeleteChat(ctx context.Context, channelID, messageID int64) error {
	return c.send(ctx, PriorityUser, http.MethodDelete,
		fmt.Sprintf("/chat/api/channels/%d/messages/%d.json", channelID, messageID), nil, nil)
}

func (c *Client) ReactChat(ctx context.Context, channelID, messageID int64, emoji string, add bool) error {
	action := "remove"
	if add {
		action = "add"
	}
	return c.send(ctx, PriorityUser, http.MethodPut, fmt.Sprintf("/chat/%d/react/%d.json", channelID, messageID),
		map[string]string{"react_action": action, "emoji": emoji}, nil)
}

func (c *Client) MarkChatRead(ctx context.Context, channelID, threadID, messageID int64) error {
	path := "/chat/api/channels/" + id(channelID)
	if threadID != 0 {
		path += "/threads/" + id(threadID)
	}
	return c.send(ctx, PriorityUser, http.MethodPut, path+"/read.json", map[string]int64{"message_id": messageID}, nil)
}

// UnfollowChat takes a channel or direct message off the person's list.
func (c *Client) UnfollowChat(ctx context.Context, channelID int64) error {
	return c.send(ctx, PriorityUser, http.MethodDelete,
		"/chat/api/channels/"+id(channelID)+"/memberships/me/follows.json", nil, nil)
}

// CreateDirectChat opens the direct message with these people, making it when
// there is none. A name makes a separate group.
func (c *Client) CreateDirectChat(ctx context.Context, usernames []string, name string) (*ChatChannel, error) {
	body := map[string]any{"target_usernames": usernames}
	if name != "" {
		body["name"] = name
	}
	var out struct {
		Channel *ChatChannel `json:"channel"`
	}
	if err := c.send(ctx, PriorityUser, http.MethodPost, "/chat/api/direct-message-channels.json", body, &out); err != nil {
		return nil, err
	}
	if out.Channel == nil {
		return nil, errors.New("the forum did not return the chat")
	}
	return out.Channel, nil
}

// SetTyping tells a chat the person is typing, or has stopped.
func (c *Client) SetTyping(ctx context.Context, clientID, presenceChannel string, typing bool) error {
	body := map[string]any{"client_id": clientID}
	if typing {
		body["present_channels"] = []string{presenceChannel}
	} else {
		body["leave_channels"] = []string{presenceChannel}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.send(ctx, PriorityLive, http.MethodPost, "/presence/update.json", body, nil)
}
