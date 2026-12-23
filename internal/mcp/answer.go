//go:build unported

package mcp

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/order"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

// Money is every amount Claude gets: never a bare number.
type Money struct {
	Amount   string `json:"amount"` // a decimal number such as "12.50"
	Currency string `json:"currency"`
}

func (m Money) String() string { return m.Currency + " " + m.Amount }

// money formats an amount in minor units. An unknown currency is refused, since its decimals are unknown.
func money(m wolt.Money) (Money, error) {
	exp, ok := wolt.CurrencyExponent(m.Currency)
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

// storeLink opens a store in the Yandex Eats app; a store whose parts do not fit gets Yandex Eats' front page.
func storeLink(lang string, s wolt.Store) string {
	if l := wolt.AppLink(lang, s.Country, s.City, s.Slug); l != "" {
		return l
	}
	return "https://wolt.com/" + lang + "/discovery"
}

// refusal is a plain sentence for Claude, written by a tool.
type refusal struct{ msg string }

func (e refusal) Error() string { return e.msg }

func refuse(format string, a ...any) error { return refusal{fmt.Sprintf(format, a...)} }

// problemText turns an error into a sentence that holds no Yandex Eats body, token, URL, coordinate or address.
func problemText(err error, site string) string {
	var settled *order.SettledError
	if errors.As(err, &settled) {
		return settled.Note + " " + problemText(settled.Err, site)
	}
	var ref refusal
	var tr *wolt.TransientError
	var st *wolt.StatusError
	var at *order.StepError
	stepped := errors.As(err, &at)
	var basket basketStep
	inBasket := errors.As(err, &basket)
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
	case errors.Is(err, accounts.ErrTooManyAccounts), errors.Is(err, wolt.ErrSignedOut):
		return "The Yandex account is not linked, or its sign-in expired. Link your Yandex account " + linkHow(site) + ", then try again."
	case errors.As(err, &tr), errors.Is(err, wolt.ErrUnauthorized):
		if stepped {
			after := onlyThisCall
			if inBasket {
				after = "Try again"
			}
			return "Yandex Eats did not answer properly when asked for " + at.Step + ". " + after + " in a minute."
		}
		return "Yandex Eats did not answer properly just now. Try again in a minute."
	case errors.As(err, &st):
		if !stepped {
			return "Yandex Eats refused that request."
		}
		said := fmt.Sprintf("Yandex Eats refused the request for %s (status %d), so the order cannot be prepared here. "+onlyThisCall+".", at.Step, st.Status)
		if woltReason(err) != "" {
			said += " Yandex Eats' own reason is in the untrusted part."
		}
		return said
	case errors.Is(err, wolt.ErrInvalidID):
		return "That id or store name is not one Yandex Eats uses. Search again for it."
	case errors.Is(err, errTimeout):
		return "That took too long. Try again."
	case inBasket:
		return "Something went wrong on the server when asking for " + at.Step + ". Try again in a minute."
	case stepped:
		return "Something went wrong on the server when asking for " + at.Step + ". " + onlyThisCall + "."
	}
	return "Something went wrong on the server. Try again, or use the Yandex Eats app."
}

// onlyThisCall speaks for the failed call alone: an earlier order at the store may not have been looked at.
const onlyThisCall = "This call ordered nothing. If an earlier order at this store was unclear, check order_history before trying again"

// woltReason is what Yandex Eats wrote when it refused a request made to price an order, or "".
func woltReason(err error) string {
	var at *order.StepError
	var st *wolt.StatusError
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
