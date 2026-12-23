// Command yandex-mcp lets Claude shop on Yandex Eats with a person's own Yandex account.
//
//	yandex-mcp                          serves the site and /mcp for several people behind Cloudflare Access
//	yandex-mcp health                   asks the running server whether it is well, and exits 0 or 1
//	yandex-mcp stdio                    serves one local account over standard input and output
//	yandex-mcp link                     links the local account: asks for the two sign-in cookies, unshown, or reads them
//	yandex-mcp set address [id]         chooses the local account's delivery address, or lists the choices
//	yandex-mcp set card [id]            chooses the local account's card, or lists the choices
//	yandex-mcp set limit <amount> <cur> sets the local account's spending limit per order
//
// Every setting is in the environment, as YANDEX_MCP_*.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	stdlog "log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/config"
	"github.com/rossetv/yandex-mcp/internal/mcp"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/site"
	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/wire"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// Both count from the stop, and docker stop kills after 10 seconds: requests under way get requestWait
// to be answered and recorded, and the sweep of idle accounts has until drainWait to finish.
// Variables so that a test need not wait that long.
var (
	requestWait = 8 * time.Second
	drainWait   = 9500 * time.Millisecond
)

// softMemoryLimit makes the collector work harder before the heap grows past it.
const softMemoryLimit = 64 << 20

// maxInput bounds what link reads: the two pasted cookies are far smaller.
const maxInput = 16 << 10

// yandexOptions is empty in the program; tests put a made-up Yandex in its place.
var yandexOptions []yandex.ClientOption

const usage = "yandex-mcp takes no arguments, or one of: health, stdio, link, set address|card [id], set limit <amount> <currency>"

func main() {
	// The container shares a small machine: keep the heap soft-capped unless the operator chose a limit.
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(softMemoryLimit)
	}
	ctx, stop := untilSignalled()
	defer stop()
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	setDefaultLog(log)
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, log); err != nil {
		if !errors.Is(err, errSaid) {
			log.Error("yandex-mcp stopped", "err", err)
		}
		stop()
		os.Exit(1)
	}
}

// setDefaultLog makes log the one that packages log through (the order code), so that they write the same JSON
// lines, and the standard library too, less what it would copy from a server's bytes.
func setDefaultLog(log *slog.Logger) {
	slog.SetDefault(log)
	stdlog.SetOutput(standardLog{stdlog.Writer()})
}

type standardLog struct{ to io.Writer }

// net/http logs the first bytes a server sends unasked on an idle connection.
func (w standardLog) Write(line []byte) (int, error) {
	out := line
	if bytes.Contains(line, []byte("Unsolicited response received on idle HTTP channel")) {
		out = []byte("a server sent something unasked on an idle connection\n")
	}
	if _, err := w.to.Write(out); err != nil {
		return 0, err
	}
	return len(line), nil
}

type secondSignalKey struct{}

// untilSignalled gives a context that ends at the first SIGINT or SIGTERM. It carries another, which
// ends at the second.
func untilSignalled() (ctx context.Context, stop func()) {
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	second, atSecond := context.WithCancel(context.Background())
	ctx, atFirst := context.WithCancel(context.WithValue(context.Background(), secondSignalKey{}, second))
	go func() {
		<-signals
		atFirst()
		<-signals
		atSecond()
	}()
	return ctx, func() { signal.Stop(signals); atFirst() }
}

// onSecondSignal calls f when someone who asked for a stop asks again, and so will not wait for it.
func onSecondSignal(ctx context.Context, f func()) {
	if second, ok := ctx.Value(secondSignalKey{}).(context.Context); ok {
		context.AfterFunc(second, f)
	}
}

