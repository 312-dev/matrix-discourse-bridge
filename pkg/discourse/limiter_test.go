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
	"net/http"
	"testing"
	"time"
)

// simulate runs a day against the forum's own rules: a request is refused when
// a window is full, and the limiter must keep that from happening.
func simulateDay(t *testing.T, limits Limits, activeHours int) (polls int, worstGap time.Duration) {
	t.Helper()
	now := time.Unix(1_800_000_000, 0)
	start := now
	l := NewLimiter(limits, nil)
	l.now = func() time.Time { return now }
	for now.Sub(start) < 24*time.Hour {
		if wait := l.reserve(PriorityLive); wait > 0 {
			now = now.Add(wait)
			worstGap = max(worstGap, wait)
			continue
		}
		polls++
		now = now.Add(PollDuration)
		gap := l.PollGap(now.Sub(start) < time.Duration(activeHours)*time.Hour)
		worstGap = max(worstGap, gap)
		now = now.Add(gap)
	}
	return
}

func TestLiveUpdatesFitTheDay(t *testing.T) {
	for _, tc := range []struct {
		name    string
		limits  Limits
		active  int
		maxGap  time.Duration
		reserve int
	}{
		{"current limits, quiet", DefaultLimits, 0, 5 * time.Second, 900},
		{"current limits, always active", DefaultLimits, 24, 12 * time.Second, 500},
		{"old limits, quiet", OldLimits, 0, 16 * time.Second, 650},
		{"old limits, eight active hours", OldLimits, 8, 65 * time.Second, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			polls, worst := simulateDay(t, tc.limits, tc.active)
			t.Logf("%d live requests a day, longest pause %s, %d left for everything else", polls, worst.Round(time.Second), tc.limits.PerDay-polls)
			if left := tc.limits.PerDay - polls; left < tc.reserve {
				t.Errorf("only %d requests left, want %d", left, tc.reserve)
			}
			if worst > tc.maxGap {
				t.Errorf("a pause of %s, want at most %s", worst, tc.maxGap)
			}
		})
	}
}

func TestLimiterPriorities(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	l := NewLimiter(Limits{PerMinute: 20, PerDay: 2880}, nil)
	l.now = func() time.Time { return now }
	take := func(p Priority) (n int) {
		for range 200 {
			switch wait := l.reserve(p); {
			case wait == 0:
				n++
			case wait <= burstEvery:
				now = now.Add(wait)
			default:
				return
			}
		}
		return
	}
	if n := take(PriorityBackground); n != 10 {
		t.Errorf("background took %d of the minute, want 10", n)
	}
	if n := take(PriorityLive); n != 5 {
		t.Errorf("live took %d more, want 5", n)
	}
	if n := take(PriorityUser); n != 4 {
		t.Errorf("the person got %d more, want 4", n)
	}
	now = now.Add(time.Minute)
	if n := take(PriorityUser); n != 19 {
		t.Errorf("a minute later the person got %d, want 19", n)
	}
}

func TestLimiterRefusals(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	newLimiter := func() *Limiter {
		l := NewLimiter(DefaultLimits, nil)
		l.now = func() time.Time { return now }
		l.reserve(PriorityUser)
		now = now.Add(2 * time.Minute)
		for range 8 {
			l.reserve(PriorityUser)
		}
		return l
	}
	l := newLimiter()
	if !l.Refused(&APIError{Status: http.StatusTooManyRequests, LimitCode: codeMinute, RetryAfter: 7 * time.Second}) {
		t.Error("the key's limit was not recognised")
	}
	if got := l.Limits().PerMinute; got != 7 {
		t.Errorf("learned %d a minute, want 7", got)
	}
	if wait := l.reserve(PriorityUser); wait != 7*time.Second {
		t.Errorf("waits %s, want 7s", wait)
	}
	l = NewLimiter(DefaultLimits, nil)
	l.now = func() time.Time { return now }
	for range 8 {
		l.reserve(PriorityUser)
	}
	if !l.Refused(&APIError{Status: http.StatusTooManyRequests, LimitCode: codeMinute}) || l.Limits() != DefaultLimits {
		t.Error("a refusal right after a restart is about requests from before it")
	}
	l = newLimiter()
	if !l.Refused(&APIError{Status: http.StatusTooManyRequests}) || l.Limits() != DefaultLimits {
		t.Error("nginx's refusal must be a short wait and teach nothing about the key")
	}
	l = newLimiter()
	if l.Refused(&APIError{Status: http.StatusTooManyRequests, Type: "rate_limit", RetryAfter: time.Hour}) {
		t.Error("a limit on one action must not stop everything")
	}
}
