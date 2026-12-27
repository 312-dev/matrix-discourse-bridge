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
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"github.com/312-dev/matrix-discourse-bridge/pkg/discourse"
)

// refused passes on what the forum said, such as "Body is too short", which
// tells the person what to change.
func refused(err error) error {
	var apiErr *discourse.APIError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, discourse.ErrNeedsApproval):
	case errors.As(err, &apiErr):
		if apiErr.Status >= 500 || (apiErr.Status == http.StatusForbidden && len(apiErr.Messages) == 0) {
			return bridgev2.WrapErrorInStatus(err).WithErrorReason(event.MessageStatusGenericError).WithSendNotice(true)
		}
	default:
		return err
	}
	return bridgev2.WrapErrorInStatus(err).WithErrorAsMessage().WithIsCertain(true).WithSendNotice(true)
}

func unsupported(format string, args ...any) error {
	return bridgev2.WrapErrorInStatus(fmt.Errorf(format, args...)).
		WithErrorAsMessage().WithIsCertain(true).WithSendNotice(true).WithErrorReason(event.MessageStatusUnsupported)
}

// outgoing is a Matrix message in the forum's terms.
type outgoing struct {
	text    string
	uploads []*discourse.Upload
}

func (o *outgoing) uploadIDs() (ids []int64) {
	for _, upload := range o.uploads {
		ids = append(ids, upload.ID)
	}
	return
}

// markup is how a post shows its files. Chat attaches them by ID instead.
func (o *outgoing) markup() string {
	var lines []string
	for _, upload := range o.uploads {
		name := strings.NewReplacer("[", "", "]", "", "|", "").Replace(upload.OriginalFilename)
		switch mimeKind(upload.Extension) {
		case "image":
			size := ""
			if upload.Width > 0 && upload.Height > 0 {
				size = fmt.Sprintf("|%dx%d", upload.Width, upload.Height)
			}
			lines = append(lines, fmt.Sprintf("![%s%s](%s)", name, size, upload.ShortURL))
		case "video", "audio":
			lines = append(lines, fmt.Sprintf("![%s|%s](%s)", name, mimeKind(upload.Extension), upload.ShortURL))
		default:
			lines = append(lines, fmt.Sprintf("[%s|attachment](%s)", name, upload.ShortURL))
		}
	}
	return strings.Join(lines, "\n")
}

func joinRaw(text, markup string) string {
	return strings.TrimSpace(text + "\n\n" + markup)
}

func (o *outgoing) raw() string { return joinRaw(o.text, o.markup()) }

func mimeKind(extension string) string {
	switch strings.ToLower(extension) {
	case "jpg", "jpeg", "png", "gif", "webp", "avif", "heic", "heif", "svg", "bmp":
		return "image"
	case "mp4", "mov", "webm", "m4v", "ogv", "avi", "3gp":
		return "video"
	case "mp3", "ogg", "oga", "opus", "wav", "m4a", "aac", "flac":
		return "audio"
	}
	return "file"
}

func (c *DiscourseClient) prepare(ctx context.Context, content *event.MessageEventContent, chat bool) (*outgoing, error) {
	username := func(mxid id.UserID) string { return c.usernameOf(ctx, mxid) }
	out := &outgoing{}
	switch content.MsgType {
	case event.MsgText, event.MsgNotice:
		out.text = toMarkdown(ctx, content, username)
	case event.MsgEmote:
		out.text = toMarkdown(ctx, content, username)
		if chat {
			out.text = "/me " + out.text
		} else {
			out.text = "*" + out.text + "*"
		}
	case event.MsgImage, event.MsgVideo, event.MsgAudio, event.MsgFile, event.CapMsgSticker, event.CapMsgGIF, event.CapMsgVoice:
		if content.FileName != "" && content.FileName != content.Body {
			out.text = toMarkdown(ctx, content, username)
		}
		data, err := c.Main.Bridge.Bot.DownloadMedia(ctx, content.URL, content.File)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", bridgev2.ErrMediaDownloadFailed, err)
		}
		name := content.GetFileName()
		if !strings.Contains(name, ".") {
			name += extensionFor(content.GetInfo().MimeType)
		}
		kind := "composer"
		if chat {
			kind = "chat-composer"
		}
		upload, err := c.API.Upload(ctx, kind, name, content.GetInfo().MimeType, data)
		if err != nil {
			return nil, refused(err)
		}
		out.uploads = append(out.uploads, upload)
	default:
		return nil, bridgev2.ErrUnsupportedMessageType
	}
	return out, nil
}

