//go:build unported

// Package site serves the one page where a person links their Yandex account and sets how Claude may use it.
//
// The page only reads. Each form on it posts to a handler another file adds with Site.Handle; the paths and
// field names are fixed here:
//
//	POST /link     field "link"      the sign-in link pasted from the Yandex email, and the five browser fields
//	POST /cookie   field "cookie"    the value of the __wrtoken cookie, and the five browser fields
//	POST /unlink   no fields
//	POST /browser  the five browser fields
//	POST /device   field "do", "save" or "forget"; with "save", field "device", the ravelinDeviceId cookie's value
//	POST /address  field "address_id"
//	POST /card     field "card_id"
//	POST /ordering field "ordering"  "on" or "off"
//	POST /limit    fields "limit" (a decimal amount such as 25.50) and "currency" (such as EUR)
//
// The five browser fields, hidden and filled by static/browser.js, are "screen_width", "screen_height",
// "colour_depth", "tz_offset" and "tz_name".
//
// A handler gets the person from Site.Person, answers with a redirect to "/" and, to say how it went, adds
// ?notice=<code> with one of the codes in notices; a refused limit also sends back what was typed, and a
// failed cookie form asks to stay open. Pasted values must never be echoed back or logged.
package site

import (
	"context"
	"embed"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"time"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

//go:embed templates/*.html
var templateFiles embed.FS

//go:embed static
var staticFiles embed.FS

// ErrNoBasket is what Choices.Cards answers when Yandex Eats lists cards only for a basket and the person has none.
var ErrNoBasket = errors.New("site: no basket to list cards for")

// Accounts is the account store as the page uses it.
type Accounts interface {
	// Create makes the person's empty record, or does nothing if there is one. It fails with
	// accounts.ErrTooManyAccounts past the cap.
	Create(id string, now time.Time) error
	Get(id string) (accounts.Record, error)
	// OrderingHeld fails with an *accounts.HeldError while ordering cannot be turned on for the account.
	OrderingHeld(id string) error
	// CheckHistory is true while a record that cannot be read may hold an order of the account.
	CheckHistory(id string) bool
}

// Identifier turns an email into the short account id.
type Identifier interface {
	AccountID(email string) string
}

// Choices is what the page asks Yandex Eats for, as the signed-in person.
type Choices interface {
	Addresses(ctx context.Context, id string) ([]wolt.Address, error)
	// Cards fails with ErrNoBasket when the person has no basket to list cards for.
	Cards(ctx context.Context, id string) ([]wolt.Card, error)
}

// Config is what the site needs to know about the server.
type Config struct {
	URL      string // such as https://yandex.example.test, no slash at the end
	Ordering bool   // whether ordering can be turned on at all
	Language string // the language Yandex Eats is asked in, such as en
}

// Site is safe for concurrent use.
type Site struct {
	cfg      Config
	check    *access.Checker
	ids      Identifier
	accounts Accounts
	choices  Choices
	log      *slog.Logger
	now      func() time.Time
	budget   time.Duration // the most a page may spend waiting on Yandex Eats, under the proxy's own limit
	tmpl     *template.Template
	mux      *http.ServeMux
}

// New gets the site ready. Handlers for the forms are added with Handle before Handler is used.
func New(cfg Config, check *access.Checker, ids Identifier, accts Accounts, choices Choices, log *slog.Logger) (*Site, error) {
	tmpl, err := template.New("").Funcs(template.FuncMap{"money": money}).ParseFS(templateFiles, "templates/*.html")
	if err != nil {
		return nil, err
	}
	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		return nil, err
	}
	s := &Site{cfg: cfg, check: check, ids: ids, accounts: accts, choices: choices, log: log, now: time.Now, budget: 40 * time.Second, tmpl: tmpl, mux: http.NewServeMux()}
	s.mux.HandleFunc("GET /{$}", s.page)
	s.mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	return s, nil
}

// Handle adds a handler for a pattern such as "POST /unlink".
func (s *Site) Handle(pattern string, h http.HandlerFunc) { s.mux.HandleFunc(pattern, h) }

// Handler is the whole site, with its security headers and its guard against changes sent from other sites.
func (s *Site) Handler() (http.Handler, error) {
	guard := http.NewCrossOriginProtection()
	if err := guard.AddTrustedOrigin(s.cfg.URL); err != nil {
		return nil, err
	}
	return secured(s.proven(guard.Handler(s.mux))), nil
}

// proven turns away every request without a valid Access proof for the site, whatever its path: the static
// files and the paths that do not exist are not answered to anyone else.
func (s *Site) proven(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := s.check.Email(r.Header, access.Site); err != nil {
			s.log.Warn("site request refused", "reason", err.Error())
			http.Error(w, "Not signed in.", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Person gives the id of whoever the request's Access proof was made for, creating the account on a first
// visit. When it returns false it has already answered.
func (s *Site) Person(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, _, ok := s.who(w, r)
	return id, ok
}

func (s *Site) who(w http.ResponseWriter, r *http.Request) (id, email string, ok bool) {
	email, err := s.check.Email(r.Header, access.Site)
	if err != nil {
		s.log.Warn("site request refused", "reason", err.Error())
		http.Error(w, "Not signed in.", http.StatusUnauthorized)
		return "", "", false
	}
	id = s.ids.AccountID(email)
	if err := s.accounts.Create(id, s.now()); err != nil {
		if errors.Is(err, accounts.ErrTooManyAccounts) {
			s.log.Warn("account refused: the server is full", "account", accounts.ShortID(id))
			s.render(w, http.StatusForbidden, view{State: "full"})
			return "", "", false
		}
		s.log.Error("account not made", "account", accounts.ShortID(id), "error", accounts.Pathless(err))
		s.render(w, http.StatusInternalServerError, view{State: "error"})
		return "", "", false
	}
	return id, email, true
}

// NotStarted answers a form that was turned away before it reached the site: said tells why.
func NotStarted(w http.ResponseWriter, status int, said string) {
	secured(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		// The status is out, so a client that has gone is all that can fail here.
		_ = notStarted.ExecuteTemplate(w, "not_started", said)
	})).ServeHTTP(w, nil)
}

var notStarted = template.Must(template.ParseFS(templateFiles, "templates/not_started.html"))

const pageRules = "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"

func secured(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", pageRules)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=(), serial=(), bluetooth=(), interest-cohort=()")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}
