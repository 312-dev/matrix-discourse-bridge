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
	"time"

	"go.mau.fi/util/l10n"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/status"

	"github.com/312-dev/matrix-discourse-bridge/pkg/discourse"
)

const (
	loginFlowForum = "forum"

	stepAddress  = "dev.312.discourse.address"
	stepCode     = "dev.312.discourse.code"
	stepPaste    = "dev.312.discourse.paste"
	stepComplete = "dev.312.discourse.complete"

	// maxCodes is how many short codes to show before giving up. Each lasts
	// about ten minutes.
	maxCodes = 3
)

var texts = l10n.NewNamespace("dev.312.discourse")

var (
	textFlowName        = texts.Define("flow.name", "Forum account")
	textFlowDescription = texts.Define("flow.description", "Sign in to a Discourse forum with your account there")

	textAddressField       = texts.Define("address.field", "Forum address")
	textAddressPlaceholder = texts.Define("address.placeholder", "forum.example.com")

	// The address stands at the end of its line: some clients take punctuation
	// after a link as part of it.
	textCode = texts.Define("code.instructions", "Open {url}\n\nSign in to {forum} if asked, and enter this code.")

	textPaste      = texts.Define("paste.instructions", "Open {url}\n\nSign in to {forum} if asked, and approve the request. Then paste the code the forum shows you.")
	textPasteField = texts.Define("paste.field", "Code from the forum")

	textAgain = texts.Define("again.instructions", "{problem}\n\n{instructions}")

	textComplete = texts.Define("complete.instructions", "Signed in to {forum} as {username}.")
)

func loginError(code, message string) error {
	return bridgev2.RespError{ErrCode: "DEV.312.DISCOURSE." + code, Err: message, StatusCode: http.StatusBadRequest}
}

// describeLoginError turns what can go wrong with a forum into something to act on.
func describeLoginError(err error) error {
	switch {
	case errors.Is(err, discourse.ErrNotDiscourse):
		return loginError("NOT_A_FORUM", "There is no Discourse forum at that address. Check the spelling and try again.")
	case errors.Is(err, discourse.ErrKeysNotAllowed):
		return loginError("APPS_NOT_ALLOWED", "This forum does not let apps sign in. Ask its admin to allow it with the setting \"user api key allowed groups\".")
	case errors.Is(err, discourse.ErrBadPayload):
		return loginError("BAD_CODE", "That is not the code from this sign-in. Copy the whole code the forum shows and try again.")
	case errors.Is(err, discourse.ErrDenied):
		return loginError("DENIED", "The request was denied on the forum. Start again and choose to approve it.")
	case errors.Is(err, discourse.ErrExpired):
		return loginError("EXPIRED", "The code expired. Start again to get a new one.")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	}
	var apiErr *discourse.APIError
	if errors.As(err, &apiErr) {
		return loginError("FORUM_ERROR", "The forum refused: "+apiErr.Error())
	}
	return loginError("UNREACHABLE", "Could not reach the forum. Check the address and try again.")
}

// askAgain repeats a step with what was wrong above its instructions. An error
// from a step ends the whole sign-in, so mistakes in typing must not be one.
func askAgain(step *bridgev2.LoginStep, err error) (*bridgev2.LoginStep, error) {
	var problem bridgev2.RespError
	if !errors.As(err, &problem) {
		return nil, err
	}
	if step.Instructions.IsZero() {
		step.Instructions = l10n.Unlocalized(problem.Err)
		return step, nil
	}
	step.Instructions = textAgain.Render(l10n.Params{
		"problem": l10n.Unlocalized(problem.Err), "instructions": step.Instructions,
	})
	return step, nil
}

func (dc *DiscourseConnector) GetLoginFlows() []bridgev2.LoginFlow {
	return []bridgev2.LoginFlow{{
		Name:        textFlowName.Message(),
		Description: textFlowDescription.Message(),
		ID:          loginFlowForum,
	}}
}

