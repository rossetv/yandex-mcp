package accounts

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rossetv/yandex-mcp/internal/wolt"
)

// Browser is what a person's own browser said of itself.
type Browser struct {
	UserAgent      string    `json:"user_agent"`
	Language       string    `json:"language,omitempty"`
	ScreenWidth    int       `json:"screen_width"`
	ScreenHeight   int       `json:"screen_height"`
	ColorDepth     int       `json:"color_depth"` //nolint:misspell // as the browser and Yandex Eats spell it
	TimeZoneOffset int       `json:"time_zone_offset"`
	TimeZoneName   string    `json:"time_zone_name,omitempty"`
	Brands         string    `json:"brands,omitempty"`
	Mobile         string    `json:"mobile,omitempty"`
	Platform       string    `json:"platform,omitempty"`
	RecordedAt     time.Time `json:"recorded_at"`
}

// PastedDevice is a device id the person took from their own browser.
type PastedDevice struct {
	ID      string    `json:"id"`
	SavedAt time.Time `json:"saved_at"`
}

var browserLanguage = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8}){0,2}$`)

var zoneName = regexp.MustCompile(`^[A-Za-z0-9_+/-]{1,64}$`)

// zone is the time zone a browser's name stands for, or nil when this server cannot use the name.
func zone(name string) *time.Location {
	// "Local" would be this server's own zone, not the browser's.
	if !zoneName.MatchString(name) || name == "Local" {
		return nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil
	}
	return loc
}

// OffsetAt is the browser's time zone offset at that moment, in minutes west of UTC as JavaScript's
// getTimezoneOffset gives it. Without a usable zone name it is the offset recorded.
func (b Browser) OffsetAt(at time.Time) int {
	loc := zone(b.TimeZoneName)
	if loc == nil {
		return b.TimeZoneOffset
	}
	_, east := at.In(loc).Zone()
	return -east / 60
}

// CleanBrowser is the check every recorded browser passes before it is saved: it drops what cannot be
// sent on. It is not ok when the user agent is not a browser's, and then nothing is to be recorded.
func CleanBrowser(b Browser) (Browser, bool) {
	if !strings.HasPrefix(b.UserAgent, "Mozilla/5.0 ") || !wolt.ValidHeaderText(b.UserAgent, 512) {
		return Browser{}, false
	}
	if !browserLanguage.MatchString(b.Language) {
		b.Language = ""
	}
	within := func(v, low, high int) bool { return low <= v && v <= high }
	// The four come from one script, so one that is off means none of them can be trusted.
	if !within(b.ScreenWidth, 1, 16384) || !within(b.ScreenHeight, 1, 16384) || !within(b.ColorDepth, 1, 64) ||
		!within(b.TimeZoneOffset, -840, 840) {
		std := wolt.Standard(time.Now()).Browser
		b.ScreenWidth, b.ScreenHeight = std.ScreenWidth, std.ScreenHeight
		b.ColorDepth, b.TimeZoneOffset = std.ColorDepth, std.TimeZoneOffset
		b.TimeZoneName = ""
	}
	if zone(b.TimeZoneName) == nil {
		b.TimeZoneName = ""
	}
	if !wolt.ValidHeaderText(b.Brands, 256) || !wolt.ValidHeaderText(b.Mobile, 256) || !wolt.ValidHeaderText(b.Platform, 256) {
		b.Brands, b.Mobile, b.Platform = "", "", ""
	}
	return b, true
}

// webIDs are the two ids a person's web requests go out with.
type webIDs struct{ client, session string }

// newID is a random UUID, which is what follows the prefix of a device id.
func newID() string { return strings.TrimPrefix(wolt.NewDeviceID(), "rjs-") }

// as attaches to ctx the identity that the requests of rec's person go out with.
func (s *Sessions) as(ctx context.Context, rec Record) context.Context {
	return s.withIdentity(ctx, rec, rec.Browser, s.sessionFor(rec.ID, s.clientID(rec)))
}

// sessionFor pairs the account's client id with its session id, which is new whenever the client id is.
func (s *Sessions) sessionFor(account, clientID string) webIDs {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessionIDs[account].client != clientID {
		s.sessionIDs[account] = webIDs{clientID, newID()}
	}
	return s.sessionIDs[account]
}

func (s *Sessions) withIdentity(ctx context.Context, rec Record, b *Browser, ids webIDs) context.Context {
	id := wolt.Standard(s.cfg.Now())
	id.DeviceIDs = slices.Collect(maps.Values(rec.Devices))
	if rec.Pasted != nil {
		id.DeviceIDs = append(id.DeviceIDs, rec.Pasted.ID)
	}
	if b != nil {
		id.Browser = wolt.BrowserInfo{ColorDepth: b.ColorDepth, Language: b.Language, ScreenHeight: b.ScreenHeight,
			ScreenWidth: b.ScreenWidth, TimeZoneOffset: b.OffsetAt(s.cfg.Now()), UserAgent: b.UserAgent}
		id.Brands, id.Mobile, id.Platform = b.Brands, b.Mobile, b.Platform
	}
	id.ClientID, id.SessionID = ids.client, ids.session
	return wolt.WithIdentity(ctx, id)
}

// clientID is the record's web client id. One that could not be saved is kept in memory, so that no call
// fails for it and the process still sends one id.
func (s *Sessions) clientID(rec Record) string {
	if rec.ClientID != "" {
		return rec.ClientID
	}
	return s.keptClientID(rec.ID)
}

func (s *Sessions) keptClientID(account string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clientIDs[account] == "" {
		s.clientIDs[account] = newID()
	}
	return s.clientIDs[account]
}

// saveClientID gives the account's record a web client id, unless it has one by now.
func (s *Sessions) saveClientID(account string) {
	id := s.keptClientID(account)
	err := s.store.Update(account, func(r *Record) error {
		if r.ClientID != "" {
			return errNoChange
		}
		r.ClientID = id
		return nil
	})
	if err != nil && !errors.Is(err, errNoChange) {
		s.log(account).Warn("saving the web client id failed", "err", Pathless(err))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.clientIDs, account)
}