// stopWithin gives a context for the end of a stop: it ends after limit, or at a second signal.
func stopWithin(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	ending, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
	onSecondSignal(ctx, cancel)
	return ending, cancel
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer, log *slog.Logger) error {
	if len(args) == 0 || args[0] == "serve" && len(args) == 1 {
		return start(ctx, log)
	}
	switch {
	case args[0] == "health" && len(args) == 1:
		return health(ctx, healthURL(os.Getenv("YANDEX_MCP_HEALTH_LISTEN")))
	case args[0] == "stdio" && len(args) == 1:
		return stopped(ctx, local(ctx, log, func(app *wire.App) error { return stdio(ctx, app) }))
	case args[0] == "link" && len(args) == 1:
		return stopped(ctx, link(ctx, in, out, log))
	case args[0] == "set" && len(args) >= 2:
		return local(ctx, log, func(app *wire.App) error {
			return setStopped(ctx, linkRemedy(set(ctx, app, args[1:], out)), args[1:], out)
		})
	}
	return errors.New(usage)
}

// stopped makes the end that Ctrl-C or SIGTERM asked for a clean one.
func stopped(ctx context.Context, err error) error {
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// linkRemedy says what to do about a sign-in that is missing or has ended.
func linkRemedy(err error) error {
	switch {
	case errors.Is(err, accounts.ErrExpired):
		return fmt.Errorf("%w: run yandex-mcp link again", err)
	case errors.Is(err, accounts.ErrNotLinked):
		return fmt.Errorf("%w: run yandex-mcp link", err)
	}
	return err
}

// errSaid ends the program as failed with nothing more to log: the person has been told.
var errSaid = errors.New("stopped")

// setStopped tells a person what became of a set command that was stopped, or met an order awaiting payment.
func setStopped(ctx context.Context, err error, args []string, out io.Writer) error {
	switch {
	// Said here and not returned: main logs what is returned, and this holds the order's number.
	case errors.Is(err, shop.ErrOrderAwaits):
		_, _ = fmt.Fprintln(out, "Your cards are not listed while an order waits for its payment, as listing them could cancel it. "+
			"Pay or cancel it in the Yandex Eats app, then run this again.")
		return errSaid
	case ctx.Err() == nil:
	case errors.Is(err, context.Canceled):
		// Only asking Yandex Eats can be cancelled, and that comes before anything is saved.
		_, _ = fmt.Fprintln(out, "Stopped. Nothing was changed.")
		return errSaid
	case err == nil && len(args) > 1:
		_, _ = fmt.Fprintln(out, "Stopped, but the change was made.")
	}
	return err
}

func start(ctx context.Context, log *slog.Logger) error {
	cfg, err := config.Load(config.Web)
	if err != nil {
		return fmt.Errorf("the settings are not all right:\n%w", err)
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	app, err := wire.New(cfg, wire.Options{Log: log, Yandex: yandexOptions})
	if err != nil {
		if _, statErr := os.Stat(cfg.KeyFile); errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("%w: YANDEX_MCP_KEY_FILE names that file; %s", err, vault.KeyRemedy)
		}
		return err
	}
	siteLn, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("YANDEX_MCP_LISTEN cannot be used: %w", err)
	}
	healthLn, err := net.Listen("tcp", cfg.HealthListen)
	if err != nil {
		return errors.Join(fmt.Errorf("YANDEX_MCP_HEALTH_LISTEN cannot be used: %w", err), siteLn.Close())
	}
	return serve(ctx, stop, app, siteLn, healthLn)
}

// newServers is the server of the site and /mcp, and the one of the health check.
func newServers(site, health http.Handler) (web, well *http.Server) {
	// Answers are whole bodies, never streams. WriteTimeout is for what is refused or served from memory: a request
	// that is let in gets a longer time from mcp.Limit, since sending an order may take a minute after its pricing.
	web = &http.Server{Handler: site, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 60 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 16 << 10}
	well = &http.Server{Handler: health, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second,
		IdleTimeout: 10 * time.Second, MaxHeaderBytes: 4 << 10}
	return web, well
}

