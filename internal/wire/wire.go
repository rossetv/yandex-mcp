// Package wire builds the parts of the server and joins them, for both programs that run it: the real one
// and the development one. It reads no environment: the caller hands it the settings.
package wire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/config"
	"github.com/rossetv/yandex-mcp/internal/images"
	"github.com/rossetv/yandex-mcp/internal/mcp"
	"github.com/rossetv/yandex-mcp/internal/order"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/site"
	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// Options are what a program adds to the settings.
type Options struct {
	Log *slog.Logger
	// Yandex options come after the ones New sets, so they win: use them to point the client at a made-up Yandex.
	Yandex []yandex.ClientOption
	// Pictures, when set, replaces the transport item pictures are fetched over.
	Pictures http.RoundTripper
}

// App is the wired server. Its fields are shared, so nothing here is built twice.
type App struct {
	Config   config.Config
	Log      *slog.Logger
	Vault    *vault.Vault
	Store    *accounts.Store
	Client   *yandex.Client // the one shared client, on the real clock
	Sessions *accounts.Sessions
	Images   *images.Fetcher
	Deps     *mcp.Deps
	Site     *site.Site // web mode only

	placer   *order.Placer
	follower *order.Follower // nil until Follow
	stop     func()
}

// New opens the key file and builds everything. It fails when the key file is missing or wrong, or
// when the data folder cannot be written.
func New(cfg config.Config, o Options) (*App, error) {
	log := o.Log
	if log == nil {
		log = slog.Default()
	}
	v, err := vault.OpenKeyFile(cfg.KeyFile)
	if err != nil {
		return nil, err
	}
	if err := writable(cfg.DataDir); err != nil {
		return nil, fmt.Errorf("the data folder that YANDEX_MCP_DATA_DIR names cannot be written: %w", err)
	}
	opts := []yandex.ClientOption{yandex.WithLanguage(cfg.Language), yandex.WithAppVersion(cfg.AppVersion)}
	if cfg.Ordering {
		opts = append(opts, yandex.WithOrdering())
	}
	client := yandex.New(cfg.Host, append(opts, o.Yandex...)...)
	store := accounts.New(v, cfg.DataDir, cfg.MaxAccounts)
	bad, err := store.Unreadable()
	if err != nil {
		return nil, fmt.Errorf("the account records could not be listed: %w", accounts.Pathless(err))
	}
	if len(bad) > 0 {
		short := make([]string, len(bad))
		for i, id := range bad {
			short[i] = accounts.ShortID(id)
		}
		log.Error("account records cannot be opened with this key (it is not the one they were made with, or the files are damaged); they are left out of the account cap; an order in them may have gone through, so nobody can turn ordering on until a day after their last save; if the key was changed on purpose, delete the files by hand after that day, not before, otherwise put the right key back and they open again",
			"count", len(bad), "accounts", short)
	}
	sessions := accounts.NewSessions(store, client, accounts.Config{PurgeAfter: cfg.PurgeAfter, Log: log,
		// Only the stdio server's own setting turns local ordering on or off, so a link must not.
		KeepOrdering: cfg.Mode == config.Local})

	a := &App{Config: cfg, Log: log, Vault: v, Store: store, Client: client, Sessions: sessions, Images: images.New(images.Options{Transport: o.Pictures, Headers: client.SetBrowserHeaders})}
	stopping := make(chan struct{})
	a.stop = sync.OnceFunc(func() { close(stopping) })
	a.placer = newOrders(cfg, sessions, store, stopping)
	a.Deps = &mcp.Deps{
		Accounts: toolAccounts{sessions, store},
		Orders:   a.placer,
		Pictures: a.Images,
		IDs:      v,
		Site:     cfg.Site,
		Host:     cfg.Host,
		Ordering: cfg.Ordering,
		Log:      log,

		OrderingHeld: store.OrderingHeld,
	}
	if cfg.Ordering {
		// An order request that was being sent when the last process stopped may have gone out: it is unknown now.
		if err := store.MarkStaleSending(time.Now()); err != nil {
			return nil, fmt.Errorf("the orders being sent at the last stop could not be recorded as unclear: %w", accounts.Pathless(err))
		}
	}
	if cfg.Mode == config.Web {
		check := access.New(cfg.Team, map[access.Part]string{access.Site: cfg.AudienceSite, access.MCP: cfg.AudienceMCP})
		a.Deps.Check = check
		s, err := site.New(site.Config{URL: cfg.Site, Host: cfg.Host, Ordering: cfg.Ordering,
			Cards: func(r accounts.Record) accounts.CardList { return shop.Cards(sessions, r.ID) }}, check, v, store, sessions, log)
		if err != nil {
			return nil, err
		}
		s.HandleActions(sessions, store)
		a.Site = s
	}
	return a, nil
}

