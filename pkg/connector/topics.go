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
	"errors"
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

const (
	// workDelay lets updates about one topic gather, so that one request
	// covers them. A post and the likes it gets at once arrive together.
	workDelay = 700 * time.Millisecond
	// reactionDelay is longer: reactions come in bursts and need a request of
	// their own per post.
	reactionDelay = 4 * time.Second
	// categoryTopicLimit is how many topics a newly followed category adds.
	categoryTopicLimit = 50
)

// topicWork is what live updates said about a topic and still has to be fetched.
type topicWork struct {
	created   map[int64]bool
	revised   map[int64]bool
	reactions map[int64]int
	// catchUp means there are posts, but not which.
	catchUp bool
	// follow makes a room if there is none.
	follow      bool
	viaCategory bool
	scheduled   bool
	// busy is held while the topic's work is done, to keep it in order.
	busy bool
}

// ownAction is a post the person wrote or edited through the bridge. The forum
// announces it like any other, but fetching it would only cost a request.
type ownAction struct {
	postID int64
	edit   bool
}

const ownActionTime = 15 * time.Second

func (c *DiscourseClient) noteOwn(postID int64, edit bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for action, at := range c.own {
		if time.Since(at) > ownActionTime {
			delete(c.own, action)
		}
	}
	c.own[ownAction{postID, edit}] = time.Now()
}

// dropOwn takes the announcements of the person's own actions out of a set.
func (c *DiscourseClient) dropOwn(posts map[int64]bool, edit bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for postID := range posts {
		action := ownAction{postID, edit}
		if at, ok := c.own[action]; ok {
			delete(c.own, action)
			if time.Since(at) < ownActionTime {
				delete(posts, postID)
			}
		}
	}
}

func (c *DiscourseClient) addWork(ctx context.Context, topicID int64, delay time.Duration, add func(*topicWork)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	work := c.work[topicID]
	if work == nil {
		work = &topicWork{created: map[int64]bool{}, revised: map[int64]bool{}, reactions: map[int64]int{}}
		c.work[topicID] = work
	}
	add(work)
	if !work.scheduled && !work.busy {
		work.scheduled = true
		time.AfterFunc(delay, func() { c.doWork(ctx, topicID) })
	}
}

