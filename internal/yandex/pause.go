package yandex

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"
)

// How long a login's calls are held back after Yandex asked for a robot check, or for fewer calls.
const (
	captchaPause = 5 * time.Minute
	slowPause    = time.Minute // where Yandex names no time
	maxSlowPause = 15 * time.Minute
)

var (
	// ErrSlowDown means Yandex answered 429. It is also a *TransientError.
	ErrSlowDown = errors.New("yandex: Yandex Eats is asking for fewer calls; try again later")
	// ErrPaused is matched by the error of a call that was not sent, because Yandex lately asked this
	// login for a robot check (the error is also ErrCaptcha) or for fewer calls (also ErrSlowDown).
	ErrPaused = errors.New("yandex: held back for now")
)

// HeldBack reports whether err says Yandex asks for a robot check or for fewer calls, so that no
// further call should follow.
func HeldBack(err error) bool { return errors.Is(err, ErrCaptcha) || errors.Is(err, ErrSlowDown) }

// paused is the error of a call held back. It reads as the answer that began the pause.
type paused struct{ error }

func (p paused) Unwrap() error        { return p.error }
func (p paused) Is(target error) bool { return target == ErrPaused }

type pause struct {
	until time.Time
	why   error
}

// hold starts a pause for a login, or lengthens the one it is in. It is kept apart from what Forget
// drops, so that linking again does not end it.
func (c *Client) hold(loginKey string, d time.Duration, why error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, p := range c.pauses {
		if !c.now().Before(p.until) {
			delete(c.pauses, key)
		}
	}
	if until := c.now().Add(d); until.After(c.pauses[loginKey].until) {
		c.pauses[loginKey] = pause{until, why}
	}
}

// held is the error a call of the login is to be refused with now, or nil.
func (c *Client) held(loginKey string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.pauses[loginKey]; ok && c.now().Before(p.until) {
		return paused{p.why}
	}
	return nil
}

// Held reports whether calls of the login are held back just now.
func (c *Client) Held(loginKey string) bool { return c.held(loginKey) != nil }

// PausedError is the error a call of the login would be refused with just now, unsent, or nil.
func (c *Client) PausedError(loginKey string) error {
	if err := c.held(loginKey); err != nil {
		return notSent{err}
	}
	return nil
}

// retryAfter is how long a 429 asks to wait, in seconds or as a date.
func (c *Client) retryAfter(h http.Header) time.Duration {
	v := h.Get("Retry-After")
	d := slowPause
	if n, err := strconv.ParseUint(v, 10, 64); err == nil {
		d = time.Duration(min(n, uint64(maxSlowPause/time.Second))) * time.Second
	} else if at, err := http.ParseTime(v); err == nil {
		d = at.Sub(c.now())
	}
	return max(0, min(d, maxSlowPause))
}

type settlingKey struct{}

// SettlingOnly lets only the calls that settle an order already sent (payment tracking, awaiting
// payment, the cancel) go out with the context; every other call fails with why, unsent.
func SettlingOnly(ctx context.Context, why error) context.Context {
	// Wrapped once only when refused, so that sentAlready can take the mark off again.
	return context.WithValue(ctx, settlingKey{}, sentAlready(why))
}
