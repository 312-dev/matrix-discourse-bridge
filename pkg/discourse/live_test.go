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
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type seedData struct {
	Users map[string]struct {
		ID  int64  `json:"id"`
		Key string `json:"key"`
	} `json:"users"`
	Topics     map[string]int64 `json:"topics"`
	Categories map[string]int64 `json:"categories"`
	Chat       map[string]int64 `json:"chat"`
	URL        string           `json:"url"`
}

// liveForum gives the test forum's seed data. See dev/README.md.
func liveForum(t *testing.T) *seedData {
	path := os.Getenv("DISCOURSE_TEST_SEED")
	if path == "" {
		t.Skip("DISCOURSE_TEST_SEED is not set")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var seed seedData
	if err = json.Unmarshal(raw, &seed); err != nil {
		t.Fatal(err)
	}
	if u := os.Getenv("DISCOURSE_TEST_URL"); u != "" {
		seed.URL = u
	}
	return &seed
}

type countingTransport struct {
	mu    sync.Mutex
	polls int
	codes map[int]int
}

func (c *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	c.mu.Lock()
	defer c.mu.Unlock()
	if strings.Contains(req.URL.Path, "/message-bus/") {
		c.polls++
	}
	if resp != nil {
		c.codes[resp.StatusCode]++
	}
	return resp, err
}

// TestLiveBudget measures what live updates cost against the request limits.
func TestLiveBudget(t *testing.T) {
	seed := liveForum(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	counter := &countingTransport{codes: map[int]int{}}
	alice := NewClient(&http.Client{Transport: counter}, seed.URL, seed.Users["alice"].Key, NewLimiter(DefaultLimits, nil))
	bob := NewClient(http.DefaultClient, seed.URL, seed.Users["bob"].Key, NewLimiter(DefaultLimits, nil))
	if os.Getenv("DISCOURSE_TEST_OLD_LIMITS") != "" {
		alice.Limiter, bob.Limiter = NewLimiter(OldLimits, nil), NewLimiter(OldLimits, nil)
	}
	lounge := seed.Chat["lounge"]

	type arrival struct {
		id int64
		at time.Time
	}
	arrivals := make(chan arrival, 100)
	bus := NewBus(alice, RandomID(), func(_ context.Context, m BusMessage) {
		var data struct {
			Type    string       `json:"type"`
			Message *ChatMessage `json:"chat_message"`
		}
		if json.Unmarshal(m.Data, &data) == nil && data.Type == "sent" && data.Message != nil {
			arrivals <- arrival{data.Message.ID, time.Now()}
		}
	})
	bus.Active = func() bool { return true }
	bus.Subscribe(map[string]int64{"/chat/" + id(lounge): -1})
	busCtx, stop := context.WithCancel(ctx)
	go func() { _ = bus.Run(busCtx) }()
	time.Sleep(2 * time.Second)

	started := time.Now()
	const count = 12
	var worst, total time.Duration
	for i := range count {
		sent := time.Now()
		msgID, err := bob.SendChat(ctx, lounge, &NewChatMessage{Message: "budget test " + RandomID()})
		if err != nil {
			t.Fatal(err)
		}
		for {
			select {
			case a := <-arrivals:
				if a.id != msgID {
					continue
				}
				d := a.at.Sub(sent)
				worst, total = max(worst, d), total+d
			case <-time.After(15 * time.Second):
				t.Fatalf("message %d never arrived", i)
			}
			break
		}
		time.Sleep(4 * time.Second)
	}
	elapsed := time.Since(started)
	stop()
	counter.mu.Lock()
	t.Logf("%d messages in %s: %d live requests, delay from sending mean %s worst %s, answers %v",
		count, elapsed.Round(time.Second), counter.polls, (total / count).Round(time.Millisecond), worst.Round(time.Millisecond), counter.codes)
	polls := counter.polls
	counter.mu.Unlock()
	if limit := int(elapsed/PollDuration) + 2; polls > limit {
		t.Errorf("used %d live requests, expected at most %d", polls, limit)
	}

	// What was missed while disconnected must come from the backlog.
	var missed []int64
	for range 3 {
		msgID, err := bob.SendChat(ctx, lounge, &NewChatMessage{Message: "backlog test " + RandomID()})
		if err != nil {
			t.Fatal(err)
		}
		missed = append(missed, msgID)
	}
	again, stopAgain := context.WithTimeout(ctx, 10*time.Second)
	defer stopAgain()
	go func() { _ = bus.Run(again) }()
	for _, want := range missed {
		select {
		case a := <-arrivals:
			if a.id != want {
				t.Fatalf("backlog gave message %d, want %d", a.id, want)
			}
		case <-again.Done():
			t.Fatalf("message %d was not in the backlog", want)
		}
	}
}

// TestLiveRefusal uses up a minute's requests and checks how the forum says so.
func TestLiveRefusal(t *testing.T) {
	seed := liveForum(t)
	carol := NewClient(http.DefaultClient, seed.URL, seed.Users["carol"].Key, nil)
	for n := range 60 {
		time.Sleep(100 * time.Millisecond) // stay below nginx's own limit
		err := carol.doOnce(t.Context(), &request{method: http.MethodGet, path: "/session/current.json", timeout: 20 * time.Second}, nil)
		if err == nil {
			continue
		}
		apiErr, ok := err.(*APIError)
		if !ok || apiErr.Status != http.StatusTooManyRequests {
			t.Fatal(err)
		}
		t.Logf("refused after %d requests: code %q, retry after %s, %v", n, apiErr.LimitCode, apiErr.RetryAfter, apiErr.Messages)
		if apiErr.LimitCode != codeMinute || apiErr.RetryAfter <= 0 {
			t.Error("the answer does not name the limit and the wait")
		}
		return
	}
	t.Fatal("never refused")
}