func (c *DiscourseClient) doWork(ctx context.Context, topicID int64) {
	c.mu.Lock()
	work := c.work[topicID]
	todo := *work
	*work = topicWork{created: map[int64]bool{}, revised: map[int64]bool{}, reactions: map[int64]int{}, busy: true}
	c.mu.Unlock()

	log := zerolog.Ctx(ctx).With().Int64("topic_id", topicID).Logger()
	if ctx.Err() == nil {
		c.creating.RLock()
		err := c.fetchWork(log.WithContext(ctx), topicID, &todo)
		c.creating.RUnlock()
		if err != nil && ctx.Err() == nil {
			log.Err(err).Msg("Failed to fetch what changed in a topic")
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	work.busy = false
	if len(work.created)+len(work.revised)+len(work.reactions) > 0 || work.catchUp || work.follow {
		work.scheduled = true
		time.AfterFunc(workDelay, func() { c.doWork(ctx, topicID) })
	} else {
		delete(c.work, topicID)
	}
}

func (c *DiscourseClient) hasRoom(ctx context.Context, key networkid.PortalKey) bool {
	portal, err := c.Main.Bridge.GetExistingPortalByKey(ctx, key)
	return err == nil && portal != nil && portal.MXID != ""
}

func (c *DiscourseClient) fetchWork(ctx context.Context, topicID int64, work *topicWork) error {
	key := c.portalKey(kindTopic, topicID)
	if !c.hasRoom(ctx, key) {
		if work.follow && !slices.Contains(c.meta().HiddenTopics, topicID) {
			c.resyncTopic(topicID, time.Now(), true, work.viaCategory)
		}
		return nil
	}
	c.followTopicUpdates(topicID, -1)
	if work.catchUp && len(work.created) == 0 {
		c.dropCachedTopic(topicID)
		c.resyncTopic(topicID, time.Now(), false, false)
	}
	c.dropOwn(work.created, false)
	c.dropOwn(work.revised, true)
	var ids []int64
	for _, set := range []map[int64]bool{work.created, work.revised} {
		for postID := range set {
			if !slices.Contains(ids, postID) {
				ids = append(ids, postID)
			}
		}
	}
	for postID := range work.reactions {
		if !slices.Contains(ids, postID) {
			ids = append(ids, postID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	posts, err := c.API.Posts(ctx, discourse.PriorityLive, topicID, ids)
	if err != nil {
		return err
	}
	for _, post := range posts {
		c.remember(post.Author())
		c.remember(post.MentionedUsers...)
		if work.revised[post.ID] {
			c.queueRevision(post)
		}
		if work.created[post.ID] {
			c.queuePost(post)
		}
		if _, ok := work.reactions[post.ID]; ok {
			c.queueReactions(ctx, post)
		}
	}
	return nil
}

func (c *DiscourseClient) postEvent(evtType bridgev2.RemoteEventType, post *discourse.Post) simplevent.EventMeta {
	return simplevent.EventMeta{
		Type:        evtType,
		PortalKey:   c.portalKey(kindTopic, post.TopicID),
		Sender:      c.sender(post.UserID),
		Timestamp:   post.CreatedAt,
		StreamOrder: int64(post.PostNumber),
		LogContext: func(l zerolog.Context) zerolog.Context {
			return l.Int64("post_id", post.ID).Int("post_number", post.PostNumber)
		},
	}
}

func isGone(post *discourse.Post) bool {
	return post.UserDeleted || post.DeletedAt != nil
}

func (c *DiscourseClient) queuePost(post *discourse.Post) {
	if isGone(post) {
		return
	}
	c.UserLogin.QueueRemoteEvent(&simplevent.Message[*discourse.Post]{
		EventMeta:          c.postEvent(bridgev2.RemoteEventMessage, post),
		Data:               post,
		ID:                 makePostID(post.TopicID, post.PostNumber),
		ConvertMessageFunc: c.convertPost,
	})
}

func (c *DiscourseClient) queueRevision(post *discourse.Post) {
	target := makePostID(post.TopicID, post.PostNumber)
	if isGone(post) {
		c.UserLogin.QueueRemoteEvent(&simplevent.MessageRemove{
			EventMeta:     c.postEvent(bridgev2.RemoteEventMessageRemove, post),
			TargetMessage: target,
		})
		return
	}
	meta := c.postEvent(bridgev2.RemoteEventEdit, post)
	meta.Timestamp = post.UpdatedAt
	c.UserLogin.QueueRemoteEvent(&simplevent.Message[*discourse.Post]{
		EventMeta:     meta,
		Data:          post,
		ID:            target,
		TargetMessage: target,
		ConvertEditFunc: func(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message, post *discourse.Post) (*bridgev2.ConvertedEdit, error) {
			converted, err := c.convertPost(ctx, portal, intent, post)
			if err != nil {
				return nil, err
			}
			return c.makeEdit(existing, converted, post.UserID == c.userID)
		},
	})
}

// ---- reactions ----

// singleReaction is the slot for a reaction to a post: everyone has only one.
const singleReaction = networkid.EmojiID("")

func reactionChar(name string) string {
	if char, ok := discourse.EmojiChar(name); ok {
		return char
	}
	return ":" + name + ":"
}

// reactionsTo lists who reacted to a post, which takes a request.
func (c *DiscourseClient) reactionsTo(ctx context.Context, priority discourse.Priority, post *discourse.Post) (*bridgev2.ReactionSyncData, error) {
	data := &bridgev2.ReactionSyncData{Users: map[networkid.UserID]*bridgev2.ReactionSyncUser{}, HasAllUsers: true}
	if !post.HasReactions() {
		return data, nil
	}
	settings := c.forumSettings()
	var groups []*discourse.ReactionUsers
	if settings.ReactionsEnabled {
		var err error
		if groups, err = c.API.ReactionUsers(ctx, priority, post.ID); err != nil {
			return nil, err
		}
	} else {
		likers, err := c.API.Likers(ctx, priority, post.ID)
		if err != nil {
			return nil, err
		}
		likers.Reaction = "heart"
		groups = append(groups, likers)
	}
	lookups := 0
	for _, group := range groups {
		if !group.Complete {
			data.HasAllUsers = false
		}
		for _, user := range group.Users {
			if user.ID == 0 {
				// The reactions plugin leaves out the ID.
				c.mu.Lock()
				known := c.byUsername[lower(user.Username)]
				c.mu.Unlock()
				if known == nil {
					if lookups++; lookups > 10 {
						data.HasAllUsers = false
						continue
					}
					var err error
					if known, err = c.userByName(ctx, user.Username); err != nil {
						data.HasAllUsers = false
						continue
					}
				}
				user = known
			} else {
				c.remember(user)
			}
			sender := c.sender(user.ID)
			data.Users[sender.Sender] = &bridgev2.ReactionSyncUser{
				HasAllReactions: true,
				Reactions: []*bridgev2.BackfillReaction{{
					Sender: sender, EmojiID: singleReaction, Emoji: reactionChar(group.Reaction),
				}},
			}
		}
	}
	return data, nil
}

func (c *DiscourseClient) queueReactions(ctx context.Context, post *discourse.Post) {
	data, err := c.reactionsTo(ctx, discourse.PriorityLive, post)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Int64("post_id", post.ID).Msg("Failed to fetch reactions")
		return
	}
	meta := c.postEvent(bridgev2.RemoteEventReactionSync, post)
	meta.Timestamp = time.Now()
	c.UserLogin.QueueRemoteEvent(&simplevent.ReactionSync{
		EventMeta:     meta,
		TargetMessage: makePostID(post.TopicID, post.PostNumber),
		Reactions:     data,
	})
}

// ---- topic details ----

// getTopic fetches a topic with its latest posts. Making a room asks for the
// same topic twice in a row, so the answer is kept for a moment.
func (c *DiscourseClient) getTopic(ctx context.Context, topicID int64) (*discourse.Topic, error) {
	c.mu.Lock()
	cached, ok := c.topics[topicID]
	c.mu.Unlock()
	if ok && time.Since(cached.at) < topicCacheTime {
		return cached.topic, nil
	}
	// Any number past the end gives the last posts.
	topic, err := c.API.Topic(ctx, c.priority(), topicID, 1_000_000)
	if err != nil {
		return nil, err
	}
	c.rememberTopic(topic)
	return topic, nil
}

func (c *DiscourseClient) rememberTopic(topic *discourse.Topic) {
	c.remember(topic.Details.CreatedBy)
	c.remember(topic.Details.AllowedUsers...)
	c.remember(topic.Details.Participants...)
	for _, post := range topic.PostStream.Posts {
		c.remember(post.Author())
		c.remember(post.MentionedUsers...)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.topics) >= maxCachedTopics {
		for id, cached := range c.topics {
			if time.Since(cached.at) > topicCacheTime {
				delete(c.topics, id)
			}
		}
	}
	c.topics[topic.ID] = cachedTopic{topic: topic, at: time.Now()}
}

func (c *DiscourseClient) dropCachedTopic(topicID int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.topics, topicID)
}

func (c *DiscourseClient) followTopicUpdates(topicID, position int64) {
	c.subscribe("/topic/"+itoa(topicID), position)
}

func (c *DiscourseClient) topicURL(topicID int64) string {
	return c.API.BaseURL + "/t/" + itoa(topicID)
}

// renameLevel lets the person change a room's name if they may edit the title.
func renameLevel(allowed bool) map[event.Type]int {
	if allowed {
		return map[event.Type]int{event.StateRoomName: 0}
	}
	return map[event.Type]int{event.StateRoomName: 50}
}

func (c *DiscourseClient) topicInfo(topic *discourse.Topic, viaCategory bool) *bridgev2.ChatInfo {
	title := topic.DisplayTitle()
	private := topic.Archetype == discourse.ArchetypeMessage
	description := c.topicURL(topic.ID)
	if path := c.categoryPath(topic.CategoryID); path != "" && !private {
		description = path + "\n" + description
	}
	members := &bridgev2.ChatMemberList{
		IsFull:                     private && len(topic.Details.AllowedGroups) == 0,
		ExcludeChangesFromTimeline: true,
		MemberMap:                  bridgev2.ChatMemberMap{},
	}
	members.MemberMap.Set(bridgev2.ChatMember{EventSender: c.sender(c.userID), Membership: event.MembershipJoin})
	people := topic.Details.Participants
	if private {
		people = append(slices.Clone(topic.Details.AllowedUsers), people...)
	}
	if topic.Details.CreatedBy != nil {
		people = append([]*discourse.User{topic.Details.CreatedBy}, people...)
	}
	for _, user := range people {
		if user.ID != c.userID {
			members.MemberMap.Set(bridgev2.ChatMember{
				EventSender: c.sender(user.ID), Membership: event.MembershipJoin, UserInfo: c.userInfo(user),
			})
		}
	}
	readOnly := !topic.Details.CanCreatePost
	level := 0
	if readOnly {
		level = 50
	}
	members.PowerLevels = &bridgev2.PowerLevelOverrides{EventsDefault: &level, Events: renameLevel(topic.Details.CanEdit)}

	roomType := database.RoomTypeDefault
	if private {
		roomType = database.RoomTypeGroupDM
	}
	info := &bridgev2.ChatInfo{
		Name:        &title,
		Topic:       &description,
		Members:     members,
		Type:        &roomType,
		CanBackfill: true,
		ExtraUpdates: func(_ context.Context, portal *bridgev2.Portal) bool {
			meta := portal.Metadata.(*PortalMetadata)
			old := *meta
			meta.URL, meta.Private, meta.CategoryID, meta.ReadOnly = c.topicURL(topic.ID), private, topic.CategoryID, readOnly
			meta.CheckedPost = max(meta.CheckedPost, topic.HighestPostNumber)
			meta.Draft = nil
			if viaCategory && portal.MXID == "" {
				meta.ViaCategory = true
			}
			return meta.URL != old.URL || meta.Private != old.Private || meta.CategoryID != old.CategoryID ||
				meta.ReadOnly != old.ReadOnly || meta.CheckedPost != old.CheckedPost || meta.ViaCategory != old.ViaCategory
		},
	}
	if icon := c.meta().IconURL; icon != "" && !private {
		info.Avatar = c.avatar("icon:"+icon, icon)
	}
	if c.Main.Config.MuteUnwatchedTopics && !private && topic.Details.NotificationLevel < discourse.LevelWatching {
		muted := event.MutedForever
		info.UserLocal = &bridgev2.UserLocalPortalInfo{MutedUntil: &muted, DoneOnCreate: true}
	}
	return info
}

func (c *DiscourseClient) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	kind, _, entity := parsePortalID(portal.ID)
	switch kind {
	case kindTopic:
		topic, err := c.getTopic(ctx, atoi(entity))
		if err != nil {
			return nil, err
		}
		c.followTopicUpdates(topic.ID, topic.MessageBusLastID)
		return c.topicInfo(topic, false), nil
	case kindChat:
		channel, err := c.getChannel(ctx, atoi(entity))
		if err != nil {
			return nil, err
		}
		return c.channelInfo(channel), nil
	case kindDraft:
		return c.draftInfo(portal.Metadata.(*PortalMetadata).Draft), nil
	}
	return nil, errors.New("unknown kind of room")
}

// resyncTopic makes the room for a topic, or brings an existing one up to date.
func (c *DiscourseClient) resyncTopic(topicID int64, latest time.Time, create, viaCategory bool) {
	c.UserLogin.QueueRemoteEvent(&simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatResync,
			PortalKey:    c.portalKey(kindTopic, topicID),
			CreatePortal: create,
			OnlyExisting: !create,
			LogContext:   func(l zerolog.Context) zerolog.Context { return l.Int64("topic_id", topicID) },
		},
		GetChatInfoFunc: func(ctx context.Context, _ *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
			topic, err := c.getTopic(ctx, topicID)
			if err != nil {
				return nil, err
			}
			c.followTopicUpdates(topicID, topic.MessageBusLastID)
			return c.topicInfo(topic, viaCategory), nil
		},
		LatestMessageTS: latest,
		CheckNeedsBackfillFunc: func(ctx context.Context, last *database.Message) (bool, error) {
			if last == nil {
				return true, nil
			}
			topic, err := c.getTopic(ctx, topicID)
			if err != nil {
				return false, err
			}
			_, number, ok := parsePostID(last.ID)
			return !ok || topic.HighestPostNumber > number, nil
		},
	})
}

