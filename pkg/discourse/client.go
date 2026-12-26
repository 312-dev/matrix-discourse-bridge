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

// Package discourse is a client for the parts of Discourse's API that a person's
// own user API key may use: topics, posts, personal messages, chat and live updates.
package discourse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	userAgent       = "matrix-discourse-bridge"
	maxResponseSize = 32 << 20
)

// Client talks to one forum as one person. The zero key makes anonymous requests.
type Client struct {
	// BaseURL is the forum's address without a trailing slash. It has a path
	// when the forum lives in a subfolder.
	BaseURL string
	Key     string
	Limiter *Limiter

	http *http.Client
}

func NewClient(httpClient *http.Client, baseURL, key string, limiter *Limiter) *Client {
	c := *httpClient
	c.CheckRedirect = sameHostRedirects
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), Key: key, Limiter: limiter, http: &c}
}

// sameHostRedirects keeps the User-Api-Key header on the forum: net/http drops
// only its own list of sensitive headers when a redirect leaves the host.
func sameHostRedirects(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("too many redirects")
	}
	first := via[0].URL
	if req.URL.Host != first.Host || (first.Scheme == "https" && req.URL.Scheme != "https") {
		return fmt.Errorf("refusing to follow a redirect to %s", req.URL.Host)
	}
	return nil
}

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"),
}

func isPublicAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return false
	}
	for _, p := range blockedPrefixes {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

// NewHTTPClient makes the client every request goes through. Forum addresses
// come from people and image addresses from posts, so unless allowPrivate is
// set it refuses to connect to anything but public addresses. The check runs on
// the resolved address, so a DNS name that points inside is refused too.
func NewHTTPClient(allowPrivate bool) *http.Client {
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	if !allowPrivate {
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return err
			}
			if !isPublicAddr(ap.Addr()) {
				return fmt.Errorf("%s is not a public address", ap.Addr())
			}
			return nil
		}
	}
	return &http.Client{Transport: &http.Transport{
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}}
}

// APIError is a request the forum answered with an error.
type APIError struct {
	Status     int
	Type       string
	Messages   []string
	RetryAfter time.Duration
	// LimitCode names the limit that was hit when Status is 429.
	LimitCode string
}

func (e *APIError) Error() string {
	if len(e.Messages) > 0 {
		return strings.Join(e.Messages, " ")
	}
	if e.Type != "" {
		return fmt.Sprintf("the forum answered %d (%s)", e.Status, e.Type)
	}
	return fmt.Sprintf("the forum answered %d", e.Status)
}

func IsStatus(err error, statuses ...int) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	for _, s := range statuses {
		if apiErr.Status == s {
			return true
		}
	}
	return false
}

func parseError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	apiErr := &APIError{Status: resp.StatusCode, LimitCode: resp.Header.Get("Discourse-Rate-Limit-Error-Code")}
	if secs, err := strconv.ParseFloat(resp.Header.Get("Retry-After"), 64); err == nil && secs > 0 {
		apiErr.RetryAfter = time.Duration(secs * float64(time.Second))
	}
	var parsed struct {
		Errors    json.RawMessage `json:"errors"`
		Message   string          `json:"message"`
		ErrorType string          `json:"error_type"`
		Extras    struct {
			WaitSeconds float64 `json:"wait_seconds"`
		} `json:"extras"`
	}
	if json.Unmarshal(body, &parsed) == nil {
		apiErr.Type = parsed.ErrorType
		if json.Unmarshal(parsed.Errors, &apiErr.Messages) != nil && parsed.Message != "" {
			apiErr.Messages = []string{parsed.Message}
		}
		if apiErr.RetryAfter == 0 {
			apiErr.RetryAfter = time.Duration(parsed.Extras.WaitSeconds * float64(time.Second))
		}
	}
	return apiErr
}

type request struct {
	method   string
	path     string
	query    url.Values
	body     []byte
	bodyType string
	priority Priority
	timeout  time.Duration
}

