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
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/id"

	"github.com/312-dev/matrix-discourse-bridge/pkg/discourse"
)

const (
	errSignedOut    status.BridgeStateErrorCode = "discourse-signed-out"
	errUnreachable  status.BridgeStateErrorCode = "discourse-unreachable"
	activeFor                                   = 5 * time.Minute
	saveInterval                                = time.Minute
	postedInterval                              = time.Hour
	topicCacheTime                              = 20 * time.Second
	syncDelay                                   = 5 * time.Second
	maxCachedTopics                             = 100
)

func init() {
	status.BridgeStateHumanErrors.Update(status.BridgeStateErrorMap{
		errSignedOut:   "The forum no longer accepts this sign-in. Please sign in again.",
		errUnreachable: "Could not reach the forum. Trying again.",
	})
}

type cachedTopic struct {
	topic *discourse.Topic
	at    time.Time
}

// DiscourseClient is one person's account on one forum.
type DiscourseClient struct {
	Main      *DiscourseConnector
	UserLogin *bridgev2.UserLogin
	API       *discourse.Client
	Bus       *discourse.Bus

	forum  string
	userID int64

	stopLock sync.Mutex
	stop     context.CancelFunc

	mu         sync.Mutex
	self       *discourse.CurrentUser
	settings   *discourse.Settings
	categories map[int64]*discourse.Category
	byUsername map[string]*discourse.User
	byID       map[int64]*discourse.User
	channels   map[int64]*discourse.ChatChannel
	// threads maps a chat thread to the message it started from.
	threads    map[int64]int64
	topics     map[int64]cachedTopic
	work       map[int64]*topicWork
	reads      map[networkid.PortalKey]*pendingRead
	own        map[ownAction]time.Time
	lastActive time.Time
	lastState  status.BridgeStateEvent

	// creating is held while a draft becomes a topic, so that the forum's
	// announcement of the topic does not make a second room.
	creating sync.RWMutex
	syncLock sync.Mutex
}

var (
	_ bridgev2.NetworkAPI                    = (*DiscourseClient)(nil)
	_ bridgev2.NetworkAPIWithUserID          = (*DiscourseClient)(nil)
	_ bridgev2.BackfillingNetworkAPI         = (*DiscourseClient)(nil)
	_ bridgev2.EditHandlingNetworkAPI        = (*DiscourseClient)(nil)
	_ bridgev2.PollHandlingNetworkAPI        = (*DiscourseClient)(nil)
	_ bridgev2.PollResultsFetchingNetworkAPI = (*DiscourseClient)(nil)
	_ bridgev2.ReactionHandlingNetworkAPI    = (*DiscourseClient)(nil)
	_ bridgev2.RedactionHandlingNetworkAPI   = (*DiscourseClient)(nil)
	_ bridgev2.ReadReceiptHandlingNetworkAPI = (*DiscourseClient)(nil)
	_ bridgev2.TypingHandlingNetworkAPI      = (*DiscourseClient)(nil)
	_ bridgev2.ChatViewingNetworkAPI         = (*DiscourseClient)(nil)
	_ bridgev2.RoomNameHandlingNetworkAPI    = (*DiscourseClient)(nil)
	_ bridgev2.DeleteChatHandlingNetworkAPI  = (*DiscourseClient)(nil)
	_ bridgev2.UserSearchingNetworkAPI       = (*DiscourseClient)(nil)
	_ bridgev2.GhostDMCreatingNetworkAPI     = (*DiscourseClient)(nil)
	_ bridgev2.GroupCreatingNetworkAPI       = (*DiscourseClient)(nil)
)