func (c *DiscourseClient) removeTopic(topicID int64) {
	c.unsubscribe("/topic/" + itoa(topicID))
	c.UserLogin.QueueRemoteEvent(&simplevent.ChatDelete{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatDelete,
			PortalKey: c.portalKey(kindTopic, topicID),
		},
		OnlyForMe: true,
	})
}

// ---- sync ----

type foundTopic struct {
	*discourse.TopicSummary
	viaCategory bool
}

// sync looks through the person's topics and channels for what is new.
func (c *DiscourseClient) sync(ctx context.Context) {
	if !c.syncLock.TryLock() {
		return
	}
	defer c.syncLock.Unlock()
	log := zerolog.Ctx(ctx)
	if c.canChat() {
		if err := c.syncChat(ctx); err != nil && ctx.Err() == nil {
			log.Err(err).Msg("Failed to sync chat")
		}
	}
	found := map[int64]*foundTopic{}
	username := c.meta().Username
	lists := []func(func(*discourse.TopicSummary) bool) error{
		func(f func(*discourse.TopicSummary) bool) error { return c.API.Messages(ctx, username, false, f) },
		func(f func(*discourse.TopicSummary) bool) error { return c.API.Messages(ctx, username, true, f) },
		func(f func(*discourse.TopicSummary) bool) error {
			return c.API.Topics(ctx, discourse.TopicQuery{State: "watching"}, f)
		},
		func(f func(*discourse.TopicSummary) bool) error {
			return c.API.Topics(ctx, discourse.TopicQuery{State: "tracking"}, f)
		},
		func(f func(*discourse.TopicSummary) bool) error {
			return c.API.Topics(ctx, discourse.TopicQuery{Tracked: true}, f)
		},
		func(f func(*discourse.TopicSummary) bool) error {
			return c.API.Topics(ctx, discourse.TopicQuery{Posted: true}, f)
		},
	}
	for _, list := range lists {
		if err := list(c.collect(found, false, c.Main.Config.InitialTopicLimit)); err != nil {
			if ctx.Err() != nil {
				return
			}
			// One list may be missing, such as messages where they are turned off.
			log.Warn().Err(err).Msg("Failed to get a topic list")
		}
	}
	c.addTopics(ctx, found, c.Main.Config.InitialTopicLimit)

	c.mu.Lock()
	categories := slices.Clone(c.meta().AllCategories)
	c.mu.Unlock()
	for _, categoryID := range categories {
		c.syncCategory(ctx, categoryID)
	}
}

