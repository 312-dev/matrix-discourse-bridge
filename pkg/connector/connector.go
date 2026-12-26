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

// Package connector implements the Discourse side of a mautrix bridge: forum
// topics, personal messages, chat channels and direct messages as Matrix rooms.
package connector

import (
	"context"
	"net/http"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/312-dev/matrix-discourse-bridge/pkg/discourse"
)

type DiscourseConnector struct {
	Bridge *bridgev2.Bridge
	Config Config

	http        *http.Client
	maxFileSize int64
}

var (
	_ bridgev2.NetworkConnector               = (*DiscourseConnector)(nil)
	_ bridgev2.MaxFileSizeingNetwork          = (*DiscourseConnector)(nil)
	_ bridgev2.IdentifierValidatingNetwork    = (*DiscourseConnector)(nil)
	_ bridgev2.PortalBridgeInfoFillingNetwork = (*DiscourseConnector)(nil)
)

func (dc *DiscourseConnector) Init(bridge *bridgev2.Bridge) {
	dc.Bridge = bridge
	dc.maxFileSize = 50 << 20
	if proc, ok := bridge.Commands.(*commands.Processor); ok {
		proc.AddHandlers(commandCategories, commandFollow, commandUnfollow)
	}
}

func (dc *DiscourseConnector) Start(context.Context) error {
	dc.http = discourse.NewHTTPClient(dc.Config.AllowPrivateAddresses)
	dc.addProvisioningRoutes()
	return nil
}

func (dc *DiscourseConnector) SetMaxFileSize(maxSize int64) {
	dc.maxFileSize = maxSize
}

func (dc *DiscourseConnector) GetName() bridgev2.BridgeName {
	return bridgev2.BridgeName{
		DisplayName:          "Discourse",
		NetworkURL:           "https://www.discourse.org",
		NetworkID:            "discourse",
		BeeperBridgeType:     "github.com/312-dev/matrix-discourse-bridge",
		DefaultPort:          29342,
		DefaultCommandPrefix: "!discourse",
	}
}

func (dc *DiscourseConnector) GetDBMetaTypes() database.MetaTypes {
	return database.MetaTypes{
		Portal:    func() any { return &PortalMetadata{} },
		Ghost:     func() any { return &GhostMetadata{} },
		Message:   func() any { return &MessageMetadata{} },
		UserLogin: func() any { return &UserLoginMetadata{} },
	}
}

func (dc *DiscourseConnector) ValidateUserID(userID networkid.UserID) bool {
	_, _, ok := parseUserID(userID)
	return ok
}

// FillPortalBridgeInfo names the forum as the network, so that rooms from
// different forums can be told apart, and links to the topic or channel.
func (dc *DiscourseConnector) FillPortalBridgeInfo(portal *bridgev2.Portal, content *event.BridgeEventContent) {
	kind, forum, _ := parsePortalID(portal.ID)
	meta := portal.Metadata.(*PortalMetadata)
	content.Channel.ExternalURL = meta.URL
	content.Network = &event.BridgeInfoSection{ID: forum, DisplayName: forum}
	if login := dc.Bridge.GetCachedUserLoginByID(portal.Receiver); login != nil {
		loginMeta := login.Metadata.(*UserLoginMetadata)
		content.Network.DisplayName = loginMeta.ForumTitle
		content.Network.ExternalURL = loginMeta.BaseURL
	}
	switch {
	case kind == kindChat:
		content.BeeperRoomTypeV2 = "chat"
	case meta.Private:
		content.BeeperRoomTypeV2 = "message"
	default:
		content.BeeperRoomTypeV2 = "topic"
	}
}

func (dc *DiscourseConnector) ghostMXID(userID networkid.UserID) id.UserID {
	return dc.Bridge.Matrix.GhostIntent(userID).GetMXID()
}
