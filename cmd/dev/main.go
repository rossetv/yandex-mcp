//go:build unported

// Command dev runs the whole web app on this machine with nothing real behind it: a pretend Cloudflare
// Access signs a made-up person in, and a pretend Yandex Eats answers with made-up stores. Run it with
// "go run ./cmd/dev" and open the address it prints. It listens on the loopback address only.
//
// The site's state is set on the page at /dev/state, or by posting to /dev/state with to=not-linked, linked or
// expired. Ordering is the -ordering flag.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/config"
	"github.com/rossetv/yandex-mcp/internal/devaccess"
	"github.com/rossetv/yandex-mcp/internal/devwolt"
	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/wire"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

const (
	team   = "dev.cloudflareaccess.com"
	person = "sam@example.com"
)

type options struct {
	site     string // the address the browser uses
	woltURL  string // where the pretend Yandex Eats listens
	dataDir  string
	keyFile  string
	ordering bool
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
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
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
	wolts, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer func() { _ = wolts.Close() }()
	go func() { _ = http.Serve(wolts, devwolt.New(devwolt.Options{})) }()

	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	site := "http://" + ln.Addr().String()
	handler, err := build(options{site: site, woltURL: "http://" + wolts.Addr().String(), dataDir: dataDir, keyFile: keyFile, ordering: ordering})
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

// build wires the app to the pretend Yandex Eats and Access, links the person, and adds the state control.
func build(o options) (http.Handler, error) {
	pretend, err := devaccess.New(team, map[access.Part]string{access.Site: strings.Repeat("a", 64), access.MCP: strings.Repeat("c", 64)})
	if err != nil {
		return nil, err
	}
	// The checker fetches the team's keys through the default transport, which now answers for the team alone.
	http.DefaultTransport = pretend

	cfg := config.Config{
		Mode: config.Web, Site: o.site, Team: team,
		AudienceSite: strings.Repeat("a", 64), AudienceMCP: strings.Repeat("c", 64),
		Language: "en", MaxAccounts: 5, IdleAfter: 30 * 24 * time.Hour, PurgeAfter: 90 * 24 * time.Hour,
		DataDir: o.dataDir, KeyFile: o.keyFile, Ordering: o.ordering,
		QuoteTTL: 5 * time.Minute,
	}
	var hosts []wolt.Option
	for _, h := range []wolt.Host{wolt.HostRestaurant, wolt.HostConsumer, wolt.HostAuth, wolt.HostPayment} {
		hosts = append(hosts, wolt.WithBaseURL(h, o.woltURL))
	}
	app, err := wire.New(cfg, wire.Options{Log: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})), Wolt: hosts})
	if err != nil {
		return nil, err
	}
	web, err := app.Web()
	if err != nil {
		return nil, err
	}
	id := app.Vault.AccountID(person)
	setState := func(ctx context.Context, to string) error {
		if err := app.Store.Create(id, time.Now()); err != nil {
			return err
		}
		switch to {
		case "not-linked":
			return app.Store.Unlink(id)
		case "linked":
			return app.Sessions.LinkWithCookie(ctx, id, devwolt.DevRefreshToken, nil)
		case "expired":
			return app.Store.Update(id, func(r *accounts.Record) error { r.State = accounts.Expired; return nil })
		}
		return fmt.Errorf("the state must be not-linked, linked or expired")
	}
	if err := setState(context.Background(), "linked"); err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	// A change is a POST that a page on another site cannot send.
	mux.HandleFunc("GET /dev/state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, `<!doctype html><title>dev state</title><form method="post" action="/dev/state">`+
			`<button name="to" value="not-linked">not linked</button> <button name="to" value="linked">linked</button> `+
			`<button name="to" value="expired">expired</button></form>`)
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