func extensionFor(mimeType string) string {
	switch mimeType {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "video/mp4":
		return ".mp4"
	case "audio/ogg":
		return ".ogg"
	case "audio/mpeg":
		return ".mp3"
	case "audio/mp4":
		return ".m4a"
	case "application/pdf":
		return ".pdf"
	}
	return ""
}

func (c *DiscourseClient) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	c.touch()
	kind, _, entity := parsePortalID(msg.Portal.ID)
	out, err := c.prepare(ctx, msg.Content, kind == kindChat)
	if err != nil {
		return nil, err
	}
	switch kind {
	case kindTopic:
		return c.sendPost(ctx, msg, atoi(entity), out.raw(), out)
	case kindDraft:
		return c.sendFirstPost(ctx, msg, out.raw(), out)
	case kindChat:
		return c.sendChat(ctx, msg, atoi(entity), out)
	}
	return nil, bridgev2.ErrNoPortal
}

func postResponse(post *discourse.Post, sender networkid.UserID, raw string, out *outgoing) *bridgev2.MatrixMessageResponse {
	meta := &MessageMetadata{PostID: post.ID, CookedHash: hashText(post.Cooked), RawHash: hashText(raw)}
	if out != nil {
		meta.UploadIDs, meta.UploadMarkup = out.uploadIDs(), out.markup()
	}
	return &bridgev2.MatrixMessageResponse{
		DB: &database.Message{
			ID:        makePostID(post.TopicID, post.PostNumber),
			SenderID:  sender,
			Timestamp: post.CreatedAt,
			Metadata:  meta,
		},
		StreamOrder: int64(post.PostNumber),
	}
}

func (c *DiscourseClient) sendPost(ctx context.Context, msg *bridgev2.MatrixMessage, topicID int64, raw string, out *outgoing) (*bridgev2.MatrixMessageResponse, error) {
	newPost := &discourse.NewPost{Raw: raw, TopicID: topicID}
	target := msg.ReplyTo
	if target == nil {
		target = msg.ThreadRoot
	}
	if target != nil {
		if topic, number, ok := parsePostID(target.ID); ok && topic == topicID {
			newPost.ReplyToPostNumber = number
		}
	}
	post, err := c.API.CreatePost(ctx, newPost)
	if err != nil {
		return nil, refused(err)
	}
	c.noteOwn(post.ID, false)
	return postResponse(post, c.GetUserID(), raw, out), nil
}

// sendFirstPost turns a draft into a topic or personal message on the forum.
// The room stays: it only gets the topic's ID.
func (c *DiscourseClient) sendFirstPost(ctx context.Context, msg *bridgev2.MatrixMessage, raw string, out *outgoing) (*bridgev2.MatrixMessageResponse, error) {
	draft := msg.Portal.Metadata.(*PortalMetadata).Draft
	if draft == nil {
		return nil, bridgev2.ErrNoPortal
	}
	newPost := &discourse.NewPost{Raw: raw, Title: draft.Title, CategoryID: draft.CategoryID}
	if len(draft.Recipients) > 0 {
		newPost.Archetype = discourse.ArchetypeMessage
		newPost.Recipients = strings.Join(draft.Recipients, ",")
		if newPost.Title == "" {
			newPost.Title = titleFrom(msg.Content.Body)
		}
	}
	c.creating.Lock()
	post, err := c.API.CreatePost(ctx, newPost)
	if err != nil {
		c.creating.Unlock()
		return nil, refused(err)
	}
	c.noteOwn(post.ID, false)
	saved := make(chan struct{}, 1)
	go func() {
		defer c.creating.Unlock()
		select {
		case <-saved:
		case <-time.After(30 * time.Second):
		}
		c.promoteDraft(c.UserLogin.Log.WithContext(c.Main.Bridge.BackgroundCtx), msg.Portal.PortalKey, post.TopicID)
	}()
	resp := postResponse(post, c.GetUserID(), raw, out)
	resp.PostSave = func(context.Context, *database.Message) { saved <- struct{}{} }
	return resp, nil
}

