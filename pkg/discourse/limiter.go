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
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Priority says who is waiting for a request, and so how much of the limits it may use.
type Priority int

const (
	// PriorityBackground is history and list syncing. It leaves half of each
	// minute, and a fifth of the day, to the others.
	PriorityBackground Priority = iota
	// PriorityLive is the live connection and fetching what it announces.
	PriorityLive
	// PriorityUser is something the person did just now.
	PriorityUser
)

// Limits are what a forum allows one user API key. They come from the forum's
// server configuration, which it does not publish.
type Limits struct {
	PerMinute int
	PerDay    int
}

var (
	// DefaultLimits are those of Discourse 2026.9 and later.
	DefaultLimits = Limits{PerMinute: 50, PerDay: 4000}
	// OldLimits are those of 2026.7 and earlier.
	OldLimits = Limits{PerMinute: 20, PerDay: 2880}
)

// LimitsFor picks the default limits of a version such as "2026.11.0-latest.2".
// Anything it does not recognise gets the lower ones.
func LimitsFor(version string) Limits {
	var year, month int
	if n, _ := fmt.Sscanf(version, "%d.%d", &year, &month); n == 2 && (year > 2026 || (year == 2026 && month >= 9)) {
		return DefaultLimits
	}
	return OldLimits
}

const (
	codeMinute = "user_api_key_limiter_60_secs"
	codeDay    = "user_api_key_limiter_1_day"

	// Discourse's standard nginx configuration turns away an address that sends
	// more than 12 requests a second. Images count, and so does everyone else
	// who uses the forum from this address.
	burstSize  = 8
	burstEvery = time.Second / 6

	// PollDuration is how long the forum holds a live request open.
	PollDuration = 25 * time.Second
)

// Limiter keeps one key inside its forum's limits. Both are sliding windows on
// the forum: the last 60 seconds and the last 24 hours.
type Limiter struct {
	mu     sync.Mutex
	limits Limits
	recent []time.Time
	// first is when the first request was made. Until a minute later, requests
	// from before a restart may still count on the forum.
	first time.Time
	// hours counts requests by hour since the epoch, for the last 24 hours.
	hours        map[int64]int
	blockedUntil time.Time
	// burstFull is when the burst allowance will be back to its full size.
	burstFull time.Time
	now       func() time.Time
}

func NewLimiter(limits Limits, usage map[int64]int) *Limiter {
	if limits.PerMinute <= 0 {
		limits.PerMinute = DefaultLimits.PerMinute
	}
	if limits.PerDay <= 0 {
		limits.PerDay = DefaultLimits.PerDay
	}
	l := &Limiter{limits: limits, hours: map[int64]int{}, now: time.Now}
	for h, n := range usage {
		l.hours[h] = n
	}
	return l
}

// Usage returns the request counts by hour, to carry over a restart.
func (l *Limiter) Usage() map[int64]int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.trim(l.now())
	out := make(map[int64]int, len(l.hours))
	for h, n := range l.hours {
		out[h] = n
	}
	return out
}

func (l *Limiter) SetLimits(limits Limits) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.limits = limits
}

func (l *Limiter) Limits() Limits {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limits
}

func (l *Limiter) trim(now time.Time) {
	cut := 0
	for cut < len(l.recent) && now.Sub(l.recent[cut]) >= time.Minute {
		cut++
	}
	l.recent = l.recent[cut:]
	oldest := now.Unix()/3600 - 24
	for h := range l.hours {
		if h < oldest {
			delete(l.hours, h)
		}
	}
}

func (l *Limiter) usedToday() (n int) {
	for _, c := range l.hours {
		n += c
	}
	return
}

func (l *Limiter) allowance(p Priority) (minute, day int) {
	switch p {
	case PriorityBackground:
		return max(l.limits.PerMinute/2, 1), l.limits.PerDay * 8 / 10
	case PriorityLive:
		return max(l.limits.PerMinute-5, 1), l.limits.PerDay * 95 / 100
	default:
		return max(l.limits.PerMinute-1, 1), l.limits.PerDay
	}
}