func (dc *DiscourseConnector) LoadUserLogin(_ context.Context, login *bridgev2.UserLogin) error {
	meta := login.Metadata.(*UserLoginMetadata)
	forum, userID, ok := parseUserID(networkid.UserID(login.ID))
	if !ok {
		return errors.New("malformed login ID")
	}
	limits := discourse.Limits{PerMinute: dc.Config.RequestsPerMinute, PerDay: dc.Config.RequestsPerDay}
	api := discourse.NewClient(dc.http, meta.BaseURL, meta.Key, discourse.NewLimiter(limits, meta.Usage))
	c := &DiscourseClient{
		Main: dc, UserLogin: login, API: api, forum: forum, userID: userID,
		settings:   &discourse.Settings{},
		categories: map[int64]*discourse.Category{},
		byUsername: map[string]*discourse.User{},
		byID:       map[int64]*discourse.User{},
		channels:   map[int64]*discourse.ChatChannel{},
		threads:    map[int64]int64{},
		topics:     map[int64]cachedTopic{},
		work:       map[int64]*topicWork{},
		reads:      map[networkid.PortalKey]*pendingRead{},
		own:        map[ownAction]time.Time{},
	}
	login.Client = c
	return nil
}

func (c *DiscourseClient) meta() *UserLoginMetadata {
	return c.UserLogin.Metadata.(*UserLoginMetadata)
}

func (c *DiscourseClient) GetUserID() networkid.UserID { return makeUserID(c.forum, c.userID) }

func (c *DiscourseClient) IsLoggedIn() bool { return c.meta().Key != "" }

func (c *DiscourseClient) IsThisUser(_ context.Context, userID networkid.UserID) bool {
	return userID == c.GetUserID()
}

func (c *DiscourseClient) portalKey(kind portalKind, entity int64) networkid.PortalKey {
	return networkid.PortalKey{ID: makePortalID(kind, c.forum, itoa(entity)), Receiver: c.UserLogin.ID}
}

func (c *DiscourseClient) sender(userID int64) bridgev2.EventSender {
	return bridgev2.EventSender{
		IsFromMe:    userID == c.userID,
		SenderLogin: makeLoginID(c.forum, userID),
		Sender:      makeUserID(c.forum, userID),
	}
}

// ---- connection ----

func (c *DiscourseClient) Connect(ctx context.Context) {
	if !c.IsLoggedIn() {
		c.setState(status.StateBadCredentials, errSignedOut, nil)
		return
	}
	c.stopLock.Lock()
	defer c.stopLock.Unlock()
	if c.stop != nil {
		c.stop()
	}
	runCtx, cancel := context.WithCancel(c.UserLogin.Log.WithContext(c.Main.Bridge.BackgroundCtx))
	c.stop = cancel
	c.setState(status.StateConnecting, "", nil)
	go c.run(runCtx)
}

func (c *DiscourseClient) Disconnect() {
	c.stopLock.Lock()
	defer c.stopLock.Unlock()
	if c.stop != nil {
		c.stop()
		c.stop = nil
		c.saveProgress(context.Background())
	}
}

func (c *DiscourseClient) LogoutRemote(ctx context.Context) {
	c.Disconnect()
	if err := c.API.Revoke(ctx); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to revoke the key on the forum")
	}
	c.meta().Key = ""
}

func (c *DiscourseClient) setState(state status.BridgeStateEvent, code status.BridgeStateErrorCode, err error) {
	c.mu.Lock()
	changed := c.lastState != state
	c.lastState = state
	c.mu.Unlock()
	if !changed {
		return
	}
	bridgeState := status.BridgeState{StateEvent: state, Error: code}
	if err != nil {
		bridgeState.Info = map[string]any{"go_error": err.Error()}
	}
	c.UserLogin.BridgeState.Send(bridgeState)
}

