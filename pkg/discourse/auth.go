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

package discourse

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Scopes are what the bridge asks for. "write" is what posting needs; Discourse
// has no narrower scope for it.
const Scopes = "read,write,message_bus"

var (
	ErrDenied         = errors.New("the request was denied on the forum")
	ErrExpired        = errors.New("the code has expired")
	ErrPending        = errors.New("not approved yet")
	ErrBadPayload     = errors.New("that is not the code the forum showed, or it is from an earlier attempt")
	ErrNotDiscourse   = errors.New("there is no Discourse forum at that address")
	ErrKeysNotAllowed = errors.New("the forum does not let apps sign in")
)

// Authorization is one attempt to get a user API key. The forum encrypts the
// key to a key pair that exists only for the attempt.
type Authorization struct {
	client   *Client
	private  *rsa.PrivateKey
	public   string
	nonce    string
	clientID string
	appName  string
}

func RandomID() string {
	buf := make([]byte, 16)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// NewAuthorization prepares an attempt. A clientID used before replaces that
// client's earlier key.
func NewAuthorization(client *Client, clientID, appName string) (*Authorization, error) {
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKIXPublicKey(&private.PublicKey)
	if err != nil {
		return nil, err
	}
	return &Authorization{
		client: client, private: private, nonce: RandomID(), clientID: clientID, appName: appName,
		public: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})),
	}, nil
}

// SupportsDevice reports whether the forum has the device flow, where the
// person confirms a short code. Older forums show a long code to copy back.
func (a *Authorization) SupportsDevice(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := a.client.newRequest(ctx, &request{method: http.MethodHead, path: "/user-api-key/new"})
	if err != nil {
		return false, err
	}
	resp, err := a.client.http.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Auth-Api-Version") == "" {
		return false, ErrKeysNotAllowed
	}
	return resp.Header.Get("Auth-Api-Device-Code") == "true", nil
}

// ApprovalURL is the page where the person approves the request and is given
// the code for Finish.
func (a *Authorization) ApprovalURL() string {
	return a.client.BaseURL + "/user-api-key/new?" + url.Values{
		"application_name": {a.appName},
		"client_id":        {a.clientID},
		"scopes":           {Scopes},
		"nonce":            {a.nonce},
		"public_key":       {a.public},
		"padding":          {"oaep"},
	}.Encode()
}

// DeviceRequest is a pending device sign-in.
type DeviceRequest struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	// DirectURI opens the approval page for this request. The person still
	// types the code there.
	DirectURI string `json:"verification_uri_with_request"`
	ExpiresIn int    `json:"expires_in"`
	Interval  int    `json:"interval"`
}

func (a *Authorization) StartDevice(ctx context.Context) (*DeviceRequest, error) {
	var out DeviceRequest
	err := a.client.send(ctx, PriorityUser, http.MethodPost, "/user-api-key/device.json", map[string]string{
		"application_name": a.appName,
		"client_id":        a.clientID,
		"scopes":           Scopes,
		"nonce":            a.nonce,
		"public_key":       a.public,
		"padding":          "oaep",
	}, &out)
	if IsStatus(err, http.StatusForbidden) {
		return nil, ErrKeysNotAllowed
	} else if err != nil {
		return nil, err
	}
	if out.DeviceCode == "" || out.UserCode == "" {
		return nil, ErrKeysNotAllowed
	}
	return &out, nil
}

// PollDevice asks once whether the person has decided, with ErrPending while they have not.
func (a *Authorization) PollDevice(ctx context.Context, d *DeviceRequest) (key string, err error) {
	var out struct {
		Status  string `json:"status"`
		Payload string `json:"payload"`
	}
	err = a.client.send(ctx, PriorityUser, http.MethodPost, "/user-api-key/device/poll.json",
		map[string]string{"device_code": d.DeviceCode}, &out)
	if err != nil {
		return "", err
	}
	switch out.Status {
	case "authorized":
		return a.Finish(out.Payload)
	case "authorization_pending":
		return "", ErrPending
	case "access_denied":
		return "", ErrDenied
	default:
		return "", ErrExpired
	}
}

// Finish reads the key out of the code the forum gave.
func (a *Authorization) Finish(payload string) (key string, err error) {
	payload = strings.Join(strings.Fields(payload), "")
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return "", ErrBadPayload
	}
	// Forums older than the padding parameter ignore it and use PKCS #1.
	plain, err := rsa.DecryptOAEP(sha1.New(), nil, a.private, raw, nil)
	if err != nil {
		plain, err = rsa.DecryptPKCS1v15(nil, a.private, raw)
	}
	if err != nil {
		return "", ErrBadPayload
	}
	var parsed struct {
		Key   string `json:"key"`
		Nonce string `json:"nonce"`
	}
	if json.Unmarshal(plain, &parsed) != nil || parsed.Nonce != a.nonce || parsed.Key == "" {
		return "", ErrBadPayload
	}
	return parsed.Key, nil
}

// Revoke ends the client's own key on the forum.
func (c *Client) Revoke(ctx context.Context) error {
	return c.send(ctx, PriorityUser, http.MethodPost, "/user-api-key/revoke.json", nil, nil)
}

// FindForum turns what a person typed, such as "meta.discourse.org" or a link
// to a topic, into a forum's base address and its public description.
func FindForum(ctx context.Context, httpClient *http.Client, typed string, allowHTTP bool) (string, *BasicInfo, error) {
	typed = strings.TrimSpace(typed)
	if !strings.Contains(typed, "://") {
		typed = "https://" + typed
	}
	u, err := url.Parse(typed)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return "", nil, ErrNotDiscourse
	}
	if u.Scheme == "http" && !allowHTTP {
		u.Scheme = "https"
	}
	// The forum may live in a subfolder, so try the parts of the path too.
	bases := []string{""}
	path := ""
	for i, part := range strings.Split(strings.Trim(u.EscapedPath(), "/"), "/") {
		if part == "" || i >= 2 {
			break
		}
		path += "/" + part
		bases = append(bases, path)
	}
	var firstErr error
	for _, base := range bases {
		address, info, err := probeForum(ctx, httpClient, u.Scheme+"://"+strings.ToLower(u.Host)+base, allowHTTP)
		if err == nil {
			return address, info, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return "", nil, firstErr
}

func probeForum(ctx context.Context, httpClient *http.Client, base string, allowHTTP bool) (string, *BasicInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	const infoPath = "/site/basic-info.json"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+infoPath, nil)
	if err != nil {
		return "", nil, ErrNotDiscourse
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	var info BasicInfo
	if resp.StatusCode != http.StatusOK || json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<20)).Decode(&info) != nil || info.Title == "" {
		return "", nil, ErrNotDiscourse
	}
	// Redirects lead to the forum's own name for itself, such as with www.
	final := resp.Request.URL
	if (final.Scheme != "https" && !allowHTTP) || !strings.HasSuffix(final.Path, infoPath) {
		return "", nil, ErrNotDiscourse
	}
	return final.Scheme + "://" + final.Host + strings.TrimSuffix(final.Path, infoPath), &info, nil
}
