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
	"net/http"
	"slices"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"

	"github.com/312-dev/matrix-discourse-bridge/pkg/discourse"
)

func (c *DiscourseClient) canChat() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.self != nil && c.self.HasChatEnabled
}

func typingChannel(channelID int64) string { return "/chat-reply/" + itoa(channelID) }

// ---- channels ----

// addChannel notes a channel and follows its updates.
func (c *DiscourseClient) addChannel(channel *discourse.ChatChannel) {
	users, _ := channel.DirectUsers()
	c.remember(users...)
	c.mu.Lock()
	c.channels[channel.ID] = channel
	bus := c.Bus
	c.mu.Unlock()
	if bus == nil {
		return
	}
	root := "/chat/" + itoa(channel.ID)
	position, newMessages := int64(-1), int64(-1)
	if last := channel.Meta.LastIDs; last.Channel != nil && last.NewMessages != nil {
		position, newMessages = *last.Channel, *last.NewMessages
	}
	bus.Subscribe(map[string]int64{
		root:                                    position,
		root + "/new-messages":                  newMessages,
		root + "/kick":                          -1,
		"/presence" + typingChannel(channel.ID): -1,
	})
}

func (c *DiscourseClient) getChannel(ctx context.Context, channelID int64) (*discourse.ChatChannel, error) {
	c.mu.Lock()
	channel := c.channels[channelID]
	c.mu.Unlock()
	if channel != nil {
		return channel, nil
	}
	channel, err := c.API.ChatChannel(ctx, discourse.PriorityLive, channelID)
	if err != nil {
		return nil, err
	}
	c.addChannel(channel)
	return channel, nil
}

func (c *DiscourseClient) channelInfo(channel *discourse.ChatChannel) *bridgev2.ChatInfo {
	members := &bridgev2.ChatMemberList{
		IsFull:                     channel.IsDirect(),
		ExcludeChangesFromTimeline: true,
		TotalMemberCount:           channel.MembershipsCount,
		MemberMap:                  bridgev2.ChatMemberMap{},
	}
	members.MemberMap.Set(bridgev2.ChatMember{EventSender: c.sender(c.userID), Membership: event.MembershipJoin})
	users, group := channel.DirectUsers()
	for _, user := range users {
		if user.ID != c.userID {
			members.MemberMap.Set(bridgev2.ChatMember{
				EventSender: c.sender(user.ID), Membership: event.MembershipJoin, UserInfo: c.userInfo(user),
			})
		}
	}
	readOnly := channel.Status != "" && channel.Status != "open"
	level := 0
	if readOnly {
		level = 50
	}
	members.PowerLevels = &bridgev2.PowerLevelOverrides{EventsDefault: &level}
	info := &bridgev2.ChatInfo{
		Members:     members,
		CanBackfill: true,
		ExtraUpdates: func(_ context.Context, portal *bridgev2.Portal) bool {
			meta := portal.Metadata.(*PortalMetadata)
			url := c.API.BaseURL + "/chat/c/-/" + itoa(channel.ID)
			changed := meta.URL != url || meta.Threading != channel.ThreadingEnabled || meta.ReadOnly != readOnly
			meta.URL, meta.Threading, meta.ReadOnly = url, channel.ThreadingEnabled, readOnly
			return changed
		},
	}
	title := channel.DisplayTitle()
	roomType := database.RoomTypeDefault
	switch {
	case channel.IsDirect() && !group && len(members.MemberMap) == 2:
		roomType = database.RoomTypeDM
	case channel.IsDirect():
		roomType = database.RoomTypeGroupDM
		info.Name = &title
	default:
		info.Name = &title
		if channel.Description != "" {
			info.Topic = &channel.Description
		}
		if icon := c.meta().IconURL; icon != "" {
			info.Avatar = c.avatar("icon:"+icon, icon)
		}
	}
	info.Type = &roomType
	if channel.Membership != nil && channel.Membership.Muted {
		muted := event.MutedForever
		info.UserLocal = &bridgev2.UserLocalPortalInfo{MutedUntil: &muted, DoneOnCreate: true}
	}
	return info
}

func (c *DiscourseClient) syncChat(ctx context.Context) error {
	channels, err := c.API.ChatChannels(ctx)
	if err != nil {
		return err
	}
	oldest := time.Now().AddDate(0, 0, -max(c.Main.Config.MaxTopicAgeDays, 1))
	for _, channel := range slices.Concat(channels.Direct, channels.Public) {
		c.addChannel(channel)
		// Discourse lists every direct message ever opened, most of them empty.
		create := !channel.IsDirect() ||
			(channel.LastMessage != nil && channel.LastMessage.ID != 0 && channel.LastMessage.CreatedAt.After(oldest))
		c.resyncChannel(channel, create)
		if channel.ThreadingEnabled {
			c.catchUpThreads(ctx, channel)
		}
	}
	return nil
}

