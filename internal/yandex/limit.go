package yandex

import (
	"context"
	"sync"
	"time"
)

// limiter is a token bucket, one for each person, so that the server stays gentle with Yandex.
type limiter struct {
	mu     sync.Mutex
	now    func() time.Time
	rate   float64 // tokens per second
	burst  float64
	tokens float64
	last   time.Time
}

// newLimiter makes a limiter that allows rate requests a second with a burst of burst at once.
func newLimiter(rate float64, burst int, now func() time.Time) *limiter {
	return &limiter{now: now, rate: rate, burst: float64(burst), tokens: float64(burst), last: now()}
}

// reserve takes one token and says how long the caller must wait for it.
func (l *limiter) reserve() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.now()
	l.tokens += t.Sub(l.last).Seconds() * l.rate
	if l.tokens > l.burst {
		l.tokens = l.burst
	}
	l.last = t
	l.tokens--
	if l.tokens >= 0 {
		return 0
	}
	return time.Duration(-l.tokens / l.rate * float64(time.Second))
}

func (l *limiter) giveBack() {
	l.mu.Lock()
	l.tokens++
	l.mu.Unlock()
}

// Wait blocks until a request may go, or ctx ends.
func (l *limiter) Wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d := l.reserve()
	if d == 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		l.giveBack()
		return ctx.Err()
	}
}