func (c *DiscourseClient) promoteDraft(ctx context.Context, draft networkid.PortalKey, topicID int64) {
	log := zerolog.Ctx(ctx)
	result, portal, err := c.Main.Bridge.ReIDPortal(ctx, draft, c.portalKey(kindTopic, topicID))
	if err != nil {
		log.Err(err).Int64("topic_id", topicID).Msg("Failed to turn a draft into its topic")
		return
	}
	log.Debug().Stringer("result", result).Int64("topic_id", topicID).Msg("Turned a draft into its topic")
	if portal != nil {
		meta := portal.Metadata.(*PortalMetadata)
		meta.Draft = nil
		if err = portal.Save(ctx); err != nil {
			log.Err(err).Msg("Failed to save a new topic's room")
		}
	}
	c.resyncTopic(topicID, time.Time{}, false, false)
}

// titleFrom makes a subject for a message sent without one.
func titleFrom(body string) string {
	title := oneLine(body)
	if runes := []rune(title); len(runes) > 60 {
		title = strings.TrimSpace(string(runes[:57])) + "..."
	}
	if len([]rune(title)) < 2 {
		title = "Message"
	}
	return title
}

func (c *DiscourseClient) sendChat(ctx context.Context, msg *bridgev2.MatrixMessage, channelID int64, out *outgoing) (*bridgev2.MatrixMessageResponse, error) {
	message := &discourse.NewChatMessage{Message: out.text, UploadIDs: out.uploadIDs()}
	if msg.ReplyTo != nil {
		message.InReplyTo, _ = parseChatMessageID(msg.ReplyTo.ID)
	}
	if msg.ThreadRoot != nil {
		root, _ := parseChatMessageID(msg.ThreadRoot.ID)
		if msg.Portal.Metadata.(*PortalMetadata).Threading {
			threadID, err := c.threadFor(ctx, channelID, msg.ThreadRoot, root)
			if err != nil {
				return nil, refused(err)
			}
			message.ThreadID = threadID
		} else if message.InReplyTo == 0 {
			message.InReplyTo = root
		}
	}
	messageID, err := c.API.SendChat(ctx, channelID, message)
	if err != nil {
		return nil, refused(err)
	}
	return &bridgev2.MatrixMessageResponse{
		DB: &database.Message{
			ID:        makeChatMessageID(messageID),
			SenderID:  c.GetUserID(),
			Timestamp: time.Now(),
			Metadata: &MessageMetadata{
				ThreadID: message.ThreadID, RawHash: hashText(out.text), UploadIDs: message.UploadIDs,
			},
		},
		StreamOrder: messageID,
	}, nil
}

// threadFor finds the thread that starts from a message, or makes it.
func (c *DiscourseClient) threadFor(ctx context.Context, channelID int64, root *database.Message, rootID int64) (int64, error) {
	if meta, ok := root.Metadata.(*MessageMetadata); ok && meta.ThreadID != 0 {
		return meta.ThreadID, nil
	}
	c.mu.Lock()
	for threadID, original := range c.threads {
		if original == rootID {
			c.mu.Unlock()
			return threadID, nil
		}
	}
	c.mu.Unlock()
	threadID, err := c.API.CreateChatThread(ctx, channelID, rootID)
	if err != nil {
		return 0, err
	}
	c.setThread(channelID, threadID, rootID)
	return threadID, nil
}