func (c *DiscourseClient) resyncChannel(channel *discourse.ChatChannel, create bool) {
	var latest time.Time
	var latestID int64
	if channel.LastMessage != nil {
		latest, latestID = channel.LastMessage.CreatedAt.Time, channel.LastMessage.ID
	}
	c.UserLogin.QueueRemoteEvent(&simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatResync,
			PortalKey:    c.portalKey(kindChat, channel.ID),
			CreatePortal: create,
			OnlyExisting: !create,
			LogContext:   func(l zerolog.Context) zerolog.Context { return l.Int64("channel_id", channel.ID) },
			PostHandleFunc: func(context.Context, *bridgev2.Portal) {
				if channel.Membership != nil && channel.Membership.LastReadMessageID > 0 {
					c.queueChatRead(channel.ID, 0, channel.Membership.LastReadMessageID)
				}
			},
		},
		ChatInfo:        c.channelInfo(channel),
		LatestMessageTS: latest,
		CheckNeedsBackfillFunc: func(_ context.Context, last *database.Message) (bool, error) {
			if last == nil {
				return latestID != 0, nil
			}
			known, ok := parseChatMessageID(last.ID)
			return !ok || latestID > known, nil
		},
	})
}

// catchUpThreads fetches thread replies missed while the bridge was off for
// longer than the forum keeps live updates.
func (c *DiscourseClient) catchUpThreads(ctx context.Context, channel *discourse.ChatChannel) {
	key := c.portalKey(kindChat, channel.ID)
	if !c.hasRoom(ctx, key) {
		return
	}
	log := zerolog.Ctx(ctx).With().Int64("channel_id", channel.ID).Logger()
	threads, err := c.API.ChatThreads(ctx, channel.ID)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to list threads")
		return
	}
	for _, thread := range threads {
		if thread.OriginalMessage == nil || thread.Preview == nil || thread.Preview.LastReplyID == 0 {
			continue
		}
		c.setThread(channel.ID, thread.ID, thread.OriginalMessage.ID)
		root := makeChatMessageID(thread.OriginalMessage.ID)
		last, err := c.Main.Bridge.DB.Message.GetLastThreadMessage(ctx, key, root)
		if err != nil || last == nil {
			// Without any of the thread in the room, its history is up to backfill.
			continue
		}
		known, _ := parseChatMessageID(last.ID)
		if known >= thread.Preview.LastReplyID {
			continue
		}
		messages, _, err := c.API.ChatMessages(ctx, discourse.PriorityBackground, channel.ID, thread.ID,
			discourse.ChatPage{Target: known, After: true, Size: 50})
		if err != nil {
			log.Warn().Err(err).Msg("Failed to catch up on a thread")
			continue
		}
		for _, message := range messages {
			if message.ID > known {
				c.queueChatMessage(message, channel.ID)
			}
		}
	}
}

// ---- threads ----

func (c *DiscourseClient) setThread(channelID, threadID, originalID int64) {
	if threadID == 0 || originalID == 0 {
		return
	}
	c.mu.Lock()
	known := c.threads[threadID] == originalID
	c.threads[threadID] = originalID
	c.mu.Unlock()
	if !known {
		// New replies come on the channel's own feed. This one adds edits,
		// reactions and deletions inside the thread.
		c.subscribe("/chat/"+itoa(channelID)+"/thread/"+itoa(threadID), -1)
	}
}

// threadOriginal finds the message a thread started from, or 0.
func (c *DiscourseClient) threadOriginal(ctx context.Context, channelID, threadID int64) int64 {
	c.mu.Lock()
	original := c.threads[threadID]
	c.mu.Unlock()
	if original != 0 {
		return original
	}
	thread, err := c.API.ChatThread(ctx, channelID, threadID)
	if err != nil || thread.OriginalMessage == nil {
		zerolog.Ctx(ctx).Warn().Err(err).Int64("thread_id", threadID).Msg("Failed to look up a thread")
		return 0
	}
	c.setThread(channelID, threadID, thread.OriginalMessage.ID)
	return thread.OriginalMessage.ID
}

// ---- messages ----

func (c *DiscourseClient) chatEvent(evtType bridgev2.RemoteEventType, channelID, messageID int64) simplevent.EventMeta {
	return simplevent.EventMeta{
		Type:      evtType,
		PortalKey: c.portalKey(kindChat, channelID),
		LogContext: func(l zerolog.Context) zerolog.Context {
			return l.Int64("channel_id", channelID).Int64("chat_message_id", messageID)
		},
	}
}

