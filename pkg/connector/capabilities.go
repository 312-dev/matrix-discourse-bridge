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
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"

	"github.com/312-dev/matrix-discourse-bridge/pkg/discourse"
)

func (dc *DiscourseConnector) GetBridgeInfoVersion() (info, capabilities int) { return 1, 1 }

func (dc *DiscourseConnector) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	return &bridgev2.NetworkGeneralCapabilities{
		// Discourse forgets that someone types after a minute.
		TypingRepeatInterval: 40 * time.Second,
		Provisioning: bridgev2.ProvisioningCapabilities{
			ResolveIdentifier: bridgev2.ResolveIdentifierCapabilities{CreateDM: true, LookupUsername: true, Search: true},
			GroupCreation: map[string]bridgev2.GroupTypeCapabilities{
				groupTopic: {
					TypeDescription: "a topic",
					Name:            bridgev2.GroupFieldCapability{Allowed: true, Required: true, MaxLength: 1000},
					Parent:          bridgev2.GroupFieldCapability{Allowed: true},
				},
				groupMessage: {
					TypeDescription: "a personal message",
					Name:            bridgev2.GroupFieldCapability{Allowed: true, Required: true, MaxLength: 1000},
					Participants:    bridgev2.GroupFieldCapability{Allowed: true, Required: true, MinLength: 1},
				},
				groupChat: {
					TypeDescription: "a group chat",
					Name:            bridgev2.GroupFieldCapability{Allowed: true, MaxLength: 1000},
					Participants:    bridgev2.GroupFieldCapability{Allowed: true, Required: true, MinLength: 1},
				},
			},
		},
	}
}

func capabilityID(name string) string { return "dev.312.discourse." + name + ".2026_12_26" }

func fileFeatures(maxSize int64, maxCaption int) event.FileFeatureMap {
	any := func(mimeType string) *event.FileFeatures {
		return &event.FileFeatures{
			MimeTypes:        map[string]event.CapabilitySupportLevel{mimeType: event.CapLevelFullySupported},
			Caption:          event.CapLevelFullySupported,
			MaxCaptionLength: maxCaption,
			MaxSize:          maxSize,
		}
	}
	return event.FileFeatureMap{
		event.MsgImage: any("image/*"), event.MsgVideo: any("video/*"), event.MsgAudio: any("audio/*"),
		event.MsgFile: any("*/*"), event.CapMsgGIF: any("image/gif"), event.CapMsgSticker: any("image/*"),
		event.CapMsgVoice: any("audio/*"),
	}
}

func formatting() event.FormattingFeatureMap {
	features := event.FormattingFeatureMap{}
	for _, feature := range []event.FormattingFeature{
		event.FmtBold, event.FmtItalic, event.FmtUnderline, event.FmtStrikethrough, event.FmtInlineCode,
		event.FmtCodeBlock, event.FmtSyntaxHighlighting, event.FmtBlockquote, event.FmtInlineLink, event.FmtUserLink,
		event.FmtUnorderedList, event.FmtOrderedList, event.FmtListStart, event.FmtListJumpValue, event.FmtSpoiler,
		event.FmtHeaders, event.FmtHorizontalLine,
	} {
		features[feature] = event.CapLevelFullySupported
	}
	return features
}

func (c *DiscourseClient) GetCapabilities(_ context.Context, portal *bridgev2.Portal) *event.RoomFeatures {
	settings := c.forumSettings()
	maxSize := settings.MaxAttachmentSizeKB * 1024
	kind, _, _ := parsePortalID(portal.ID)
	if kind == kindChat {
		maxText := settings.ChatMaxLength
		if maxText == 0 {
			maxText = 6000
		}
		features := &event.RoomFeatures{
			Formatting:           formatting(),
			File:                 fileFeatures(maxSize, maxText),
			MaxTextLength:        maxText,
			Reply:                event.CapLevelFullySupported,
			Thread:               event.CapLevelFullySupported,
			Edit:                 event.CapLevelFullySupported,
			Delete:               event.CapLevelFullySupported,
			Reaction:             event.CapLevelFullySupported,
			Poll:                 event.CapLevelRejected,
			LocationMessage:      event.CapLevelRejected,
			ReadReceipts:         true,
			TypingNotifications:  true,
			DeleteChat:           true,
			CustomEmojiReactions: false,
		}
		if !portal.Metadata.(*PortalMetadata).Threading {
			features.Thread = event.CapLevelPartialSupport
		}
		return features
	}
	maxText := settings.MaxPostLength
	if maxText == 0 {
		maxText = 32000
	}
	features := &event.RoomFeatures{
		Formatting:      formatting(),
		File:            fileFeatures(maxSize, maxText),
		State:           event.StateFeatureMap{event.StateRoomName.Type: {Level: event.CapLevelFullySupported}},
		MaxTextLength:   maxText,
		Reply:           event.CapLevelFullySupported,
		Thread:          event.CapLevelUnsupported,
		Edit:            event.CapLevelFullySupported,
		Delete:          event.CapLevelFullySupported,
		Reaction:        event.CapLevelFullySupported,
		ReactionCount:   1,
		Poll:            event.CapLevelFullySupported,
		PollResultsAPI:  true,
		PollMaxOptions:  20,
		PollHiddenVotes: event.CapLevelFullySupported,
		LocationMessage: event.CapLevelRejected,
		ReadReceipts:    true,
		DeleteChat:      true,
	}
	for _, name := range postReactions(settings) {
		if char, ok := discourse.EmojiChar(name); ok {
			features.AllowedReactions = append(features.AllowedReactions, char)
		}
	}
	return features
}
