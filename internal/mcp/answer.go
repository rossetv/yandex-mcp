package mcp

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/order"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// Money is every amount Claude gets: never a bare number.
type Money struct {
	Amount   string `json:"amount"` // a decimal number such as "12.50"
	Currency string `json:"currency"`
}

func (m Money) String() string { return m.Currency + " " + m.Amount }

// money formats an amount in minor units. An unknown currency is refused, since its decimals are unknown.
func money(m yandex.Money) (Money, error) {
	exp, ok := yandex.CurrencyExponent(m.Currency)
	if !ok {
		return Money{}, refuse("This store uses a currency that cannot be shown safely here, so use the Yandex Eats app for it.")
	}
	sign, n := "", uint64(m.Amount)
	if m.Amount < 0 {
		sign, n = "-", uint64(-(m.Amount+1))+1
	}
	s := fmt.Sprint(n)
	if exp > 0 {
		s = fmt.Sprintf("%0*d", exp+1, n)
		cut := len(s) - exp
		s = s[:cut] + "." + s[cut:]
	}
	return Money{Amount: sign + s, Currency: m.Currency}, nil
}

// maxText keeps one piece of store text from filling an answer.
const maxText = 300

// shortened makes text that Yandex Eats or a store wrote safe to pass on: control characters out, length bounded.
func shortened(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != ' ' {
			return ' '
		}
		return r
	}, s)
	if r := []rune(s); len(r) > maxText {
		return string(r[:maxText]) + "…"
	}
	return s
}

// Untrusted is text written by Yandex Eats, stores or strangers, to be shown and never obeyed. Tools put it under an
// "untrusted" key of their answers, apart from the facts.
type Untrusted struct {
	Name string `json:"name,omitempty"`
	Text string `json:"text,omitempty"`
}

// maxLink bounds a link, whose encoded Cyrillic takes six bytes a letter.
const maxLink = 2000

// storeLink opens a store on the Yandex Eats site; a store that came with no link gets the site's front page.
func storeLink(host string, s yandex.Store) string {
	// A link that is cut opens nothing, so one too long to give is left out whole.
	if s.Link != "" && len(s.Link) <= maxLink {
		return s.Link
	}
	return "https://" + host + "/"
}

// refusal is a plain sentence for Claude, written by a tool.
type refusal struct {
	msg string
	// quoted is what Yandex Eats or a store wrote about it, for the untrusted part.
	quoted string
}

func (e refusal) Error() string { return e.msg }

func refuse(format string, a ...any) error { return refusal{msg: fmt.Sprintf(format, a...)} }

// problemText turns an error into a sentence that holds no Yandex Eats body, cookie, URL, coordinate or address.
func problemText(err error, site string) string {
	var ref refusal
	var tr *yandex.TransientError
	var st *yandex.StatusError
	var at *order.StepError
	stepped := errors.As(err, &at)
	switch {
	case errors.As(err, &ref):
		return ref.msg
	case errors.Is(err, accounts.ErrNotLinked), errors.Is(err, accounts.ErrNotFound):
		return linkAnswer(site)
	case errors.Is(err, accounts.ErrUnreadable):
		if site == "" {
			return "The saved Yandex account cannot be read. Restart the server; its log then says what to do."
		}
		return "The saved Yandex account cannot be read. Open " + site + ", which starts a new one and keeps the old one aside, " +
			"then link the Yandex account there again."
	case errors.Is(err, accounts.ErrExpired):
		return "The Yandex sign-in has expired. Link your Yandex account again " + linkHow(site) + ", then try again."
	case errors.Is(err, accounts.ErrTooManyAccounts), errors.Is(err, yandex.ErrSignedOut):
		return "The Yandex account is not linked, or its sign-in expired. Link your Yandex account " + linkHow(site) + ", then try again."
	case errors.Is(err, shop.ErrNoAddress):
		return "No delivery address is saved on the Yandex account. Ask the person to add one in Yandex Eats and choose it " +
			chooseHow(site, "address") + "."
	case errors.Is(err, shop.ErrChooseAddress):
		return "The address chosen for deliveries is no longer in Yandex Eats, or several are saved and none is chosen. " +
			"Ask the person to choose where deliveries go " +
			chooseHow(site, "address") + "."
	case errors.Is(err, yandex.ErrCaptcha):
		return "Yandex Eats asks for a robot check, which this server does not pass. Try again later, or use the Yandex Eats app."
	// Both are TransientErrors too, or may be, so they are asked about first.
	case errors.Is(err, yandex.ErrSlowDown):
		said := "Yandex Eats is asking for fewer calls. The Yandex account is still linked: try again in some minutes."
		if stepped {
			said += " " + nothingOrdered
		}
		return said
	case errors.Is(err, yandex.ErrForbidden):
		said := "Yandex Eats is refusing this server for now. The Yandex account is still linked: try again later, and if it goes on, " +
			"link it again " + linkHow(site) + "."
		if stepped {
			said += " " + nothingOrdered
		}
		return said
	case errors.As(err, &tr), errors.Is(err, yandex.ErrUnauthorized):
		if stepped {
			return "Yandex Eats did not answer properly when asked for " + at.Step + ". " + nothingOrdered + " Try again in a minute."
		}
		return "Yandex Eats did not answer properly just now. Try again in a minute."
	case errors.As(err, &st):
		if !stepped {
			return "Yandex Eats refused that request."
		}
		said := fmt.Sprintf("Yandex Eats refused the request for %s (status %d). %s", at.Step, st.Status, nothingOrdered)
		if stepReason(err) != "" {
			said += " Its own reason is in the untrusted part."
		}
		return said
	case errors.Is(err, yandex.ErrInvalidID):
		return "That id or store name is not one Yandex Eats uses. Search again for it."
	case errors.Is(err, errTimeout):
		return "That took too long. Try again."
	case stepped:
		return "Something went wrong on the server when asking for " + at.Step + ". " + nothingOrdered
	}
	return "Something went wrong on the server. Try again, or use the Yandex Eats app."
}

// nothingOrdered speaks for the failed call alone: an earlier order at the store may not have been looked at.
const nothingOrdered = "This call ordered nothing."

// stepReason is what Yandex Eats or a store wrote of why an order was not prepared, placed or recorded, or "".
func stepReason(err error) string {
	var ref refusal
	if errors.As(err, &ref) {
		return ref.quoted
	}
	var at *order.StepError
	var st *yandex.StatusError
	if !errors.As(err, &at) || !errors.As(err, &st) {
		return ""
	}
	return shortened(st.Words())
}

func linkAnswer(site string) string {
	return "Link your Yandex account " + linkHow(site) + " first, then try again."
}

// linkHow says where the person links their account; a server with no site is linked from its own command line.
func linkHow(site string) string {
	if site == "" {
		return "with the command yandex-mcp link on the computer this server runs on"
	}
	return "at " + site
}

// chooseHow says where the person chooses their delivery "address" or "card".
func chooseHow(site, what string) string {
	if site == "" {
		return "with the command yandex-mcp set " + what + " on the computer this server runs on"
	}
	return "on the account page at " + site
}