func (c *Client) newRequest(ctx context.Context, r *request) (*http.Request, error) {
	target := c.BaseURL + r.path
	if len(r.query) > 0 {
		target += "?" + r.query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, r.method, target, bytes.NewReader(r.body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	if r.bodyType != "" {
		req.Header.Set("Content-Type", r.bodyType)
	}
	if c.Key != "" {
		req.Header.Set("User-Api-Key", c.Key)
	}
	return req, nil
}

// do sends a request once its turn comes, and again if the forum turned it away
// for sending too many: those checks run before the request is acted on, so
// nothing is done twice.
func (c *Client) do(ctx context.Context, r *request, out any) error {
	if r.timeout == 0 {
		r.timeout = 60 * time.Second
	}
	for attempt := 0; ; attempt++ {
		if err := c.Limiter.Wait(ctx, r.priority); err != nil {
			return err
		}
		err := c.doOnce(ctx, r, out)
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusTooManyRequests {
			if general := c.Limiter.Refused(apiErr); general && attempt < 2 {
				continue
			}
		}
		return err
	}
}

func (c *Client) doOnce(ctx context.Context, r *request, out any) error {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	req, err := c.newRequest(ctx, r)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return parseError(resp)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseSize))
		return nil
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(out); err != nil {
		return fmt.Errorf("unexpected answer to %s %s: %w", r.method, r.path, err)
	}
	return nil
}

func (c *Client) get(ctx context.Context, p Priority, path string, query url.Values, out any) error {
	return c.do(ctx, &request{method: http.MethodGet, path: path, query: query, priority: p}, out)
}

func (c *Client) send(ctx context.Context, p Priority, method, path string, body, out any) error {
	r := &request{method: method, path: path, priority: p}
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r.body, r.bodyType = data, "application/json"
	}
	return c.do(ctx, r, out)
}

// Upload stores a file on the forum. kind is "composer" for posts and
// "chat-composer" for chat, which may allow different file types.
func (c *Client) Upload(ctx context.Context, kind, name, mimeType string, data []byte) (*Upload, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	_ = w.WriteField("upload_type", kind)
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", mime(name))
	header.Set("Content-Type", mimeType)
	part, err := w.CreatePart(header)
	if err != nil {
		return nil, err
	}
	_, _ = part.Write(data)
	if err = w.Close(); err != nil {
		return nil, err
	}
	var out Upload
	err = c.do(ctx, &request{
		method: http.MethodPost, path: "/uploads.json", body: buf.Bytes(),
		bodyType: w.FormDataContentType(), priority: PriorityUser, timeout: 5 * time.Minute,
	}, &out)
	if err != nil {
		return nil, err
	}
	if out.ShortURL == "" {
		return nil, errors.New("the forum did not accept the file")
	}
	return &out, nil
}

func mime(name string) string {
	return fmt.Sprintf(`form-data; name="file"; filename=%q`, strings.Map(func(r rune) rune {
		if r < ' ' || r == '"' || r == '\\' {
			return '_'
		}
		return r
	}, name))
}

// Download fetches a file named in a post or message. The key goes along only
// for files the forum itself guards, which is also the only case that counts
// against the request limits.
func (c *Client) Download(ctx context.Context, address string, maxSize int64) ([]byte, string, error) {
	target, err := c.Resolve(address)
	if err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", userAgent)
	client := &http.Client{Transport: c.http.Transport}
	if c.guarded(req.URL) {
		if err = c.Limiter.Wait(ctx, PriorityLive); err != nil {
			return nil, "", err
		}
		req.Header.Set("User-Api-Key", c.Key)
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Host != via[0].URL.Host {
				// Guarded files redirect to a signed address on the file store.
				req.Header.Del("User-Api-Key")
			}
			return nil
		}
	} else if c.ownHost(req.URL) {
		if err = c.Limiter.WaitFile(ctx); err != nil {
			return nil, "", err
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", &APIError{Status: resp.StatusCode}
	}
	if resp.ContentLength > maxSize {
		return nil, "", ErrTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSize+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > maxSize {
		return nil, "", ErrTooLarge
	}
	return data, resp.Header.Get("Content-Type"), nil
}

var ErrTooLarge = errors.New("file is too large")

func (c *Client) ownHost(u *url.URL) bool {
	base, err := url.Parse(c.BaseURL)
	return err == nil && u.Host == base.Host && u.Scheme == base.Scheme
}

func (c *Client) guarded(u *url.URL) bool {
	return c.Key != "" && c.ownHost(u) && strings.Contains(u.Path, "/secure-")
}

// Resolve makes an address from the forum absolute. Discourse writes them as
// full, scheme-relative or path-only, the last already with any subfolder. A
// forum behind a proxy may get its own scheme or port wrong, so addresses on
// its host use those the person signed in with.
func (c *Client) Resolve(address string) (string, error) {
	base, err := url.Parse(c.BaseURL + "/")
	if err != nil {
		return "", err
	}
	ref, err := url.Parse(address)
	if err != nil {
		return "", err
	}
	u := base.ResolveReference(ref)
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("unsupported address %q", u.Scheme)
	}
	if u.Hostname() == base.Hostname() {
		u.Scheme, u.Host = base.Scheme, base.Host
	}
	return u.String(), nil
}