func (c *DiscourseClient) syncCategory(ctx context.Context, categoryID int64) {
	found := map[int64]*foundTopic{}
	err := c.API.Topics(ctx, discourse.TopicQuery{CategoryID: categoryID}, c.collect(found, true, categoryTopicLimit))
	if err != nil && ctx.Err() == nil {
		zerolog.Ctx(ctx).Err(err).Int64("category_id", categoryID).Msg("Failed to get the topics of a category")
	}
	c.addTopics(ctx, found, categoryTopicLimit)
}

// syncPosted looks for topics the person joined in a browser.
func (c *DiscourseClient) syncPosted(ctx context.Context) {
	found := map[int64]*foundTopic{}
	err := c.API.Topics(ctx, discourse.TopicQuery{Posted: true}, c.collect(found, false, 30))
	if err != nil && ctx.Err() == nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to get the topics posted in")
	}
	c.addTopics(ctx, found, 30)
}

// collect gathers a list's topics until they are too old or enough.
func (c *DiscourseClient) collect(found map[int64]*foundTopic, viaCategory bool, limit int) func(*discourse.TopicSummary) bool {
	oldest := time.Now().AddDate(0, 0, -max(c.Main.Config.MaxTopicAgeDays, 1))
	seen, old := 0, 0
	return func(topic *discourse.TopicSummary) bool {
		if topic.BumpedAt.Before(oldest) {
			// Pinned topics come first whatever their age.
			old++
			return old < 10
		}
		if topic.NotificationLevel != nil && *topic.NotificationLevel == discourse.LevelMuted {
			return true
		}
		if existing := found[topic.ID]; existing == nil {
			found[topic.ID] = &foundTopic{TopicSummary: topic, viaCategory: viaCategory}
		}
		seen++
		return seen < max(limit, 1)
	}
}

