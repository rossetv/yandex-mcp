package yandex

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// pauseFake answers with what mode says, and counts what reaches it.
type pauseFake struct {
	mode, retryAfter string
	hits             int
	now              time.Time
}

func newPauseFake(t *testing.T) (*Client, *pauseFake) {
	t.Helper()
	f := &pauseFake{now: time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)}
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		f.hits++
		switch f.mode {
		case "captcha":
			_, _ = io.WriteString(w, `{"type":"captcha"}`)
		case "429":
			if f.retryAfter != "" {
				w.Header().Set("Retry-After", f.retryAfter)
			}
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}, WithClock(func() time.Time { return f.now }), WithOrdering())
	return c, f
}

func TestAfterARobotCheckOrA429ThatLoginIsHeldBack(t *testing.T) {
	t.Parallel()
	date := time.Date(2030, 1, 2, 12, 3, 0, 0, time.UTC).Format(http.TimeFormat)
	for name, tc := range map[string]struct {
		mode, retryAfter string
		is               error
		held             time.Duration
	}{
		"a robot check":    {"captcha", "", ErrCaptcha, captchaPause},
		"429":              {"429", "", ErrSlowDown, time.Minute},
		"429 in seconds":   {"429", "120", ErrSlowDown, 2 * time.Minute},
		"429 with a date":  {"429", date, ErrSlowDown, 3 * time.Minute},
		"429 for too long": {"429", "999999999", ErrSlowDown, maxSlowPause},
	} {
		c, f := newPauseFake(t)
		f.mode, f.retryAfter = tc.mode, tc.retryAfter
		if err := c.do(as("a"), layout, nil); !errors.Is(err, tc.is) || errors.Is(err, ErrNotSent) || errors.Is(err, ErrPaused) {
			t.Fatalf("%s: first %v", name, err)
		}
		f.mode = ""
		c.Forget("a")
		f.now = f.now.Add(tc.held - time.Second)
		err := c.do(as("a"), layout, nil)
		if !errors.Is(err, tc.is) || !errors.Is(err, ErrNotSent) || !errors.Is(err, ErrPaused) || f.hits != 1 ||
			errors.Is(tc.is, ErrSlowDown) && !isTransient(err) {
			t.Errorf("%s: held %v, %d sent", name, err, f.hits)
		}
		if err := c.do(as("b"), layout, nil); err != nil {
			t.Errorf("%s: another login: %v", name, err)
		}
		f.now = f.now.Add(2 * time.Second)
		if err := c.do(as("a"), layout, nil); err != nil {
			t.Errorf("%s: after the pause: %v", name, err)
		}
	}
}

func TestDuringAPauseOnlyWhatSettlesAnOrderIsSent(t *testing.T) {
	t.Parallel()
	c, f := newPauseFake(t)
	f.mode = "captcha"
	ctx := context.Background()
	_ = c.do(ctx, layout, nil)
	f.mode = ""

	// Calls with no login key share one pause.
	if _, err := c.Launch(ctx, layout.Token); !errors.Is(err, ErrPaused) || f.hits != 1 {
		t.Errorf("another call with no login: %v", err)
	}
	_, err := placeOrder(c, madeUpOffer())
	if SortOrderError(err) != OrderRefused || !errors.Is(err, ErrNotSent) || f.hits != 1 {
		t.Errorf("the order: %v, %d sent", err, f.hits)
	}
	_, _, _ = c.PaymentStatus(ctx, layout.Token, madeUpOrderNr)
	_, _ = c.AwaitingPayment(ctx, layout.Token, "KZT")
	_ = c.CancelUnpaid(WithGiveUp(ctx, madeUpOrderNr), layout.Token, madeUpOrderNr)
	if f.hits != 4 {
		t.Errorf("%d calls arrived, want the three that settle", f.hits-1)
	}
}

func TestAContextForSettlingSendsNothingElse(t *testing.T) {
	t.Parallel()
	c, f := newPauseFake(t)
	why := errors.New("made up: " + strings.Repeat("x", 3))
	ctx := SettlingOnly(context.Background(), why)
	if err := c.do(ctx, layout, nil); !errors.Is(err, why) || f.hits != 0 {
		t.Errorf("%v, %d sent", err, f.hits)
	}
	if _, _, err := c.PaymentStatus(ctx, layout.Token, madeUpOrderNr); err != nil || f.hits != 1 {
		t.Errorf("%v, %d sent", err, f.hits)
	}
}

func TestAPauseThatStartsMidwayDoesNotSayTheChangeWasNeverSent(t *testing.T) {
	t.Parallel()
	var c *Client
	c = testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		// Another call of the same person is answered with a robot check meanwhile.
		_ = c.robotCheck("a")
		w.WriteHeader(http.StatusNoContent)
	})
	err := c.EmptyCart(as("a"), layout.Token, Point{Lat: 51.1283, Lon: 71.4305}, "made_up_shop")
	if !errors.Is(err, ErrPaused) || errors.Is(err, ErrNotSent) {
		t.Fatalf("err = %v", err)
	}
}

func TestAnEndedPauseIsDroppedWhenAnotherBegins(t *testing.T) {
	t.Parallel()
	c, f := newPauseFake(t)
	f.mode = "captcha"
	_ = c.do(as("a"), layout, nil)
	f.now = f.now.Add(time.Minute)
	_ = c.do(as("b"), layout, nil)
	f.now = f.now.Add(captchaPause - time.Minute)
	_ = c.do(as("c"), layout, nil)
	if _, ok := c.pauses["a"]; ok || len(c.pauses) != 2 || !c.Held("b") {
		t.Errorf("kept %d pauses, a=%v", len(c.pauses), ok)
	}
}
