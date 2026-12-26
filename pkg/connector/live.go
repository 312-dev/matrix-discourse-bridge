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
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"

	"github.com/312-dev/matrix-discourse-bridge/pkg/discourse"
)

// handleBus sorts live updates by channel. It must not wait for the forum: the
// connection it is called from would stand still.
func (c *DiscourseClient) handleBus(ctx context.Context, msg discourse.BusMessage) {
	parts := strings.Split(strings.TrimPrefix(msg.Channel, "/"), "/")
	var err error
	switch parts[0] {
	case "topic":
		if len(parts) == 2 {
			err = c.handleTopicUpdate(ctx, atoi(parts[1]), msg.Data)
		}
	case "private-message-topic-tracking-state":
		err = c.handleTracking(ctx, true, msg.Data)
	case "latest", "new", "unread", "delete", "destroy", "recover":
		err = c.handleTracking(ctx, false, msg.Data)
	case "presence":
		if len(parts) == 3 {
			err = c.handleTyping(atoi(parts[2]), msg.Data)
		}
	case "chat":
		err = c.handleChatUpdate(ctx, parts[1:], msg.Data)
	}
	if err != nil {
		var kind struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(msg.Data, &kind)
		zerolog.Ctx(ctx).Err(err).Str("channel", msg.Channel).Str("update_type", kind.Type).Msg("Failed to read a live update")
	}
}

// ---- topics ----

func (c *DiscourseClient) handleTopicUpdate(ctx context.Context, topicID int64, data json.RawMessage) error {
	var update struct {
		ID          int64  `json:"id"`
		PostNumber  int    `json:"post_number"`
		Type        string `json:"type"`
		ReloadTopic bool   `json:"reload_topic"`
	}
	if err := json.Unmarshal(data, &update); err != nil {
		return err
	}
	switch update.Type {
	case "created", "recovered":
		c.addWork(ctx, topicID, workDelay, func(w *topicWork) { w.created[update.ID] = true })
	case "revised", "rebaked":
		c.addWork(ctx, topicID, workDelay, func(w *topicWork) { w.revised[update.ID] = true })
	case "liked", "unliked", "acted", "reactions_changed":
		c.addWork(ctx, topicID, reactionDelay, func(w *topicWork) { w.reactions[update.ID] = update.PostNumber })
	case "deleted", "destroyed":
		if update.PostNumber > 0 {
			c.UserLogin.QueueRemoteEvent(&simplevent.MessageRemove{
				EventMeta: simplevent.EventMeta{
					Type:      bridgev2.RemoteEventMessageRemove,
					PortalKey: c.portalKey(kindTopic, topicID),
				},
				TargetMessage: makePostID(topicID, update.PostNumber),
			})
		}
	}
	if update.ReloadTopic {
		// The title, the category or who may post has changed.
		c.dropCachedTopic(topicID)
		c.resyncTopic(topicID, time.Time{}, false, false)
	}
	return nil
}