func (c *DiscourseClient) HandleMatrixEdit(ctx context.Context, msg *bridgev2.MatrixEdit) error {
	c.touch()
	kind, _, entity := parsePortalID(msg.Portal.ID)
	meta := msg.EditTarget.Metadata.(*MessageMetadata)
	username := func(mxid id.UserID) string { return c.usernameOf(ctx, mxid) }
	text := ""
	if !msg.Content.MsgType.IsMedia() || (msg.Content.FileName != "" && msg.Content.FileName != msg.Content.Body) {
		text = toMarkdown(ctx, msg.Content, username)
	}
	if kind == kindChat {
		messageID, _ := parseChatMessageID(msg.EditTarget.ID)
		if err := c.API.EditChat(ctx, atoi(entity), messageID, text, meta.UploadIDs); err != nil {
			return refused(err)
		}
		meta.RawHash = hashText(text)
		return nil
	}
	if meta.PostID == 0 {
		return bridgev2.ErrTargetMessageNotFound
	}
	raw := joinRaw(text, meta.UploadMarkup)
	if err := c.API.EditPost(ctx, meta.PostID, raw); err != nil {
		return refused(err)
	}
	c.noteOwn(meta.PostID, true)
	meta.RawHash = hashText(raw)
	return nil
}

func (c *DiscourseClient) HandleMatrixMessageRemove(ctx context.Context, msg *bridgev2.MatrixMessageRemove) error {
	c.touch()
	kind, _, entity := parsePortalID(msg.Portal.ID)
	if kind == kindChat {
		messageID, _ := parseChatMessageID(msg.TargetMessage.ID)
		return refused(c.API.DeleteChat(ctx, atoi(entity), messageID))
	}
	meta := msg.TargetMessage.Metadata.(*MessageMetadata)
	if meta.PostID == 0 {
		return bridgev2.ErrTargetMessageNotFound
	}
	return refused(c.API.DeletePost(ctx, meta.PostID))
}

// ---- reactions ----