// toolAccounts adds to the sessions what the tools ask of the record.
type toolAccounts struct {
	*accounts.Sessions
	store *accounts.Store
}

func (a toolAccounts) Settings(_ context.Context, id string) (accounts.Settings, error) {
	r, err := a.store.Get(id)
	return r.Settings, err
}

func (a toolAccounts) SetLimit(_ context.Context, id string, limit yandex.Money) error {
	if err := accounts.ValidateLimit(limit); err != nil {
		return err
	}
	return a.store.Update(id, func(r *accounts.Record) error {
		r.Settings.Limit = &limit
		return nil
	})
}

func (a toolAccounts) Attempts(_ context.Context, id string) ([]accounts.Attempt, error) {
	r, err := a.store.Get(id)
	return r.Attempts, err
}

// newOrders is the one placer, sharing the process's codes. With ordering off it places nothing, but the orders
// made while it was on are still followed to their end.
func newOrders(cfg config.Config, sessions *accounts.Sessions, store *accounts.Store, stop <-chan struct{}) *order.Placer {
	preparer := &order.Preparer{Accounts: sessions, Quotes: &order.Quotes{TTL: cfg.QuoteTTL}}
	return &order.Placer{Preparer: preparer, Attempts: store, Stop: stop, OrderingOff: !cfg.Ordering}
}

// Follow takes up the orders on record that wait for their payment, and follows every later one. A program that
// serves the tools calls it before it serves any.
func (a *App) Follow() {
	if a.follower != nil {
		return
	}
	follower, err := order.StartFollowing(a.placer, a.Store, a.Config.DataDir)
	a.follower = follower
	if err != nil {
		a.Log.Error("the orders on record could not be listed; they are looked for again shortly", "err", accounts.Pathless(err))
	}
}

// Stop says that the server is stopping: no order is begun after it, and no answer waits for a payment.
func (a *App) Stop() { a.stop() }

// Close stops following orders, and waits for what is under way until ctx ends.
func (a *App) Close(ctx context.Context) error {
	a.Stop()
	if a.follower == nil {
		return nil
	}
	return a.follower.Close(ctx)
}

// writable writes a file where the account records go, the way they are written, and removes it.
func writable(dataDir string) error {
	probe := filepath.Join(dataDir, "accounts", "_writable")
	if err := vault.WriteFileAtomic(probe, nil); err != nil {
		return err
	}
	// Another process starting on the same folder may have removed it first.
	if err := os.Remove(probe); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Web is the whole web server: the site at / and the tools at /mcp. Orders are followed from here on.
func (a *App) Web() (http.Handler, error) {
	if a.Site == nil {
		return nil, errors.New("wire: the site exists only in web mode")
	}
	page, err := a.Site.Handler()
	if err != nil {
		return nil, err
	}
	a.Follow()
	mux := http.NewServeMux()
	limit := mcp.NewLimit(a.Deps)
	mux.Handle("/mcp", limit.Handler(access.MCP, mcp.Handler(a.Deps)))
	mux.Handle("/", limit.Handler(access.Site, page))
	mux.Handle("/static/", page) // files from memory, so they take no seat
	return proofFirst(mux, page), nil
}

// proofFirst hands the site, which asks for the proof before anything else, every address the router would
// answer with a redirect of its own, to anyone and without the security headers.
func proofFirst(router, site http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.EscapedPath()
		clean := path.Clean(p)
		if clean != "/" && strings.HasSuffix(p, "/") {
			clean += "/"
		}
		if p != clean || p == "/static" {
			site.ServeHTTP(w, r)
			return
		}
		router.ServeHTTP(w, r)
	})
}

// Health answers GET /health with counts only.
func (a *App) Health() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		c, err := a.Store.Counts()
		if err != nil {
			a.Log.Error("health: counting accounts failed", "err", accounts.Pathless(err))
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(c)
	})
	return mux
}

// Run keeps the Yandex sessions alive until ctx ends, and returns when it has.
func (a *App) Run(ctx context.Context) { a.Sessions.Run(ctx) }
