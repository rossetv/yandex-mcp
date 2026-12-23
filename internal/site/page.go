//go:build unported

package site

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

const forgotDevice = " The device id you pasted was forgotten: paste it again if orders should still carry it."

// notices are the only messages the page shows after an action; the query holds a code, never text.
var notices = map[string]string{
	"browser_saved":      "This browser is now the one Yandex Eats sees.",
	"browser_unreadable": "This browser's details could not be read, so nothing changed.",
	"device_saved":       "Orders now carry the device id of your browser.",
	"device_bad":         "That is not a ravelinDeviceId cookie value, so nothing was saved.",
	"device_forgotten":   "Orders carry an id made on this server again.",
	"device_unlinked":    "Nothing was saved: your Yandex account is not linked.",
	"bad_link":           "That is not a Yandex sign-in link. Copy the link from the email exactly as it is, without opening it.",
	"bad_cookie":         "That is not a Yandex cookie value. Copy the value of the __wrtoken cookie exactly as it is.",
	"link_refused":       "Yandex Eats refused that sign-in. Get a new sign-in link, or copy the cookie again, and try again.",
	"link_unchecked":     "Your Yandex account is linked, but Yandex Eats could not be reached to check it. Reload in a moment.",
	"linked":             "Your Yandex account is linked.",
	"unlinked":           "Your Yandex account is unlinked.",
	"saved":              "Saved.",
	"bad_limit":          "That limit was not saved. Write the currency as its three-letter code, such as EUR, and an amount above zero such as 25.50 or 25,50, with no spaces, thousands separators or currency sign.",
	"yandex_failed":      "Yandex Eats did not answer. Try again in a moment.",
	"yandex_refused":     "Yandex Eats refused that request, so nothing was changed.",
	"yandex_busy":        "Yandex Eats is limiting requests right now. Wait a minute and try again.",
	"not_saved":          "That was not saved: this server could not write it. Try again in a moment.",
	"expired":            "Your Yandex sign-in has expired. Link your account again.",
	"not_linked":         "No Yandex account is linked. Link one first.",
	"yandex_slow":        "Yandex Eats is slow right now. Reload in a moment to see the rest.",
	"needs_limit":        "Set a limit first: ordering stays refused until you do.",
	"needs_choice":       "Pick one of the saved options.",
	"order_held":         "Ordering was not turned on: an earlier record on this server could not be read, so an order you made here before may have gone through. Check your Yandex Eats order history first.",

	"linked_forgot":         "Your Yandex account is linked." + forgotDevice,
	"link_unchecked_forgot": "Your Yandex account is linked, but Yandex Eats could not be reached to check it. Reload in a moment." + forgotDevice,
}

// noticeFor gives the message of a code from the address bar, if it is still true of the page: the address
// outlives the state it was written for, on reload, back or a link from elsewhere.
func (s *Site) noticeFor(code string, rec accounts.Record) string {
	linked := rec.State == accounts.Linked
	var fits bool
	switch code {
	case "linked", "link_unchecked", "saved", "needs_choice", "browser_saved", "browser_unreadable", "device_bad":
		fits = linked
	case "device_saved":
		fits = linked && s.cfg.Ordering && rec.Pasted != nil
	case "device_forgotten":
		fits = linked && rec.Pasted == nil
	case "device_unlinked":
		fits = !linked
	case "needs_limit":
		fits = linked && s.cfg.Ordering && rec.Settings.Ordering && rec.Settings.Limit == nil
	case "order_held":
		fits = linked && s.cfg.Ordering && !rec.Settings.Ordering
	case "bad_limit":
		fits = linked && s.cfg.Ordering
	case "unlinked", "not_linked":
		fits = !linked && rec.State != accounts.Expired
	case "expired":
		fits = rec.State == accounts.Expired
	case "bad_link", "bad_cookie", "link_refused":
		fits = !linked
	case "linked_forgot", "link_unchecked_forgot":
		fits = linked && rec.Pasted == nil
	case "yandex_failed", "yandex_refused", "yandex_busy", "not_saved":
		fits = true
	}
	// Saved as linked but with nothing to sign in with: every call to Yandex Eats fails, and only linking again mends it.
	if code == "not_linked" && linked && (rec.Session == nil || rec.Session.Refresh == "") {
		return "Your Yandex sign-in can no longer be used. Unlink your account below, then link it again."
	}
	if !fits {
		return ""
	}
	return notices[code]
}

