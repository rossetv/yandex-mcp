package site

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/order"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// notices are the only messages the page shows after an action; the query holds a code, never text.
var notices = map[string]string{
	"linked":         "Your Yandex account is linked.",
	"unlinked":       "Your Yandex account is unlinked.",
	"bad_cookie":     "Those are not Yandex cookie values, so nothing was changed. Copy the values of Session_id and sessionid2 exactly as they are.",
	"link_refused":   "Those values are not signed in to Yandex Eats, so nothing was changed. Sign in there, then copy both again.",
	"link_forbidden": "Yandex Eats is refusing this server for now, so the values could not be checked, and nothing was linked. Try again later.",
	"link_busy":      "A linking of your account is already running. Wait for it to finish.",
	"saved":          "Saved.",
	"bad_limit":      "That limit was not saved. Write the currency as its three-letter code, such as KZT, and an amount above zero such as 2500 or 25,50, with no spaces, thousands separators or currency sign.",
	"yandex_failed":  "Yandex Eats did not answer, so nothing was changed. Try again in a moment.",
	"yandex_refused": "Yandex Eats refused that request, so nothing was changed.",
	"yandex_busy":    "Yandex Eats is asking for fewer calls, so nothing was changed. Your account is still linked: try again in a few minutes.",
	// Said for yandex_busy where no account is linked.
	"yandex_busy_unlinked": "Yandex Eats is asking for fewer calls, so nothing was changed. Try again in a few minutes.",
	"yandex_forbidden": "Yandex Eats is refusing this server for now, so nothing was changed. " +
		"Your account is still linked: try again later, and if it goes on, link it again.",
	"yandex_captcha": "Yandex asks for a robot check, which this server does not pass, so nothing was changed. Try again later.",
	"not_saved":      "That was not saved: this server could not write it. Try again in a moment.",
	"expired":        "Your Yandex sign-in has expired. Link your account again.",
	"not_linked":     "No Yandex account is linked. Link one first.",
	"choose_address": "Choose a delivery address first: Yandex Eats lists your saved cards for an address.",
	"yandex_slow":    "Yandex Eats is slow right now. Reload in a moment to see the rest.",
	"needs_limit":    "Set a limit first: ordering stays refused until you do.",
	"needs_choice":   "Pick one of the saved options.",
	"needs_basket":   "Yandex Eats lists cards only while there is a basket. Add a basket to change the card.",
	"order_awaits": "Your cards are not listed while an order waits for its payment, as listing them could cancel it. " +
		"Pay or cancel it in the Yandex Eats app, then reload this page.",
	"order_held": "Ordering was not turned on: an earlier record on this server could not be read, so an order you made here before may have gone through. Check your Yandex Eats order history first.",
}

// hostCurrencies is the currency of each Yandex Eats site that is not Kazakhstan's.
var hostCurrencies = map[string]string{
	"eda.yandex.ru": "RUB", "eda.yandex.by": "BYN", "eda.yandex.kg": "KGS", "eda.yandex.uz": "UZS", "eats.yandex.com": "AMD",
}

// exampleCurrency is the currency the page's examples name: a limit in another country's is of no use.
func (s *Site) exampleCurrency() string { return cmp.Or(hostCurrencies[s.cfg.Host], "KZT") }

