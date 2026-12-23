package site

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// maxForm bounds what a form may carry; a pasted link or cookie is far smaller.
const maxForm = 16 << 10

// Linker is what the forms need from the sessions: *accounts.Sessions fits.
type Linker interface {
	LinkWithCookie(ctx context.Context, id, sessionID, sessionID2 string, b *accounts.Browser) error
	Unlink(id string) error
	ChooseAddress(ctx context.Context, id, addressID string) error
	ChooseCard(ctx context.Context, id, cardID string, list accounts.CardList) error
}

// Settings is what the forms need from the store: *accounts.Store fits.
type Settings interface {
	Update(id string, fn func(*accounts.Record) error) error
}

// HandleActions adds the handlers of the page's forms.
func (s *Site) HandleActions(l Linker, st Settings) {
	s.Handle("POST /link", s.action("link", func(r *http.Request, id string) (string, error) {
		// All linking shares one slow way to Yandex, so one person repeating it must not hold up the others.
		if _, running := s.linking.LoadOrStore(id, true); running {
			return "link_busy", nil
		}
		defer s.linking.Delete(id)
		err := l.LinkWithCookie(r.Context(), id, r.PostFormValue("Session_id"), r.PostFormValue("sessionid2"), browserOf(r))
		return linkNotice(err), err
	}))
	s.Handle("POST /unlink", s.action("unlink", func(r *http.Request, id string) (string, error) {
		if err := l.Unlink(id); err != nil {
			return "not_saved", err
		}
		return "unlinked", nil
	}))
	s.Handle("POST /address", s.action("address", func(r *http.Request, id string) (string, error) {
		addr := r.PostFormValue("address_id")
		if addr == "" {
			return "needs_choice", nil
		}
		err := l.ChooseAddress(r.Context(), id, addr)
		return choiceNotice(err), err
	}))
	s.Handle("POST /card", s.action("card", func(r *http.Request, id string) (string, error) {
		if !s.cfg.Ordering {
			return "", nil
		}
		card := r.PostFormValue("card_id")
		if card == "" {
			return "needs_choice", nil
		}
		rec, err := s.accounts.Get(id)
		if err != nil {
			return failureNotice(err), err
		}
		err = l.ChooseCard(r.Context(), id, card, s.cfg.Cards(rec))
		return choiceNotice(err), err
	}))
	s.Handle("POST /ordering", s.action("ordering", func(r *http.Request, id string) (string, error) {
		if !s.cfg.Ordering {
			return "", nil
		}
		on := r.PostFormValue("ordering")
		if on != "on" && on != "off" {
			return "needs_choice", nil
		}
		noLimit := false
		err := st.Update(id, func(rec *accounts.Record) error {
			rec.Settings.Ordering = on == "on"
			noLimit = rec.Settings.Limit == nil
			return nil
		})
		var held *accounts.HeldError
		switch {
		case errors.As(err, &held):
			return "order_held", err
		case err != nil:
			return "not_saved", err
		case on == "on" && noLimit:
			return "needs_limit", nil
		}
		return "saved", nil
	}))
	s.Handle("POST /limit", s.action("limit", func(r *http.Request, id string) (string, error) {
		m, ok := parseLimit(r.PostFormValue("limit"), r.PostFormValue("currency"))
		if !ok {
			return "bad_limit", nil
		}
		if err := st.Update(id, func(rec *accounts.Record) error {
			rec.Settings.Limit = &m
			return nil
		}); err != nil {
			return "not_saved", err
		}
		return "saved", nil
	}))
}

// browserOf is the browser a form was posted from, or nil when the request is not a browser's.
func browserOf(r *http.Request) *accounts.Browser {
	number := func(field string) int {
		// A field the script did not fill reads as 0, which CleanBrowser answers with the standard screen.
		n, _ := strconv.Atoi(r.PostFormValue(field))
		return n
	}
	language, _, _ := strings.Cut(r.Header.Get("Accept-Language"), ",")
	language, _, _ = strings.Cut(language, ";")
	b, ok := accounts.CleanBrowser(accounts.Browser{
		UserAgent:      r.UserAgent(),
		Language:       strings.TrimSpace(language),
		ScreenWidth:    number("screen_width"),
		ScreenHeight:   number("screen_height"),
		ColorDepth:     number("colour_depth"),
		TimeZoneOffset: number("tz_offset"),
		TimeZoneName:   r.PostFormValue("tz_name"),
		Brands:         r.Header.Get("Sec-CH-UA"),
		Mobile:         r.Header.Get("Sec-CH-UA-Mobile"),
		Platform:       r.Header.Get("Sec-CH-UA-Platform"),
	})
	if !ok {
		return nil
	}
	return &b
}