// heldNotice completes the notice with when ordering can be turned on, asked now so that the address bar
// decides nothing. It is empty once the account is no longer held.
func (s *Site) heldNotice(id, notice string) string {
	var held *accounts.HeldError
	switch err := s.accounts.OrderingHeld(id); {
	case !errors.As(err, &held):
		return ""
	case held.Until.IsZero():
		return notice + " Try again later."
	}
	return notice + " You can turn ordering on from " + held.UntilText() + "."
}

// fillRefused puts a refused limit back in the form. Only what would be refused again goes back, and nothing with
// a control character, which a browser may drop, so a link from elsewhere cannot set up a limit.
func fillRefused(v *view, amount, currency string) {
	if _, ok := parseLimit(amount, currency); ok || strings.ContainsFunc(amount+currency, unicode.IsControl) {
		return
	}
	// The saved amount must not stay beside a currency it was not saved in.
	v.LimitValue, v.CurrencyValue = "", currency
	// An unknown currency says nothing about the amount, which is then read as one with two decimals.
	if _, known := wolt.CurrencyExponent(strings.ToUpper(strings.TrimSpace(currency))); !known {
		currency = "EUR"
	}
	if _, ok := parseLimit(amount, currency); !ok {
		v.LimitValue = amount
	}
}

// badLimit says what a limit has to look like in the currency that was typed.
func badLimit(currency string) string {
	currency = strings.ToUpper(strings.TrimSpace(currency))
	exp, ok := wolt.CurrencyExponent(currency)
	switch {
	case !ok:
		return notices["bad_limit"]
	case exp == 0:
		return "That limit was not saved. Write it in " + currency + " as a whole number above zero, such as 2500, with no spaces, separators or currency sign."
	}
	return "That limit was not saved. Write it in " + currency + " as an amount above zero, such as 25.50 or 25,50, with no spaces, thousands separators or currency sign."
}

type option struct {
	ID       string
	Name     string
	Selected bool
}

type view struct {
	State      string // unlinked, linked, expired, full or error
	Email      string
	Notice     string
	CookieOpen bool // the cookie form is unfolded, after a cookie that was not accepted

	LastUsed string
	URL      string

	UserAgent   string // empty while no browser is recorded
	BrowserLine string
	// Elsewhere: the page is being shown to another user agent than the recorded one.
	Elsewhere   bool
	DeviceSaved string // the date a device id was saved, empty while none is; the id itself never reaches the page
	DeviceOpen  bool   // the device id form is unfolded, after a value that was not accepted

	Addresses    []option
	AddressName  string // the saved choice, shown when the list is not
	AddressError bool
	AddressUnset bool // nothing in the list can be shown as chosen
	AddressGone  bool // the chosen address is no longer saved at Yandex Eats
	NoAddress    bool
	Cards        []option
	DefaultCard  bool     // Yandex Eats has a default card that can pay, so it can be offered
	CardDefault  bool     // no card is chosen: Yandex Eats' default card is used
	CardUnset    bool     // nothing in the list can be shown as chosen
	CardGone     bool     // the chosen card cannot pay any more
	NoCard       bool     // no saved card can pay
	Blocked      []string // stores where an unsettled order stops a new one
	CardLabel    string
	CardsNeedBasket,
	CardsError bool

	Ordering     bool
	OrderingOn   bool
	CheckHistory bool // ordering is off, and an earlier order may be in a record that cannot be read
	Limit        string
	LimitCurrent string
	// What the two limit fields hold: the saved limit, or what was typed and refused.
	LimitValue, CurrencyValue string
}

