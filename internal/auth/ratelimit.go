package auth

import (
	"sync"
	"time"
)

const rateLimiterMaxEntries = 10000

type rateLimitEntry struct {
	windowStart time.Time
	count       int
}

// RateLimiter is a small in-memory fixed-window limiter. It is deliberately
// per-process and temporary; distributed rate limiting needs shared state
// (not Redis in this checkpoint).
type RateLimiter struct {
	mu         sync.Mutex
	limit      int
	window     time.Duration
	now        func() time.Time
	entries    map[string]rateLimitEntry
	maxEntries int
}

// NewRateLimiter returns a fixed-window limiter allowing limit requests per
// key per window. Invalid limits/windows fall back to conservative values.
func NewRateLimiter(limit int, window time.Duration) *RateLimiter {
	if limit < 1 {
		limit = 1
	}
	if window <= 0 {
		window = time.Minute
	}
	return &RateLimiter{
		limit:      limit,
		window:     window,
		now:        time.Now,
		entries:    make(map[string]rateLimitEntry),
		maxEntries: rateLimiterMaxEntries,
	}
}

// Allow records a request for key and reports whether it is allowed. When
// denied, retryAfter is the remaining duration of the current window.
func (l *RateLimiter) Allow(key string) (bool, time.Duration) {
	if key == "" {
		key = "unknown"
	}
	now := l.now()

	l.mu.Lock()
	defer l.mu.Unlock()

	entry, ok := l.entries[key]
	if !ok || now.Sub(entry.windowStart) >= l.window {
		if !ok && len(l.entries) >= l.maxEntries {
			l.evictLocked(now)
		}
		l.entries[key] = rateLimitEntry{windowStart: now, count: 1}
		return true, 0
	}
	if entry.count >= l.limit {
		return false, entry.windowStart.Add(l.window).Sub(now)
	}
	entry.count++
	l.entries[key] = entry
	return true, 0
}

func (l *RateLimiter) evictLocked(now time.Time) {
	for key, entry := range l.entries {
		if now.Sub(entry.windowStart) >= l.window {
			delete(l.entries, key)
		}
	}
	if len(l.entries) < l.maxEntries {
		return
	}
	var (
		oldestKey string
		oldest    time.Time
		first     = true
	)
	for key, entry := range l.entries {
		if first || entry.windowStart.Before(oldest) {
			oldestKey, oldest, first = key, entry.windowStart, false
		}
	}
	delete(l.entries, oldestKey)
}