func (c *DiscourseClient) addTopics(ctx context.Context, found map[int64]*foundTopic, limit int) {
	topics := make([]*foundTopic, 0, len(found))
	for _, topic := range found {
		topics = append(topics, topic)
	}
	slices.SortFunc(topics, func(a, b *foundTopic) int { return b.BumpedAt.Compare(a.BumpedAt) })
	hidden := c.meta().HiddenTopics
	created := 0
	c.creating.RLock()
	defer c.creating.RUnlock()
	for _, topic := range topics {
		portal, err := c.Main.Bridge.GetExistingPortalByKey(ctx, c.portalKey(kindTopic, topic.ID))
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to look up a room")
			continue
		}
		muted := c.isMuted(topic)
		if portal == nil || portal.MXID == "" {
			if created < limit && !muted && !slices.Contains(hidden, topic.ID) {
				created++
				c.resyncTopic(topic.ID, topic.LastPostedAt, true, topic.viaCategory)
			}
			continue
		}
		if muted {
			c.removeTopic(topic.ID)
			continue
		}
		meta := portal.Metadata.(*PortalMetadata)
		c.followTopicUpdates(topic.ID, -1)
		if topic.HighestPostNumber > meta.CheckedPost {
			c.resyncTopic(topic.ID, topic.LastPostedAt, false, false)
		} else if topic.LastReadNumber > 0 {
			c.queueTopicRead(topic.ID, topic.LastReadNumber)
		}
	}
}