func (s *Site) page(w http.ResponseWriter, r *http.Request) {
	id, email, ok := s.who(w, r)
	if !ok {
		return
	}
	rec, err := s.accounts.Get(id)
	if err != nil {
		s.log.Error("account not read", "account", accounts.ShortID(id), "error", accounts.Pathless(err))
		s.render(w, http.StatusInternalServerError, view{State: "error"})
		return
	}
	v := s.view(r.Context(), id, rec)
	// The sign-in may have ended while Yandex Eats was being asked.
	if rec.State == accounts.Linked {
		if now, err := s.accounts.Get(id); err == nil && now.State != accounts.Linked {
			rec = now
			v = s.view(r.Context(), id, rec)
		}
	}
	v.Email = email
	v.Elsewhere = r.UserAgent() != v.UserAgent
	q := r.URL.Query()
	code := q.Get("notice")
	notice := s.noticeFor(code, rec)
	if code == "bad_limit" && notice != "" {
		notice = badLimit(q.Get("currency"))
		fillRefused(&v, q.Get("limit"), q.Get("currency"))
	}
	if code == "order_held" && notice != "" {
		notice = s.heldNotice(id, notice)
	}
	v.Notice = strings.TrimSpace(notice + " " + v.Notice)
	v.CookieOpen = code == "bad_cookie" || q.Get("form") == "cookie"
	v.DeviceOpen = code == "device_bad"
	s.render(w, http.StatusOK, v)
}

// view is the page for a record, with what Yandex Eats has to say about it. Its notice is only about loading it.
func (s *Site) view(ctx context.Context, id string, rec accounts.Record) view {
	v := view{State: string(rec.State), URL: s.cfg.URL + "/mcp"}
	switch rec.State {
	case accounts.Linked:
		ctx, cancel := context.WithTimeout(ctx, s.budget)
		defer cancel()
		s.linked(ctx, &v, id, rec)
		if ctx.Err() != nil {
			v.Notice = notices["yandex_slow"]
		}
	case accounts.Expired:
	default:
		v.State = "unlinked"
	}
	return v
}

func (s *Site) linked(ctx context.Context, v *view, id string, rec accounts.Record) {
	v.LastUsed = ago(s.now().Sub(rec.LastUsed))
	if b := rec.Browser; b != nil {
		v.UserAgent, v.BrowserLine = b.UserAgent, browserLine(*b, s.cfg.Language, s.now())
	}
	if p := rec.Pasted; p != nil {
		v.DeviceSaved = p.SavedAt.Format("2 Jan 2006")
	}
	set := rec.Settings
	v.Ordering = s.cfg.Ordering
	v.OrderingOn = set.Ordering
	if set.Limit != nil {
		v.Limit = money(set.Limit.Amount, set.Limit.Currency)
		v.LimitCurrent = set.Limit.Currency
	}
	v.LimitValue, v.CurrencyValue = v.Limit, v.LimitCurrent

	v.AddressName = set.AddressName
	if addrs, err := s.choices.Addresses(ctx, id); err != nil {
		v.AddressError = true
	} else {
		// As ordering reads it: the chosen address, or the only one when none is chosen.
		found := slices.ContainsFunc(addrs, func(a wolt.Address) bool { return a.ID == set.AddressID })
		v.AddressGone = set.AddressID != "" && !found
		switch {
		case len(addrs) == 0:
			v.AddressName, v.NoAddress = "", true
		case len(addrs) == 1 && !v.AddressGone:
			v.AddressName = addrs[0].Name
		default:
			v.AddressUnset = !found
			for _, a := range addrs {
				v.Addresses = append(v.Addresses, option{ID: a.ID, Name: a.Name, Selected: a.ID == set.AddressID})
			}
		}
	}

	v.CardLabel = set.CardLabel
	if !s.cfg.Ordering {
		return
	}
	v.CheckHistory = !set.Ordering && s.accounts.CheckHistory(id)
	v.Blocked = blockedStores(rec.Attempts)
	cards, err := s.choices.Cards(ctx, id)
	switch {
	case errors.Is(err, ErrNoBasket):
		v.CardsNeedBasket = true
	case err != nil:
		v.CardsError = true
	default:
		// As ordering reads it: a card pays only when enabled, and Yandex Eats' default only when it is one of those.
		found := false
		for _, c := range usable(cards) {
			chosen := c.ID == set.CardID
			found = found || chosen
			v.DefaultCard = v.DefaultCard || c.Default
			v.Cards = append(v.Cards, option{ID: c.ID, Name: c.Label(), Selected: chosen})
		}
		v.NoCard = len(v.Cards) == 0
		v.CardGone = set.CardID != "" && !found
		v.CardDefault = set.CardID == "" && v.DefaultCard
		v.CardUnset = !found && !v.CardDefault
	}
}