// noticeFor gives the message of a code from the address bar, if it is still true of the page: the address
// outlives the state it was written for, on reload, back or a link from elsewhere.
func (s *Site) noticeFor(code string, rec accounts.Record) string {
	linked := rec.State == accounts.Linked
	var fits bool
	switch code {
	case "linked", "saved", "needs_choice", "yandex_forbidden":
		fits = linked
	case "needs_basket", "choose_address":
		fits = linked && s.cfg.Ordering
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
	// A failed link keeps what was linked before, so these are true in any state.
	case "bad_cookie", "link_refused", "link_forbidden", "link_busy", "yandex_failed", "yandex_refused", "yandex_busy", "yandex_captcha", "not_saved":
		fits = true
	}
	if !fits {
		return ""
	}
	if code == "yandex_busy" && !linked {
		code = "yandex_busy_unlinked"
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
	if _, known := yandex.CurrencyExponent(strings.ToUpper(strings.TrimSpace(currency))); !known {
		currency = "KZT"
	}
	if _, ok := parseLimit(amount, currency); !ok {
		v.LimitValue = amount
	}
}

// badLimit says what a limit has to look like in the currency that was typed.
func (s *Site) badLimit(currency string) string {
	currency = strings.ToUpper(strings.TrimSpace(currency))
	if _, ok := yandex.CurrencyExponent(currency); !ok {
		return strings.Replace(notices["bad_limit"], "KZT", s.exampleCurrency(), 1)
	}
	return "That limit was not saved. Write it in " + currency + " as an amount above zero, such as 2500 or 25,50, with no spaces, thousands separators or currency sign."
}

type option struct {
	ID       string
	Name     string
	Selected bool
}

type waiting struct {
	Store    string
	Total    string
	GivingUp bool // a cancel was sent: the payment is not to be approved
	Card     string
}

type view struct {
	State    string // unlinked, linked, expired, full or error
	Email    string
	Notice   string
	LinkOpen bool   // the form to link again is unfolded, after a link that did not happen
	Host     string // the Yandex Eats site the person signs in to

	LastUsed string

	Addresses    []option
	AddressName  string // the one delivered to, shown when the list is not
	AddressError bool
	AddressUnset bool // nothing in the list can be shown as chosen
	AddressGone  bool // the chosen address is no longer saved at Yandex Eats
	NoAddress    bool
	Cards        []option
	CardUnset    bool     // nothing in the list can be shown as chosen
	CardGone     bool     // the chosen card cannot pay any more
	NoCard       bool     // no saved card can pay
	Blocked      []string // stores where an unsettled order stops a new one
	Waiting      *waiting // the order waiting for the bank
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
	CurrencyExample           string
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
	if b := browserOf(r); b != nil {
		if err := s.choices.RefreshBrowser(id, *b); err != nil {
			s.log.Warn("browser not recorded", "account", accounts.ShortID(id), "error", accounts.Pathless(err))
		}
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
	q := r.URL.Query()
	code := q.Get("notice")
	notice := s.noticeFor(code, rec)
	if code == "bad_limit" && notice != "" {
		notice = s.badLimit(q.Get("currency"))
		fillRefused(&v, q.Get("limit"), q.Get("currency"))
	}
	if code == "order_held" && notice != "" {
		notice = s.heldNotice(id, notice)
	}
	v.Notice = strings.TrimSpace(notice + " " + v.Notice)
	v.LinkOpen = q.Get("form") == "link"
	s.render(w, http.StatusOK, v)
}

// view is the page for a record, with what Yandex Eats has to say about it. Its notice is only about loading it.
func (s *Site) view(ctx context.Context, id string, rec accounts.Record) view {
	v := view{State: string(rec.State), Host: s.cfg.Host, Ordering: s.cfg.Ordering, CurrencyExample: s.exampleCurrency()}
	if s.cfg.Ordering {
		v.Blocked = blockedStores(rec.Attempts)
		v.Waiting = waitingOrder(rec.Attempts)
	}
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
	set := rec.Settings
	v.OrderingOn = set.Ordering
	if set.Limit != nil {
		v.Limit = money(*set.Limit)
		v.LimitCurrent = set.Limit.Currency
	}
	v.LimitValue, v.CurrencyValue = v.Limit, v.LimitCurrent

	v.AddressName = set.AddressName
	if addrs, err := s.choices.Addresses(ctx, id); err != nil {
		v.AddressError = true
	} else {
		// As ordering reads it: the chosen address, or the only one when none is chosen.
		list := addrs.Addresses
		i := slices.IndexFunc(list, func(a yandex.Address) bool { return a.ID == set.AddressID })
		v.AddressGone = set.AddressID != "" && i < 0
		if set.AddressID == "" && len(list) == 1 {
			i = 0
		}
		v.AddressName = ""
		if i >= 0 {
			v.AddressName = addressLine(list[i])
		}
		v.NoAddress = len(list) == 0
		if len(list) > 1 || v.AddressGone && len(list) > 0 {
			v.AddressUnset = i < 0
			for n, a := range list {
				v.Addresses = append(v.Addresses, option{ID: a.ID, Name: addressLine(a), Selected: n == i})
			}
		}
	}

	v.CardLabel = set.CardLabel
	if !s.cfg.Ordering {
		return
	}
	v.CheckHistory = !set.Ordering && s.accounts.CheckHistory(id)
	// While an order waits for the bank the page only tells of it, and the card is not to be changed.
	if v.Waiting != nil {
		// The card the order went with, which need not be a saved choice.
		v.CardLabel = cmp.Or(v.Waiting.Card, v.CardLabel)
		return
	}
	cards, err := s.choices.Cards(ctx, id, s.cfg.Cards(rec))
	switch {
	case errors.Is(err, shop.ErrChooseAddress):
		v.Notice = notices["choose_address"]
	case errors.Is(err, shop.ErrOrderAwaits):
		v.Notice = notices["order_awaits"]
	// The page already says that no address is saved.
	case errors.Is(err, shop.ErrNoAddress):
	case err != nil:
		v.CardsError = true
	case cards.NeedsBasket:
		v.CardsNeedBasket = true
	default:
		found := false
		for _, c := range cards.Cards {
			// As ordering reads it: the chosen card, or the only one when none is chosen.
			chosen := c.ID == set.CardID || set.CardID == "" && len(cards.Cards) == 1
			found = found || chosen
			v.Cards = append(v.Cards, option{ID: c.ID, Name: c.Label, Selected: chosen})
		}
		v.NoCard = len(v.Cards) == 0
		v.CardGone = set.CardID != "" && !found
		v.CardUnset = !found
	}
}

// addressLine is an address by its title and, when it says more, its street and house.
func addressLine(a yandex.Address) string {
	var full struct {
		ShortText string `json:"short_text"`
	}
	// The title alone still names the address when the rest cannot be read.
	_ = json.Unmarshal(a.Full, &full)
	if full.ShortText == "" || full.ShortText == a.Title {
		return a.Title
	}
	return a.Title + " · " + full.ShortText
}

// blockedStores lists the stores where an order may have gone through and is not settled, each by its name,
// or by its id for an attempt that kept no name.
func blockedStores(attempts []accounts.Attempt) []string {
	var out, seen []string
	for _, a := range attempts {
		if (a.State == accounts.AttemptSending || a.State == accounts.AttemptUnknown) && !slices.Contains(seen, a.Store) {
			seen = append(seen, a.Store)
			out = append(out, storeName(a))
		}
	}
	return out
}

// waitingOrder is the order waiting for the bank, of which there is at most one.
func waitingOrder(attempts []accounts.Attempt) *waiting {
	for _, a := range attempts {
		if a.State == accounts.AttemptWaiting {
			return &waiting{Store: storeName(a), Total: grouped(money(a.Total)) + " " + a.Total.Currency, GivingUp: order.GivingUp(a), Card: a.CardLabel}
		}
	}
	return nil
}

func storeName(a accounts.Attempt) string {
	if a.StoreName != "" {
		return a.StoreName
	}
	return a.Store
}

func (s *Site) render(w http.ResponseWriter, status int, v view) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := s.tmpl.ExecuteTemplate(w, "page.html", v); err != nil {
		s.log.Error("page not drawn", "error", err.Error())
	}
}

// money writes an amount in minor units as a decimal, with no decimals where they are all zero.
func money(m yandex.Money) string {
	exp, ok := yandex.CurrencyExponent(m.Currency)
	if !ok {
		exp = 2
	}
	div := int64(1)
	for range exp {
		div *= 10
	}
	whole := strconv.FormatInt(m.Amount/div, 10)
	if m.Amount%div == 0 {
		return whole
	}
	return fmt.Sprintf("%s.%0*d", whole, exp, m.Amount%div)
}

// grouped sets a comma between each three digits of the whole part of a decimal that is not negative.
func grouped(amount string) string {
	whole, frac, decimals := strings.Cut(amount, ".")
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "," + whole[i:]
	}
	if decimals {
		return whole + "." + frac
	}
	return whole
}

func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < 2*time.Minute:
		return "a minute ago"
	case d < time.Hour:
		return fmt.Sprintf("%d minutes ago", int(d/time.Minute))
	case d < 24*time.Hour:
		return "today"
	case d < 48*time.Hour:
		return "a day ago"
	default:
		return fmt.Sprintf("%d days ago", int(d/(24*time.Hour)))
	}
}
