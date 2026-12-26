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
	"strconv"
	"strings"

	"maunium.net/go/mautrix/bridgev2/networkid"
)

// Every ID that is not tied to one room names the forum, because one bridge
// serves people on different forums. A forum is its address without the scheme:
// "meta.discourse.org", or "example.com/forum" in a subfolder.

type portalKind string

const (
	kindTopic portalKind = "topic"
	kindChat  portalKind = "chat"
	// kindDraft is a topic or personal message that has no first post yet.
	kindDraft portalKind = "draft"
	// kindCategory never becomes a room: it names a category as the parent of
	// a new topic.
	kindCategory portalKind = "category"
)

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func forumID(baseURL string) string {
	_, rest, _ := strings.Cut(baseURL, "://")
	return strings.TrimRight(rest, "/")
}

func makeUserID(forum string, id int64) networkid.UserID {
	return networkid.UserID(forum + "_" + itoa(id))
}

func parseUserID(userID networkid.UserID) (forum string, id int64, ok bool) {
	i := strings.LastIndexByte(string(userID), '_')
	if i <= 0 {
		return "", 0, false
	}
	id, err := strconv.ParseInt(string(userID[i+1:]), 10, 64)
	return string(userID[:i]), id, err == nil
}

func makeLoginID(forum string, id int64) networkid.UserLoginID {
	return networkid.UserLoginID(makeUserID(forum, id))
}

func makePortalID(kind portalKind, forum, id string) networkid.PortalID {
	return networkid.PortalID(string(kind) + ":" + forum + ":" + id)
}

func parsePortalID(portalID networkid.PortalID) (kind portalKind, forum, id string) {
	k, rest, _ := strings.Cut(string(portalID), ":")
	i := strings.LastIndexByte(rest, ':')
	if i < 0 {
		return "", "", ""
	}
	return portalKind(k), rest[:i], rest[i+1:]
}

// makePostID names a post by its place in the topic, which is how Discourse
// refers to the target of a reply. Rooms belong to one login, so messages need
// no forum in their ID.
func makePostID(topicID int64, postNumber int) networkid.MessageID {
	return networkid.MessageID("post:" + itoa(topicID) + ":" + strconv.Itoa(postNumber))
}

func parsePostID(messageID networkid.MessageID) (topicID int64, postNumber int, ok bool) {
	rest, isPost := strings.CutPrefix(string(messageID), "post:")
	topic, number, found := strings.Cut(rest, ":")
	topicID, err1 := strconv.ParseInt(topic, 10, 64)
	postNumber, err2 := strconv.Atoi(number)
	return topicID, postNumber, isPost && found && err1 == nil && err2 == nil
}

func makeChatMessageID(id int64) networkid.MessageID {
	return networkid.MessageID("chat:" + itoa(id))
}

func parseChatMessageID(messageID networkid.MessageID) (id int64, ok bool) {
	rest, isChat := strings.CutPrefix(string(messageID), "chat:")
	id, err := strconv.ParseInt(rest, 10, 64)
	return id, isChat && err == nil
}
