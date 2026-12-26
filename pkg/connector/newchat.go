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
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"github.com/312-dev/matrix-discourse-bridge/pkg/discourse"
)

// The kinds of conversation that can be started, as CreateGroup types.
const (
	groupTopic   = "topic"
	groupMessage = "message"
	groupChat    = "chat"
)

func requestError(code, message string) error {
	return bridgev2.RespError{ErrCode: "DEV.312.DISCOURSE." + code, Err: message, StatusCode: http.StatusBadRequest}
}

func (c *DiscourseClient) resolved(ctx context.Context, user *discourse.User) (*bridgev2.ResolveIdentifierResponse, error) {
	c.remember(user)
	userID := makeUserID(c.forum, user.ID)
	ghost, err := c.Main.Bridge.GetGhostByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	return &bridgev2.ResolveIdentifierResponse{Ghost: ghost, UserID: userID, UserInfo: c.userInfo(user)}, nil
}

func (c *DiscourseClient) ResolveIdentifier(ctx context.Context, identifier string, createChat bool) (*bridgev2.ResolveIdentifierResponse, error) {
	username := strings.TrimPrefix(strings.TrimSpace(identifier), "@")
	if name := c.usernameOfGhost(ctx, networkid.UserID(identifier)); name != "" {
		username = name
	}
	user, err := c.userByName(ctx, username)
	if discourse.IsStatus(err, http.StatusNotFound) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	resp, err := c.resolved(ctx, user)
	if err != nil || !createChat {
		return resp, err
	}
	resp.Chat, err = c.startConversation(ctx, user.Username)
	return resp, err
}

func (c *DiscourseClient) SearchUsers(ctx context.Context, query string) ([]*bridgev2.ResolveIdentifierResponse, error) {
	users, err := c.API.SearchUsers(ctx, strings.TrimPrefix(query, "@"), 20)
	if err != nil {
		return nil, err
	}
	results := make([]*bridgev2.ResolveIdentifierResponse, 0, len(users))
	for _, user := range users {
		if user.ID == 0 {
			// Forums may leave the ID out of search results.
			full, err := c.userByName(ctx, user.Username)
			if err != nil {
				continue
			}
			user = full
		}
		if user.ID == c.userID {
			continue
		}
		result, err := c.resolved(ctx, user)
		if err != nil {
			return nil, err
		}
		results = append(results, result)
	}
	return results, nil
}

func (c *DiscourseClient) CreateChatWithGhost(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.CreateChatResponse, error) {
	username := c.usernameOfGhost(ctx, ghost.ID)
	if username == "" {
		return nil, bridgev2.ErrCannotMessageUser
	}
	return c.startConversation(ctx, username)
}

// startConversation opens a direct chat, or a personal message where the forum
// has no chat.
func (c *DiscourseClient) startConversation(ctx context.Context, username string) (*bridgev2.CreateChatResponse, error) {
	c.mu.Lock()
	self := c.self
	c.mu.Unlock()
	if self == nil {
		return nil, bridgev2.ErrNotLoggedIn
	}
	if self.HasChatEnabled && self.CanDirectMessage {
		return c.openDirectChat(ctx, []string{username}, "")
	}
	if !self.CanSendPrivateMessages {
		return nil, bridgev2.ErrCannotMessageUser
	}
	return c.newDraft(ctx, &Draft{Recipients: []string{username}})
}

func (c *DiscourseClient) openDirectChat(ctx context.Context, usernames []string, name string) (*bridgev2.CreateChatResponse, error) {
	channel, err := c.API.CreateDirectChat(ctx, usernames, name)
	if err != nil {
		return nil, requestError("REFUSED", err.Error())
	}
	c.addChannel(channel)
	return &bridgev2.CreateChatResponse{
		PortalKey:  c.portalKey(kindChat, channel.ID),
		PortalInfo: c.channelInfo(channel),
	}, nil
}

func (c *DiscourseClient) newDraft(ctx context.Context, draft *Draft) (*bridgev2.CreateChatResponse, error) {
	key := networkid.PortalKey{ID: makePortalID(kindDraft, c.forum, discourse.RandomID()), Receiver: c.UserLogin.ID}
	portal, err := c.Main.Bridge.GetPortalByKey(ctx, key)
	if err != nil {
		return nil, err
	}
	meta := portal.Metadata.(*PortalMetadata)
	meta.Draft, meta.Private, meta.CategoryID = draft, len(draft.Recipients) > 0, draft.CategoryID
	return &bridgev2.CreateChatResponse{PortalKey: key, Portal: portal, PortalInfo: c.draftInfo(draft)}, nil
}

