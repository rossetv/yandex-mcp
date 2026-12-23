package wolt

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
)

// Errors never hold a URL (it carries coordinates), a token or a body from Wolt.
var (
	// ErrUnauthorized means Wolt answered 401: the caller should refresh the access token.
	ErrUnauthorized = errors.New("wolt: the access token was not accepted")
	// ErrSignedOut means the refresh endpoint definitely refused the refresh token.
	ErrSignedOut = errors.New("wolt: the session is signed out")
	// ErrInvalidID means an id or slug is not in the form Wolt uses, so it never reaches a request.
	ErrInvalidID = errors.New("wolt: not a valid id")
)

// TransientError is a failure that may pass: a timeout, a 5xx, a 409, a 423, a status below 200, a 403 from the firewall, a page that is not JSON.
type TransientError struct {
	Reason  string
	cause   string
	orderID string // the order a refused answer names, or ""
}

func (e *TransientError) Error() string { return "wolt: temporary failure: " + e.Reason }

// Cause is what a log may hold: fixed words, with at most a status code.
func (e *TransientError) Cause() string { return e.cause }

// shapeError is an answer that was read but is not what Wolt sends.
type shapeError struct{ text string }

func (e *shapeError) Error() string { return e.text }

// Cause is what a log may hold.
func (e *shapeError) Cause() string { return "wolt's answer has the wrong shape" }

func answered(status int) string { return fmt.Sprintf("wolt answered %d", status) }

// StatusError is a definite answer other than success that is neither 401 nor transient.
// What the answer said is kept beside the status and never printed by Error.
type StatusError struct {
	Status int
	answer refusedAnswer
}

// refusedAnswer is what Do takes from the whole of a refused answer.
type refusedAnswer struct {
	results bool   // it may stand for an order
	orderID string // the order it names, or ""
	words   string // Wolt's message, cleaned and shortened, or ""
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("wolt: the request was refused with status %d", e.Status)
}

// unauthorizedError is a 401 whose answer may stand for an order.
type unauthorizedError struct{ answer refusedAnswer }

func (e *unauthorizedError) Error() string { return ErrUnauthorized.Error() }

func (e *unauthorizedError) Unwrap() error { return ErrUnauthorized }

// RefusedError means the allowlist stopped a request before it left.
type RefusedError struct{ Method, Host, Path string }

func (e *RefusedError) Error() string {
	return fmt.Sprintf("wolt: %s %s%s is not on the allowlist", e.Method, e.Host, e.Path)
}

// cleanTransport turns an error from the HTTP client into one without the URL.
func cleanTransport(err error) error {
	var ref *RefusedError
	if errors.As(err, &ref) {
		return ref
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	var ue *url.Error
	isURL := errors.As(err, &ue)
	if isURL && (ue.Timeout() || errors.Is(ue.Err, context.DeadlineExceeded)) {
		return &TransientError{Reason: "timeout", cause: "wolt timed out"}
	}
	// Only a network error keeps its text; the rest get fixed words.
	why, cause := "the connection failed", "the call to wolt failed"
	var oe *net.OpError
	if errors.As(err, &oe) {
		why, cause = oe.Error(), "network error reaching wolt"
	}
	if isURL {
		why = ue.Op + ": " + why
	}
	return &TransientError{Reason: why, cause: cause}
}

// statusError maps a non-2xx status to an error that holds only the status. A 409 is transient: a
// conflict on an order request can mean the order is already being made, so it never reads as refused,
// and neither does a locked resource or a status that is no final answer.
func statusError(status int) error {
	switch {
	case status == http.StatusUnauthorized:
		return ErrUnauthorized
	case status == http.StatusForbidden, status == http.StatusRequestTimeout, status == http.StatusConflict,
		status == http.StatusTooManyRequests, status == http.StatusLocked, status < 200, status >= 500:
		return &TransientError{Reason: fmt.Sprintf("status %d", status), cause: answered(status)}
	case status >= 300 && status < 400:
		return &TransientError{Reason: fmt.Sprintf("unexpected redirect (status %d)", status), cause: answered(status)}
	}
	return &StatusError{Status: status}
}
