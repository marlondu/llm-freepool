package upstream

import (
	"context"
	"sync"
	"time"
)

// limiter is a token bucket used to keep the gateway below a source's request
// rate limit, so probing cannot trip upstream anti-abuse controls (FR-1.6).
type limiter struct {
	mu       sync.Mutex
	capacity float64
	tokens   float64
	perToken time.Duration
	last     time.Time
}

// maxBurst caps how many requests may be issued back-to-back regardless of the
// configured rpm. A bucket sized to the full per-minute allowance would let a
// caller spend a whole minute's quota in one second, which upstreams enforce
// against with sliding windows.
const maxBurst = 5

// newLimiter builds a limiter allowing rpm requests per minute with a small
// burst allowance.
func newLimiter(rpm int) *limiter {
	if rpm <= 0 {
		return nil
	}
	burst := rpm
	if burst > maxBurst {
		burst = maxBurst
	}
	if burst < 1 {
		burst = 1
	}
	return &limiter{
		capacity: float64(burst),
		tokens:   float64(burst),
		perToken: time.Minute / time.Duration(rpm),
		last:     time.Now(),
	}
}

// wait blocks until a token is available or ctx is done.
func (l *limiter) wait(ctx context.Context) error {
	for {
		l.mu.Lock()
		now := time.Now()
		if elapsed := now.Sub(l.last); elapsed > 0 {
			l.tokens = minF(l.capacity, l.tokens+float64(elapsed)/float64(l.perToken))
			l.last = now
		}
		if l.tokens >= 1 {
			l.tokens--
			l.mu.Unlock()
			return nil
		}
		deficit := 1 - l.tokens
		wait := time.Duration(deficit * float64(l.perToken))
		l.mu.Unlock()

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

// tokensNow reports the current token count, for tests.
func (l *limiter) tokensNow() float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.tokens
}

func minF(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}
