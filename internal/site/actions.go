//go:build unported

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
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

// maxForm bounds what a form may carry; a pasted link or cookie is far smaller.
const maxForm = 16 << 10

// Linker is what the forms need from the sessions: *accounts.Sessions fits.
type Linker interface {
	LinkWithSignInLink(ctx context.Context, id, link string, b *accounts.Browser) error
	LinkWithCookie(ctx context.Context, id, cookie string, b *accounts.Browser) error
	ChooseAddress(ctx context.Context, id, addressID string) error
	ChooseCard(ctx context.Context, id, cardID string) error
}

// Settings is what the forms need from the store: *accounts.Store fits.
type Settings interface {
	Unlink(id string) error
	Update(id string, fn func(*accounts.Record) error) error
}

// HandleActions adds the handlers of the page's forms.
func (s *Site) HandleActions(l Linker, st Settings) {
	s.Handle("POST /link", s.action("link", func(r *http.Request, id string) (string, error) {
		had := s.hasPasted(id)
		err := l.LinkWithSignInLink(r.Context(), id, strings.TrimSpace(r.PostFormValue("link")), browserOf(r))
		return forgotNotice(linkNotice(err), had), err
	}))
	s.Handle("POST /cookie", s.action("cookie", func(r *http.Request, id string) (string, error) {
		had := s.hasPasted(id)
		err := l.LinkWithCookie(r.Context(), id, strings.TrimSpace(r.PostFormValue("cookie")), browserOf(r))
		return forgotNotice(linkNotice(err), had), err
	}))
	s.Handle("POST /unlink", s.action("unlink", func(r *http.Request, id string) (string, error) {
		if err := st.Unlink(id); err != nil {
			return "not_saved", err
		}
		return "unlinked", nil
	}))
	s.Handle("POST /browser", s.action("browser", func(r *http.Request, id string) (string, error) {
		b := browserOf(r)
		if b == nil {
			return "browser_unreadable", nil
		}
		b.RecordedAt = s.now()
		if err := st.Update(id, func(rec *accounts.Record) error {
			rec.Browser = b
			return nil
		}); err != nil {
			return "not_saved", err
		}
		return "browser_saved", nil
	}))
	s.Handle("POST /device", s.action("device", func(r *http.Request, id string) (string, error) {
		var pasted *accounts.PastedDevice
		notice := "device_forgotten"
		switch r.PostFormValue("do") {
		case "save":
			if !s.cfg.Ordering {
				return "", nil
			}
			device, err := wolt.ParseDeviceID(r.PostFormValue("device"))
			if err != nil {
				return "device_bad", nil
			}
			pasted, notice = &accounts.PastedDevice{ID: device, SavedAt: s.now()}, "device_saved"
		case "forget":
		default:
			return "needs_choice", nil
		}
		err := st.Update(id, func(rec *accounts.Record) error {
			// A tab left open can post after the link is gone; forgetting always works.
			if pasted != nil && rec.State != accounts.Linked {
				return accounts.ErrNotLinked
			}
			rec.Pasted = pasted
			return nil
		})
		switch {
		case errors.Is(err, accounts.ErrNotLinked):
			return "device_unlinked", err
		case err != nil:
			return "not_saved", err
		}
		return notice, nil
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
		// An unpicked list sends no field at all; an empty one means Yandex Eats' default card.
		if !r.PostForm.Has("card_id") {
			return "needs_choice", nil
		}
		err := l.ChooseCard(r.Context(), id, r.PostFormValue("card_id"))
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

// hasPasted is asked before a link, which drops the id.
func (s *Site) hasPasted(id string) bool {
	rec, err := s.accounts.Get(id)
	return err == nil && rec.Pasted != nil
}

// forgotNotice is a link's notice, saying too that the link dropped a pasted device id.
func forgotNotice(notice string, had bool) string {
	if had && (notice == "linked" || notice == "link_unchecked") {
		return notice + "_forgot"
	}
	return notice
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
func parseLimit(amount, currency string) (wolt.Money, bool) {
	cur := strings.ToUpper(strings.TrimSpace(currency))
	if whole, frac, ok := strings.Cut(strings.TrimSpace(amount), ","); ok && (len(frac) == 1 || len(frac) == 2) {
		amount = whole + "." + frac
	}
	n, ok := ParseAmount(amount, cur)
	m := wolt.Money{Amount: n, Currency: cur}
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
			// What is pasted into the device id field can be too large for the form.
			if name == "device" {
				http.Redirect(w, r, "/?notice=device_bad", http.StatusSeeOther)
				return
			}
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
		if name == "cookie" && err != nil && !errors.Is(err, accounts.ErrLinkUnchecked) {
			q.Set("form", "cookie")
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
	case errors.Is(err, accounts.ErrLinkUnchecked):
		return "link_unchecked"
	case errors.Is(err, accounts.ErrBadLink):
		return "bad_link"
	case errors.Is(err, accounts.ErrBadCookie):
		return "bad_cookie"
	case errors.Is(err, accounts.ErrLinkRefused):
		return "link_refused"
	}
	return failureNotice(err)
}

func choiceNotice(err error) string {
	switch {
	case err == nil:
		return "saved"
	case errors.Is(err, accounts.ErrNoSuchChoice), errors.Is(err, accounts.ErrNeedBasket):
		return "needs_choice"
	}
	return failureNotice(err)
}

func failureNotice(err error) string {
	var (
		passing *wolt.TransientError
		status  *wolt.StatusError
		disk    syscall.Errno
	)
	switch {
	case errors.Is(err, accounts.ErrExpired):
		return "expired"
	case errors.Is(err, accounts.ErrNotLinked):
		return "not_linked"
	case errors.As(err, &passing):
		// The sign-in endpoint words its status, the others number it.
		if strings.HasSuffix(passing.Reason, "status 429") || strings.HasSuffix(passing.Reason, "status "+http.StatusText(http.StatusTooManyRequests)) {
			return "yandex_busy"
		}
	case errors.As(err, &status), errors.Is(err, wolt.ErrUnauthorized):
		return "yandex_refused"
	case errors.As(err, &disk):
		return "not_saved"
	}
	return "yandex_failed"
}

// cause is an error as the log may hold it: only the kinds known to carry no path, token or link are written out.
func cause(err error) string {
	var (
		passing *wolt.TransientError
		status  *wolt.StatusError
		refused *wolt.RefusedError
		disk    syscall.Errno
		held    *accounts.HeldError
	)
	switch {
	case errors.As(err, &held):
		return held.Cause()
	case errors.As(err, &passing):
		return passing.Error()
	case errors.As(err, &status):
		return status.Error()
	case errors.As(err, &refused):
		return refused.Error()
	case errors.As(err, &disk):
		return "disk: " + disk.Error()
	}
	for _, known := range []error{
		accounts.ErrExpired, accounts.ErrNotLinked, accounts.ErrNotFound, accounts.ErrBadLink, accounts.ErrBadCookie,
		accounts.ErrLinkRefused, accounts.ErrLinkUnchecked, accounts.ErrNoSuchChoice, accounts.ErrNeedBasket,
		wolt.ErrUnauthorized, context.Canceled, context.DeadlineExceeded,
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
	exp, ok := wolt.CurrencyExponent(currency)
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