// parseLimit reads the two fields of the limit form; a comma may stand for the decimal mark, though not
// where it could be read as a thousands separator.
func parseLimit(amount, currency string) (yandex.Money, bool) {
	cur := strings.ToUpper(strings.TrimSpace(currency))
	if whole, frac, ok := strings.Cut(strings.TrimSpace(amount), ","); ok && (len(frac) == 1 || len(frac) == 2) {
		amount = whole + "." + frac
	}
	n, ok := ParseAmount(amount, cur)
	m := yandex.Money{Amount: n, Currency: cur}
	return m, ok && accounts.ValidateLimit(m) == nil
}

// action wraps a form handler: it knows the person, reads a capped form and redirects with the notice the
// handler returns. An empty notice means the form does not exist on this server.
func (s *Site) action(name string, do func(r *http.Request, id string) (string, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := s.Person(w, r)
		if !ok {
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxForm)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "That form was not understood.", http.StatusBadRequest)
			return
		}
		notice, err := do(r, id)
		if notice == "" {
			http.NotFound(w, r)
			return
		}
		attrs := []any{"account", accounts.ShortID(id), "action", name, "notice", notice}
		if err != nil {
			attrs = append(attrs, "error", cause(err))
		}
		s.log.Info("site action", attrs...)
		q := url.Values{"notice": {notice}}
		if notice == "bad_limit" {
			q.Set("limit", clip(r.PostFormValue("limit")))
			q.Set("currency", clip(r.PostFormValue("currency")))
		}
		if name == "link" && notice != "linked" {
			q.Set("form", "link")
		}
		http.Redirect(w, r, "/?"+q.Encode(), http.StatusSeeOther)
	}
}

// clip keeps a typed value short enough to travel in the redirect.
func clip(s string) string { return strings.ToValidUTF8(s[:min(len(s), 32)], "") }

func linkNotice(err error) string {
	switch {
	case err == nil:
		return "linked"
	case errors.Is(err, accounts.ErrBadCookie):
		return "bad_cookie"
	case errors.Is(err, accounts.ErrLinkRefused):
		return "link_refused"
	case errors.Is(err, yandex.ErrForbidden):
		return "link_forbidden"
	}
	return failureNotice(err)
}

func choiceNotice(err error) string {
	switch {
	case err == nil:
		return "saved"
	case errors.Is(err, accounts.ErrNeedBasket):
		return "needs_basket"
	case errors.Is(err, shop.ErrOrderAwaits):
		return "order_awaits"
	case errors.Is(err, accounts.ErrNoSuchChoice):
		return "needs_choice"
	}
	return failureNotice(err)
}

func failureNotice(err error) string {
	var (
		status *yandex.StatusError
		disk   syscall.Errno
	)
	switch {
	case errors.Is(err, accounts.ErrExpired):
		return "expired"
	case errors.Is(err, accounts.ErrNotLinked):
		return "not_linked"
	case errors.Is(err, yandex.ErrCaptcha):
		return "yandex_captcha"
	case errors.Is(err, yandex.ErrSlowDown):
		return "yandex_busy"
	case errors.Is(err, yandex.ErrForbidden):
		return "yandex_forbidden"
	case errors.As(err, &status), errors.Is(err, yandex.ErrUnauthorized):
		return "yandex_refused"
	case errors.As(err, &disk):
		return "not_saved"
	}
	return "yandex_failed"
}

// cause is an error as the log may hold it: only the kinds known to carry no path, token or cookie are written out.
func cause(err error) string {
	var (
		worded  interface{ Cause() string }
		status  *yandex.StatusError
		refused *yandex.RefusedError
		disk    syscall.Errno
	)
	switch {
	case errors.As(err, &status):
		return status.Error()
	case errors.As(err, &refused):
		return refused.Error()
	case errors.As(err, &disk):
		return "disk: " + disk.Error()
	case errors.As(err, &worded) && worded.Cause() != "":
		return worded.Cause()
	}
	for _, known := range []error{
		accounts.ErrExpired, accounts.ErrNotLinked, accounts.ErrNotFound, accounts.ErrBadCookie,
		accounts.ErrLinkRefused, accounts.ErrNoSuchChoice, accounts.ErrNeedBasket,
		shop.ErrOrderAwaits, yandex.ErrUnauthorized, yandex.ErrCaptcha, context.Canceled, context.DeadlineExceeded,
	} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "unexpected error"
}

// ParseAmount reads a decimal such as "25.50" as minor units, using the currency's own number of decimals.
// It refuses an unknown currency, a sign, more decimals than the currency has, and anything that is not digits.
func ParseAmount(s, currency string) (int64, bool) {
	exp, ok := yandex.CurrencyExponent(currency)
	if !ok {
		return 0, false
	}
	s = strings.TrimSpace(s)
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" || len(frac) > exp || (strings.Contains(s, ".") && frac == "") {
		return 0, false
	}
	digits := whole + frac + strings.Repeat("0", exp-len(frac))
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	return n, err == nil
}