func (c *DiscourseClient) rememberChat(message *discourse.ChatMessage) {
	c.remember(message.User)
	c.remember(message.Mentioned...)
	for _, reaction := range message.Reactions {
		c.remember(reaction.Users...)
	}
	if message.Thread != nil && message.ThreadID != 0 && message.ChannelID != 0 {
		c.setThread(message.ChannelID, message.ThreadID, message.ID)
	}
}

func chatAuthor(message *discourse.ChatMessage) int64 {
	if message.User == nil {
		return -1 // Discourse's own system user, also for webhooks
	}
	return message.User.ID
}

func (c *DiscourseClient) queueChatMessage(message *discourse.ChatMessage, channelID int64) {
	if message.DeletedAt != nil {
		return
	}
	message.ChannelID = channelID
	c.rememberChat(message)
	meta := c.chatEvent(bridgev2.RemoteEventMessage, channelID, message.ID)
	meta.Sender = c.sender(chatAuthor(message))
	meta.Timestamp = message.CreatedAt.Time
	meta.StreamOrder = message.ID
	meta.CreatePortal = true
	c.UserLogin.QueueRemoteEvent(&simplevent.Message[*discourse.ChatMessage]{
		EventMeta:          meta,
		Data:               message,
		ID:                 makeChatMessageID(message.ID),
		ConvertMessageFunc: c.convertChatMessage,
	})
}

func (c *DiscourseClient) queueChatEdit(message *discourse.ChatMessage, channelID int64) {
	message.ChannelID = channelID
	c.rememberChat(message)
	meta := c.chatEvent(bridgev2.RemoteEventEdit, channelID, message.ID)
	meta.Sender = c.sender(chatAuthor(message))
	meta.Timestamp = time.Now()
	c.UserLogin.QueueRemoteEvent(&simplevent.Message[*discourse.ChatMessage]{
		EventMeta:     meta,
		Data:          message,
		ID:            makeChatMessageID(message.ID),
		TargetMessage: makeChatMessageID(message.ID),
		ConvertEditFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message, message *discourse.ChatMessage) (*bridgev2.ConvertedEdit, error) {
			converted, err := c.convertChatMessage(ctx, portal, intent, message)
			if err != nil {
				return nil, err
			}
			return c.makeEdit(existing, converted, chatAuthor(message) == c.userID)
		},
	})
}

func (c *DiscourseClient) queueChatDelete(channelID, messageID int64) {
	c.UserLogin.QueueRemoteEvent(&simplevent.MessageRemove{
		EventMeta:     c.chatEvent(bridgev2.RemoteEventMessageRemove, channelID, messageID),
		TargetMessage: makeChatMessageID(messageID),
	})
}

func (c *DiscourseClient) queueChatRead(channelID, threadID, messageID int64) {
	c.noteRead(c.portalKey(kindChat, channelID), threadID, messageID)
	meta := c.chatEvent(bridgev2.RemoteEventReadReceipt, channelID, messageID)
	meta.Sender = c.sender(c.userID)
	meta.OnlyExisting = true
	receipt := &simplevent.Receipt{
		EventMeta: meta, LastTarget: makeChatMessageID(messageID), ReadUpToStreamOrder: messageID,
	}
	if threadID != 0 {
		c.mu.Lock()
		original := c.threads[threadID]
		c.mu.Unlock()
		if original != 0 && original != messageID {
			receipt.ThreadRoot = makeChatMessageID(original)
		}
	}
	c.UserLogin.QueueRemoteEvent(receipt)
}

