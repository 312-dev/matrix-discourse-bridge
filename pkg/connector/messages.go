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
	"bytes"
	"context"
	"fmt"
	"html"
	"image"
	_ "image/gif"  // for the size of pictures
	_ "image/jpeg" // for the size of pictures
	_ "image/png"  // for the size of pictures
	"mime"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog"
	_ "golang.org/x/image/webp" // for the size of pictures
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"github.com/312-dev/matrix-discourse-bridge/pkg/discourse"
)

func atoi(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

func lower(s string) string { return strings.ToLower(s) }

func pollPartID(name string) networkid.PartID { return networkid.PartID("poll:" + name) }

func filePartID(address string) networkid.PartID {
	return networkid.PartID("file:" + hashText(address))
}

func (c *DiscourseClient) parseCooked(cooked string) *cookedText {
	parser := &cookedParser{
		Mention: c.mention,
		Resolve: func(address string) string {
			if resolved, err := c.API.Resolve(address); err == nil {
				return resolved
			}
			return ""
		},
	}
	return parser.Parse(cooked)
}

// actionTexts describe the entries Discourse adds to a topic for things that
// happen to it. The person who did it is the sender.
var actionTexts = map[string]string{
	"public_topic":             "made this a public topic",
	"open_topic":               "converted this to a topic",
	"private_topic":            "made this a personal message",
	"split_topic":              "split this topic",
	"invited_user":             "invited %s",
	"invited_group":            "invited %s",
	"user_left":                "left the message",
	"removed_user":             "removed %s",
	"removed_group":            "removed %s",
	"autobumped":               "This topic was bumped automatically",
	"tags_changed":             "changed the tags",
	"category_changed":         "changed the category",
	"forwarded":                "forwarded the email above",
	"autoclosed.enabled":       "closed this topic",
	"autoclosed.disabled":      "opened this topic",
	"closed.enabled":           "closed this topic",
	"closed.disabled":          "opened this topic",
	"archived.enabled":         "archived this topic",
	"archived.disabled":        "unarchived this topic",
	"pinned.enabled":           "pinned this topic",
	"pinned.disabled":          "unpinned this topic",
	"visible.enabled":          "listed this topic",
	"visible.disabled":         "unlisted this topic",
	"banner.enabled":           "made this topic a banner",
	"banner.disabled":          "removed this banner",
	"pinned_globally.enabled":  "pinned this topic everywhere",
	"pinned_globally.disabled": "unpinned this topic",
}

func actionText(post *discourse.Post) string {
	text, ok := actionTexts[post.ActionCode]
	if !ok {
		text = strings.ReplaceAll(strings.ReplaceAll(post.ActionCode, "_", " "), ".", " ")
	}
	if strings.Contains(text, "%s") {
		text = fmt.Sprintf(text, post.ActionCodeWho)
	}
	return text
}

func (c *DiscourseClient) convertPost(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, post *discourse.Post) (*bridgev2.ConvertedMessage, error) {
	text := c.parseCooked(post.Cooked)
	meta := func() *MessageMetadata {
		return &MessageMetadata{PostID: post.ID, CookedHash: hashText(post.Cooked), RawHash: hashText(post.Raw)}
	}
	polls := map[string]*discourse.Poll{}
	for _, poll := range post.Polls {
		polls[poll.Name] = poll
	}
	msg := c.makeMessage(ctx, portal, intent, text, polls, meta)
	if post.PostType == discourse.PostSmallAction {
		action := &bridgev2.ConvertedMessagePart{
			Type:       event.EventMessage,
			Content:    &event.MessageEventContent{MsgType: event.MsgNotice, Body: actionText(post)},
			DBMetadata: meta(),
		}
		if text.HTML != "" && len(msg.Parts) > 0 && msg.Parts[0].ID == "" {
			action.Content.Body += ": " + msg.Parts[0].Content.Body
			msg.Parts = msg.Parts[1:]
		}
		msg.Parts = append([]*bridgev2.ConvertedMessagePart{action}, msg.Parts...)
	}
	if len(msg.Parts) == 0 {
		msg.Parts = []*bridgev2.ConvertedMessagePart{{
			Type: event.EventMessage,
			Content: &event.MessageEventContent{
				MsgType: event.MsgNotice,
				Body:    c.topicURL(post.TopicID) + "/" + strconv.Itoa(post.PostNumber),
			},
			DBMetadata: meta(),
		}}
	}
	if post.ReplyToPostNumber > 0 && post.ReplyToPostNumber != post.PostNumber {
		msg.ReplyTo = &networkid.MessageOptionalPartID{MessageID: makePostID(post.TopicID, post.ReplyToPostNumber)}
	}
	return msg, nil
}

// makeMessage builds the parts of a message: its text, then a part for each
// file and each poll.
func (c *DiscourseClient) makeMessage(
	ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI,
	text *cookedText, polls map[string]*discourse.Poll, meta func() *MessageMetadata,
) *bridgev2.ConvertedMessage {
	msg := &bridgev2.ConvertedMessage{}
	if text.HTML != "" {
		content := &event.MessageEventContent{MsgType: event.MsgText, Body: text.Body(), Mentions: &event.Mentions{}}
		if html.EscapeString(content.Body) != text.HTML {
			content.Format, content.FormattedBody = event.FormatHTML, text.HTML
		}
		for _, mxid := range text.Mentions {
			content.Mentions.Add(mxid)
		}
		for _, card := range text.Cards {
			content.BeeperLinkPreviews = append(content.BeeperLinkPreviews, c.linkPreview(ctx, portal, intent, card))
		}
		msg.Parts = append(msg.Parts, &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: content, DBMetadata: meta()})
	}
	for _, file := range text.Files {
		msg.Parts = append(msg.Parts, &bridgev2.ConvertedMessagePart{
			ID:         filePartID(file.URL),
			Type:       event.EventMessage,
			Content:    c.bridgeFile(ctx, portal, intent, &file),
			DBMetadata: meta(),
		})
	}
	for _, name := range text.Polls {
		poll := polls[name]
		if poll == nil {
			continue
		}
		part := c.convertPoll(poll)
		pollMeta := meta()
		pollMeta.Poll = &PollMetadata{Name: name}
		part.DBMetadata = pollMeta
		msg.Parts = append(msg.Parts, part)
	}
	return msg
}

