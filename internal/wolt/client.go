// Package wolt is the client for Wolt's web API. It can only call the few addresses in the
// allowlist, and one Client serves every account: each call brings the account's access token.
package wolt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
)

const (
	timeout     = 30 * time.Second
	answerLimit = 8 << 20
	maxWords    = 300
	maxConsents = 5

	// The web app's own version, and the number format it asks for.
	builtInVersion = "1.16.169"
	currencyFormat = "wqQxLDIzNC41Ng=="
	checkoutSDK    = "5.56.1"
)

var errBadBase = errors.New("not a usable base address")

// Client calls Wolt. It holds no state of any person.
type Client struct {
	bases    map[Host]string
	ordering bool
	lang     string
	version  string
	// What a call made outside any account is identified by.
	clientID, sessionID string
	now                 func() time.Time
	limiter             *Limiter
	http                *http.Client
	err                 error
}

// Option changes what only a test or the ordering build needs.
type Option func(*Client)

// WithBaseURL replaces the address of one host.
func WithBaseURL(h Host, u string) Option { return func(c *Client) { c.bases[h] = u } }

// WithClock replaces the clock.
func WithClock(now func() time.Time) Option { return func(c *Client) { c.now = now } }

// WithLanguage sets the Accept-Language the answers come in.
func WithLanguage(lang string) Option { return func(c *Client) { c.lang = lang } }

// WithClientVersion replaces the web app version the requests name; an empty one keeps the built-in one.
func WithClientVersion(v string) Option {
	return func(c *Client) {
		if v != "" {
			c.version = v
		}
	}
}

// WithLimiter replaces the shared rate limiter.
func WithLimiter(l *Limiter) Option { return func(c *Client) { c.limiter = l } }

// WithOrdering adds the calls that place an order to what the client may send.
func WithOrdering() Option { return func(c *Client) { c.ordering = true } }

// New makes a client. A base address that is not a URL makes every call fail.
func New(opts ...Option) *Client {
	c := &Client{bases: map[Host]string{}, lang: "en", version: builtInVersion,
		clientID: newUUID(), sessionID: newUUID(), now: time.Now}
	for h, b := range defaultBases {
		c.bases[h] = b
	}
	for _, o := range opts {
		o(c)
	}
	if c.limiter == nil {
		c.limiter = NewLimiter(5, 5, c.now)
	}
	at, err := newAllowTransport(&http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          2,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
	}, c.bases, c.ordering)
	c.err = err
	c.http = &http.Client{
		Timeout:   timeout,
		Transport: at,
		// An answer that points elsewhere is never followed.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return c
}

// Request is one call to Wolt.
type Request struct {
	Method string
	Host   Host
	Path   string
	Query  url.Values
	Body   any    // marshalled as JSON when not nil
	Token  string // the account's access token; empty for calls that need none

	appLocale   bool   // the web app names its locale on this call
	checkoutSDK bool   // the call carries the payment library's version
	device      string // the device id the call itself sends, removed from the answer like the identity's

	last func() error // asked as the request is about to leave; its error keeps it here
}

