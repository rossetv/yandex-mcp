//go:build unported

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
	"path/filepath"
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
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

// Options are what a program adds to the settings.
type Options struct {
	Log *slog.Logger
	// Yandex Eats options come after the ones New sets, so they win: use them to point the hosts at a pretend Yandex Eats.
	Wolt []wolt.Option
	// Stop is closed when the server begins to stop, after which no order is begun.
	Stop <-chan struct{}
	// Pictures, when set, replaces the transport item pictures are fetched over.
	Pictures http.RoundTripper
}

// App is the wired server. Its fields are shared, so nothing here is built twice.
type App struct {
	Config   config.Config
	Log      *slog.Logger
	Vault    *vault.Vault
	Store    *accounts.Store
	Client   *wolt.Client // the one shared client, on the real clock
	Sessions *accounts.Sessions
	Images   *images.Fetcher
	Deps     *mcp.Deps
	Site     *site.Site // web mode only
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
	opts := []wolt.Option{wolt.WithLanguage(cfg.Language), wolt.WithClientVersion(cfg.ClientVersion)}
	if cfg.Ordering {
		opts = append(opts, wolt.WithOrdering())
	}
	client := wolt.New(append(opts, o.Wolt...)...)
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
	sessions := accounts.NewSessions(store, client, accounts.Config{IdleAfter: cfg.IdleAfter, PurgeAfter: cfg.PurgeAfter, Log: log,
		// Only the stdio server's own setting turns local ordering on or off, so a link must not.
		KeepOrdering: cfg.Mode == config.Local})

	a := &App{Config: cfg, Log: log, Vault: v, Store: store, Client: client, Sessions: sessions, Images: images.New(images.Options{Transport: o.Pictures, Headers: client.SetBrowserHeaders})}
	acc := settingsOver{sessions, store}
	a.Deps = &mcp.Deps{
		Accounts: acc,
		Wolt:     client,
		Shop:     shopOver{client},
		Pictures: a.Images,
		IDs:      v,
		Site:     cfg.Site,
		Language: cfg.Language,
		Ordering: cfg.Ordering,
		Log:      log,

		OrderingHeld: store.OrderingHeld,
	}
	if cfg.Ordering {
		// An order request that was being sent when the last process stopped may have gone out: it is unknown now.
		if err := store.MarkStaleSending(time.Now()); err != nil {
			return nil, fmt.Errorf("the orders being sent at the last stop could not be recorded as unclear: %w", accounts.Pathless(err))
		}
		a.Deps.Orders = newOrders(cfg, acc, client, store, o.Stop)
	} else {
		// Without a way to Yandex Eats, all this can do is warn of the orders on record: nothing can be priced or sent.
		a.Deps.Orders = orders{Placer: &order.Placer{Attempts: store, OrderingOff: true}}
	}
	if cfg.Mode == config.Web {
		check := access.New(cfg.Team, map[access.Part]string{access.Site: cfg.AudienceSite, access.MCP: cfg.AudienceMCP})
		a.Deps.Check = check
		s, err := site.New(site.Config{URL: cfg.Site, Ordering: cfg.Ordering, Language: cfg.Language}, check, v, store, choicesOver{sessions}, log)
		if err != nil {
			return nil, err
		}
		s.HandleActions(sessions, store)
		a.Site = s
	}
	return a, nil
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

// Web is the whole web server: the site at / and the tools at /mcp.
func (a *App) Web() (http.Handler, error) {
	if a.Site == nil {
		return nil, errors.New("wire: the site exists only in web mode")
	}
	page, err := a.Site.Handler()
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	limit := mcp.NewLimit(a.Deps)
	mux.Handle("/mcp", limit.Handler(access.MCP, mcp.Handler(a.Deps)))
	mux.Handle("/", limit.Handler(access.Site, page))
	mux.Handle("/static/", page) // files from memory, so they take no seat
	return mux, nil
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

// settingsOver adds the two methods *accounts.Sessions lacks to what mcp.Accounts asks.
type settingsOver struct {
	*accounts.Sessions
	store *accounts.Store
}

func (s settingsOver) Settings(_ context.Context, id string) (accounts.Settings, error) {
	r, err := s.store.Get(id)
	return r.Settings, err
}

func (s settingsOver) SetLimit(_ context.Context, id string, limit wolt.Money) error {
	if err := accounts.ValidateLimit(limit); err != nil {
		return err
	}
	return s.store.Update(id, func(r *accounts.Record) error {
		r.Settings.Limit = &limit
		return nil
	})
}

// orders is mcp.Orders: one preparer and one placer sharing the process's quotes.
type orders struct {
	*order.Preparer
	*order.Placer
}

func newOrders(cfg config.Config, acc settingsOver, c *wolt.Client, store *accounts.Store, stop <-chan struct{}) orders {
	quotes := &order.Quotes{TTL: cfg.QuoteTTL}
	prep := &order.Preparer{Accounts: acc, Wolt: c, Shop: shopOver{c}, Quotes: quotes}
	return orders{prep, &order.Placer{Preparer: prep, Wolt: c, Attempts: store, Lang: cfg.Language, Stop: stop}}
}

// shopOver is mcp.Shop over the shared client.
type shopOver struct{ c *wolt.Client }

func (s shopOver) Update(ctx context.Context, tok, account string, v shop.Venue, req []shop.Line) (wolt.Basket, []shop.Outcome, error) {
	return shop.Update(ctx, s.c, tok, account, v, req)
}

func (s shopOver) Quote(ctx context.Context, tok string, b wolt.Basket, addr wolt.Address) (shop.Bill, error) {
	return shop.Quote(ctx, s.c, tok, b, addr)
}

// choicesOver is the page's view of the sessions' address and card lists.
type choicesOver struct{ s *accounts.Sessions }

func (c choicesOver) Addresses(ctx context.Context, id string) ([]wolt.Address, error) {
	ch, err := c.s.Addresses(ctx, id)
	return ch.Addresses, err
}

func (c choicesOver) Cards(ctx context.Context, id string) ([]wolt.Card, error) {
	ch, err := c.s.Cards(ctx, id)
	if err != nil {
		return nil, err
	}
	if ch.NeedsBasket {
		return nil, site.ErrNoBasket
	}
	return ch.Cards, nil
}