func (dc *DiscourseConnector) CreateLogin(_ context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	if flowID != loginFlowForum {
		return nil, bridgev2.ErrInvalidLoginFlowID
	}
	return &forumLogin{main: dc, user: user}, nil
}

// forumLogin asks for the forum's address, then has the person approve the
// bridge there: by entering a short code or, on older forums, by copying a
// long one back.
type forumLogin struct {
	main     *DiscourseConnector
	user     *bridgev2.User
	override *bridgev2.UserLogin

	client   *discourse.Client
	info     *discourse.BasicInfo
	clientID string
	auth     *discourse.Authorization
	device   *discourse.DeviceRequest
	deadline time.Time
	codes    int
}

var (
	_ bridgev2.LoginProcessUserInput      = (*forumLogin)(nil)
	_ bridgev2.LoginProcessDisplayAndWait = (*forumLogin)(nil)
	_ bridgev2.LoginProcessWithOverride   = (*forumLogin)(nil)
)

func (fl *forumLogin) Cancel() {}

func (fl *forumLogin) Start(context.Context) (*bridgev2.LoginStep, error) {
	return fl.askAddress(), nil
}

// askAddress has no instructions: the bot asks for each field by name, and
// would then say the same thing twice.
func (fl *forumLogin) askAddress() *bridgev2.LoginStep {
	return &bridgev2.LoginStep{
		Type:   bridgev2.LoginStepTypeUserInput,
		StepID: stepAddress,
		UserInputParams: &bridgev2.LoginUserInputParams{Fields: []bridgev2.LoginInputDataField{{
			Type:        bridgev2.LoginInputFieldTypeURL,
			ID:          "address",
			Name:        textAddressField.Message(),
			Placeholder: textAddressPlaceholder.Message(),
		}}},
	}
}

// StartWithOverride signs in again, to the forum that is already known.
func (fl *forumLogin) StartWithOverride(ctx context.Context, override *bridgev2.UserLogin) (*bridgev2.LoginStep, error) {
	fl.override = override
	meta := override.Metadata.(*UserLoginMetadata)
	fl.clientID = meta.ClientID
	return fl.useForum(ctx, meta.BaseURL)
}

func (fl *forumLogin) SubmitUserInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	if fl.auth == nil {
		step, err := fl.useForum(ctx, input["address"])
		if err != nil {
			fl.auth = nil
			return askAgain(fl.askAddress(), err)
		}
		return step, nil
	}
	key, err := fl.auth.Finish(input["code"])
	if err != nil {
		return askAgain(fl.askPaste(), describeLoginError(err))
	}
	return fl.finish(ctx, key)
}

func (fl *forumLogin) useForum(ctx context.Context, address string) (*bridgev2.LoginStep, error) {
	base, info, err := discourse.FindForum(ctx, fl.main.http, address, fl.main.Config.AllowPrivateAddresses)
	if err != nil {
		return nil, describeLoginError(err)
	}
	if !fl.main.Config.AllowsForum(forumID(base)) {
		return nil, loginError("FORUM_NOT_ALLOWED", "This bridge is not set up for that forum.")
	}
	fl.info = info
	fl.client = discourse.NewClient(fl.main.http, base, "", nil)
	if fl.clientID == "" {
		fl.clientID = discourse.RandomID()
	}
	auth, err := discourse.NewAuthorization(fl.client, fl.clientID, fl.main.Config.AppName)
	if err != nil {
		return nil, err
	}
	device, err := auth.SupportsDevice(ctx)
	if err != nil {
		return nil, describeLoginError(err)
	}
	fl.auth = auth
	if device {
		return fl.showCode(ctx)
	}
	return fl.askPaste(), nil
}

func (fl *forumLogin) askPaste() *bridgev2.LoginStep {
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		StepID:       stepPaste,
		Instructions: textPaste.Render(l10n.Params{"url": fl.auth.ApprovalURL(), "forum": fl.info.Title}),
		UserInputParams: &bridgev2.LoginUserInputParams{Fields: []bridgev2.LoginInputDataField{{
			Type: bridgev2.LoginInputFieldTypeToken,
			ID:   "code",
			Name: textPasteField.Message(),
		}}},
	}
}