// Do makes the call and decodes the JSON answer into out (when not nil). The errors it gives hold no
// URL, token or body. The identity's ids and user agent, and anything shaped
// like a device id, are removed from the answer before anything reads it.
func (c *Client) Do(ctx context.Context, r Request, out any) error {
	if c.err != nil {
		return c.err
	}
	var payload io.Reader
	if r.Body != nil {
		b, err := json.Marshal(r.Body)
		if err != nil {
			return errors.New("wolt: the request could not be written")
		}
		payload = bytes.NewReader(b)
	}
	u, err := url.Parse(c.bases[r.Host])
	if err != nil {
		return errBadBase
	}
	u.Path = r.Path
	u.RawQuery = r.Query.Encode()
	req, err := http.NewRequestWithContext(ctx, r.Method, u.String(), payload)
	if err != nil {
		return errors.New("wolt: the request could not be made")
	}
	id := c.identity(ctx)
	c.setBrowser(req.Header, id, "empty", "cors")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	// Without it Wolt refuses to list the saved cards (422).
	req.Header.Set("Platform", "Web")
	req.Header.Set("App-Language", c.lang)
	req.Header.Set("App-Currency-Format", currencyFormat)
	req.Header.Set("Client-Version", c.version)
	req.Header.Set("ClientVersionNumber", c.version)
	setIfAny(req.Header, "X-Wolt-Web-Clientid", id.ClientID)
	setIfAny(req.Header, "W-Wolt-Session-Id", id.SessionID)
	if r.appLocale {
		req.Header.Set("App-Locale", c.lang)
	}
	if r.checkoutSDK {
		req.Header.Set("X-Adyen-Checkout-Sdk-Version", checkoutSDK)
	}
	if r.Body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if r.Token != "" {
		req.Header.Set("Authorization", "Bearer "+r.Token)
	}
	if err := c.limiter.Wait(ctx); err != nil {
		return err
	}
	if r.last != nil {
		if err := r.last(); err != nil {
			return err
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return cleanTransport(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, answerLimit+1))
	if err != nil {
		return &TransientError{Reason: "the answer could not be read", cause: "wolt's answer could not be read"}
	}
	// Measured before the cut, which may bring an answer back under the limit.
	tooLarge := len(raw) > answerLimit
	raw = id.cutFrom(raw, r.device)
	if resp.StatusCode/100 != 2 {
		err := statusError(resp.StatusCode)
		answer := readRefusal(raw, tooLarge)
		var se *StatusError
		var te *TransientError
		switch {
		case errors.As(err, &se):
			se.answer = answer
		case errors.As(err, &te):
			te.orderID = answer.orderID
		case answer.results && errors.Is(err, ErrUnauthorized):
			return &unauthorizedError{answer}
		}
		return err
	}
	if tooLarge {
		return &TransientError{Reason: "the answer is too large", cause: "wolt's answer was too large"}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		// A garbled or truncated body (usually an HTML page from the firewall)
		// may pass on a retry; a well-formed answer of the wrong shape will not.
		var syn *json.SyntaxError
		if errors.As(err, &syn) {
			return &TransientError{Reason: "the answer is not JSON", cause: "wolt's answer was not JSON"}
		}
		return &shapeError{"the answer has an unexpected shape"}
	}
	return nil
}

// Words is the human message Wolt gave in a refused answer, cleaned and shortened, or "".
func (e *StatusError) Words() string { return e.answer.words }

// cutFrom removes from an answer, in place, everything that tells the identity's browser and devices
// apart, the one more device id a call may have sent, and any other text shaped like a device id.
func (id Identity) cutFrom(raw []byte, device string) []byte {
	agent := id.Browser.UserAgent
	quoted, _ := json.Marshal(agent) // a string always marshals
	// The form inside a JSON string goes first: the plain one can be part of it, and cutting that
	// would leave a backslash behind to escape what follows.
	for _, form := range []string{string(quoted[1 : len(quoted)-1]), agent} {
		raw = without(raw, "", form, false)
		// Some JSON writers escape a slash.
		raw = without(raw, "", strings.ReplaceAll(form, "/", `\/`), false)
	}
	raw = without(raw, "", id.ClientID, true)
	raw = without(raw, "", id.SessionID, true)
	for _, d := range append(slices.Clip(id.DeviceIDs), device) {
		raw = without(raw, "rjs-", strings.TrimPrefix(d, "rjs-"), true)
	}
	// One pasted once and since forgotten is on no record, so its shape is all that tells it.
	return withoutDeviceShaped(raw)
}

// withoutDeviceShaped removes in place every text shaped like a device id.
func withoutDeviceShaped(raw []byte) []byte {
	kept, done := 0, 0
	for _, m := range deviceShaped.FindAllIndex(raw, -1) {
		slashes := 0
		for slashes < m[0] && raw[m[0]-1-slashes] == '\\' {
			slashes++
		}
		// The r of a JSON \r: taking it would leave the backslash to escape what follows.
		if slashes%2 == 1 {
			continue
		}
		kept += copy(raw[kept:], raw[done:m[0]])
		done = m[1]
	}
	return append(raw[:kept], raw[done:]...)
}

// without removes in place every occurrence of text, along with prefix where that stands before it;
// fold takes no account of case. An answer that holds none is not copied.
func without(raw []byte, prefix, text string, fold bool) []byte {
	if text == "" {
		return raw
	}
	same := func(b []byte, s string) bool { return string(b) == s || fold && bytes.EqualFold(b, []byte(s)) }
	// Candidates are found by one byte of the text: a dash, which has no case, when it has one.
	k := max(strings.IndexByte(text, '-'), 0)
	anchor := text[k : k+1]
	if up := strings.ToUpper(anchor); fold && up != strings.ToLower(anchor) {
		anchor = up + strings.ToLower(anchor)
	}
	// raw[:kept] is the answer so far; raw[done:] is still to be copied there.
	kept, done := 0, 0
	for from := 0; ; {
		i := bytes.IndexAny(raw[from:], anchor)
		if i < 0 {
			break
		}
		start := from + i - k
		from += i + 1
		end := start + len(text)
		if start < done || end > len(raw) || !same(raw[start:end], text) {
			continue
		}
		if p := start - len(prefix); p >= done && same(raw[p:start], prefix) {
			start = p
		}
		kept += copy(raw[kept:], raw[done:start])
		done, from = end, max(from, end)
	}
	if done == 0 {
		return raw
	}
	return append(raw[:kept], raw[done:]...)
}

func readRefusal(raw []byte, tooLarge bool) refusedAnswer {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	r, ok := m["results"]
	results := ok && string(r) != "null"
	// An answer past the limit was not read whole, so it might hold results.
	a := refusedAnswer{results: results || tooLarge, orderID: namedOrder(raw)}
	for _, k := range []string{"msg", "message", "title", "description", "reason", "error"} {
		var s string
		if json.Unmarshal(m[k], &s) == nil {
			if a.words = cleanWords(s); a.words != "" {
				break
			}
		}
	}
	// A validation error's title says little; its detail says what was wrong.
	for _, k := range []string{"detail", "details"} {
		d := cleanWords(detailWords(m[k]))
		if d == "" {
			continue
		}
		if a.words != "" && !strings.HasPrefix(d, a.words) {
			d = cleanWords(a.words + ": " + d)
		}
		a.words = d
		break
	}
	return a
}

// detailWords reads a validation error: a text, or a list naming each field and what is wrong with
// it. The list's other keys repeat what was sent, so they are never read.
func detailWords(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var list []struct {
		Loc json.RawMessage `json:"loc"`
		Msg string          `json:"msg"`
	}
	// An entry of another shape is left empty; the others are still read.
	_ = json.Unmarshal(raw, &list)
	var all []string
	for _, d := range list {
		if d.Msg == "" {
			continue
		}
		var loc []any
		_ = json.Unmarshal(d.Loc, &loc)
		var at []string
		for _, p := range loc {
			if p != "body" {
				at = append(at, fmt.Sprint(p))
			}
		}
		if len(at) > 0 {
			d.Msg = strings.Join(at, ".") + ": " + d.Msg
		}
		all = append(all, d.Msg)
	}
	return strings.Join(all, "; ")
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