func (c *DiscourseClient) linkPreview(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, card linkCard) *event.BeeperLinkPreview {
	preview := &event.BeeperLinkPreview{
		MatchedURL: card.URL,
		LinkPreview: event.LinkPreview{
			CanonicalURL: card.URL, Title: card.Title, Description: card.Description, SiteName: card.Site,
		},
	}
	if card.ImageURL == "" {
		return preview
	}
	data, mimeType, err := c.API.Download(ctx, card.ImageURL, 5<<20)
	if err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).Msg("Failed to get the picture of a link preview")
		return preview
	}
	mimeType = detectType(data, mimeType, card.ImageURL)
	mxc, file, err := intent.UploadMedia(ctx, portal.MXID, data, "preview", mimeType)
	if err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).Msg("Failed to upload the picture of a link preview")
		return preview
	}
	preview.ImageURL, preview.ImageType, preview.ImageSize = mxc, mimeType, event.IntOrString(len(data))
	if file != nil {
		preview.ImageEncryption = file
		preview.ImageURL = file.URL
	}
	if size, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		preview.ImageWidth, preview.ImageHeight = event.IntOrString(size.Width), event.IntOrString(size.Height)
	}
	return preview
}

// detectType settles a file's type: servers often say no more than "binary".
func detectType(data []byte, claimed, name string) string {
	claimed, _, _ = strings.Cut(claimed, ";")
	if claimed != "" && claimed != "application/octet-stream" && claimed != "binary/octet-stream" {
		return claimed
	}
	if byName := mime.TypeByExtension(path.Ext(name)); byName != "" {
		byName, _, _ = strings.Cut(byName, ";")
		return byName
	}
	detected, _, _ := strings.Cut(http.DetectContentType(data), ";")
	return detected
}

// bridgeFile copies a file to Matrix. One that cannot be copied becomes a link.
func (c *DiscourseClient) bridgeFile(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, file *attachment) *event.MessageEventContent {
	name := file.fileName()
	data, mimeType, err := c.API.Download(ctx, file.URL, c.Main.maxFileSize)
	if err == nil {
		mimeType = detectType(data, mimeType, file.URL)
		if path.Ext(name) == "" {
			name += path.Ext(strings.SplitN(file.URL, "?", 2)[0])
		}
		content := &event.MessageEventContent{
			Body: name, FileName: name,
			Info: &event.FileInfo{MimeType: mimeType, Size: len(data), Width: file.Width, Height: file.Height},
		}
		switch kind, _, _ := strings.Cut(mimeType, "/"); kind {
		case "image":
			content.MsgType = event.MsgImage
			if size, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
				content.Info.Width, content.Info.Height = size.Width, size.Height
			}
		case "video":
			content.MsgType = event.MsgVideo
		case "audio":
			content.MsgType = event.MsgAudio
		default:
			content.MsgType = event.MsgFile
		}
		if content.URL, content.File, err = intent.UploadMedia(ctx, portal.MXID, data, name, mimeType); err == nil {
			return content
		}
	}
	zerolog.Ctx(ctx).Warn().Err(err).Str("file_name", name).Msg("Failed to copy a file, linking to it instead")
	return &event.MessageEventContent{
		MsgType: event.MsgNotice,
		Body:    name + ": " + file.URL,
		Format:  event.FormatHTML, FormattedBody: link(file.URL, html.EscapeString(name)),
	}
}