func (c *DiscourseClient) draftInfo(draft *Draft) *bridgev2.ChatInfo {
	if draft == nil {
		draft = &Draft{}
	}
	members := &bridgev2.ChatMemberList{
		MemberMap:   bridgev2.ChatMemberMap{},
		PowerLevels: &bridgev2.PowerLevelOverrides{Events: renameLevel(true)},
	}
	members.MemberMap.Set(bridgev2.ChatMember{EventSender: c.sender(c.userID), Membership: event.MembershipJoin})
	for _, username := range draft.Recipients {
		c.mu.Lock()
		user := c.byUsername[lower(username)]
		c.mu.Unlock()
		if user != nil {
			members.MemberMap.Set(bridgev2.ChatMember{
				EventSender: c.sender(user.ID), Membership: event.MembershipJoin, UserInfo: c.userInfo(user),
			})
		}
	}
	roomType := database.RoomTypeDefault
	description := c.categoryPath(draft.CategoryID)
	name := draft.Title
	if len(draft.Recipients) > 0 {
		roomType = database.RoomTypeGroupDM
		if name == "" {
			name = strings.Join(draft.Recipients, ", ")
		}
	}
	return &bridgev2.ChatInfo{Name: &name, Topic: &description, Members: members, Type: &roomType}
}

func (c *DiscourseClient) CreateGroup(ctx context.Context, params *bridgev2.GroupCreateParams) (*bridgev2.CreateChatResponse, error) {
	c.mu.Lock()
	self := c.self
	c.mu.Unlock()
	if self == nil {
		return nil, bridgev2.ErrNotLoggedIn
	}
	title := ""
	if params.Name != nil {
		title = strings.TrimSpace(params.Name.Name)
	}
	var usernames []string
	for _, userID := range params.Participants {
		username := c.usernameOfGhost(ctx, userID)
		if username == "" {
			return nil, requestError("UNKNOWN_PERSON", fmt.Sprintf("%s is not on this forum.", userID))
		}
		usernames = append(usernames, username)
	}
	switch params.Type {
	case groupChat:
		if !self.HasChatEnabled || !self.CanDirectMessage {
			return nil, requestError("NO_CHAT", "This forum does not let you start chats.")
		}
		return c.openDirectChat(ctx, usernames, title)
	case groupMessage:
		if !self.CanSendPrivateMessages {
			return nil, requestError("NO_MESSAGES", "This forum does not let you send personal messages.")
		}
		if err := checkTitle(title, c.forumSettings().MinMessageTitleLength, c.forumSettings().MaxTitleLength); err != nil {
			return nil, err
		}
		return c.newDraft(ctx, &Draft{Title: title, Recipients: usernames})
	case groupTopic:
		return c.newTopic(ctx, title, params.Parent)
	}
	return nil, requestError("UNKNOWN_KIND", "Unknown kind of conversation.")
}

func checkTitle(title string, shortest, longest int) error {
	length := utf8.RuneCountInString(title)
	if length < shortest {
		return requestError("TITLE_TOO_SHORT", fmt.Sprintf("The title needs at least %d characters on this forum.", shortest))
	}
	if longest > 0 && length > longest {
		return requestError("TITLE_TOO_LONG", fmt.Sprintf("The title can have at most %d characters on this forum.", longest))
	}
	return nil
}

func canStartTopics(category *discourse.Category) bool {
	return category.Permission == nil || *category.Permission == 1
}

func (c *DiscourseClient) newTopic(ctx context.Context, title string, parent *networkid.PortalKey) (*bridgev2.CreateChatResponse, error) {
	settings := c.forumSettings()
	if err := checkTitle(title, settings.MinTitleLength, settings.MaxTitleLength); err != nil {
		return nil, err
	}
	var categoryID int64
	if parent != nil && parent.ID != "" {
		kind, forum, entity := parsePortalID(parent.ID)
		category := c.category(atoi(entity))
		if kind != kindCategory || forum != c.forum || category == nil {
			return nil, requestError("UNKNOWN_CATEGORY", "That category is not on this forum.")
		}
		if !canStartTopics(category) {
			return nil, requestError("CATEGORY_CLOSED", "You cannot start topics in "+category.Name+".")
		}
		categoryID = category.ID
	} else if !settings.AllowUncategorized {
		return nil, requestError("CATEGORY_NEEDED", "Choose a category for the topic.")
	}
	return c.newDraft(ctx, &Draft{Title: title, CategoryID: categoryID})
}