// serve runs the web server on these listeners until ctx is done or one of them fails, and closes them.
// It calls stop, which ends ctx, as soon as it begins to stop.
func serve(ctx context.Context, stop context.CancelFunc, app *wire.App, siteLn, healthLn net.Listener) error {
	handler, err := app.Web()
	if err != nil {
		return errors.Join(err, siteLn.Close(), healthLn.Close())
	}
	var underWay atomic.Int64
	counted := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		underWay.Add(1)
		defer underWay.Add(-1)
		handler.ServeHTTP(w, r)
	})
	web, well := newServers(counted, app.Health())

	kept := make(chan struct{})
	go func() { app.Run(ctx); close(kept) }()
	served := make(chan error, 2)
	go func() { served <- web.Serve(siteLn) }()
	go func() { served <- well.Serve(healthLn) }()
	app.Log.Info("serving", "site", app.Config.Site)

	select {
	case <-ctx.Done():
		err = nil
	case err = <-served:
		err = fmt.Errorf("a server stopped: %w", err)
	}
	stop()
	app.Stop()
	closing, done := stopWithin(ctx, requestWait)
	defer done()
	draining, over := stopWithin(ctx, drainWait)
	defer over()
	if web.Shutdown(closing) != nil {
		if n := underWay.Load(); n > 0 {
			app.Log.Warn("stopping with calls still under way", "calls", n)
		}
		_ = web.Close()
	}
	if well.Shutdown(closing) != nil {
		_ = well.Close()
	}
	closeOrders(draining, app)
	select {
	case <-kept:
	case <-draining.Done():
	}
	app.Log.Info("stopped")
	return err
}

// closeOrders stops following orders, within what time the stop has left.
func closeOrders(ctx context.Context, app *wire.App) {
	if app.Close(ctx) != nil {
		app.Log.Warn("stopping with an order still being followed")
	}
}

// health asks the running server, for the image's health check, which has no shell to do it with.
func health(ctx context.Context, address string) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the server answered %d", resp.StatusCode)
	}
	return nil
}

// healthURL is where the health listener is, as the server's own setting names it.
func healthURL(listen string) string {
	if listen == "" {
		listen = "127.0.0.1:8081"
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "http://" + listen + "/health"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/health"
}

// local wires the one-account mode and runs fn. The key file must already exist.
// A saved account that will not open is refused, and nothing is written.
func local(ctx context.Context, log *slog.Logger, fn func(*wire.App) error) error {
	cfg, err := config.Load(config.Local)
	if err != nil {
		return fmt.Errorf("the settings are not all right:\n%w", err)
	}
	if err := keyLost(cfg); err != nil {
		return err
	}
	app, err := wire.New(cfg, wire.Options{Log: log, Yandex: yandexOptions})
	if err != nil {
		if _, statErr := os.Stat(cfg.KeyFile); errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("%w: run yandex-mcp link first", err)
		}
		return err
	}
	// Create would set an unreadable record aside and start an empty one, losing the orders it remembers.
	if err := canOpen(cfg, app.Store); err != nil {
		return err
	}
	if err := app.Store.Create(accounts.LocalID, time.Now()); err != nil {
		return err
	}
	return fn(app)
}

// canOpen refuses a saved account that cannot be read. None yet is fine.
func canOpen(cfg config.Config, store *accounts.Store) error {
	_, err := store.Get(accounts.LocalID)
	switch {
	case errors.Is(err, accounts.ErrUnreadable):
		return cannotOpen(cfg, "the key file does not match the saved account, or the account file is damaged: put the right key back")
	case errors.Is(err, accounts.ErrNotFound):
		return nil
	}
	return err
}

// recordFile is where the store keeps the local account.
func recordFile(cfg config.Config) string {
	return filepath.Join(cfg.DataDir, "accounts", accounts.LocalID+".json")
}

// cannotOpen says why the saved account is unusable and what starting again costs.
func cannotOpen(cfg config.Config, why string) error {
	return fmt.Errorf("%s. Moving %s away starts again, but also forgets any order whose outcome is unclear, "+
		"so you could pay twice: check the Yandex Eats app first", why, recordFile(cfg))
}

// keyLost refuses a missing key file while an account saved with it is still there.
func keyLost(cfg config.Config) error {
	if _, err := os.Stat(cfg.KeyFile); !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	switch _, err := os.Stat(recordFile(cfg)); {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	}
	return cannotOpen(cfg, "the key file "+cfg.KeyFile+" is missing and there is a saved account: put the key file back")
}