// handleTracking handles the channels that say which topics have something new.
// One of them is for personal messages only, and does not say so in the update.
func (c *DiscourseClient) handleTracking(ctx context.Context, private bool, data json.RawMessage) error {
	var update struct {
		TopicID int64  `json:"topic_id"`
		Type    string `json:"message_type"`
		Payload struct {
			CategoryID   int64  `json:"category_id"`
			Archetype    string `json:"archetype"`
			LastRead     int    `json:"last_read_post_number"`
			Notification *int   `json:"notification_level"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(data, &update); err != nil {
		return err
	}
	if update.TopicID == 0 {
		return nil
	}
	switch update.Type {
	case "latest", "new_topic":
		private = private || update.Payload.Archetype == discourse.ArchetypeMessage
		category := update.Payload.CategoryID
		follow := private || c.followsAll(category) || (update.Type == "new_topic" && c.followsNew(category))
		c.catchUp(ctx, update.TopicID, follow, !private && c.followsAll(category))
	case "unread":
		// Only sent for topics the person watches or tracks, and messages.
		c.catchUp(ctx, update.TopicID, true, false)
	case "read":
		if update.Payload.LastRead > 0 {
			c.queueTopicRead(update.TopicID, update.Payload.LastRead)
		}
	case "delete", "destroy":
		c.removeTopic(update.TopicID)
	case "recover":
		c.catchUp(ctx, update.TopicID, c.followsAll(update.Payload.CategoryID), true)
	}
	return nil
}

// catchUp looks for new posts in a topic. One whose own updates are followed
// needs nothing: they name each post.
func (c *DiscourseClient) catchUp(ctx context.Context, topicID int64, follow, viaCategory bool) {
	c.mu.Lock()
	_, followed := c.Bus.Positions()["/topic/"+itoa(topicID)]
	c.mu.Unlock()
	if followed {
		return
	}
	c.addWork(ctx, topicID, workDelay, func(w *topicWork) {
		w.catchUp = true
		w.follow = w.follow || follow
		w.viaCategory = viaCategory
	})
}

// ---- chat ----

func (c *DiscourseClient) handleTyping(channelID int64, data json.RawMessage) error {
	var update struct {
		Entering []*discourse.User `json:"entering_users"`
		Leaving  []int64           `json:"leaving_user_ids"`
	}
	if err := json.Unmarshal(data, &update); err != nil {
		return err
	}
	c.remember(update.Entering...)
	send := func(userID int64, timeout time.Duration) {
		if userID == c.userID {
			return
		}
		meta := c.chatEvent(bridgev2.RemoteEventTyping, channelID, 0)
		meta.Sender = c.sender(userID)
		meta.OnlyExisting = true
		c.UserLogin.QueueRemoteEvent(&simplevent.Typing{EventMeta: meta, Timeout: timeout})
	}
	for _, user := range update.Entering {
		send(user.ID, 60*time.Second)
	}
	for _, userID := range update.Leaving {
		send(userID, 0)
	}
	return nil
}

type chatUpdate struct {
	Type       string                 `json:"type"`
	Message    *discourse.ChatMessage `json:"chat_message"`
	NewMessage *discourse.ChatMessage `json:"message"`
	MessageID  int64                  `json:"chat_message_id"`
	ThreadID   int64                  `json:"thread_id"`
	OriginalID int64                  `json:"original_message_id"`
	DeletedID  int64                  `json:"deleted_id"`
	DeletedIDs []int64                `json:"deleted_ids"`

	Action string          `json:"action"`
	Emoji  string          `json:"emoji"`
	User   *discourse.User `json:"user"`

	ChannelID  int64                  `json:"channel_id"`
	LastReadID int64                  `json:"last_read_message_id"`
	Channel    *discourse.ChatChannel `json:"channel"`
}

func (c *DiscourseClient) handleChatUpdate(ctx context.Context, path []string, data json.RawMessage) error {
	if len(path) == 0 {
		return nil
	}
	var update chatUpdate
	if err := json.Unmarshal(data, &update); err != nil {
		return err
	}
	switch path[0] {
	case "new-channel":
		if update.Channel != nil {
			c.addChannel(update.Channel)
			c.resyncChannel(update.Channel, true)
		}
		return nil
	case "channel-edits":
		// Names the channel's new title and description, but not all of it.
		channelID := update.ChannelID
		if channelID == 0 {
			var bare struct {
				ID int64 `json:"chat_channel_id"`
			}
			_ = json.Unmarshal(data, &bare)
			channelID = bare.ID
		}
		go c.refreshChannel(ctx, channelID)
		return nil
	case "user-tracking-state":
		if update.LastReadID > 0 {
			c.queueChatRead(update.ChannelID, update.ThreadID, update.LastReadID)
		}
		return nil
	}
	channelID := atoi(path[0])
	if len(path) == 2 && path[1] == "kick" {
		c.removeChannel(channelID)
		return nil
	}
	c.handleChannelUpdate(channelID, &update)
	return nil
}

func (c *DiscourseClient) handleChannelUpdate(channelID int64, update *chatUpdate) {
	switch update.Type {
	case "sent", "restore":
		if update.Message != nil {
			c.queueChatMessage(update.Message, channelID)
		}
	case "channel", "thread":
		if update.NewMessage != nil {
			c.queueChatMessage(update.NewMessage, channelID)
		}
	case "processed", "edit", "refresh":
		if update.Message != nil && !update.Message.Streaming {
			c.queueChatEdit(update.Message, channelID)
		}
	case "thread_created":
		if update.Message != nil {
			c.setThread(channelID, update.ThreadID, update.Message.ID)
		}
	case "update_thread_original_message":
		c.setThread(channelID, update.ThreadID, update.OriginalID)
	case "delete":
		c.queueChatDelete(channelID, update.DeletedID)
	case "bulk_delete":
		for _, messageID := range update.DeletedIDs {
			c.queueChatDelete(channelID, messageID)
		}
	case "reaction":
		if update.User == nil {
			return
		}
		c.remember(update.User)
		evtType := bridgev2.RemoteEventReaction
		if update.Action == "remove" {
			evtType = bridgev2.RemoteEventReactionRemove
		}
		meta := c.chatEvent(evtType, channelID, update.MessageID)
		meta.Sender = c.sender(update.User.ID)
		meta.Timestamp = time.Now()
		c.UserLogin.QueueRemoteEvent(&simplevent.Reaction{
			EventMeta:     meta,
			TargetMessage: makeChatMessageID(update.MessageID),
			EmojiID:       networkid.EmojiID(update.Emoji),
			Emoji:         reactionChar(update.Emoji),
		})
	}
}

func (c *DiscourseClient) refreshChannel(ctx context.Context, channelID int64) {
	c.mu.Lock()
	_, known := c.channels[channelID]
	c.mu.Unlock()
	if !known {
		return
	}
	channel, err := c.API.ChatChannel(ctx, discourse.PriorityLive, channelID)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Int64("channel_id", channelID).Msg("Failed to refresh a channel")
		return
	}
	c.addChannel(channel)
	c.resyncChannel(channel, false)
}

func (c *DiscourseClient) forgetChannel(channelID int64) {
	c.mu.Lock()
	delete(c.channels, channelID)
	c.mu.Unlock()
	root := "/chat/" + itoa(channelID)
	c.unsubscribe(root, root+"/new-messages", root+"/kick", "/presence"+typingChannel(channelID))
}

func (c *DiscourseClient) removeChannel(channelID int64) {
	c.forgetChannel(channelID)
	c.UserLogin.QueueRemoteEvent(&simplevent.ChatDelete{
		EventMeta: c.chatEvent(bridgev2.RemoteEventChatDelete, channelID, 0),
		OnlyForMe: true,
	})
}
