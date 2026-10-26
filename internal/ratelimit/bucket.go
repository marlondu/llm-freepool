// Package ratelimit provides the small token bucket the gateway uses both for
// self-imposed upstream limits and for per-client-key limits (FR-1.6, FR-10.1).
package ratelimit

import (
	"context"
	"sync"
	"time"
)

// maxBurst caps how many requests may be issued back-to-back regardless of the
// configured rate. A bucket sized to a full minute's allowance would let a
// caller spend a whole minute's quota in one second, which upstreams enforce
// against with sliding windows.
const maxBurst = 5

// Bucket is a token bucket allowing rate tokens per minute.
//
// A nil *Bucket is valid and unlimited, so callers can disable limiting without
// branching.
type Bucket struct {
	mu       sync.Mutex
	capacity float64
	tokens   float64
	perToken time.Duration
	last     time.Time
}

// New returns a bucket allowing rate requests per minute with a small burst
// allowance, or nil when rate <= 0 (unlimited).
func New(rate int) *Bucket {
	if rate <= 0 {
		return nil
	}
	burst := rate
	if burst > maxBurst {
		burst = maxBurst
	}
	if burst < 1 {
		burst = 1
	}
	return &Bucket{
		capacity: float64(burst),
		tokens:   float64(burst),
		perToken: time.Minute / time.Duration(rate),
		last:     time.Now(),
	}
}

// Wait blocks until a token is available or ctx is done.
func (b *Bucket) Wait(ctx context.Context) error {
	if b == nil {
		return nil
	}
	for {
		b.mu.Lock()
		now := time.Now()
		if elapsed := now.Sub(b.last); elapsed > 0 {
			b.tokens = minF(b.capacity, b.tokens+float64(elapsed)/float64(b.perToken))
			b.last = now
		}
		if b.tokens >= 1 {
			b.tokens--
			b.mu.Unlock()
			return nil
		}
		deficit := 1 - b.tokens
		wait := time.Duration(deficit * float64(b.perToken))
		b.mu.Unlock()

		if wait <= 0 {
			wait = time.Millisecond
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// TryAcquire consumes a token if one is free, without blocking.
func (b *Bucket) TryAcquire() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	if elapsed := now.Sub(b.last); elapsed > 0 {
		b.tokens = minF(b.capacity, b.tokens+float64(elapsed)/float64(b.perToken))
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// Tokens reports the current token count, for tests and diagnostics.
func (b *Bucket) Tokens() float64 {
	if b == nil {
		return -1
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tokens
}

// Capacity reports the burst allowance.
func (b *Bucket) Capacity() float64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.capacity
}

// PerToken reports the refill interval, so callers can derive the configured
// rate back out of a bucket.
func (b *Bucket) PerToken() time.Duration {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.perToken
}

func minF(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}
