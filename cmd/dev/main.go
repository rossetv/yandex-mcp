// Command dev runs the whole web app on this machine with nothing real behind it: a pretend Cloudflare
// Access signs a made-up person in, and a made-up Yandex answers with made-up stores. Run it with
// "go run ./cmd/dev" and open the address it prints. It listens on the loopback address only.
//
// The site's state is set on the page at /dev/state, or by posting to /dev/state with to=unlinked, linked,
// waiting or expired. Ordering is the -ordering flag, and an order waiting for the bank shows only with it.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/config"
	"github.com/rossetv/yandex-mcp/internal/devaccess"
	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/wire"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

const (
	team   = "dev.cloudflareaccess.com"
	person = "sam@example.com"
	// A name that can never resolve, so that nothing here could reach a real site.
	host  = "eda.yandex.invalid"
	store = "green_crate"
)

type options struct {
	site      string // the address the browser uses
	yandexURL string // where the made-up Yandex listens
	dataDir   string
	keyFile   string
	ordering  bool
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8080", "loopback address to serve on")
	dataDir := flag.String("data", "", "folder for the accounts (default: a temporary one)")
	keyFile := flag.String("key", "", "key file (default: a new one in the data folder)")
	ordering := flag.Bool("ordering", false, "make the ordering tools available")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, *listen, *dataDir, *keyFile, *ordering); err != nil {
		fmt.Fprintln(os.Stderr, "dev:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, listen, dataDir, keyFile string, ordering bool) error {
	name, _, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	if !loopback(name) {
		return fmt.Errorf("%q is not a loopback address: the pretend sign-in must never be reachable from outside", listen)
	}
	if dataDir == "" {
		if dataDir, err = os.MkdirTemp("", "yandex-mcp-dev-"); err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(dataDir) }()
	}
	if keyFile == "" {
		keyFile = filepath.Join(dataDir, "key")
	}
	if _, err := os.Stat(keyFile); os.IsNotExist(err) {
		if err := vault.GenerateKeyFile(keyFile); err != nil {
			return err
		}
	}
	fake, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer func() { _ = fake.Close() }()
	go func() { _ = http.Serve(fake, devyandex.New()) }()

	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	site := "http://" + ln.Addr().String()
	handler, err := build(options{site: site, yandexURL: "http://" + fake.Addr().String(), dataDir: dataDir, keyFile: keyFile, ordering: ordering})
	if err != nil {
		_ = ln.Close()
		return err
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	fmt.Printf("site and /mcp: %s  (signed in as %s)\nstates: %s/dev/state\n", site, person, site)
	if err := srv.Serve(ln); err != http.ErrServerClosed {
		return err
	}
	return nil
}

func loopback(name string) bool {
	ip := net.ParseIP(name)
	return ip != nil && ip.IsLoopback()
}

// toFake sends every picture request to the made-up Yandex, whatever host it names.
type toFake struct {
	fake *url.URL
	next http.RoundTripper
}

func (t toFake) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host, r.Host = t.fake.Scheme, t.fake.Host, ""
	return t.next.RoundTrip(r)
}

