package yandex

import "regexp"

var (
	slugRE    = regexp.MustCompile(`^` + slugSeg + `$`)
	lineIDRE  = regexp.MustCompile(`^` + lineSeg + `$`)
	orderNrRE = regexp.MustCompile(`^` + orderSeg + `$`)
)

const (
	slugSeg = `[A-Za-z0-9_-]{1,100}`
	// Digits only: words in the same place of a cart path are other calls, which remove several lines.
	lineSeg  = `[0-9]{1,20}`
	orderSeg = `[0-9]{1,12}-[0-9]{1,12}`
)

// CheckSlug checks a store slug before it goes into a request.
func CheckSlug(s string) error { return check(slugRE, s) }

// CheckLineID checks the id of a cart line.
func CheckLineID(s string) error { return check(lineIDRE, s) }

// CheckOrderNr checks an order number.
func CheckOrderNr(s string) error { return check(orderNrRE, s) }

func check(re *regexp.Regexp, s string) error {
	if !re.MatchString(s) {
		return ErrInvalidID
	}
	return nil
}
