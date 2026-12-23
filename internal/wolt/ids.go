package wolt

import "regexp"

var (
	slugRE   = regexp.MustCompile(`^[a-z0-9-]{1,100}$`)
	langRE   = regexp.MustCompile(`^[a-z]{2,3}(-[A-Za-z]{2,4})?$`)
	idRE     = regexp.MustCompile(`^[0-9a-f]{24}$`)
	cardIDRE = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// CheckSlug checks a store slug before it goes into a path.
func CheckSlug(s string) error { return check(slugRE, s) }

// CheckID checks a Wolt id (24 hex digits).
func CheckID(s string) error { return check(idRE, s) }

// CheckCardID checks a payment card id (32 hex digits).
func CheckCardID(s string) error { return check(cardIDRE, s) }

func check(re *regexp.Regexp, s string) error {
	if !re.MatchString(s) {
		return ErrInvalidID
	}
	return nil
}
