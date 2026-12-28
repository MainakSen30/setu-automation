package auth

import (
	"sync"
	"testing"
	"time"
)

func TestRateLimiterFixedWindow(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	limiter := NewRateLimiter(2, time.Minute)
	limiter.now = func() time.Time { return now }

	for i := 0; i < 2; i++ {
		if allowed, _ := limiter.Allow("ip:1.2.3.4"); !allowed {
			t.Fatalf("Allow() attempt %d = false, want true", i+1)
		}
	}
	allowed, retryAfter := limiter.Allow("ip:1.2.3.4")
	if allowed {
		t.Fatal("Allow() over limit = true, want false")
	}
	if retryAfter != time.Minute {
		t.Errorf("retryAfter = %v, want 1m", retryAfter)
	}

	// A different key has its own window.
	if allowed, _ := limiter.Allow("ip:5.6.7.8"); !allowed {
		t.Error("Allow(other key) = false, want true")
	}

	now = now.Add(30 * time.Second)
	allowed, retryAfter = limiter.Allow("ip:1.2.3.4")
	if allowed || retryAfter != 30*time.Second {
		t.Errorf("Allow() mid-window = (%v, %v), want (false, 30s)", allowed, retryAfter)
	}

	now = now.Add(30 * time.Second)
	if allowed, _ := limiter.Allow("ip:1.2.3.4"); !allowed {
		t.Error("Allow() after window = false, want true")
	}
}

func TestRateLimiterDefaultsAndEviction(t *testing.T) {
	limiter := NewRateLimiter(0, 0)
	if limiter.limit != 1 || limiter.window != time.Minute {
		t.Errorf("fallback limit/window = (%d, %v), want (1, 1m)", limiter.limit, limiter.window)
	}

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	limiter = NewRateLimiter(5, time.Minute)
	limiter.now = func() time.Time { return now }
	limiter.maxEntries = 2

	limiter.Allow("old")
	now = now.Add(time.Second)
	limiter.Allow("new")
	now = now.Add(time.Second)
	limiter.Allow("third")

	if len(limiter.entries) > limiter.maxEntries {
		t.Errorf("entries = %d, want at most %d", len(limiter.entries), limiter.maxEntries)
	}
	now = now.Add(2 * time.Minute)
	for i := 0; i < 3; i++ {
		limiter.Allow("fresh-" + string(rune('a'+i)))
	}
	if len(limiter.entries) > limiter.maxEntries {
		t.Errorf("entries after expiry refill = %d, want at most %d", len(limiter.entries), limiter.maxEntries)
	}
}

func TestRateLimiterConcurrentAccess(t *testing.T) {
	const limit = 10
	limiter := NewRateLimiter(limit, time.Minute)
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		allowed int
	)
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, _ := limiter.Allow("shared"); ok {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if allowed != limit {
		t.Errorf("allowed = %d, want %d", allowed, limit)
	}
}
