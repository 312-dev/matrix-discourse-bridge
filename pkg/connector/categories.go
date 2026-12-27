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
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"github.com/312-dev/matrix-discourse-bridge/pkg/discourse"
)

// categoryInfo describes a category to an app that offers the choice.
type categoryInfo struct {
	ID       int64  `json:"id"`
	ParentID int64  `json:"parent_id,omitempty"`
	Name     string `json:"name"`
	Path     string `json:"path"`
	Color    string `json:"color,omitempty"`
	Topics   int    `json:"topics"`
	// Level is the person's own setting on the forum.
	Level string `json:"level"`
	// All is whether every topic of the category is followed.
	All bool `json:"all"`
	// CanStartTopics and PortalID are for making a topic: the latter goes into
	// create_group as the parent's ID.
	CanStartTopics bool               `json:"can_start_topics"`
	PortalID       networkid.PortalID `json:"portal_id"`
}

var levelNames = map[int]string{
	discourse.LevelMuted: "muted", discourse.LevelRegular: "regular",
	discourse.LevelTracking: "tracking", discourse.LevelWatching: "watching",
	4: "watching_first_post",
}

func levelName(category *discourse.Category) string {
	if category.NotificationLevel == nil {
		return "regular"
	}
	return cmp.Or(levelNames[*category.NotificationLevel], "regular")
}