// run keeps the account connected until it is stopped or signed out.
func (c *DiscourseClient) run(ctx context.Context) {
	log := zerolog.Ctx(ctx)
	for attempt := 0; ctx.Err() == nil; attempt++ {
		err := c.load(ctx)
		if err == nil {
			attempt = 0
			err = c.live(ctx)
		}
		if ctx.Err() != nil {
			return
		}
		if discourse.IsStatus(err, http.StatusForbidden) && c.isSignedOut(ctx) {
			log.Warn().Msg("The forum no longer accepts the key")
			c.setState(status.StateBadCredentials, errSignedOut, err)
			return
		}
		log.Warn().Err(err).Msg("Connection to the forum failed")
		c.setState(status.StateTransientDisconnect, errUnreachable, err)
		select {
		case <-ctx.Done():
		case <-time.After(min(time.Duration(5<<min(attempt, 6))*time.Second, 5*time.Minute)):
		}
	}
}

// isSignedOut makes sure a refusal is about the key and not about one page.
func (c *DiscourseClient) isSignedOut(ctx context.Context) bool {
	_, err := c.API.CurrentUser(ctx)
	return discourse.IsStatus(err, http.StatusForbidden)
}

// load fetches what the bridge needs to know about the person and the forum.
func (c *DiscourseClient) load(ctx context.Context) error {
	self, err := c.API.CurrentUser(ctx)
	if err != nil {
		return err
	}
	settings, err := c.API.Settings(ctx)
	if err != nil {
		return err
	}
	site, err := c.API.Site(ctx)
	if err != nil {
		return err
	}
	if cfg := c.Main.Config; cfg.RequestsPerMinute == 0 || cfg.RequestsPerDay == 0 {
		version, err := c.API.Version(ctx)
		if err != nil {
			zerolog.Ctx(ctx).Debug().Err(err).Msg("The forum does not tell its version")
		}
		limits := discourse.LimitsFor(version)
		if cfg.RequestsPerMinute > 0 {
			limits.PerMinute = cfg.RequestsPerMinute
		}
		if cfg.RequestsPerDay > 0 {
			limits.PerDay = cfg.RequestsPerDay
		}
		c.API.Limiter.SetLimits(limits)
	}
	c.remember(&self.User)
	c.mu.Lock()
	c.self, c.settings = self, settings
	clear(c.categories)
	for _, category := range site.Categories {
		c.categories[category.ID] = category
	}
	c.mu.Unlock()
	return nil
}

func (c *DiscourseClient) live(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	bus := discourse.NewBus(c.API, c.meta().ClientID, c.handleBus)
	bus.Active = c.isActive
	bus.OnState = func(err error) {
		if err == nil {
			c.setState(status.StateConnected, "", nil)
		} else {
			c.setState(status.StateTransientDisconnect, errUnreachable, err)
		}
	}
	bus.Subscribe(maps.Clone(c.meta().Positions))
	uid := itoa(c.userID)
	for _, channel := range []string{
		"/latest", "/new", "/unread", "/unread/" + uid, "/delete", "/destroy", "/recover",
		"/private-message-topic-tracking-state/user/" + uid,
	} {
		bus.Subscribe(map[string]int64{channel: -1})
	}
	c.mu.Lock()
	c.Bus = bus
	canChat := c.self.HasChatEnabled
	c.mu.Unlock()
	if canChat {
		bus.Subscribe(map[string]int64{
			"/chat/new-channel": -1, "/chat/channel-edits": -1, "/chat/user-tracking-state/" + uid: -1,
		})
	}
	go c.maintain(ctx)
	return bus.Run(ctx)
}

// maintain does the periodic work: a sync at the start and every few hours,
// a look for topics the person posted in elsewhere, and saving progress.
func (c *DiscourseClient) maintain(ctx context.Context) {
	if len(c.meta().Positions) > 0 {
		// What was missed while the bridge was off comes first.
		select {
		case <-ctx.Done():
			return
		case <-time.After(syncDelay):
		}
	}
	c.sync(ctx)
	fullSync := time.NewTicker(time.Duration(max(c.Main.Config.SyncIntervalHours, 1)) * time.Hour)
	posted := time.NewTicker(postedInterval)
	save := time.NewTicker(saveInterval)
	defer fullSync.Stop()
	defer posted.Stop()
	defer save.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-fullSync.C:
			// The person may have watched or muted a category since.
			if err := c.load(ctx); err != nil && ctx.Err() == nil {
				zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to refresh the forum's settings")
			}
			c.sync(ctx)
		case <-posted.C:
			c.syncPosted(ctx)
		case <-save.C:
			c.saveProgress(ctx)
		}
	}
}