func (fl *forumLogin) showCode(ctx context.Context) (*bridgev2.LoginStep, error) {
	device, err := fl.auth.StartDevice(ctx)
	if err != nil {
		return nil, describeLoginError(err)
	}
	fl.codes++
	fl.device = device
	fl.deadline = time.Now().Add(time.Duration(device.ExpiresIn) * time.Second)
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeDisplayAndWait,
		StepID:       stepCode,
		Instructions: textCode.Render(l10n.Params{"url": device.DirectURI, "forum": fl.info.Title}),
		DisplayAndWaitParams: &bridgev2.LoginDisplayAndWaitParams{
			Type: bridgev2.LoginDisplayTypeCode,
			Data: device.UserCode,
		},
	}, nil
}

func (fl *forumLogin) Wait(ctx context.Context) (*bridgev2.LoginStep, error) {
	interval := time.Duration(max(fl.device.Interval, 2)) * time.Second
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
		key, err := fl.auth.PollDevice(ctx, fl.device)
		switch {
		case err == nil:
			return fl.finish(ctx, key)
		case errors.Is(err, discourse.ErrPending):
			failures = 0
			if time.Now().Before(fl.deadline) {
				continue
			}
			err = discourse.ErrExpired
		case discourse.IsStatus(err, http.StatusTooManyRequests):
			interval += 5 * time.Second
			continue
		case errors.Is(err, discourse.ErrDenied), errors.Is(err, discourse.ErrExpired), errors.Is(err, discourse.ErrBadPayload):
		default:
			// The person may be in the middle of approving: ride out a hiccup.
			if failures++; failures < 5 && ctx.Err() == nil {
				continue
			}
		}
		if errors.Is(err, discourse.ErrExpired) && fl.codes < maxCodes {
			return fl.showCode(ctx)
		}
		return nil, describeLoginError(err)
	}
}

func (fl *forumLogin) finish(ctx context.Context, key string) (*bridgev2.LoginStep, error) {
	client := discourse.NewClient(fl.main.http, fl.client.BaseURL, key, nil)
	self, err := client.CurrentUser(ctx)
	if err != nil {
		return nil, describeLoginError(err)
	}
	forum := forumID(client.BaseURL)
	loginID := makeLoginID(forum, self.ID)
	if fl.override != nil && fl.override.ID != loginID {
		_ = client.Revoke(ctx)
		return nil, loginError("WRONG_ACCOUNT", "You approved this with a different account. Sign in as "+fl.override.RemoteName+" and try again.")
	}
	icon := fl.info.AppleTouchIconURL
	if icon == "" {
		icon = fl.info.LogoSmallURL
	}
	login, err := fl.user.NewLogin(ctx, &database.UserLogin{
		ID:         loginID,
		RemoteName: self.Username + " on " + fl.info.Title,
		RemoteProfile: status.RemoteProfile{
			Username: self.Username,
			Name:     self.Name,
		},
		Metadata: &UserLoginMetadata{
			BaseURL: client.BaseURL, Key: key, ClientID: fl.clientID,
			ForumTitle: fl.info.Title, IconURL: icon, Username: self.Username,
		},
	}, &bridgev2.NewLoginParams{DeleteOnConflict: true})
	if err != nil {
		return nil, err
	}
	// The person is waiting for their rooms, so the first sync may go faster.
	login.Client.(*DiscourseClient).touch()
	go login.Client.Connect(login.Log.WithContext(fl.main.Bridge.BackgroundCtx))
	return &bridgev2.LoginStep{
		Type:           bridgev2.LoginStepTypeComplete,
		StepID:         stepComplete,
		Instructions:   textComplete.Render(l10n.Params{"forum": fl.info.Title, "username": self.Username}),
		CompleteParams: &bridgev2.LoginCompleteParams{UserLoginID: login.ID, UserLogin: login},
	}, nil
}