// isMuted reports whether a topic is only in the person's lists because they
// posted in it, while they muted its category on the forum.
func (c *DiscourseClient) isMuted(topic *foundTopic) bool {
	if topic.viaCategory || topic.Archetype == discourse.ArchetypeMessage || c.followsAll(topic.CategoryID) {
		return false
	}
	if topic.NotificationLevel != nil && *topic.NotificationLevel > discourse.LevelRegular {
		return false
	}
	category := c.category(topic.CategoryID)
	if category == nil || category.NotificationLevel == nil || *category.NotificationLevel != discourse.LevelMuted {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !slices.Contains(c.meta().AddedTopics, topic.ID)
}

func (c *DiscourseClient) listCategories() []*categoryInfo {
	c.mu.Lock()
	categories := make([]*discourse.Category, 0, len(c.categories))
	for _, category := range c.categories {
		categories = append(categories, category)
	}
	c.mu.Unlock()
	list := make([]*categoryInfo, 0, len(categories))
	for _, category := range categories {
		list = append(list, &categoryInfo{
			ID: category.ID, ParentID: category.ParentCategoryID, Name: category.Name,
			Path: c.categoryPath(category.ID), Color: category.Color, Topics: category.TopicCount,
			Level: levelName(category), All: c.followsAll(category.ID),
			CanStartTopics: canStartTopics(category), PortalID: makePortalID(kindCategory, c.forum, itoa(category.ID)),
		})
	}
	slices.SortFunc(list, func(a, b *categoryInfo) int {
		return cmp.Compare(strings.ToLower(a.Path), strings.ToLower(b.Path))
	})
	return list
}

// followCategory switches following every topic of a category on or off.
func (c *DiscourseClient) followCategory(ctx context.Context, categoryID int64, all bool) error {
	c.mu.Lock()
	meta := c.meta()
	had := slices.Contains(meta.AllCategories, categoryID)
	if all && !had {
		meta.AllCategories = append(meta.AllCategories, categoryID)
	} else if !all {
		meta.AllCategories = slices.DeleteFunc(meta.AllCategories, func(id int64) bool { return id == categoryID })
	}
	c.mu.Unlock()
	if had == all {
		return nil
	}
	if err := c.UserLogin.Save(ctx); err != nil {
		return err
	}
	background := c.UserLogin.Log.WithContext(c.Main.Bridge.BackgroundCtx)
	if all {
		go c.syncCategory(background, categoryID)
	} else {
		go c.dropCategory(background, categoryID)
	}
	return nil
}

// dropCategory removes the rooms that were only there for their category.
func (c *DiscourseClient) dropCategory(ctx context.Context, categoryID int64) {
	portals, err := c.Main.Bridge.DB.UserPortal.GetAllForLogin(ctx, c.UserLogin.UserLogin)
	if err != nil {
		c.UserLogin.Log.Err(err).Msg("Failed to list rooms")
		return
	}
	for _, userPortal := range portals {
		portal, err := c.Main.Bridge.GetExistingPortalByKey(ctx, userPortal.Portal)
		if err != nil || portal == nil {
			continue
		}
		kind, _, entity := parsePortalID(portal.ID)
		meta := portal.Metadata.(*PortalMetadata)
		if kind == kindTopic && meta.ViaCategory && meta.CategoryID == categoryID {
			c.removeTopic(atoi(entity))
		}
	}
}

var topicPath = regexp.MustCompile(`/t/(?:[^/]+/)?(\d+)(?:/|$|\?)`)

// topicFromLink reads the topic out of an address on this forum.
func (c *DiscourseClient) topicFromLink(address string) (int64, bool) {
	rest, ok := strings.CutPrefix(address, c.API.BaseURL)
	if !ok {
		return 0, false
	}
	match := topicPath.FindStringSubmatch(rest)
	if match == nil {
		return 0, false
	}
	return atoi(match[1]), true
}

func (c *DiscourseClient) followTopic(ctx context.Context, topicID int64) error {
	c.mu.Lock()
	meta := c.meta()
	meta.HiddenTopics = slices.DeleteFunc(meta.HiddenTopics, func(id int64) bool { return id == topicID })
	if !slices.Contains(meta.AddedTopics, topicID) {
		meta.AddedTopics = append(meta.AddedTopics, topicID)
	}
	c.mu.Unlock()
	if err := c.UserLogin.Save(ctx); err != nil {
		return err
	}
	c.resyncTopic(topicID, time.Now(), true, false)
	return nil
}

// ---- commands ----

var helpSection = commands.HelpSection{Name: "Forums", Order: 20}

var commandCategories = &commands.FullHandler{
	Func: func(ce *commands.Event) {
		for _, login := range ce.User.GetUserLogins() {
			c, ok := login.Client.(*DiscourseClient)
			if !ok {
				continue
			}
			var sb strings.Builder
			fmt.Fprintf(&sb, "**%s**\n\n", c.meta().ForumTitle)
			for _, category := range c.listCategories() {
				note := ""
				if category.All {
					note = " (all topics)"
				} else if category.Level == "watching" || category.Level == "tracking" {
					note = " (" + category.Level + ")"
				}
				fmt.Fprintf(&sb, "* `%d` %s%s\n", category.ID, category.Path, note)
			}
			ce.Reply("%s", sb.String())
		}
	},
	Name: "categories",
	Help: commands.HelpMeta{Section: helpSection, Description: "List your forums' categories and which you follow"},

	RequiresLogin: true,
}

var commandFollow = &commands.FullHandler{
	Func: func(ce *commands.Event) { switchFollow(ce, true) },
	Name: "follow",
	Help: commands.HelpMeta{
		Section:     helpSection,
		Description: "Get every topic of a category, or one topic",
		Args:        "<_category number or name_ | _topic link_>",
	},
	RequiresLogin: true,
}

var commandUnfollow = &commands.FullHandler{
	Func: func(ce *commands.Event) { switchFollow(ce, false) },
	Name: "unfollow",
	Help: commands.HelpMeta{
		Section:     helpSection,
		Description: "Go back to only the topics you watch, track or post in",
		Args:        "<_category number or name_>",
	},
	RequiresLogin: true,
}

func switchFollow(ce *commands.Event, follow bool) {
	wanted := strings.TrimSpace(ce.RawArgs)
	if wanted == "" {
		ce.Reply("Usage: `$cmdprefix %s <category or topic link>`", ce.Command)
		return
	}
	type match struct {
		client   *DiscourseClient
		category *categoryInfo
	}
	var matches []match
	for _, login := range ce.User.GetUserLogins() {
		c, ok := login.Client.(*DiscourseClient)
		if !ok {
			continue
		}
		if topicID, ok := c.topicFromLink(wanted); ok && follow {
			if err := c.followTopic(ce.Ctx, topicID); err != nil {
				ce.Reply("Failed to add the topic: %v", err)
				return
			}
			ce.Reply("Adding the topic.")
			return
		}
		for _, category := range c.listCategories() {
			if strconv.FormatInt(category.ID, 10) == wanted || strings.EqualFold(category.Name, wanted) || strings.EqualFold(category.Path, wanted) {
				matches = append(matches, match{c, category})
			}
		}
	}
	switch len(matches) {
	case 0:
		ce.Reply("No category matches. `$cmdprefix categories` lists them.")
		return
	case 1:
	default:
		var names []string
		for _, m := range matches {
			names = append(names, fmt.Sprintf("%s on %s (`%d`)", m.category.Path, m.client.meta().ForumTitle, m.category.ID))
		}
		ce.Reply("More than one category matches: %s", strings.Join(names, ", "))
		return
	}
	if err := matches[0].client.followCategory(ce.Ctx, matches[0].category.ID, follow); err != nil {
		ce.Reply("Failed to save that: %v", err)
		return
	}
	if follow {
		ce.Reply("Following every topic in %s.", matches[0].category.Path)
	} else {
		ce.Reply("No longer following every topic in %s.", matches[0].category.Path)
	}
}

// ---- provisioning ----

// addProvisioningRoutes gives apps the category switch:
//
//	GET /_matrix/provision/v3/discourse/categories?login_id=...
//	PUT /_matrix/provision/v3/discourse/categories/{id}?login_id=...  {"all": true}
func (dc *DiscourseConnector) addProvisioningRoutes() {
	matrix, ok := dc.Bridge.Matrix.(bridgev2.MatrixConnectorWithProvisioning)
	if !ok || matrix.GetProvisioning() == nil || matrix.GetProvisioning().GetRouter() == nil {
		return
	}
	prov := matrix.GetProvisioning()
	client := func(w http.ResponseWriter, r *http.Request) *DiscourseClient {
		login := prov.GetLoginForRequest(w, r)
		if login == nil {
			return nil
		}
		c, ok := login.Client.(*DiscourseClient)
		if !ok {
			mautrix.MNotFound.WithMessage("Login not found").Write(w)
			return nil
		}
		return c
	}
	prov.GetRouter().HandleFunc("GET /v3/discourse/categories", func(w http.ResponseWriter, r *http.Request) {
		if c := client(w, r); c != nil {
			writeJSON(w, map[string]any{"forum": c.meta().ForumTitle, "categories": c.listCategories()})
		}
	})
	prov.GetRouter().HandleFunc("PUT /v3/discourse/categories/{id}", func(w http.ResponseWriter, r *http.Request) {
		c := client(w, r)
		if c == nil {
			return
		}
		categoryID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || c.category(categoryID) == nil {
			mautrix.MNotFound.WithMessage("Category not found").Write(w)
			return
		}
		var body struct {
			All *bool `json:"all"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body) != nil || body.All == nil {
			mautrix.MBadJSON.WithMessage("Expected {\"all\": true or false}").Write(w)
			return
		}
		if err = c.followCategory(r.Context(), categoryID, *body.All); err != nil {
			mautrix.MUnknown.WithMessage("Failed to save the choice").Write(w)
			return
		}
		writeJSON(w, map[string]any{"id": categoryID, "all": *body.All})
	})
}

func writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}