// build wires the app to the made-up Yandex and Access, links the person, and adds the state control.
func build(o options) (http.Handler, error) {
	fake, err := url.Parse(o.yandexURL)
	if err != nil || fake.Scheme != "http" || !loopback(fake.Hostname()) {
		return nil, fmt.Errorf("%q is not on the loopback address: the development program calls nobody outside", o.yandexURL)
	}
	pretend, err := devaccess.New(team, map[access.Part]string{access.Site: strings.Repeat("a", 64), access.MCP: strings.Repeat("c", 64)})
	if err != nil {
		return nil, err
	}
	// The checker fetches the team's keys through the default transport, which now answers for the team alone.
	http.DefaultTransport = pretend

	cfg := config.Config{
		Mode: config.Web, Site: o.site, Team: team,
		AudienceSite: strings.Repeat("a", 64), AudienceMCP: strings.Repeat("c", 64),
		Host: host, Language: "en", MaxAccounts: 5, PurgeAfter: 90 * 24 * time.Hour,
		DataDir: o.dataDir, KeyFile: o.keyFile, Ordering: o.ordering,
		QuoteTTL: 5 * time.Minute,
	}
	app, err := wire.New(cfg, wire.Options{Log: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
		Yandex: []yandex.ClientOption{yandex.WithBaseURL(o.yandexURL)}, Pictures: toFake{fake, &http.Transport{}}})
	if err != nil {
		return nil, err
	}
	web, err := app.Web()
	if err != nil {
		return nil, err
	}
	id := app.Vault.AccountID(person)
	setState := func(ctx context.Context, to string) error { return setState(ctx, app, id, to) }
	if err := setState(context.Background(), "linked"); err != nil {
		return nil, err
	}
	// The page offers cards only once there is a basket to open a checkout of.
	if o.ordering {
		if err := fillBasket(context.Background(), app, id); err != nil {
			return nil, err
		}
	}

	mux := http.NewServeMux()
	// A change is a POST that a page on another site cannot send.
	mux.HandleFunc("GET /dev/state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, `<!doctype html><title>dev state</title><form method="post" action="/dev/state">`+
			`<button name="to" value="unlinked">unlinked</button> <button name="to" value="linked">linked</button> `+
			`<button name="to" value="waiting">waiting for the bank</button> <button name="to" value="expired">expired</button></form>`)
	})
	mux.Handle("POST /dev/state", http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := setState(r.Context(), r.PostFormValue("to")); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})))
	mux.Handle("/", pretend.Front(web, person))
	return mux, nil
}

// setState puts the made-up person's account in one of the states the page shows.
func setState(ctx context.Context, app *wire.App, id, to string) error {
	if to != "unlinked" && to != "linked" && to != "waiting" && to != "expired" {
		return fmt.Errorf("the state must be unlinked, linked, waiting or expired")
	}
	if err := app.Store.Create(id, time.Now()); err != nil {
		return err
	}
	if err := app.Store.Update(id, func(r *accounts.Record) error { r.Attempts = nil; return nil }); err != nil {
		return err
	}
	switch to {
	case "unlinked":
		return app.Sessions.Unlink(id)
	case "expired":
		return app.Store.Update(id, func(r *accounts.Record) error { r.State = accounts.Expired; return nil })
	}
	if err := app.Sessions.LinkWithCookie(ctx, id, devyandex.SessionA, "", nil); err != nil {
		return err
	}
	if err := app.Sessions.ChooseAddress(ctx, id, "101"); err != nil {
		return err
	}
	if to == "linked" {
		return nil
	}
	total := yandex.Money{Amount: 450000, Currency: "KZT"}
	now := time.Now()
	if err := app.Store.Update(id, func(r *accounts.Record) error {
		r.Settings.Ordering, r.Settings.Limit = true, &yandex.Money{Amount: 1000000, Currency: "KZT"}
		return accounts.BeginAttempt(r, accounts.Attempt{Key: "dev", Store: store, StoreName: "Green Crate Market",
			Total: total, CardLabel: "Card •• 0001", StartedAt: now, Login: r.LoginKey})
	}); err != nil {
		return err
	}
	_, err := app.Store.ChangeAttempt(id, "dev", accounts.AttemptSending, "", func(a *accounts.Attempt) {
		a.State, a.OrderNr, a.Deadline = accounts.AttemptWaiting, "261223-00000099", now.Add(15*time.Minute)
	})
	return err
}

// fillBasket puts one product in the made-up person's basket.
func fillBasket(ctx context.Context, app *wire.App, id string) error {
	addr, err := shop.DeliveryAddress(ctx, app.Sessions, id)
	if err != nil {
		return err
	}
	return app.Sessions.WithSession(ctx, id, func(ctx context.Context, token string) error {
		_, _, err := app.Client.AddLine(ctx, token, yandex.Point{Lat: addr.Lat, Lon: addr.Lon}, store, yandex.KindShop,
			"00000000-0000-4000-8000-000000005001", 1, nil)
		return err
	})
}
