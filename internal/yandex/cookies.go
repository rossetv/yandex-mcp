package yandex

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

const maxCookie = 4096

// The characters a cookie value may hold: printable ASCII but space, quote, comma, semicolon and backslash.
var cookieValue = regexp.MustCompile(`^[\x21\x23-\x2b\x2d-\x3a\x3c-\x5b\x5d-\x7e]+$`)

var (
	errBadSessionID  = errors.New("this is not the value of the Session_id cookie: copy the value alone, exactly")
	errBadSessionID2 = errors.New("this is not the value of the sessionid2 cookie: copy the value alone, exactly")
)

// SessionToken builds, from the two values a person pasted, the token every call takes: the Cookie
// header value. sessionID2 may be empty. Its errors never hold what was pasted.
func SessionToken(sessionID, sessionID2 string) (string, error) {
	sessionID, sessionID2 = strings.TrimSpace(sessionID), strings.TrimSpace(sessionID2)
	ok := func(v string) bool { return len(v) <= maxCookie && cookieValue.MatchString(v) }
	if !ok(sessionID) {
		return "", errBadSessionID
	}
	token := "Session_id=" + sessionID
	if sessionID2 != "" {
		if !ok(sessionID2) {
			return "", errBadSessionID2
		}
		token += "; sessionid2=" + sessionID2
	}
	return token, nil
}

// The cookies Yandex sets that are sent back to it; every other one is dropped.
var keptCookies = []string{"PHPSESSID", "_yasc"}

// login is what is kept in memory for one person between calls. Its fields are guarded by Client.mu.
type login struct {
	cookies     map[string]string // nil where none are kept
	limiter     *limiter
	session     string // X-Client-Session
	since, last time.Time
	at          *Point    // the delivery point last asked about
	checked     time.Time // when the last good check began; zero when there is none to rely on
	doubts      int       // how many times a check has stopped counting
}

// Format keeps the cookies out of anything that prints a login.
func (login) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("login")) }

func (l *login) stale(now time.Time) bool {
	return l.session == "" || now.Sub(l.last) >= sessionIdle || now.Sub(l.since) >= sessionAge
}

// loginFor gives what is kept for the person with that login key. Without a key nothing is kept: each
// such operation gets a client session of its own and no cookies, and they all share one pace.
func (c *Client) loginFor(key string) *login {
	c.mu.Lock()
	defer c.mu.Unlock()
	if key == "" {
		return &login{limiter: c.unknown}
	}
	l := c.logins[key]
	if l == nil {
		l = &login{cookies: map[string]string{}, limiter: newLimiter(c.rate, c.burst, c.now)}
		c.logins[key] = l
	}
	return l
}

// doubt stops the last check counting, and any check now under way.
func (l *login) doubt() {
	l.checked = time.Time{}
	l.doubts++
}

// use marks a call now, beginning a new client session if the old one is over.
func (l *login) use(now time.Time) {
	if l.stale(now) {
		l.session, l.since = NewDeviceID(), now
		l.doubt()
	}
	l.last = now
}

// begin renews the person's client session if it is over, and gives it with the Cookie header of a call
// and the delivery point to name: the call's own, else the last one known.
func (c *Client) begin(l *login, token string, at *Point) (session, cookie string, point *Point) {
	c.mu.Lock()
	defer c.mu.Unlock()
	l.use(c.now())
	cookie = token
	for _, name := range keptCookies {
		if v := l.cookies[name]; v != "" {
			cookie += "; " + name + "=" + v
		}
	}
	if at != nil {
		known := *at
		l.at = &known
	}
	return l.session, cookie, l.at
}

// keep takes from an answer the cookies that are sent back.
func (c *Client) keep(l *login, set []*http.Cookie) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range set {
		// Max-Age, where there is one, overrides Expires.
		expired := k.MaxAge < 0 || k.MaxAge == 0 && !k.Expires.IsZero() && !k.Expires.After(c.now())
		switch {
		case l.cookies == nil || !slices.Contains(keptCookies, k.Name):
		case expired || k.Value == "" || len(k.Value) > maxCookie || !cookieValue.MatchString(k.Value):
			delete(l.cookies, k.Name)
		default:
			l.cookies[k.Name] = k.Value
		}
	}
}

// Forget drops everything kept in memory for a login: its cookies and its client session. Call it when
// an account is linked, unlinked or found expired.
func (c *Client) Forget(loginKey string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.logins, loginKey)
}
