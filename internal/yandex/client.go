// Package yandex is the client for Yandex Eats' web API. It can only make the few calls in the
// allowlist, to one host, and one Client serves every account: each call brings the account's cookie.
package yandex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	timeout     = 30 * time.Second
	answerLimit = 6 << 20
	largeAtOnce = 2

	// The web app's own version.
	builtInVersion = "26.54.3"

	// The pace of one person's calls: a few a second, with room for one page's worth at once.
	paceRate  = 3
	paceBurst = 6
)

var hostRE = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+$`)

var errBadHost = errors.New("yandex: not a usable host")

// Client calls Yandex Eats.
type Client struct {
	// site is the web origin the requests say they come from; base is where they are sent.
	site, base string
	rules      []rule
	lang       string
	version    string
	now        func() time.Time
	rate       float64
	burst      int
	http       *http.Client
	large      chan struct{}
	err        error

	mu      sync.Mutex
	logins  map[string]*login
	unknown *limiter         // the one pace of all the calls with no login key
	pauses  map[string]pause // by Identity.pauseKey; "" is all the calls with none

	stores storeMemory
}

// Format keeps what is remembered of people out of anything that prints a client.
func (c *Client) Format(f fmt.State, _ rune) { _, _ = fmt.Fprintf(f, "yandex client of %s", c.site) }

// Host is the Yandex Eats host the client is of.
func (c *Client) Host() string { return strings.TrimPrefix(c.site, "https://") }

// ClientOption changes how a client is made.
type ClientOption func(*Client)

// WithBaseURL sends the requests to another address, for tests.
func WithBaseURL(u string) ClientOption { return func(c *Client) { c.base = u } }

// WithClock replaces the clock.
func WithClock(now func() time.Time) ClientOption { return func(c *Client) { c.now = now } }

// WithLanguage sets the Accept-Language the answers come in.
func WithLanguage(lang string) ClientOption { return func(c *Client) { c.lang = lang } }

// WithAppVersion replaces the web app version the requests name; an empty one keeps the built-in one.
func WithAppVersion(v string) ClientOption {
	return func(c *Client) {
		if v != "" {
			c.version = v
		}
	}
}

// WithPace replaces how many calls a second each person may make, and how many at once.
func WithPace(rate float64, burst int) ClientOption {
	return func(c *Client) { c.rate, c.burst = rate, burst }
}

// WithOrdering adds the call that places an order to what the client may send.
func WithOrdering() ClientOption {
	return func(c *Client) { c.rules = append(c.rules, orderingRules...) }
}

// New makes a client of one Yandex Eats host, such as eda.yandex.example, spoken to over https. A
// host that is not a bare name makes every call fail.
func New(host string, opts ...ClientOption) *Client {
	c := &Client{site: "https://" + host, base: "https://" + host, rules: append([]rule(nil), baseRules...),
		lang: "en", version: builtInVersion, now: time.Now,
		rate: paceRate, burst: paceBurst, large: make(chan struct{}, largeAtOnce), logins: map[string]*login{}, pauses: map[string]pause{}}
	if !hostRE.MatchString(host) {
		c.err = errBadHost
	}
	for _, o := range opts {
		o(c)
	}
	c.unknown = newLimiter(c.rate, c.burst, c.now)
	c.http = &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          2,
			MaxIdleConnsPerHost:   2,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 20 * time.Second,
		},
		// An answer that points elsewhere is never followed, so the cookie goes to one host.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return c
}

// request is one call to Yandex.
type request struct {
	Method string
	Path   string
	Query  url.Values
	Body   any    // marshalled as JSON when not nil
	Token  string // the person's cookie, from SessionToken
	At     *Point // where the call is about, when known
	// Large marks a call whose answer can be big: only a few such are read and decoded at once.
	Large bool
	// Store, Checkout and Order say which page the site makes the call from: the store's own, the
	// checkout of a store, or the checkout an order was made on. With none it is the front page.
	Store, Checkout, Order string
	// Settles marks a call that settles an order already sent: it goes out even during a pause.
	Settles bool
	// EmptyOK accepts a success with nothing in it, leaving out as it was.
	EmptyOK bool
}

// Format keeps the cookie out of anything that prints a request.
func (r request) Format(f fmt.State, _ rune) { _, _ = fmt.Fprintf(f, "%s %s", r.Method, r.Path) }

// sender makes one request of an operation and decodes the JSON answer into out (when not nil). The
// errors it gives hold no URL, cookie, header or body, and match ErrNotSent when nothing was sent.
type sender func(r request, out any) error

// operation gives what sends the requests of one operation. The login is looked up here, once, so that
// after a Forget an operation still running writes only to a record nobody can find.
func (c *Client) operation(ctx context.Context) sender {
	id := c.identity(ctx)
	person := c.loginFor(id.LoginKey)
	return func(r request, out any) error { return c.perform(ctx, id, person, r, out) }
}

func (c *Client) perform(ctx context.Context, id Identity, person *login, r request, out any) error {
	// First, so that a call that is not allowed reads no cookie and sends nothing.
	if !c.allowed(ctx, r.Method, r.Path, r.Query) {
		return notSent{&RefusedError{Method: r.Method, Path: r.Path}}
	}
	if c.err != nil {
		return notSent{c.err}
	}
	if r.Token == "" {
		return notSent{ErrUnauthorized}
	}
	if isCancel(r.Method, r.Path) {
		r.Body = map[string]string{"reasonCode": "client.self.did_not_pay"}
	}
	err := c.send(ctx, id, person, r, out)
	var te *TransientError
	// The web app repeats this one call when Yandex answers that it conflicts.
	if r.Path == pathFullCarts && errors.As(err, &te) && te.cause == answered(http.StatusConflict) {
		// Where the second never left, the first still did.
		if again := c.send(ctx, id, person, r, out); !errors.Is(again, ErrNotSent) {
			err = again
		}
	}
	if errors.Is(err, ErrUnauthorized) {
		c.mu.Lock()
		person.doubt()
		c.mu.Unlock()
	}
	return err
}

func (c *Client) send(ctx context.Context, id Identity, person *login, r request, out any) error {
	var payload io.Reader
	if r.Body != nil {
		b, err := json.Marshal(r.Body)
		if err != nil {
			return notSent{errors.New("yandex: the request could not be written")}
		}
		payload = bytes.NewReader(b)
	}
	u, err := url.Parse(c.base)
	if err != nil {
		return notSent{errBadHost}
	}
	u.Path = r.Path
	u.RawQuery = r.Query.Encode()
	req, err := http.NewRequestWithContext(ctx, r.Method, u.String(), payload)
	if err != nil {
		return notSent{errors.New("yandex: the request could not be made")}
	}
	// Without it the transport cannot send a body a second time on its own.
	req.GetBody = nil

	if err := person.limiter.Wait(ctx); err != nil {
		return notSent{err}
	}
	// After the wait, during which another call may have been answered with a robot check.
	why, _ := ctx.Value(settlingKey{}).(error)
	if why == nil {
		why = c.held(id.pauseKey())
	}
	if why != nil && !r.Settles {
		return notSent{why}
	}
	session, cookie, at := c.begin(person, r.Token, r.At)
	c.setHeaders(req.Header, id, r.Method, session, c.page(r), at)
	if r.Body != nil {
		req.Header.Set("Content-Type", "application/json;charset=UTF-8")
	}
	req.Header.Set("Cookie", cookie)

	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return cleanTransport(err)
	}
	defer func() { _ = resp.Body.Close() }()
	c.keep(person, resp.Cookies())
	status := resp.StatusCode
	if resp.Header.Get("X-Yandex-Captcha") != "" || status/100 == 3 && strings.Contains(resp.Header.Get("Location"), "captcha") {
		return c.robotCheck(id.pauseKey())
	}

	if r.Large {
		select {
		case c.large <- struct{}{}:
			defer func() { <-c.large }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, answerLimit+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &TransientError{Reason: "the answer could not be read", cause: "yandex's answer could not be read"}
	}
	switch {
	case isCaptcha(raw):
		return c.robotCheck(id.pauseKey())
	case status == http.StatusUnauthorized:
		return ErrUnauthorized
	case status >= 300 && status < 400:
		return &TransientError{Reason: fmt.Sprintf("unexpected redirect (status %d)", status), cause: answered(status)}
	case status == http.StatusTooManyRequests:
		c.hold(id.pauseKey(), c.retryAfter(resp.Header),
			&TransientError{Reason: "Yandex Eats is asking for fewer calls; try again later", cause: answered(status)})
		limited := &TransientError{Reason: fmt.Sprintf("status %d", status), cause: answered(status)}
		if resp.Header.Get("Retry-After") != "" {
			limited.RetryAfter = c.retryAfter(resp.Header)
		}
		return limited
	case status == http.StatusRequestTimeout, status == http.StatusConflict, status == http.StatusLocked,
		status < 200, status >= 500,
		status == http.StatusForbidden && r.Path == pathLaunch:
		return &TransientError{Reason: fmt.Sprintf("status %d", status), cause: answered(status)}
	case status >= 400:
		secrets := append([]string{session, id.DeviceID}, cookieValues(r.Token)...)
		set := cookieValues(strings.TrimPrefix(cookie, r.Token))
		for _, k := range resp.Cookies() {
			set = append(set, k.Value)
		}
		for _, v := range set {
			if len(v) >= minSecret {
				secrets = append(secrets, v)
			}
		}
		return readRefusal(status, raw, secrets)
	case len(raw) > answerLimit:
		return &TransientError{Reason: "the answer is too large", cause: "yandex's answer was too large"}
	}
	body := bytes.TrimSpace(raw)
	if len(body) == 0 || status == http.StatusNoContent {
		if out == nil || r.EmptyOK {
			return nil
		}
		return &TransientError{Reason: "the answer is empty", cause: "yandex's answer was empty"}
	}
	// A page in place of an answer is no success, even where nothing is read from it.
	if body[0] != '{' && body[0] != '[' {
		return &TransientError{Reason: "the answer is not JSON", cause: "yandex's answer was not JSON"}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		var syn *json.SyntaxError
		if errors.As(err, &syn) {
			return &TransientError{Reason: "the answer is not JSON", cause: "yandex's answer was not JSON"}
		}
		var kind *json.UnmarshalTypeError
		if errors.As(err, &kind) {
			return &shapeError{field: kind.Field}
		}
		return &shapeError{}
	}
	return nil
}

func (c *Client) robotCheck(loginKey string) error {
	c.hold(loginKey, captchaPause, ErrCaptcha)
	return ErrCaptcha
}

// cookieValues gives the values in a Cookie header.
func cookieValues(header string) []string {
	var out []string
	for _, part := range strings.Split(header, "; ") {
		_, v, _ := strings.Cut(part, "=")
		out = append(out, v)
	}
	return out
}

// isCaptcha tells a robot check by its answer: a page that speaks of a captcha, or JSON that says it
// is one. JSON that merely holds the word, say in a dish's name, is not one.
func isCaptcha(raw []byte) bool {
	if !bytes.Contains(raw, []byte("captcha")) {
		return false
	}
	body := bytes.TrimSpace(raw)
	if body[0] != '{' && body[0] != '[' {
		return true
	}
	var a struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(body, &a) == nil && a.Type == "captcha"
}