// postReactions are the names a post accepts, or nil for any.
func postReactions(settings *discourse.Settings) []string {
	if !settings.ReactionsEnabled {
		return []string{"heart"}
	}
	if settings.AnyReaction {
		return nil
	}
	names := []string{settings.ReactionForLike}
	for name := range strings.SplitSeq(settings.EnabledReactions, "|") {
		if name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

func (c *DiscourseClient) PreHandleMatrixReaction(_ context.Context, msg *bridgev2.MatrixReaction) (bridgev2.MatrixReactionPreResponse, error) {
	resp := bridgev2.MatrixReactionPreResponse{SenderID: c.GetUserID()}
	name, ok := discourse.EmojiName(msg.Content.RelatesTo.Key)
	if !ok {
		return resp, unsupported("the forum does not know that emoji")
	}
	if kind, _, _ := parsePortalID(msg.Portal.ID); kind == kindChat {
		resp.EmojiID, resp.Emoji = networkid.EmojiID(name), reactionChar(name)
		return resp, nil
	}
	settings := c.forumSettings()
	if !settings.ReactionsEnabled && name == "+1" {
		name = "heart" // a like is the only reaction there is
	}
	if allowed := postReactions(settings); allowed != nil && !slices.Contains(allowed, name) {
		var chars []string
		for _, option := range allowed {
			chars = append(chars, reactionChar(option))
		}
		return resp, unsupported("this forum only allows %s on posts", strings.Join(chars, " "))
	}
	resp.EmojiID, resp.Emoji, resp.MaxReactions = singleReaction, reactionChar(name), 1
	return resp, nil
}

func (c *DiscourseClient) HandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (*database.Reaction, error) {
	c.touch()
	name, _ := discourse.EmojiName(msg.PreHandleResp.Emoji)
	kind, _, entity := parsePortalID(msg.Portal.ID)
	if kind == kindChat {
		messageID, _ := parseChatMessageID(msg.TargetMessage.ID)
		return &database.Reaction{}, refused(c.API.ReactChat(ctx, atoi(entity), messageID, name, true))
	}
	postID := msg.TargetMessage.Metadata.(*MessageMetadata).PostID
	var err error
	switch {
	case msg.ReactionToOverride != nil && msg.ReactionToOverride.Emoji == msg.PreHandleResp.Emoji:
		// Toggling it again would take it away.
	case c.forumSettings().ReactionsEnabled:
		err = c.API.ToggleReaction(ctx, postID, name)
	default:
		err = c.API.Like(ctx, postID)
	}
	if err != nil {
		return nil, refused(err)
	}
	return &database.Reaction{}, nil
}

func (c *DiscourseClient) HandleMatrixReactionRemove(ctx context.Context, msg *bridgev2.MatrixReactionRemove) error {
	c.touch()
	name, _ := discourse.EmojiName(msg.TargetReaction.Emoji)
	kind, _, entity := parsePortalID(msg.Portal.ID)
	if kind == kindChat {
		if msg.TargetReaction.EmojiID != "" {
			name = string(msg.TargetReaction.EmojiID)
		}
		messageID, _ := parseChatMessageID(msg.TargetReaction.MessageID)
		return refused(c.API.ReactChat(ctx, atoi(entity), messageID, name, false))
	}
	target, err := c.Main.Bridge.DB.Message.GetFirstPartByID(ctx, msg.Portal.Receiver, msg.TargetReaction.MessageID)
	if err != nil {
		return err
	} else if target == nil {
		return bridgev2.ErrTargetMessageNotFound
	}
	postID := target.Metadata.(*MessageMetadata).PostID
	if c.forumSettings().ReactionsEnabled {
		return refused(c.API.ToggleReaction(ctx, postID, name))
	}
	return refused(c.API.Unlike(ctx, postID))
}

// ---- polls ----

func (c *DiscourseClient) HandleMatrixPollStart(ctx context.Context, msg *bridgev2.MatrixPollStart) (*bridgev2.MatrixMessageResponse, error) {
	c.touch()
	kind, _, entity := parsePortalID(msg.Portal.ID)
	if kind == kindChat {
		return nil, unsupported("polls only work in topics, not in chat")
	}
	poll := &msg.Content.PollStart
	raw := pollMarkup(poll)
	var resp *bridgev2.MatrixMessageResponse
	var err error
	if kind == kindDraft {
		resp, err = c.sendFirstPost(ctx, &msg.MatrixMessage, raw, nil)
	} else {
		resp, err = c.sendPost(ctx, &msg.MatrixMessage, atoi(entity), raw, nil)
	}
	if err != nil {
		return nil, err
	}
	meta := resp.DB.Metadata.(*MessageMetadata)
	resp.DB.PartID = pollPartID("poll")
	meta.Poll = &PollMetadata{Name: "poll", Options: map[string]string{}}
	topicID, _, _ := parsePostID(resp.DB.ID)
	posts, err := c.API.Posts(ctx, discourse.PriorityUser, topicID, []int64{meta.PostID})
	if err != nil || len(posts) == 0 || len(posts[0].Polls) == 0 {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to read a new poll back, votes on it will not work")
		return resp, nil
	}
	for i, option := range posts[0].Polls[0].Options {
		if i < len(poll.Answers) {
			meta.Poll.Options[poll.Answers[i].ID] = option.ID
		}
	}
	return resp, nil
}

func (c *DiscourseClient) HandleMatrixPollVote(ctx context.Context, msg *bridgev2.MatrixPollVote) (*bridgev2.MatrixMessageResponse, error) {
	c.touch()
	meta := msg.VoteTo.Metadata.(*MessageMetadata)
	if meta.Poll == nil {
		return nil, bridgev2.ErrUnknownPoll
	}
	answers := make([]string, 0, len(msg.Content.Response.Answers))
	for _, answer := range msg.Content.Response.Answers {
		if mapped, ok := meta.Poll.Options[answer]; ok {
			answer = mapped
		}
		answers = append(answers, answer)
	}
	if err := c.API.Vote(ctx, meta.PostID, meta.Poll.Name, answers); err != nil {
		return nil, refused(err)
	}
	return &bridgev2.MatrixMessageResponse{DB: &database.Message{
		ID:        networkid.MessageID("vote:" + string(msg.Event.ID)),
		SenderID:  c.GetUserID(),
		Timestamp: time.Now(),
		Metadata:  &MessageMetadata{},
	}}, nil
}

func (c *DiscourseClient) FetchPollResults(ctx context.Context, _ *bridgev2.Portal, msg *database.Message) (*bridgev2.PollResults, error) {
	meta := msg.Metadata.(*MessageMetadata)
	topicID, _, ok := parsePostID(msg.ID)
	if !ok || meta.Poll == nil {
		return nil, bridgev2.ErrUnknownPoll
	}
	posts, err := c.API.Posts(ctx, discourse.PriorityUser, topicID, []int64{meta.PostID})
	if err != nil {
		return nil, err
	}
	toMatrix := map[string]string{}
	for matrixID, optionID := range meta.Poll.Options {
		toMatrix[optionID] = matrixID
	}
	for _, post := range posts {
		for _, poll := range post.Polls {
			if poll.Name != meta.Poll.Name {
				continue
			}
			chosen := post.Votes(poll.Name)
			results := &bridgev2.PollResults{Closed: poll.Status == "closed", TotalVoters: poll.Voters}
			for _, option := range poll.Options {
				answer := &bridgev2.PollAnswerResult{ID: option.ID, Chosen: slices.Contains(chosen, option.ID)}
				if matrixID, ok := toMatrix[option.ID]; ok {
					answer.ID = matrixID
				}
				if option.Votes != nil {
					answer.Voters = *option.Votes
				}
				results.Answers = append(results.Answers, answer)
			}
			return results, nil
		}
	}
	return nil, bridgev2.ErrUnknownPoll
}

// ---- reading, typing and room changes ----

// readDelay gathers read receipts, as scrolling through a topic sends many.
const readDelay = 2 * time.Second

type pendingRead struct {
	// done is the highest that was sent, next the highest that has to be.
	done, next int64
	threadID   int64
	scheduled  bool
}

// noteRead records how far the forum says the person has read. The receipt that
// makes in Matrix comes back to the bridge, and must not go to the forum again.
func (c *DiscourseClient) noteRead(key networkid.PortalKey, threadID, number int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	read := c.reads[key]
	if read == nil {
		read = &pendingRead{}
		c.reads[key] = read
	}
	if threadID == read.threadID || number > read.done {
		read.threadID, read.done = threadID, max(read.done, number)
	}
}

func (c *DiscourseClient) HandleMatrixReadReceipt(ctx context.Context, msg *bridgev2.MatrixReadReceipt) error {
	c.touch()
	kind, _, entity := parsePortalID(msg.Portal.ID)
	if kind == kindDraft || msg.Implicit {
		return nil
	}
	target := msg.ExactMessage
	if target == nil {
		var err error
		target, err = c.Main.Bridge.DB.Message.GetLastPartAtOrBeforeTime(ctx, msg.Portal.PortalKey, msg.ReadUpTo)
		if err != nil || target == nil {
			return err
		}
	}
	var number, threadID int64
	if kind == kindTopic {
		_, postNumber, _ := parsePostID(target.ID)
		number = int64(postNumber)
	} else {
		number, _ = parseChatMessageID(target.ID)
		if target.ThreadRoot != "" {
			threadID = target.Metadata.(*MessageMetadata).ThreadID
		}
	}
	if number == 0 {
		return nil
	}
	key := msg.Portal.PortalKey
	c.mu.Lock()
	defer c.mu.Unlock()
	read := c.reads[key]
	if read == nil {
		read = &pendingRead{}
		c.reads[key] = read
	}
	if number <= read.done && threadID == read.threadID {
		return nil
	}
	read.next, read.threadID = max(read.next, number), threadID
	if !read.scheduled {
		read.scheduled = true
		background := zerolog.Ctx(ctx).WithContext(c.Main.Bridge.BackgroundCtx)
		time.AfterFunc(readDelay, func() { c.sendRead(background, key, kind, atoi(entity)) })
	}
	return nil
}

func (c *DiscourseClient) sendRead(ctx context.Context, key networkid.PortalKey, kind portalKind, entity int64) {
	c.mu.Lock()
	read := c.reads[key]
	from, number, threadID := read.done, read.next, read.threadID
	read.done, read.scheduled = number, false
	c.mu.Unlock()
	var err error
	if kind == kindTopic {
		err = c.API.MarkTopicRead(ctx, entity, int(from)+1, int(number))
	} else {
		err = c.API.MarkChatRead(ctx, entity, threadID, number)
	}
	if err != nil && ctx.Err() == nil {
		zerolog.Ctx(ctx).Warn().Err(err).Stringer("portal_key", key).Msg("Failed to mark a chat read on the forum")
	}
}

func (c *DiscourseClient) HandleMatrixTyping(ctx context.Context, msg *bridgev2.MatrixTyping) error {
	c.touch()
	if kind, _, entity := parsePortalID(msg.Portal.ID); kind == kindChat {
		return c.API.SetTyping(ctx, c.meta().ClientID, typingChannel(atoi(entity)), msg.IsTyping)
	}
	return nil
}

func (c *DiscourseClient) HandleMatrixViewingChat(context.Context, *bridgev2.MatrixViewingChat) error {
	c.touch()
	return nil
}

func (c *DiscourseClient) HandleMatrixRoomName(ctx context.Context, msg *bridgev2.MatrixRoomName) (bool, error) {
	kind, _, entity := parsePortalID(msg.Portal.ID)
	title := strings.TrimSpace(msg.Content.Name)
	switch kind {
	case kindDraft:
		msg.Portal.Metadata.(*PortalMetadata).Draft.Title = title
	case kindTopic:
		if err := c.API.RenameTopic(ctx, atoi(entity), title); err != nil {
			return false, refused(err)
		}
	default:
		return false, bridgev2.ErrRoomMetadataNotAllowed
	}
	msg.Portal.Name, msg.Portal.NameSet = title, true
	return true, nil
}

// HandleMatrixDeleteChat takes a conversation off the person's list. Nothing
// is deleted on the forum.
func (c *DiscourseClient) HandleMatrixDeleteChat(ctx context.Context, msg *bridgev2.MatrixDeleteChat) error {
	kind, _, entity := parsePortalID(msg.Portal.ID)
	switch kind {
	case kindChat:
		c.forgetChannel(atoi(entity))
		return refused(c.API.UnfollowChat(ctx, atoi(entity)))
	case kindTopic:
		topicID := atoi(entity)
		c.unsubscribe("/topic/" + entity)
		if msg.Portal.Metadata.(*PortalMetadata).Private {
			return refused(c.API.ArchiveMessage(ctx, topicID))
		}
		c.mu.Lock()
		meta := c.meta()
		if !slices.Contains(meta.HiddenTopics, topicID) {
			meta.HiddenTopics = append(meta.HiddenTopics, topicID)
		}
		meta.AddedTopics = slices.DeleteFunc(meta.AddedTopics, func(id int64) bool { return id == topicID })
		c.mu.Unlock()
		return c.UserLogin.Save(ctx)
	}
	return nil
}
