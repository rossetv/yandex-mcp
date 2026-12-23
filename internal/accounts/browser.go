package accounts

import (
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// Browser is what a person's own browser said of itself.
type Browser struct {
	UserAgent  string    `json:"user_agent"`
	Language   string    `json:"language,omitempty"`
	Brands     string    `json:"brands,omitempty"`
	Mobile     string    `json:"mobile,omitempty"`
	Platform   string    `json:"platform,omitempty"`
	RecordedAt time.Time `json:"recorded_at"`
}

var browserLanguage = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8}){0,2}$`)

// CleanBrowser is the check every recorded browser passes before it is saved: it drops what cannot be
// sent on. It is not ok when the user agent is not a computer's browser's, and then nothing is to be recorded.
func CleanBrowser(b Browser) (Browser, bool) {
	if !strings.HasPrefix(b.UserAgent, "Mozilla/5.0 ") || !headerText(b.UserAgent, 512) || phone(b) {
		return Browser{}, false
	}
	if !browserLanguage.MatchString(b.Language) {
		b.Language = ""
	}
	if !headerText(b.Brands, 256) || !headerText(b.Mobile, 256) || !headerText(b.Platform, 256) {
		b.Brands, b.Mobile, b.Platform = "", "", ""
	}
	return b, true
}

// phone says whether the browser is a phone's or a tablet's: the calls are the desktop site's, which
// is never used from one.
func phone(b Browser) bool {
	return b.Mobile == "?1" || slices.ContainsFunc([]string{"Mobi", "Android", "iPhone", "iPad"}, func(mark string) bool {
		return strings.Contains(b.UserAgent, mark)
	})
}

var versions = regexp.MustCompile(`[0-9]+`)

// kind is a user agent without its version numbers: the same browser on the same system.
func kind(userAgent string) string { return versions.ReplaceAllString(userAgent, "") }

// identity is the browser a person's calls go out as, without the device and login they are for. With
// no computer's browser recorded the client sends its standard one.
func identity(b *Browser) yandex.Identity {
	if b == nil || phone(*b) {
		return yandex.Identity{}
	}
	return yandex.Identity{UserAgent: b.UserAgent, Brands: b.Brands, Mobile: b.Mobile, Platform: b.Platform}
}

// headerText is true for text that can go in a header as it is.
func headerText(s string, max int) bool {
	if len(s) == 0 || len(s) > max {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}
