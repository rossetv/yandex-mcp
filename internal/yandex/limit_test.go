package yandex

import (
	"context"
	"testing"
	"time"
)

func TestLimiterBurstThenPaces(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	l := newLimiter(2, 2, func() time.Time { return now })
	for i := 0; i < 2; i++ {
		if d := l.reserve(); d != 0 {
			t.Fatalf("burst call %d waits %v, want none", i, d)
		}
	}
	if d := l.reserve(); d != 500*time.Millisecond {
		t.Fatalf("third call waits %v, want 500ms", d)
	}
	now = now.Add(10 * time.Second)
	if l.reserve() != 0 {
		t.Fatal("tokens should refill with time")
	}
}

func TestLimiterWaitHonoursContext(t *testing.T) {
	t.Parallel()
	l := newLimiter(0.001, 1, time.Now)
	ctx, cancel := context.WithCancel(context.Background())
	if err := l.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := l.Wait(ctx); err == nil {
		t.Fatal("a cancelled wait should fail")
	}
}
