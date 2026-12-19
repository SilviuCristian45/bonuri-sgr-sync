package api

import (
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const maxRateLimitKeys = 16384

type limiterEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// KeyedRateLimiter maintains per-key token bucket limiters with periodic eviction.
type KeyedRateLimiter struct {
	mu      sync.Mutex
	entries map[string]*limiterEntry
	rps     rate.Limit
	burst   int
	stopCh  chan struct{}
}

// NewKeyedRateLimiter creates a keyed rate limiter. If rps <= 0, returns nil (disabled).
func NewKeyedRateLimiter(rps float64, burst int) *KeyedRateLimiter {
	if rps <= 0 {
		return nil
	}
	if burst < 1 {
		burst = 1
	}
	rl := &KeyedRateLimiter{
		entries: make(map[string]*limiterEntry),
		rps:     rate.Limit(rps),
		burst:   burst,
		stopCh:  make(chan struct{}),
	}
	go rl.cleanupLoop()
	return rl
}

// Allow returns true if key is allowed to perform a request right now.
func (rl *KeyedRateLimiter) Allow(key string) bool {
	if rl == nil {
		return true
	}
	now := time.Now()
	rl.mu.Lock()
	entry, ok := rl.entries[key]
	if !ok {
		if len(rl.entries) >= maxRateLimitKeys {
			rl.mu.Unlock()
			return false
		}
		entry = &limiterEntry{
			limiter: rate.NewLimiter(rl.rps, rl.burst),
		}
		rl.entries[key] = entry
	}
	entry.lastSeen = now
	allowed := entry.limiter.Allow()
	rl.mu.Unlock()
	return allowed
}

// Stop terminates the background eviction goroutine.
func (rl *KeyedRateLimiter) Stop() {
	if rl == nil {
		return
	}
	select {
	case <-rl.stopCh:
	default:
		close(rl.stopCh)
	}
}

func (rl *KeyedRateLimiter) cleanupLoop() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			cutoff := time.Now().Add(-10 * time.Minute)
			rl.mu.Lock()
			for k, v := range rl.entries {
				if v.lastSeen.Before(cutoff) {
					delete(rl.entries, k)
				}
			}
			rl.mu.Unlock()
		case <-rl.stopCh:
			return
		}
	}
}

func clientIP(r *http.Request, trustProxy bool) string {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return "unknown"
	}
	ip := peer.Addr().Unmap()
	if trustProxy && ip.IsLoopback() {
		// The nearest proxy appends its peer at the right of X-Forwarded-For.
		values := r.Header.Values("X-Forwarded-For")
		if len(values) > 0 {
			last := values[len(values)-1]
			last = last[strings.LastIndexByte(last, ',')+1:]
			if forwarded, err := netip.ParseAddr(strings.TrimSpace(last)); err == nil && forwarded.Zone() == "" {
				ip = forwarded.Unmap()
			}
		}
	}
	return ip.String()
}
