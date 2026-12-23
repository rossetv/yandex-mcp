package wolt

import (
	"context"
	"sync"
	"time"
)

// Limiter is a token bucket shared by every account, so the server as a whole stays gentle with Wolt.
type Limiter struct {
	mu     sync.Mutex
	now    func() time.Time
	rate   float64 // tokens per second
	burst  float64
	tokens float64
	last   time.Time
}

// NewLimiter makes a limiter that allows rate requests a second with a burst of burst at once.
func NewLimiter(rate float64, burst int, now func() time.Time) *Limiter {
	return &Limiter{now: now, rate: rate, burst: float64(burst), tokens: float64(burst), last: now()}
}

// reserve takes one token and says how long the caller must wait for it.
func (l *Limiter) reserve() time.Duration {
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

func (l *Limiter) giveBack() {
	l.mu.Lock()
	l.tokens++
	l.mu.Unlock()
}

// Wait blocks until a request may go, or ctx ends.
func (l *Limiter) Wait(ctx context.Context) error {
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