func (c *DiscourseClient) saveProgress(ctx context.Context) {
	c.mu.Lock()
	bus := c.Bus
	c.mu.Unlock()
	if bus == nil {
		return
	}
	positions := bus.Positions()
	for channel, position := range positions {
		// Typing is only worth knowing now, and -1 is not a position.
		if position < 0 || strings.HasPrefix(channel, "/presence/") {
			delete(positions, channel)
		}
	}
	usage := c.API.Limiter.Usage()
	meta := c.meta()
	if maps.Equal(meta.Positions, positions) && maps.Equal(meta.Usage, usage) {
		return
	}
	meta.Positions, meta.Usage = positions, usage
	if err := c.UserLogin.Save(ctx); err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to save progress")
	}
}

// ---- activity ----

// touch notes that the person is using the forum, which keeps the live
// connection unbroken for a while.
func (c *DiscourseClient) touch() {
	c.mu.Lock()
	wasActive := time.Since(c.lastActive) < activeFor
	c.lastActive = time.Now()
	bus := c.Bus
	c.mu.Unlock()
	if !wasActive && bus != nil {
		bus.Wake()
	}
}

func (c *DiscourseClient) isActive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Since(c.lastActive) < activeFor
}

// priority is for history and details: they can wait, unless the person is there.
func (c *DiscourseClient) priority() discourse.Priority {
	if c.isActive() {
		return discourse.PriorityLive
	}
	return discourse.PriorityBackground
}

func (c *DiscourseClient) subscribe(channel string, position int64) {
	c.mu.Lock()
	bus := c.Bus
	c.mu.Unlock()
	if bus != nil {
		bus.Subscribe(map[string]int64{channel: position})
	}
}

func (c *DiscourseClient) unsubscribe(channels ...string) {
	c.mu.Lock()
	bus := c.Bus
	c.mu.Unlock()
	if bus != nil {
		bus.Unsubscribe(channels...)
	}
}

// ---- people ----

// remember keeps a person's details from any response that has them, because
// there is no way to look someone up by ID.
func (c *DiscourseClient) remember(users ...*discourse.User) {
	for _, user := range users {
		if user == nil || user.Username == "" || user.ID == 0 {
			continue
		}
		c.mu.Lock()
		old := c.byID[user.ID]
		c.byID[user.ID] = user
		c.byUsername[strings.ToLower(user.Username)] = user
		c.mu.Unlock()
		if old != nil && *old != *user {
			go c.updateGhost(c.UserLogin.Log.WithContext(c.Main.Bridge.BackgroundCtx), user)
		}
	}
}

func (c *DiscourseClient) updateGhost(ctx context.Context, user *discourse.User) {
	ghost, err := c.Main.Bridge.GetExistingGhostByID(ctx, makeUserID(c.forum, user.ID))
	if err == nil && ghost != nil {
		ghost.UpdateInfo(ctx, c.userInfo(user))
	}
}

func (c *DiscourseClient) knownUser(userID int64) *discourse.User {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byID[userID]
}

// userByName finds a person by username, asking the forum if need be.
func (c *DiscourseClient) userByName(ctx context.Context, username string) (*discourse.User, error) {
	c.mu.Lock()
	user := c.byUsername[strings.ToLower(username)]
	c.mu.Unlock()
	if user != nil {
		return user, nil
	}
	user, err := c.API.User(ctx, username)
	if err != nil {
		return nil, err
	}
	c.remember(user)
	return user, nil
}