func (c *DiscourseClient) queueTopicRead(topicID int64, postNumber int) {
	c.noteRead(c.portalKey(kindTopic, topicID), 0, int64(postNumber))
	c.UserLogin.QueueRemoteEvent(&simplevent.Receipt{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventReadReceipt,
			PortalKey:    c.portalKey(kindTopic, topicID),
			Sender:       c.sender(c.userID),
			OnlyExisting: true,
		},
		LastTarget:          makePostID(topicID, postNumber),
		ReadUpToStreamOrder: int64(postNumber),
	})
}

// ---- history ----

// fetchPosts serves FetchMessages for topics.
func (c *DiscourseClient) fetchPosts(ctx context.Context, params bridgev2.FetchMessagesParams, topicID int64) (*bridgev2.FetchMessagesResponse, error) {
	topic, err := c.getTopic(ctx, topicID)
	if discourse.IsStatus(err, http.StatusNotFound, http.StatusForbidden) {
		return &bridgev2.FetchMessagesResponse{Forward: params.Forward}, nil
	} else if err != nil {
		return nil, err
	}
	ids, more := pickPosts(topic.PostStream.Stream, params)
	if more && params.AnchorMessage == nil && !c.Main.Bridge.Config.Backfill.Queue.Enabled {
		// Nothing will fill in the rest later. The opening post says what the
		// topic is about, so it is worth more than the oldest of the others.
		ids = append([]int64{topic.PostStream.Stream[0]}, ids[1:]...)
	}
	have := map[int64]*discourse.Post{}
	for _, post := range topic.PostStream.Posts {
		have[post.ID] = post
	}
	var missing []int64
	for _, postID := range ids {
		if have[postID] == nil {
			missing = append(missing, postID)
		}
	}
	fetched, err := c.API.Posts(ctx, c.priority(), topicID, missing)
	if err != nil {
		return nil, err
	}
	for _, post := range fetched {
		c.remember(post.Author())
		c.remember(post.MentionedUsers...)
		have[post.ID] = post
	}
	resp := &bridgev2.FetchMessagesResponse{Forward: params.Forward, HasMore: more}
	for _, postID := range ids {
		post := have[postID]
		if post == nil || isGone(post) {
			continue
		}
		message, err := c.backfillPost(ctx, params.Portal, post)
		if err != nil {
			return nil, err
		}
		resp.Messages = append(resp.Messages, message)
		if params.Forward && post.PostNumber == topic.LastReadNumber {
			resp.ReadUpTo = post.CreatedAt
		}
	}
	if params.Forward {
		c.noteRead(params.Portal.PortalKey, 0, int64(topic.LastReadNumber))
		resp.MarkRead = topic.LastReadNumber >= topic.HighestPostNumber
		c.addRecentReactions(ctx, resp.Messages, have)
	}
	return resp, nil
}

