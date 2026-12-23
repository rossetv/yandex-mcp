package wolt

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

var (
	errBadLink   = errors.New("this is not a Wolt sign-in link: copy the link from the email exactly as it is, or use the cookie method instead")
	errBadCookie = errors.New("this is not a Wolt session cookie value: copy the value of the __wrtoken cookie exactly, or use the sign-in link instead")

	linkPath    = regexp.MustCompile(`^(/[a-z]{2,3}(-[A-Za-z]{2,4})?)?/me/magic_login/?$`)
	linkToken   = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)
	cookieValue = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]+$`)
)

// ParseSignInLink takes the token out of a pasted Wolt sign-in link. It only parses: the link is
// never fetched, and the error never holds the pasted text. Other query fields Wolt adds (email,
// email_hash, attribution, ref) are ignored and kept nowhere.
func ParseSignInLink(pasted string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(pasted))
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" {
		return "", errBadLink
	}
	if h := u.Host; h != "wolt.com" && h != "www.wolt.com" {
		return "", errBadLink
	}
	if !linkPath.MatchString(u.Path) {
		return "", errBadLink
	}
	tokens := u.Query()["token"]
	if len(tokens) != 1 || !shaped(linkToken, tokens[0], 4096) {
		return "", errBadLink
	}
	return tokens[0], nil
}

// ParseRefreshCookie takes the refresh token out of a pasted __wrtoken cookie value, bare or as
// "__wrtoken=<value>".
func ParseRefreshCookie(pasted string) (string, error) {
	s := strings.Trim(strings.TrimSpace(pasted), `"'`)
	s = strings.TrimPrefix(s, "__wrtoken=")
	s = strings.Trim(strings.TrimSpace(s), `"'`)
	if dec, err := url.PathUnescape(s); err == nil {
		s = dec
	} else {
		return "", errBadCookie
	}
	// The browser stores the value as a quoted string, written %22...%22, so the quotes only
	// show once it is unescaped.
	s = strings.Trim(s, `"`)
	if !shaped(cookieValue, s, 8192) {
		return "", errBadCookie
	}
	return s, nil
}

func shaped(re *regexp.Regexp, s string, max int) bool {
	return len(s) >= 16 && len(s) <= max && re.MatchString(s)
}
