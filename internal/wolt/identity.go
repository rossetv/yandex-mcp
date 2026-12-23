package wolt

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Identity is the browser a request is sent as.
type Identity struct {
	Browser BrowserInfo // what the order body says of it, and its user agent

	// The browser's sec-ch-ua, sec-ch-ua-mobile and sec-ch-ua-platform headers, empty for one that sends none.
	Brands, Mobile, Platform string

	ClientID  string // the web app's id for this browser
	SessionID string

	DeviceIDs []string // every device id orders go out with: kept out of answers, never sent by itself
}

type identityKey struct{}

// WithIdentity makes every request made with the context go out as id. One with no user agent goes
// out as the standard browser, under id's own ids.
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, identityKey{}, id)
}

// Standard is the browser used for someone whose own is not known, in at's time zone.
func Standard(at time.Time) Identity {
	_, east := at.Zone()
	return Identity{
		Browser: BrowserInfo{
			ColorDepth: 24, ScreenHeight: 1080, ScreenWidth: 1920,
			TimeZoneOffset: -east / 60, // as JavaScript's getTimezoneOffset gives it
			UserAgent:      "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Safari/537.36",
		},
		Brands: `"Google Chrome";v="159", "Not/A)Brand";v="8", "Chromium";v="159"`,
		Mobile: "?0", Platform: `"macOS"`,
	}
}

func (c *Client) identity(ctx context.Context) Identity {
	id, ok := ctx.Value(identityKey{}).(Identity)
	if !ok {
		id.ClientID, id.SessionID = c.clientID, c.sessionID
	}
	// Without one, Go would send its own user agent.
	if id.Browser.UserAgent == "" {
		std := Standard(c.now())
		std.ClientID, std.SessionID, std.DeviceIDs = id.ClientID, id.SessionID, id.DeviceIDs
		return std
	}
	return id
}

var languageTag = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8}){0,2}$`)

// OrderLanguage is the language an order names in its browser details: the browser's own tag, such as
// en-GB, only when it is the configured language, so that the order does not contradict Accept-Language.
func OrderLanguage(browser, configured string) string {
	theirs, _, _ := strings.Cut(browser, "-")
	ours, _, _ := strings.Cut(configured, "-")
	if languageTag.MatchString(browser) && strings.EqualFold(theirs, ours) {
		return browser
	}
	return configured
}

// setBrowser sets what the browser itself adds to a request; dest and mode say what the request is for.
func (c *Client) setBrowser(h http.Header, id Identity, dest, mode string) {
	h.Set("Accept-Language", c.lang)
	h.Set("Referer", "https://wolt.com/")
	h.Set("Sec-Fetch-Dest", dest)
	h.Set("Sec-Fetch-Mode", mode)
	h.Set("Sec-Fetch-Site", "same-site")
	if mode == "cors" {
		h.Set("Origin", "https://wolt.com")
	}
	h.Set("User-Agent", id.Browser.UserAgent)
	setIfAny(h, "Sec-Ch-Ua", id.Brands)
	setIfAny(h, "Sec-Ch-Ua-Mobile", id.Mobile)
	setIfAny(h, "Sec-Ch-Ua-Platform", id.Platform)
}

func setIfAny(h http.Header, name, value string) {
	if value != "" {
		h.Set(name, value)
	}
}

// SetBrowserHeaders sets on an image request what the context's browser would send with it.
func (c *Client) SetBrowserHeaders(ctx context.Context, h http.Header) {
	c.setBrowser(h, c.identity(ctx), "image", "no-cors")
}