// browserLine is the rest of what Yandex Eats is told of a browser, under its user agent.
func browserLine(b accounts.Browser, configured string, at time.Time) string {
	line := fmt.Sprintf("Screen %d × %d", b.ScreenWidth, b.ScreenHeight)
	if lang := wolt.OrderLanguage(b.Language, configured); lang != "" {
		line += " · language " + lang
	}
	return line + " · time zone " + timeZone(b.OffsetAt(at)) + " · recorded " + b.RecordedAt.Format("2 Jan 2006")
}

// timeZone writes an offset as JavaScript gives it, in minutes west of UTC, the usual way round.
func timeZone(west int) string {
	sign, minutes := "+", -west
	switch {
	case west == 0:
		return "UTC"
	case west > 0:
		sign, minutes = "-", west
	}
	if minutes%60 == 0 {
		return fmt.Sprintf("UTC%s%d", sign, minutes/60)
	}
	return fmt.Sprintf("UTC%s%d:%02d", sign, minutes/60, minutes%60)
}

// blockedStores lists the stores where an order may have gone through and is not settled, each by its name,
// or by its id for an attempt that kept no name.
func blockedStores(attempts []accounts.Attempt) []string {
	var out, seen []string
	for _, a := range attempts {
		if (a.State == accounts.AttemptSending || a.State == accounts.AttemptUnknown) && !slices.Contains(seen, a.Store) {
			seen = append(seen, a.Store)
			if a.StoreName != "" {
				out = append(out, a.StoreName)
			} else {
				out = append(out, a.Store)
			}
		}
	}
	return out
}

func usable(cards []wolt.Card) []wolt.Card {
	var out []wolt.Card
	for _, c := range cards {
		if c.Enabled {
			out = append(out, c)
		}
	}
	return out
}

func (s *Site) render(w http.ResponseWriter, status int, v view) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := s.tmpl.ExecuteTemplate(w, "page.html", v); err != nil {
		s.log.Error("page not drawn", "error", err.Error())
	}
}

// money writes an amount in minor units as a decimal with the currency's own number of decimals.
func money(minor int64, currency string) string {
	exp, ok := wolt.CurrencyExponent(currency)
	if !ok {
		exp = 2
	}
	if exp == 0 {
		return strconv.FormatInt(minor, 10)
	}
	sign := ""
	u := uint64(minor)
	if minor < 0 {
		sign, u = "-", -u
	}
	div := uint64(1)
	for range exp {
		div *= 10
	}
	return fmt.Sprintf("%s%d.%0*d", sign, u/div, exp, u%div)
}

func ago(d time.Duration) string {
	plural := func(n int, unit string) string {
		if n == 1 {
			return fmt.Sprintf("1 %s ago", unit)
		}
		return fmt.Sprintf("%d %ss ago", n, unit)
	}
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return plural(int(d/time.Minute), "minute")
	case d < 24*time.Hour:
		return plural(int(d/time.Hour), "hour")
	default:
		return plural(int(d/(24*time.Hour)), "day")
	}
}