// reserve takes a slot, or says how long until it is worth asking again.
func (l *Limiter) reserve(p Priority) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if l.first.IsZero() {
		l.first = now
	}
	l.trim(now)
	if wait := l.blockedUntil.Sub(now); wait > 0 {
		return wait
	}
	minute, day := l.allowance(p)
	if l.usedToday() >= day {
		return time.Minute
	}
	if len(l.recent) >= minute {
		return max(time.Minute-now.Sub(l.recent[len(l.recent)-minute]), 10*time.Millisecond)
	}
	if wait := l.reserveBurst(now); wait > 0 {
		return wait
	}
	l.recent = append(l.recent, now)
	l.hours[now.Unix()/3600]++
	return 0
}

func (l *Limiter) reserveBurst(now time.Time) time.Duration {
	full := l.burstFull
	if full.Before(now) {
		full = now
	}
	full = full.Add(burstEvery)
	if over := full.Sub(now) - burstSize*burstEvery; over > 0 {
		return over
	}
	l.burstFull = full
	return 0
}

// Wait blocks until a request of this priority may go out.
func (l *Limiter) Wait(ctx context.Context, p Priority) error {
	if l == nil {
		return ctx.Err()
	}
	return waitFor(ctx, func() time.Duration { return l.reserve(p) })
}

// WaitFile blocks until a public file may be fetched from the forum. Files do
// not count against the key's limits, only against the burst allowance.
func (l *Limiter) WaitFile(ctx context.Context) error {
	if l == nil {
		return ctx.Err()
	}
	return waitFor(ctx, func() time.Duration {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.reserveBurst(l.now())
	})
}

func waitFor(ctx context.Context, reserve func() time.Duration) error {
	for {
		wait := reserve()
		if wait <= 0 {
			return ctx.Err()
		}
		timer := time.NewTimer(min(wait, time.Minute))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// Refused records a 429 answer. It reports whether a limit on all requests was
// the cause, so that the request was not looked at and can be sent again. Other
// limits guard one action, such as creating topics, and waiting for them would
// hold up everything else.
func (l *Limiter) Refused(err *APIError) (general bool) {
	if l == nil || err.Status != http.StatusTooManyRequests {
		return false
	}
	perIP := strings.HasPrefix(err.LimitCode, "ip_") || strings.HasPrefix(err.LimitCode, "id_")
	// nginx names no limit. Discourse always gives at least an error type.
	fromProxy := err.LimitCode == "" && err.Type == ""
	if err.LimitCode != codeMinute && err.LimitCode != codeDay && !perIP && !fromProxy {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.trim(now)
	wait := err.RetryAfter
	if wait <= 0 {
		wait = 30 * time.Second
		if fromProxy {
			wait = 3 * time.Second
		}
	}
	switch err.LimitCode {
	case codeMinute:
		// Turned away below the assumed limit: this forum allows less.
		if n := len(l.recent); n < l.limits.PerMinute && n > 1 && now.Sub(l.first) > time.Minute {
			l.limits.PerMinute = max(n-1, 5)
		}
	case codeDay:
		if n := l.usedToday(); n < l.limits.PerDay && n > 500 {
			l.limits.PerDay = n
		}
	}
	if until := now.Add(wait); until.After(l.blockedUntil) {
		l.blockedUntil = until
	}
	return true
}

// PollGap is how long to leave between two live requests. An unbroken
// connection takes 3,456 requests a day, more than old forums allow in total,
// so quiet times get a pause. Nothing is lost in it: the forum keeps a backlog.
func (l *Limiter) PollGap(active bool) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.trim(l.now())
	used := float64(l.usedToday()) / float64(l.limits.PerDay)
	share := 0.75
	switch {
	case used > 0.93:
		share = 0.35
	case used > 0.85:
		share = 0.6
	case active:
		return 0
	}
	cycle := time.Duration(float64(24*time.Hour) / (share * float64(l.limits.PerDay)))
	return max(cycle-PollDuration, 0)
}