// pickPosts chooses which posts to load from a topic's full list.
func pickPosts(stream []int64, params bridgev2.FetchMessagesParams) (ids []int64, more bool) {
	count := params.Count
	if count <= 0 {
		count = 50
	}
	if params.AnchorMessage != nil {
		var anchor int64
		if meta, ok := params.AnchorMessage.Metadata.(*MessageMetadata); ok {
			anchor = meta.PostID
		}
		// The anchor itself may have been deleted since. Post IDs grow with time.
		at, found := slices.BinarySearch(stream, anchor)
		if params.Forward {
			if found {
				at++
			}
			stream = stream[at:]
		} else {
			stream = stream[:at]
		}
	}
	if len(stream) > count {
		return stream[len(stream)-count:], true
	}
	return stream, false
}

func (c *DiscourseClient) backfillPost(ctx context.Context, portal *bridgev2.Portal, post *discourse.Post) (*bridgev2.BackfillMessage, error) {
	sender := c.sender(post.UserID)
	intent, ok := portal.GetIntentFor(ctx, sender, c.UserLogin, bridgev2.RemoteEventMessage)
	if !ok {
		return nil, bridgev2.ErrFailedToGetIntent
	}
	converted, err := c.convertPost(ctx, portal, intent, post)
	if err != nil {
		return nil, err
	}
	message := &bridgev2.BackfillMessage{
		ConvertedMessage: converted,
		Sender:           sender,
		ID:               makePostID(post.TopicID, post.PostNumber),
		Timestamp:        post.CreatedAt,
		StreamOrder:      int64(post.PostNumber),
	}
	mine := ""
	if post.CurrentUserReaction != nil {
		mine = post.CurrentUserReaction.ID
	} else if _, liked := post.Likes(); liked {
		mine = "heart"
	}
	if mine != "" {
		message.Reactions = append(message.Reactions, &bridgev2.BackfillReaction{
			Sender: c.sender(c.userID), EmojiID: singleReaction, Emoji: reactionChar(mine), Timestamp: post.CreatedAt,
		})
	}
	for _, poll := range post.Polls {
		if votes := post.Votes(poll.Name); len(votes) > 0 {
			part := pollPartID(poll.Name)
			message.PollVotes = append(message.PollVotes, &bridgev2.BackfillPollVote{
				TargetPart: &part, Timestamp: post.CreatedAt, Sender: c.sender(c.userID), Answers: votes,
			})
		}
	}
	return message, nil
}

// recentReactions is how many posts of a history batch get everyone's
// reactions. Each takes a request, so older ones only show the person's own
// until something about them changes.
const recentReactions = 5

func (c *DiscourseClient) addRecentReactions(ctx context.Context, messages []*bridgev2.BackfillMessage, posts map[int64]*discourse.Post) {
	byNumber := map[int]*discourse.Post{}
	for _, post := range posts {
		byNumber[post.PostNumber] = post
	}
	done := 0
	for _, message := range slices.Backward(messages) {
		_, number, _ := parsePostID(message.ID)
		post := byNumber[number]
		if post == nil || !post.HasReactions() {
			continue
		}
		if done++; done > recentReactions {
			return
		}
		data, err := c.reactionsTo(ctx, discourse.PriorityBackground, post)
		if err != nil {
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to fetch reactions for history")
			return
		}
		message.Reactions = nil
		for _, user := range data.Users {
			for _, reaction := range user.Reactions {
				reaction.Timestamp = post.CreatedAt
				message.Reactions = append(message.Reactions, reaction)
			}
		}
	}
}