// stdio serves the tools. Local mode has no site, so the server's own setting is the person's opt-in,
// and only the server writes it: another command's environment must not change it under a running one.
func stdio(ctx context.Context, app *wire.App) error {
	if err := app.Store.Update(accounts.LocalID, func(r *accounts.Record) error {
		r.Settings.Ordering = app.Config.Ordering
		return nil
	}); err != nil {
		var held *accounts.HeldError
		if errors.As(err, &held) {
			return fmt.Errorf("the server did not start, because YANDEX_MCP_ORDERING is on and %w. "+
				"To use baskets now, start it with YANDEX_MCP_ORDERING off", err)
		}
		return err
	}
	app.Follow()
	served := make(chan error, 1)
	go func() { served <- mcp.RunStdio(ctx, app.Deps) }()
	select {
	case err := <-served:
		closing, done := stopWithin(ctx, drainWait)
		defer done()
		closeOrders(closing, app)
		return err
	case <-ctx.Done():
	}
	app.Stop()
	draining, over := stopWithin(ctx, drainWait)
	defer over()
	defer closeOrders(draining, app)
	// A stop waits for the calls under way, but not so long that a client kills the process before the drain.
	// A call left behind is cut off when the process ends, so an order being sent stays recorded as such.
	waiting, done := stopWithin(ctx, requestWait)
	defer done()
	select {
	case err := <-served:
		return err
	case <-waiting.Done():
		app.Log.Warn("stopping with calls still under way")
		return ctx.Err()
	}
}

