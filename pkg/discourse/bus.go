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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// BusMessage is one live update.
type BusMessage struct {
	Channel   string          `json:"channel"`
	MessageID int64           `json:"message_id"`
	Data      json.RawMessage `json:"data"`
}

const statusChannel = "/__status"

// Bus is the live connection: long polling of Discourse's MessageBus. One
// request covers every channel and stays open for PollDuration, during which
// updates arrive as they happen.
type Bus struct {
	client   *Client
	clientID string
	handle   func(context.Context, BusMessage)

	mu        sync.Mutex
	positions map[string]int64
	changed   chan struct{}
	wakeup    chan struct{}

	// Active reports whether the person is using the forum now, when updates
	// should not wait. OnState is told when the connection starts and stops working.
	Active  func() bool
	OnState func(error)
}

func NewBus(client *Client, clientID string, handle func(context.Context, BusMessage)) *Bus {
	return &Bus{
		client: client, clientID: clientID, handle: handle,
		positions: map[string]int64{},
		changed:   make(chan struct{}, 1),
		wakeup:    make(chan struct{}, 1),
	}
}

// Subscribe adds channels at the given positions: the id of the last update
// already seen, or -1 to start with the next one. Channels already followed
// keep their position.
func (b *Bus) Subscribe(channels map[string]int64) {
	b.mu.Lock()
	added := false
	for name, pos := range channels {
		if _, ok := b.positions[name]; !ok {
			b.positions[name] = pos
			added = true
		}
	}
	b.mu.Unlock()
	if added {
		signal(b.changed)
	}
}

func (b *Bus) Unsubscribe(channels ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, name := range channels {
		delete(b.positions, name)
	}
}

func (b *Bus) Positions() map[string]int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return maps.Clone(b.positions)
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Run polls until the context ends or the forum rejects the key.
func (b *Bus) Run(ctx context.Context) error {
	failures := 0
	for ctx.Err() == nil {
		started := time.Now()
		err := b.poll(ctx)
		if ctx.Err() != nil {
			break
		}
		var gap time.Duration
		if err != nil {
			if IsStatus(err, http.StatusForbidden) {
				return err
			}
			failures++
			if b.OnState != nil && failures > 1 {
				b.OnState(err)
			}
			gap = min(time.Duration(1<<min(failures, 7))*time.Second, 2*time.Minute)
			var apiErr *APIError
			if errors.As(err, &apiErr) {
				gap = max(gap, min(apiErr.RetryAfter, 5*time.Minute))
			}
		} else {
			failures = 0
			gap = b.client.Limiter.PollGap(b.Active != nil && b.Active())
			// A proxy that ends the request with each update must not turn a
			// busy forum into a stream of requests.
			if short := 2*time.Second - time.Since(started); short > gap {
				gap = short
			}
		}
		b.pause(ctx, gap)
	}
	return ctx.Err()
}

// pause waits between polls. A new channel or renewed activity cuts it short.
func (b *Bus) pause(ctx context.Context, gap time.Duration) {
	if gap <= 0 {
		return
	}
	timer := time.NewTimer(gap)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	case <-b.wakeup:
	case <-b.changed:
		// poll sends the new channels anyway.
	}
}

// Wake ends the pause between polls, for when the person starts using the forum.
func (b *Bus) Wake() { signal(b.wakeup) }

// refreshAfter is how long a request is left open before new channels cut it
// short. A request that is already open cannot take them in.
const refreshAfter = 10 * time.Second

// watchChannels ends the request when channels are added.
func (b *Bus) watchChannels(ctx context.Context, stop context.CancelFunc) {
	started := time.Now()
	select {
	case <-ctx.Done():
	case <-b.changed:
		timer := time.NewTimer(refreshAfter - time.Since(started))
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
			stop()
		}
	}
}

func (b *Bus) poll(ctx context.Context) error {
	if err := b.client.Limiter.Wait(ctx, PriorityLive); err != nil {
		return err
	}
	select {
	case <-b.changed:
	default:
	}
	form := url.Values{}
	for name, pos := range b.Positions() {
		form.Set(name, strconv.FormatInt(pos, 10))
	}
	pollCtx, cancel := context.WithTimeout(ctx, 2*PollDuration)
	defer cancel()
	req, err := b.client.newRequest(pollCtx, &request{
		method: http.MethodPost, path: "/message-bus/" + b.clientID + "/poll",
		body: []byte(form.Encode()), bodyType: "application/x-www-form-urlencoded",
	})
	if err != nil {
		return err
	}
	req.Header.Set("X-SILENCE-LOGGER", "true")
	go b.watchChannels(pollCtx, cancel)
	resp, err := b.client.http.Do(req)
	if err != nil {
		if errors.Is(pollCtx.Err(), context.Canceled) {
			return nil
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		err = parseError(resp)
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusTooManyRequests {
			b.client.Limiter.Refused(apiErr)
		}
		return err
	}
	if b.OnState != nil {
		b.OnState(nil)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64<<10), maxResponseSize)
	scanner.Split(splitChunks)
	for scanner.Scan() {
		if err = b.deliver(ctx, scanner.Bytes()); err != nil {
			return err
		}
	}
	if err = scanner.Err(); errors.Is(err, io.ErrUnexpectedEOF) || (err != nil && pollCtx.Err() != nil) {
		return nil
	}
	return err
}

var (
	chunkSeparator = []byte("\r\n|\r\n")
	chunkEscaped   = []byte("\r\n||\r\n")
)

// splitChunks separates the batches of a streamed response.
func splitChunks(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if i := bytes.Index(data, chunkSeparator); i >= 0 {
		return i + len(chunkSeparator), data[:i], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func (b *Bus) deliver(ctx context.Context, chunk []byte) error {
	chunk = bytes.TrimSpace(bytes.ReplaceAll(chunk, chunkEscaped, chunkSeparator))
	if len(chunk) == 0 {
		return nil
	}
	var messages []BusMessage
	if err := json.Unmarshal(chunk, &messages); err != nil {
		return err
	}
	for _, msg := range messages {
		if msg.Channel == statusChannel {
			// The forum's own positions, sent for channels that asked for -1 and
			// for those whose position it no longer knows.
			var status map[string]int64
			if json.Unmarshal(msg.Data, &status) == nil {
				b.mu.Lock()
				for name, pos := range status {
					if _, ok := b.positions[name]; ok {
						b.positions[name] = pos
					}
				}
				b.mu.Unlock()
			}
			b.handle(ctx, msg)
			continue
		}
		b.mu.Lock()
		_, followed := b.positions[msg.Channel]
		if followed {
			b.positions[msg.Channel] = msg.MessageID
		}
		b.mu.Unlock()
		if followed {
			b.handle(ctx, msg)
		}
	}
	return nil
}