func (c *DiscourseClient) userInfo(user *discourse.User) *bridgev2.UserInfo {
	name := c.Main.Config.FormatDisplayname(user)
	return &bridgev2.UserInfo{
		Identifiers: []string{"discourse:" + user.Username},
		Name:        &name,
		Avatar:      c.avatar(user.AvatarTemplate, user.AvatarURL("288")),
		ExtraUpdates: func(_ context.Context, ghost *bridgev2.Ghost) bool {
			meta := ghost.Metadata.(*GhostMetadata)
			changed := meta.Username != user.Username
			meta.Username = user.Username
			return changed
		},
	}
}

func (c *DiscourseClient) avatar(avatarID, address string) *bridgev2.Avatar {
	if address == "" {
		return nil
	}
	return &bridgev2.Avatar{
		ID: networkid.AvatarID(avatarID),
		Get: func(ctx context.Context) ([]byte, error) {
			data, _, err := c.API.Download(ctx, address, 5<<20)
			return data, err
		},
	}
}

func (c *DiscourseClient) GetUserInfo(_ context.Context, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	_, userID, ok := parseUserID(ghost.ID)
	if !ok {
		return nil, nil
	}
	if user := c.knownUser(userID); user != nil {
		return c.userInfo(user), nil
	}
	return nil, nil
}

// mention resolves an @username for the text conversion.
func (c *DiscourseClient) mention(username string) (id.UserID, string, bool) {
	c.mu.Lock()
	user := c.byUsername[strings.ToLower(username)]
	c.mu.Unlock()
	if user == nil {
		return "", "", false
	}
	name := c.Main.Config.FormatDisplayname(user)
	if user.ID == c.userID {
		return c.UserLogin.UserMXID, name, true
	}
	return c.Main.ghostMXID(makeUserID(c.forum, user.ID)), name, true
}

// usernameOf is the reverse of mention.
func (c *DiscourseClient) usernameOf(ctx context.Context, mxid id.UserID) string {
	if mxid == c.UserLogin.UserMXID {
		return c.meta().Username
	}
	userID, ok := c.Main.Bridge.Matrix.ParseGhostMXID(mxid)
	if !ok {
		return ""
	}
	return c.usernameOfGhost(ctx, userID)
}

func (c *DiscourseClient) usernameOfGhost(ctx context.Context, userID networkid.UserID) string {
	forum, numeric, ok := parseUserID(userID)
	if !ok || forum != c.forum {
		return ""
	}
	if user := c.knownUser(numeric); user != nil {
		return user.Username
	}
	ghost, err := c.Main.Bridge.GetExistingGhostByID(ctx, userID)
	if err != nil || ghost == nil {
		return ""
	}
	return ghost.Metadata.(*GhostMetadata).Username
}

// ---- categories ----

func (c *DiscourseClient) category(categoryID int64) *discourse.Category {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.categories[categoryID]
}

// categoryPath is a category's name with those above it.
func (c *DiscourseClient) categoryPath(categoryID int64) string {
	var names []string
	for range 4 {
		category := c.category(categoryID)
		if category == nil {
			break
		}
		names = append(names, category.Name)
		categoryID = category.ParentCategoryID
	}
	slices.Reverse(names)
	return strings.Join(names, " \u203a ")
}

func (c *DiscourseClient) followsAll(categoryID int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return categoryID != 0 && slices.Contains(c.meta().AllCategories, categoryID)
}

// followsNew reports whether new topics in a category are for this person.
func (c *DiscourseClient) followsNew(categoryID int64) bool {
	if c.followsAll(categoryID) {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.self != nil && (slices.Contains(c.self.WatchedCategoryIDs, categoryID) ||
		slices.Contains(c.self.TrackedCategoryIDs, categoryID))
}

func (c *DiscourseClient) forumSettings() *discourse.Settings {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.settings
}
