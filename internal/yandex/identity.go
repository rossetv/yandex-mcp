package yandex

import (
	"cmp"
	"context"
	"crypto/rand"
	"net/http"
	"strconv"
	"time"
)

// Identity is the browser a request is sent as, and whose it is.
type Identity struct {
	UserAgent string
	// The browser's sec-ch-ua, sec-ch-ua-mobile and sec-ch-ua-platform headers, empty for one that sends none.
	Brands, Mobile, Platform string

	DeviceID string // from NewDeviceID, one for each Yandex login
	// LoginKey is what Launch gave for this person; empty before it is known. Cookies, the client
	// session and the pace are kept under it; a call without one keeps nothing.
	LoginKey string
	// LinkKey names who is linking, for a call made before the login is known, so that a robot check or
	// a 429 it meets holds back that person alone. Nothing else is kept under it.
	LinkKey string
}

// pauseKey is what a pause of the identity's calls is kept under.
func (id Identity) pauseKey() string { return cmp.Or(id.LoginKey, id.LinkKey) }

type identityKey struct{}

// WithIdentity makes every request made with the context go out as id. One with no user agent goes
// out as the standard browser.
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, identityKey{}, id)
}

// Standard is the browser used for someone whose own is not known.
func Standard() Identity {
	return Identity{
		UserAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Safari/537.36",
		Brands:    `"Google Chrome";v="159", "Not/A)Brand";v="8", "Chromium";v="159"`,
		Mobile:    "?0", Platform: `"macOS"`,
	}
}

// NewDeviceID makes a random id in the shape the web app's device and session ids have.
func NewDeviceID() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	// A byte past the last multiple of 36 is drawn again, so that every character is as likely.
	out := []byte("xxxxxxxx-xxxxxxxxxxx-xxxxxxxxxxx-xxxxxxxxxx")
	var b [1]byte
	for i := range out {
		if out[i] == '-' {
			continue
		}
		for {
			_, _ = rand.Read(b[:]) // never fails
			if int(b[0]) < 256-256%len(alphabet) {
				break
			}
		}
		out[i] = alphabet[int(b[0])%len(alphabet)]
	}
	return string(out)
}

func (c *Client) identity(ctx context.Context) Identity {
	id, _ := ctx.Value(identityKey{}).(Identity)
	// Without one, Go would send its own user agent.
	if id.UserAgent == "" {
		std := Standard()
		std.DeviceID, std.LoginKey, std.LinkKey = id.DeviceID, id.LoginKey, id.LinkKey
		id = std
	}
	if id.DeviceID == "" {
		// One shared by all of them would tell Yandex that they are one person.
		id.DeviceID = NewDeviceID()
	}
	return id
}

// setBrowser sets what the browser itself adds to a request; dest and mode say what the request is for.
func (c *Client) setBrowser(h http.Header, id Identity, dest, mode, site string) {
	h.Set("Accept-Language", c.lang)
	h.Set("Referer", c.site+"/")
	h.Set("Sec-Fetch-Dest", dest)
	h.Set("Sec-Fetch-Mode", mode)
	h.Set("Sec-Fetch-Site", site)
	h.Set("User-Agent", id.UserAgent)
	setIfAny(h, "Sec-Ch-Ua", id.Brands)
	setIfAny(h, "Sec-Ch-Ua-Mobile", id.Mobile)
	setIfAny(h, "Sec-Ch-Ua-Platform", id.Platform)
}

// setHeaders sets what the web app sends on a call of its own.
func (c *Client) setHeaders(h http.Header, id Identity, method, session, page string, at *Point) {
	c.setBrowser(h, id, "empty", "cors", "same-origin")
	// A browser names the origin on a same-origin call only when it is not a read.
	if method != http.MethodGet {
		h.Set("Origin", c.site)
	}
	h.Set("Accept", "application/json, text/plain, */*")
	h.Set("X-Platform", "desktop_web")
	h.Set("X-App-Version", c.version)
	h.Set("X-Requested-With", "XMLHttpRequest")
	h.Set("X-Device-Id", id.DeviceID)
	h.Set("X-Client-Session", session)
	h.Set("X-Taxi", id.UserAgent+" platform=eats_desktop_web")
	h.Set("X-Retpath-Y", c.site+page)
	h.Set("X-Ya-Client-Time", c.now().UTC().Format("2006-01-02T15:04:05.000Z"))
	if at != nil {
		number := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
		h.Set("X-Ya-Coordinates", "latitude="+number(at.Lat)+",longitude="+number(at.Lon))
	}
}

func setIfAny(h http.Header, name, value string) {
	if value != "" {
		h.Set(name, value)
	}
}

// SetBrowserHeaders sets on an image request what the context's browser would send with it. It never
// adds a cookie.
func (c *Client) SetBrowserHeaders(ctx context.Context, h http.Header) {
	c.setBrowser(h, c.identity(ctx), "image", "no-cors", "cross-site")
	// A browser lists AVIF first; it is left out because a picture in it could not be decoded here.
	h.Set("Accept", "image/webp,image/apng,image/*,*/*;q=0.8")
}

// A client session ends after an hour without a call, and in any case after six.
const (
	sessionIdle = time.Hour
	sessionAge  = 6 * time.Hour
)