// link takes the two cookie values from in, never from the arguments, which others can see.
func link(ctx context.Context, in io.Reader, out io.Writer, log *slog.Logger) error {
	cfg, err := config.Load(config.Local)
	if err != nil {
		return fmt.Errorf("the settings are not all right:\n%w", err)
	}
	if err := keyLost(cfg); err != nil {
		return err
	}
	if _, err := os.Stat(cfg.KeyFile); errors.Is(err, os.ErrNotExist) {
		if err := vault.GenerateKeyFile(cfg.KeyFile); err != nil {
			return err
		}
	}
	// Find a bad key or data folder before asking for the cookies, not after.
	early := cfg
	early.Ordering = false // nothing about orders is touched before the paste
	checked, err := wire.New(early, wire.Options{Log: log})
	if err != nil {
		return err
	}
	if err := canOpen(cfg, checked.Store); err != nil {
		return err
	}
	unlinked := func() { _, _ = fmt.Fprintln(out, "Stopped. No account was linked.") }
	session, second, err := cookieValues(ctx, in, out, cfg.Host)
	if ctx.Err() != nil {
		unlinked()
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	return local(ctx, log, func(app *wire.App) error {
		if _, err := fmt.Fprintln(out, "Waiting for Yandex Eats..."); err != nil {
			return err
		}
		if err := app.Sessions.LinkWithCookie(ctx, accounts.LocalID, session, second, nil); err != nil {
			// The link is saved in one last step, so a stopped one has saved nothing.
			if ctx.Err() != nil {
				unlinked()
				return ctx.Err()
			}
			if errors.Is(err, yandex.ErrForbidden) {
				return errors.New("link: Yandex Eats is refusing this server for now, so the values could not be checked, " +
					"and nothing was linked. Try again later")
			}
			return err
		}
		_, err = fmt.Fprintln(out, "linked")
		return err
	})
}

// cookieValues asks for the two values and reads them: a line each at a terminal, which is kept from
// showing them, and otherwise all that in holds. sessionid2 may be left out.
func cookieValues(ctx context.Context, in io.Reader, out io.Writer, host string) (session, second string, err error) {
	// Before the prompt, so that nothing can be pasted while the terminal still shows it.
	restore, err := hideTyping(in)
	if err != nil {
		return "", "", err
	}
	how := "Paste the value of Session_id, press Enter, paste the value of sessionid2, press Enter and then Ctrl-D."
	if restore != nil {
		defer func() { err = errors.Join(err, restore()) }()
		how = "What you paste is not shown.\nPaste the value of Session_id and press Enter."
	}
	if _, err := fmt.Fprintf(out, "Sign in to https://%s in a browser and copy the values of its two cookies, Session_id and sessionid2. "+
		"They open your account: paste them nowhere else.\n%s\n", host, how); err != nil {
		return "", "", err
	}
	if restore != nil {
		return typedValues(ctx, in, out)
	}
	text, err := untilDone(ctx, func() ([]byte, error) { return io.ReadAll(io.LimitReader(in, maxInput)) })
	if err != nil {
		return "", "", err
	}
	values := strings.Fields(string(text))
	if len(values) == 0 || len(values) > 2 {
		return "", "", errors.New("paste the value of Session_id and then of sessionid2, a line each, on standard input")
	}
	values = append(values, "")
	return values[0], values[1], nil
}

func typedValues(ctx context.Context, in io.Reader, out io.Writer) (session, second string, err error) {
	typed := &lines{in: in}
	// An empty line is an Enter pressed early, or a blank line above the value: what follows is still the value.
	for {
		session, err = untilDone(ctx, typed.next)
		if err != nil {
			return "", "", err
		}
		if session != "" {
			break
		}
		if _, err := fmt.Fprintln(out, "Nothing was pasted. Paste the value of Session_id and press Enter, or press Ctrl-C to stop."); err != nil {
			return "", "", err
		}
	}
	if _, err := fmt.Fprintln(out, "Session_id was read.\nPaste the value of sessionid2 and press Enter, or only Enter if there is none."); err != nil {
		return "", "", err
	}
	second, err = untilDone(ctx, typed.next)
	if err != nil {
		return "", "", err
	}
	said := "sessionid2 was read."
	if second == "" {
		said = "No sessionid2 was given."
	}
	_, err = fmt.Fprintln(out, said)
	return session, second, err
}

// untilDone gives what read gives, or gives up when ctx is done: a read under way cannot be interrupted.
func untilDone[T any](ctx context.Context, read func() (T, error)) (T, error) {
	var got T
	var err error
	done := make(chan struct{})
	go func() {
		got, err = read()
		close(done)
	}()
	select {
	case <-done:
		return got, err
	case <-ctx.Done():
		var none T
		return none, ctx.Err()
	}
}

// set changes the local account's choices; with no id, address and card list what can be chosen.
func set(ctx context.Context, app *wire.App, args []string, out io.Writer) error {
	s := app.Sessions
	switch {
	case args[0] == "address" && len(args) == 1:
		ch, err := s.Addresses(ctx, accounts.LocalID)
		if err != nil {
			return err
		}
		for _, a := range ch.Addresses {
			mark := " "
			if a.ID == ch.ChosenID {
				mark = "*"
			}
			_, _ = fmt.Fprintf(out, "%s %s  %s\n", mark, a.ID, a.Title)
		}
		return nil
	case args[0] == "address" && len(args) == 2:
		return s.ChooseAddress(ctx, accounts.LocalID, args[1])
	case args[0] == "card" && len(args) == 1:
		ch, err := s.Cards(ctx, accounts.LocalID, shop.Cards(s, accounts.LocalID))
		if err != nil {
			return err
		}
		if ch.NeedsBasket {
			return errors.New("add something to a basket first: Yandex Eats lists cards only for a store")
		}
		for _, c := range ch.Cards {
			mark := " "
			if c.ID == ch.ChosenID {
				mark = "*"
			}
			_, _ = fmt.Fprintf(out, "%s %s  %s\n", mark, c.ID, c.Label)
		}
		return nil
	case args[0] == "card" && len(args) == 2:
		return s.ChooseCard(ctx, accounts.LocalID, args[1], shop.Cards(s, accounts.LocalID))
	case args[0] == "limit" && len(args) == 3:
		cur := strings.ToUpper(args[2])
		amount, ok := site.ParseAmount(args[1], cur)
		if !ok {
			return errors.New("the limit is an amount such as 2500 and a currency such as KZT")
		}
		m := yandex.Money{Amount: amount, Currency: cur}
		if err := accounts.ValidateLimit(m); err != nil {
			return err
		}
		return app.Store.Update(accounts.LocalID, func(r *accounts.Record) error {
			r.Settings.Limit = &m
			return nil
		})
	}
	return errors.New(usage)
}
