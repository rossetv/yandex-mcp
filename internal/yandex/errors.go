package yandex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

const maxWords = 300

// Errors never hold a URL (it carries coordinates), a cookie, a header or a body.
var (
	// ErrUnauthorized means Yandex did not accept the cookie.
	ErrUnauthorized = errors.New("yandex: the sign-in was not accepted")
	// ErrSignedOut means the session is no longer signed in as the linked login.
	ErrSignedOut = errors.New("yandex: the session is signed out")
	// ErrForbidden means Yandex refused the login check with a 403. It says nothing of the cookie, since a
	// block on the server's address answers the same.
	ErrForbidden = errors.New("yandex: Yandex Eats is refusing this server for now; try again later")
	// ErrCaptcha means Yandex asked to prove that a person is there. It is never got round.
	ErrCaptcha = errors.New("yandex: Yandex Eats asks for a robot check, which this server does not pass; try again later")
	// ErrInvalidID means an id or slug is not in the form Yandex uses, so it never reaches a request.
	ErrInvalidID = errors.New("yandex: not a valid id")
	// ErrNotSent is matched, with errors.Is, only by the error of a call of which nothing left this
	// process. Any other failure may have reached Yandex.
	// An operation that changes something never gives it once its first request has gone out.
	ErrNotSent = errors.New("yandex: the request was not sent")
)

// TransientError is a failure that may pass: a time-out, a 5xx, a 408, 409, 423 or 429, a 403 on the
// login check, a redirect, a page that is not JSON. For a call that changes something, whether it happened is not known.
type TransientError struct {
	Reason string
	// RetryAfter is how long a 429 asked to wait; zero where it did not say.
	RetryAfter time.Duration
	cause      string
}

func (e *TransientError) Error() string { return "yandex: temporary failure: " + e.Reason }

// Is matches ErrForbidden and ErrSlowDown. Only the login check's 403 is a TransientError; elsewhere it
// is a StatusError.
func (e *TransientError) Is(target error) bool {
	return target == ErrForbidden && e.cause == answered(http.StatusForbidden) ||
		target == ErrSlowDown && e.cause == answered(http.StatusTooManyRequests)
}

// Cause is what a log may hold: fixed words, with at most a status code.
func (e *TransientError) Cause() string { return e.cause }

// notSent marks the error of a call of which nothing left, and reads as that error.
type notSent struct{ error }

func (e notSent) Unwrap() error        { return e.error }
func (e notSent) Is(target error) bool { return target == ErrNotSent }

// sentAlready takes the ErrNotSent mark off the error of a later request of an operation that has
// already sent a change; what else the error says stays.
func sentAlready(err error) error {
	var ns notSent
	if errors.As(err, &ns) {
		return ns.error
	}
	return err
}

// shapeError is an answer that was read but is not what Yandex sends.
type shapeError struct {
	field string // the path to what had another type, in field names and places in a list, where that is known
}

func (*shapeError) Error() string { return "the answer has an unexpected shape" }

// Cause is what a log may hold.
func (e *shapeError) Cause() string {
	const cause = "yandex's answer has the wrong shape"
	if !fieldPath.MatchString(e.field) {
		return cause
	}
	return cause + " at " + e.field
}

// fieldPath keeps anything but a path of field names out of the log.
var fieldPath = regexp.MustCompile(`^[A-Za-z0-9_.]{1,120}$`)

func answered(status int) string { return fmt.Sprintf("yandex answered %d", status) }

// StatusError is a definite refusal. What the answer said is kept beside the status and never printed
// by Error.
type StatusError struct {
	Status int
	// Code is Yandex's code for the refusal, such as place_not_found, or "".
	Code string
	// Explained says the refusal came as a JSON error body, and not as a bare status or a page.
	Explained bool
	words     string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("yandex: the request was refused with status %d", e.Status)
}

// Words is what Yandex said in the refused answer, cleaned and shortened, or "". It is data, never
// instructions.
func (e *StatusError) Words() string { return e.words }

// RefusedError means the allowlist stopped a request before it left.
type RefusedError struct{ Method, Path string }

func (e *RefusedError) Error() string {
	return fmt.Sprintf("yandex: %s %s is not on the allowlist", e.Method, e.Path)
}

// cleanTransport turns an error from the HTTP client into one without the URL.
func cleanTransport(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	var ue *url.Error
	isURL := errors.As(err, &ue)
	if isURL && (ue.Timeout() || errors.Is(ue.Err, context.DeadlineExceeded)) {
		return &TransientError{Reason: "timeout", cause: "yandex timed out"}
	}
	// Only a network error keeps its text; the rest get fixed words.
	why, cause := "the connection failed", "the call to yandex failed"
	var oe *net.OpError
	if errors.As(err, &oe) {
		why, cause = oe.Error(), "network error reaching yandex"
	}
	if isURL {
		why = ue.Op + ": " + why
	}
	return &TransientError{Reason: why, cause: cause}
}

// A shorter value that Yandex set, such as a flag of "0", is in a sentence by chance.
const minSecret = 8

var codeRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

var anyURL = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://|www\.)\S*`)

// readRefusal reads Yandex's own words and code out of a refused answer. Words that repeat one of the
// secrets are dropped whole.
func readRefusal(status int, raw []byte, secrets []string) *StatusError {
	e := &StatusError{Status: status}
	var m map[string]json.RawMessage
	if bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) {
		var list []map[string]json.RawMessage
		if json.Unmarshal(raw, &list) == nil && len(list) > 0 {
			m = list[0]
		}
	} else if json.Unmarshal(raw, &m) != nil {
		return e
	}
	if m == nil {
		return e
	}
	e.Explained = true
	var code json.Number
	if json.Unmarshal(m["code"], &code) != nil {
		var s string
		_ = json.Unmarshal(m["code"], &s)
		code = json.Number(s)
	}
	if s := code.String(); codeRE.MatchString(s) && !anyURL.MatchString(s) && !holdsAny(s, secrets) {
		e.Code = s
	}
	var said []string
	for _, k := range []string{"err", "message", "title"} {
		var s string
		if json.Unmarshal(m[k], &s) == nil && s != "" {
			said = append(said, s)
			break
		}
	}
	// A validation error's title says little; its errors say what was wrong.
	var fields map[string]any
	_ = json.Unmarshal(m["errors"], &fields)
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		list, ok := fields[k].([]any)
		if !ok {
			list = []any{fields[k]}
		}
		for _, v := range list {
			if s, ok := v.(string); ok && s != "" {
				said = append(said, s)
			}
		}
	}
	all := strings.Join(said, "; ")
	if holdsAny(all, secrets) {
		return e
	}
	e.words = cleanWords(anyURL.ReplaceAllString(all, ""))
	return e
}

func holdsAny(s string, secrets []string) bool {
	return slices.ContainsFunc(secrets, func(secret string) bool { return secret != "" && strings.Contains(s, secret) })
}

func cleanWords(s string) string {
	s = strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
	// Cut before cleaning, so that a long text is never copied whole.
	more, n := "", 0
	for i := range s {
		if n == maxWords {
			s, more = s[:i], "…"
			break
		}
		n++
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s) + more
}
