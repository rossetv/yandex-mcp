package wolt

import (
	"errors"
	"regexp"
	"strings"
)

var (
	errBadDeviceID = errors.New("this is not a Wolt device id: copy the value of the ravelinDeviceId cookie exactly, which starts with rjs-")

	deviceID     = regexp.MustCompile(`^rjs-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	deviceShaped = regexp.MustCompile(`[Rr][Jj][Ss]-[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}`)
)

// ParseDeviceID takes the device id out of a pasted ravelinDeviceId cookie, bare or as
// "ravelinDeviceId=<value>". The error never holds the pasted text, which may be a secret.
func ParseDeviceID(s string) (string, error) {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		s = s[1 : len(s)-1]
	}
	s = strings.TrimPrefix(s, "ravelinDeviceId=")
	if !deviceID.MatchString(s) {
		return "", errBadDeviceID
	}
	return s, nil
}

// ValidHeaderText reports whether s is 1 to max bytes of printable ASCII, safe to send as an HTTP
// header value.
func ValidHeaderText(s string, max int) bool {
	if len(s) == 0 || len(s) > max {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}