func (c *DiscourseClient) convertChatMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, message *discourse.ChatMessage) (*bridgev2.ConvertedMessage, error) {
	text := c.parseCooked(message.Cooked)
	for _, upload := range message.Uploads {
		if address, err := c.API.Resolve(upload.URL); err == nil {
			text.Files = append(text.Files, attachment{
				URL: address, Name: upload.OriginalFilename, Width: upload.Width, Height: upload.Height,
			})
		}
	}
	meta := func() *MessageMetadata {
		return &MessageMetadata{
			ThreadID: message.ThreadID, CookedHash: hashText(message.Cooked), RawHash: hashText(message.Message),
		}
	}
	msg := c.makeMessage(ctx, portal, intent, text, nil, meta)
	if len(msg.Parts) == 0 {
		msg.Parts = []*bridgev2.ConvertedMessagePart{{
			Type:       event.EventMessage,
			Content:    &event.MessageEventContent{MsgType: event.MsgNotice, Body: message.Message},
			DBMetadata: meta(),
		}}
	}
	first := msg.Parts[0]
	if message.IsAction && first.ID == "" {
		first.Content.MsgType = event.MsgEmote
	}
	if hook := message.Webhook; hook != nil && hook.Username != "" && first.ID == "" {
		first.Content.BeeperPerMessageProfile = &event.BeeperPerMessageProfile{
			ID: "webhook:" + hook.Username, Displayname: hook.Username,
		}
	}
	if message.ThreadID != 0 {
		if original := c.threadOriginal(ctx, message.ChannelID, message.ThreadID); original != 0 && original != message.ID {
			root := makeChatMessageID(original)
			msg.ThreadRoot = &root
		}
	}
	if message.InReplyTo != nil && message.InReplyTo.ID != 0 && msg.ThreadRoot == nil {
		msg.ReplyTo = &networkid.MessageOptionalPartID{MessageID: makeChatMessageID(message.InReplyTo.ID)}
	}
	return msg, nil
}

func (c *DiscourseClient) fetchChatMessages(ctx context.Context, params bridgev2.FetchMessagesParams, channelID int64) (*bridgev2.FetchMessagesResponse, error) {
	page := discourse.ChatPage{Size: params.Count, After: params.Forward}
	if params.AnchorMessage != nil {
		page.Target, _ = parseChatMessageID(params.AnchorMessage.ID)
	}
	if page.Target == 0 {
		page.After = false
	}
	var threadID int64
	if params.ThreadRoot != "" {
		root, err := c.Main.Bridge.DB.Message.GetFirstPartByID(ctx, params.Portal.Receiver, params.ThreadRoot)
		if err != nil {
			return nil, err
		}
		if root != nil {
			threadID = root.Metadata.(*MessageMetadata).ThreadID
		}
		if threadID == 0 {
			return &bridgev2.FetchMessagesResponse{Forward: params.Forward}, nil
		}
	}
	messages, more, err := c.API.ChatMessages(ctx, c.priority(), channelID, threadID, page)
	if discourse.IsStatus(err, http.StatusNotFound, http.StatusForbidden) {
		return &bridgev2.FetchMessagesResponse{Forward: params.Forward}, nil
	} else if err != nil {
		return nil, err
	}
	resp := &bridgev2.FetchMessagesResponse{Forward: params.Forward, HasMore: more}
	slices.SortFunc(messages, func(a, b *discourse.ChatMessage) int { return int(a.ID - b.ID) })
	for _, message := range messages {
		if message.DeletedAt != nil || (page.Target != 0 && (message.ID == page.Target || (message.ID > page.Target) != params.Forward)) {
			continue
		}
		if threadID != 0 && makeChatMessageID(message.ID) == params.ThreadRoot {
			continue
		}
		message.ChannelID = channelID
		c.rememberChat(message)
		sender := c.sender(chatAuthor(message))
		intent, ok := params.Portal.GetIntentFor(ctx, sender, c.UserLogin, bridgev2.RemoteEventMessage)
		if !ok {
			return nil, bridgev2.ErrFailedToGetIntent
		}
		converted, err := c.convertChatMessage(ctx, params.Portal, intent, message)
		if err != nil {
			return nil, err
		}
		item := &bridgev2.BackfillMessage{
			ConvertedMessage: converted,
			Sender:           sender,
			ID:               makeChatMessageID(message.ID),
			Timestamp:        message.CreatedAt.Time,
			StreamOrder:      message.ID,
		}
		for _, reaction := range message.Reactions {
			for _, user := range reaction.Users {
				item.Reactions = append(item.Reactions, &bridgev2.BackfillReaction{
					Sender: c.sender(user.ID), Timestamp: message.CreatedAt.Time,
					EmojiID: networkid.EmojiID(reaction.Emoji), Emoji: reactionChar(reaction.Emoji),
				})
			}
		}
		if threadID == 0 && message.Thread != nil && message.Thread.Preview != nil && message.Thread.Preview.ReplyCount > 0 {
			item.ShouldBackfillThread = true
			item.LastThreadMessage = makeChatMessageID(message.Thread.Preview.LastReplyID)
		}
		resp.Messages = append(resp.Messages, item)
	}
	return resp, nil
}

func (c *DiscourseClient) FetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	kind, _, entity := parsePortalID(params.Portal.ID)
	switch kind {
	case kindTopic:
		return c.fetchPosts(ctx, params, atoi(entity))
	case kindChat:
		return c.fetchChatMessages(ctx, params, atoi(entity))
	}
	return &bridgev2.FetchMessagesResponse{Forward: params.Forward}, nil
}