func (c *DiscourseClient) convertPoll(poll *discourse.Poll) *bridgev2.ConvertedMessagePart {
	question := poll.Title
	if question == "" {
		question = "Poll"
	}
	var fallback strings.Builder
	fallback.WriteString(question)
	answers := make([]map[string]any, 0, len(poll.Options))
	for i, option := range poll.Options {
		label := c.parseCooked(option.HTML).Body()
		if label == "" {
			label = fmt.Sprintf("Option %d", i+1)
		}
		answers = append(answers, map[string]any{"id": option.ID, "org.matrix.msc1767.text": label})
		fmt.Fprintf(&fallback, "\n%d. %s", i+1, label)
	}
	part := &bridgev2.ConvertedMessagePart{ID: pollPartID(poll.Name)}
	// Ranked choice and number polls with many steps do not fit Matrix's polls.
	if poll.Type == "ranked_choice" || len(answers) > 20 || len(answers) == 0 {
		part.Type = event.EventMessage
		part.Content = &event.MessageEventContent{MsgType: event.MsgText, Body: fallback.String()}
		return part
	}
	selections := 1
	if poll.Type == "multiple" {
		selections = len(answers)
		if poll.Max > 0 {
			selections = min(poll.Max, len(answers))
		}
	}
	kind := "org.matrix.msc3381.poll.disclosed"
	if poll.Results != "" && poll.Results != "always" && poll.Results != "on_vote" {
		kind = "org.matrix.msc3381.poll.undisclosed"
	}
	part.Type = event.EventUnstablePollStart
	part.Content = &event.MessageEventContent{MsgType: event.MsgText, Body: fallback.String()}
	part.Extra = map[string]any{
		"org.matrix.msc1767.text": fallback.String(),
		"org.matrix.msc3381.poll.start": map[string]any{
			"kind":           kind,
			"max_selections": selections,
			"question":       map[string]any{"org.matrix.msc1767.text": question},
			"answers":        answers,
		},
	}
	return part
}

// makeEdit compares a message with what is in the room already.
func (c *DiscourseClient) makeEdit(existing []*database.Message, converted *bridgev2.ConvertedMessage, own bool) (*bridgev2.ConvertedEdit, error) {
	if len(existing) == 0 || len(converted.Parts) == 0 {
		return nil, bridgev2.ErrIgnoringRemoteEvent
	}
	oldMeta, _ := existing[0].Metadata.(*MessageMetadata)
	newMeta := converted.Parts[0].DBMetadata.(*MessageMetadata)
	if oldMeta != nil {
		fromMatrix := own && existing[0].SenderMXID == c.UserLogin.UserMXID
		if oldMeta.CookedHash == newMeta.CookedHash || (fromMatrix && oldMeta.RawHash == newMeta.RawHash) {
			return nil, bridgev2.ErrIgnoringRemoteEvent
		}
	}
	edit := &bridgev2.ConvertedEdit{}
	var added []*bridgev2.ConvertedMessagePart
	for _, part := range converted.Parts {
		i := slices.IndexFunc(existing, func(m *database.Message) bool { return m.PartID == part.ID })
		switch {
		case i < 0:
			added = append(added, part)
		case part.ID == "":
			edit.ModifiedParts = append(edit.ModifiedParts, part.ToEditPart(existing[i]))
		}
		// Files and polls with the same ID have not changed.
	}
	for _, old := range existing {
		if !slices.ContainsFunc(converted.Parts, func(p *bridgev2.ConvertedMessagePart) bool { return p.ID == old.PartID }) {
			edit.DeletedParts = append(edit.DeletedParts, old)
		}
	}
	if len(existing) == 1 && existing[0].SenderMXID == c.UserLogin.UserMXID && existing[0].PartID == "" && len(edit.ModifiedParts) == 0 {
		// A picture sent from Matrix is one part there, with its caption.
		return nil, bridgev2.ErrIgnoringRemoteEvent
	}
	if len(added) > 0 {
		edit.AddedParts = &bridgev2.ConvertedMessage{Parts: added}
	}
	if len(edit.ModifiedParts) == 0 && len(edit.DeletedParts) == 0 && edit.AddedParts == nil {
		return nil, bridgev2.ErrIgnoringRemoteEvent
	}
	return edit, nil
}
