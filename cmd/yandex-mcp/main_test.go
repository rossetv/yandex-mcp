package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/config"
	"github.com/rossetv/yandex-mcp/internal/devaccess"
	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/wire"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// localEnv points the local mode at a fresh folder and a made-up Yandex.
func localEnv(t *testing.T) string {
	t.Helper()
	dir, _ := localYandex(t)
	return dir
}

// madeUp is the made-up Yandex, which can be made slow to answer and says when it has been asked.
type madeUp struct {
	*devyandex.Server
	delay atomic.Int64
	asked chan struct{} // gets one value for a call that arrives while it is slow
}

func (m *madeUp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if d := time.Duration(m.delay.Load()); d > 0 {
		select {
		case m.asked <- struct{}{}:
		default:
		}
		time.Sleep(d)
	}
	m.Server.ServeHTTP(w, r)
}

// slow makes every later call take d.
func (m *madeUp) slow(d time.Duration) { m.delay.Store(int64(d)) }

// waitForACall waits until the made-up Yandex, made slow, has been asked.
func (m *madeUp) waitForACall(t *testing.T) {
	t.Helper()
	select {
	case <-m.asked:
	case <-time.After(5 * time.Second):
		t.Error("Yandex was not asked")
	}
}

// localYandex is localEnv that also gives the made-up Yandex.
func localYandex(t *testing.T) (string, *madeUp) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("YANDEX_MCP_DATA_DIR", dir)
	t.Setenv("YANDEX_MCP_KEY_FILE", filepath.Join(t.TempDir(), "key")) // beside the data, never inside it
	pretend := &madeUp{Server: devyandex.New(), asked: make(chan struct{}, 1)}
	fake := httptest.NewServer(pretend)
	t.Cleanup(fake.Close)
	yandexOptions = []yandex.ClientOption{yandex.WithBaseURL(fake.URL), yandex.WithPace(1000, 1000)}
	t.Cleanup(func() { yandexOptions = nil })
	return dir, pretend
}

// cookies is what a person pastes: the two values, a line each.
const cookies = devyandex.SessionA + "\nsecond-value\n"

func TestLinkReadsStandardInputAndMakesTheKeyFile(t *testing.T) {
	localEnv(t)
	var out bytes.Buffer
	in := strings.NewReader(cookies)
	if err := run(t.Context(), []string{"link"}, in, &out, quiet); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "linked") {
		t.Fatalf("got %q", out.String())
	}
	st, err := os.Stat(os.Getenv("YANDEX_MCP_KEY_FILE"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v %v", st, err)
	}
	var lim bytes.Buffer
	if err := run(t.Context(), []string{"set", "limit", "2500", "kzt"}, nil, &lim, quiet); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"set", "address", "102"}, nil, io.Discard, quiet); err != nil {
		t.Fatal(err)
	}
	var addrs bytes.Buffer
	if err := run(t.Context(), []string{"set", "address"}, nil, &addrs, quiet); err != nil || !strings.Contains(addrs.String(), "* 102") {
		t.Fatalf("addresses: %q %v", addrs.String(), err)
	}
}

func TestLinkSaysWhatToPasteBeforeItReads(t *testing.T) {
	localEnv(t)
	var out bytes.Buffer
	_ = run(t.Context(), []string{"link"}, strings.NewReader(" \n"), &out, quiet)
	for _, want := range []string{"https://eda.yandex.kz", "Session_id", "sessionid2", "paste them nowhere else"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("%q does not say %q", out.String(), want)
		}
	}
}
func TestLinkTakesNothingFromTheArguments(t *testing.T) {
	localEnv(t)
	err := run(t.Context(), []string{"link", devyandex.SessionA}, strings.NewReader(""), io.Discard, quiet)
	if err == nil {
		t.Fatal("a cookie in the arguments must be refused")
	}
}

func TestLinkWithEmptyInputFailsBeforeAnythingIsCalled(t *testing.T) {
	localEnv(t)
	if err := run(t.Context(), []string{"link"}, strings.NewReader(" \n"), io.Discard, quiet); err == nil {
		t.Fatal("expected an error")
	}
}

func TestStdioRefusesWithoutAKeyFile(t *testing.T) {
	localEnv(t)
	if err := run(t.Context(), []string{"stdio"}, nil, io.Discard, quiet); err == nil || !strings.Contains(err.Error(), "link") {
		t.Fatalf("got %v", err)
	}
}

func TestEveryProblemWithTheSettingsIsListed(t *testing.T) {
	for _, k := range []string{"SITE_URL", "ACCESS_TEAM", "ACCESS_AUD_SITE", "ACCESS_AUD_MCP"} {
		t.Setenv("YANDEX_MCP_"+k, "")
	}
	err := run(t.Context(), nil, nil, io.Discard, quiet)
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, name := range []string{"SITE_URL", "ACCESS_TEAM", "ACCESS_AUD_SITE", "ACCESS_AUD_MCP"} {
		if !strings.Contains(err.Error(), "YANDEX_MCP_"+name) {
			t.Errorf("missing %s in %v", name, err)
		}
	}
}

func TestUnknownCommandIsRefused(t *testing.T) {
	if err := run(t.Context(), []string{"frobnicate"}, nil, io.Discard, quiet); err == nil {
		t.Fatal("expected an error")
	}
}

func TestHealthIsWellOnlyOnAnOkAnswer(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer ok.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }))
	defer bad.Close()
	if err := health(context.Background(), ok.URL); err != nil {
		t.Fatal(err)
	}
	if health(context.Background(), bad.URL) == nil {
		t.Fatal("503 must be unwell")
	}
}

func TestHealthURLReachesTheLoopbackWhateverTheListenerSays(t *testing.T) {
	for in, want := range map[string]string{
		"":               "http://127.0.0.1:8081/health",
		":9000":          "http://127.0.0.1:9000/health",
		"0.0.0.0:9000":   "http://127.0.0.1:9000/health",
		"127.0.0.1:8123": "http://127.0.0.1:8123/health",
	} {
		if got := healthURL(in); got != want {
			t.Errorf("%q: got %s", in, got)
		}
	}
}

// linkLocal links the local account to the pretend Yandex Eats.
func linkLocal(t *testing.T) {
	t.Helper()
	in := strings.NewReader(cookies)
	if err := run(t.Context(), []string{"link"}, in, io.Discard, quiet); err != nil {
		t.Fatal(err)
	}
}

// settings is the local account's saved choices.
func settings(app *wire.App) (accounts.Settings, error) {
	r, err := app.Store.Get(accounts.LocalID)
	return r.Settings, err
}

// serveNobody runs stdio with a client that has already gone.
func serveNobody(t *testing.T) {
	t.Helper()
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	was := os.Stdin
	os.Stdin = null
	defer func() { os.Stdin = was; _ = null.Close() }()
	if err := run(t.Context(), []string{"stdio"}, nil, io.Discard, quiet); err != nil {
		t.Fatal(err)
	}
}

func TestOnlyStdioWritesTheLocalOrderingSetting(t *testing.T) {
	localEnv(t)
	stored := func() (on bool) {
		t.Helper()
		if err := local(t.Context(), quiet, func(app *wire.App) error {
			s, err := settings(app)
			on = s.Ordering
			if app.Deps.Ordering != app.Config.Ordering {
				t.Errorf("ordering %v, want %v", app.Deps.Ordering, app.Config.Ordering)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return on
	}
	others := func() {
		t.Helper()
		linkLocal(t)
		if err := run(t.Context(), []string{"set", "limit", "2000", "KZT"}, nil, io.Discard, quiet); err != nil {
			t.Fatal(err)
		}
	}
	for _, on := range []bool{true, false} {
		value, other := "on", "off"
		if !on {
			value, other = other, value
		}
		t.Setenv("YANDEX_MCP_ORDERING", value)
		linkLocal(t)
		serveNobody(t)
		t.Setenv("YANDEX_MCP_ORDERING", other)
		others()
		if got := stored(); got != on {
			t.Errorf("stdio said %s, then other commands said %s: stored %v", value, other, got)
		}
	}
}

func TestALinkKeepsWhatStdioSaidWhileItWasAtYandex(t *testing.T) {
	_, pretend := localYandex(t)
	t.Setenv("YANDEX_MCP_ORDERING", "on")
	linkLocal(t)
	serveNobody(t)
	pretend.slow(100 * time.Millisecond)
	linked := make(chan error, 1)
	go func() { linked <- run(t.Context(), []string{"link"}, strings.NewReader(cookies), io.Discard, quiet) }()
	pretend.waitForACall(t)
	t.Setenv("YANDEX_MCP_ORDERING", "off")
	serveNobody(t)
	if err := <-linked; err != nil {
		t.Fatal(err)
	}
	if err := local(t.Context(), quiet, func(app *wire.App) error {
		s, err := settings(app)
		if s.Ordering {
			t.Error("the link put back the ordering stdio had turned off meanwhile")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// snapshot reads every file of the local account's folder.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "accounts"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, "accounts", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[e.Name()] = string(b)
	}
	return files
}

func TestASavedAccountTheKeyCannotOpenIsRefusedAndLeftAlone(t *testing.T) {
	for name, spoil := range map[string]func(t *testing.T, key string){
		"another key": func(t *testing.T, key string) {
			if err := os.Remove(key); err != nil {
				t.Fatal(err)
			}
			if err := vault.GenerateKeyFile(key); err != nil {
				t.Fatal(err)
			}
		},
		"no key": func(t *testing.T, key string) {
			if err := os.Remove(key); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := localEnv(t)
			linkLocal(t)
			key := os.Getenv("YANDEX_MCP_KEY_FILE")
			spoil(t, key)
			before := snapshot(t, dir)
			keyBefore, _ := os.ReadFile(key)
			for _, args := range [][]string{{"link"}, {"stdio"}, {"set", "limit", "20", "EUR"}} {
				in := strings.NewReader(cookies)
				var out bytes.Buffer
				err := run(t.Context(), args, in, &out, quiet)
				if out.Len() != 0 {
					t.Errorf("%v: said %q before refusing", args, out.String())
				}
				want := "does not match"
				if name == "no key" {
					want = "is missing"
				}
				if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "check the Yandex Eats app") {
					t.Errorf("%v: got %v", args, err)
				}
			}
			if !maps.Equal(before, snapshot(t, dir)) {
				t.Error("the account folder was written to")
			}
			if keyAfter, _ := os.ReadFile(key); !bytes.Equal(keyBefore, keyAfter) {
				t.Error("a key was made")
			}
		})
	}
}

func TestAHeldAccountStopsStdioFromStartingAndSaysWhatToDo(t *testing.T) {
	dir := localEnv(t)
	linkLocal(t)
	if err := os.WriteFile(filepath.Join(dir, "accounts", accounts.LocalID+".json.unreadable"), []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YANDEX_MCP_ORDERING", "on")
	err := run(t.Context(), []string{"stdio"}, nil, io.Discard, quiet)
	var held *accounts.HeldError
	if !errors.As(err, &held) {
		t.Fatalf("got %v", err)
	}
	for _, want := range []string{"did not start", "YANDEX_MCP_ORDERING is on", "could not be read", "order history",
		held.UntilText(), "baskets", "YANDEX_MCP_ORDERING off"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q does not say %q", err, want)
		}
	}
}

// webApp is the web server's parts over a fresh folder and a made-up Yandex.
func webApp(t *testing.T) *wire.App {
	t.Helper()
	dir := localEnv(t)
	key := os.Getenv("YANDEX_MCP_KEY_FILE")
	if err := vault.GenerateKeyFile(key); err != nil {
		t.Fatal(err)
	}
	app, err := wire.New(config.Config{Mode: config.Web, Site: "https://yandex.example.test", Team: "example.cloudflareaccess.com",
		AudienceSite: strings.Repeat("a", 64), AudienceMCP: strings.Repeat("c", 64), Host: "yandex.example.com", MaxAccounts: 5,
		PurgeAfter: 2 * time.Hour, DataDir: dir, KeyFile: key}, wire.Options{Log: quiet, Yandex: yandexOptions})
	if err != nil {
		t.Fatal(err)
	}
	return app
}

// loopback gives two listeners for serve, which closes them.
func loopback(t *testing.T) (site, well net.Listener) {
	t.Helper()
	var listeners [2]net.Listener
	for i := range listeners {
		var err error
		if listeners[i], err = (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
	}
	return listeners[0], listeners[1]
}

func TestTheServerProgramRefusesWhoeverHasNoAccessProof(t *testing.T) {
	const team = "example.cloudflareaccess.com"
	pretend, err := devaccess.New(team, map[access.Part]string{access.Site: strings.Repeat("a", 64), access.MCP: strings.Repeat("c", 64)})
	if err != nil {
		t.Fatal(err)
	}
	was := http.DefaultTransport
	http.DefaultTransport = pretend
	t.Cleanup(func() { http.DefaultTransport = was })
	app := webApp(t)
	siteLn, healthLn := loopback(t)
	ctx, stop := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, stop, app, siteLn, healthLn) }()
	defer func() {
		stop()
		if err := <-served; err != nil {
			t.Error(err)
		}
	}()
	get := func(method, path, proof string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, "http://"+siteLn.Addr().String()+path,
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set(access.Header, proof)
		resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	mine, err := pretend.Proof("ann@example.test", access.MCP)
	if err != nil {
		t.Fatal(err)
	}
	if code := get("POST", "/mcp", ""); code != http.StatusForbidden {
		t.Errorf("/mcp without a proof: %d", code)
	}
	if code := get("GET", "/", mine); code != http.StatusUnauthorized {
		t.Errorf("the site with a proof for /mcp: %d", code)
	}
	if code := get("POST", "/mcp", mine); code != http.StatusOK {
		t.Errorf("/mcp with its proof: %d", code)
	}
}
func TestAStopDoesNotWaitPastItsDeadlineForTheSweep(t *testing.T) {
	app := webApp(t)
	was := [2]time.Duration{requestWait, drainWait}
	requestWait, drainWait = 100*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { requestWait, drainWait = was[0], was[1] })
	// An account due to be purged, whose record is held: the first sweep cannot get past it.
	const id = "0123456789abcdef"
	if err := app.Store.Create(id, time.Now().Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	held, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	go func() {
		_ = app.Store.Update(id, func(*accounts.Record) error {
			close(held)
			<-release
			return errors.New("leave it as it is")
		})
	}()
	<-held
	siteLn, healthLn := loopback(t)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	served := make(chan error, 1)
	go func() { served <- serve(ctx, stop, app, siteLn, healthLn) }()
	// Nothing says when the sweep has reached the held record; it needs only to read the folder first.
	time.Sleep(20 * time.Millisecond)
	stop()
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server waited for the sweep past its deadline")
	}
}

func TestAKeyFileInsideTheDataFolderIsRefusedAndNoKeyIsMade(t *testing.T) {
	dir := localEnv(t)
	inside := filepath.Join(dir, "key")
	t.Setenv("YANDEX_MCP_KEY_FILE", inside)
	in := strings.NewReader(cookies)
	if err := run(t.Context(), []string{"link"}, in, io.Discard, quiet); err == nil {
		t.Fatal("a key beside the accounts was accepted")
	}
	if _, err := os.Stat(inside); err == nil {
		t.Fatal("a key was made inside the data folder")
	}
}

// onWrite calls itself for every write.
type onWrite func([]byte)

func (f onWrite) Write(p []byte) (int, error) { f(p); return len(p), nil }

func TestAStopEndsLinkCleanlyWhileItWaitsForInput(t *testing.T) {
	localEnv(t)
	in, never := io.Pipe()
	t.Cleanup(func() { _ = never.Close() })
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var prompt strings.Builder
	// The stop arrives once the person has been asked.
	out := onWrite(func(p []byte) { prompt.Write(p); stop() })
	ended := make(chan error, 1)
	go func() { ended <- run(ctx, []string{"link"}, in, out, quiet) }()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatalf("got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("link did not prompt and stop")
	}
	if !strings.Contains(prompt.String(), "Session_id") {
		t.Errorf("prompt %q does not say what to paste", prompt.String())
	}
	if !strings.Contains(prompt.String(), "No account was linked") {
		t.Errorf("%q does not say that nothing was linked", prompt.String())
	}
}

func TestAStopOfStdioIsNotAnError(t *testing.T) {
	localEnv(t)
	linkLocal(t)
	in, client, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	was := os.Stdin
	os.Stdin = in
	defer func() { os.Stdin = was; _ = client.Close(); _ = in.Close() }()
	ctx, stop := context.WithCancel(t.Context())
	stop()
	if err := run(ctx, []string{"stdio"}, nil, io.Discard, quiet); err != nil {
		t.Fatalf("got %v", err)
	}
}

func TestOnlyAMissingKeyFileSendsAPersonToLink(t *testing.T) {
	localEnv(t)
	if err := run(t.Context(), []string{"stdio"}, nil, io.Discard, quiet); err == nil || !strings.Contains(err.Error(), "link first") {
		t.Fatalf("no key file: got %v", err)
	}
	if err := os.WriteFile(os.Getenv("YANDEX_MCP_KEY_FILE"), []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := run(t.Context(), []string{"stdio"}, nil, io.Discard, quiet)
	if err == nil || strings.Contains(err.Error(), "link first") {
		t.Fatalf("got %v", err)
	}
}

func TestAListenAddressThatCannotBeUsedNamesItsSetting(t *testing.T) {
	for _, setting := range []string{"YANDEX_MCP_LISTEN", "YANDEX_MCP_HEALTH_LISTEN"} {
		t.Run(setting, func(t *testing.T) {
			webEnv(t)
			if err := vault.GenerateKeyFile(os.Getenv("YANDEX_MCP_KEY_FILE")); err != nil {
				t.Fatal(err)
			}
			t.Setenv(setting, "127.0.0.1:no-such-port")
			err := run(t.Context(), nil, nil, io.Discard, quiet)
			if err == nil || !strings.HasPrefix(err.Error(), setting+" ") {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// webEnv is localEnv with every setting the web server needs.
func webEnv(t *testing.T) {
	t.Helper()
	localEnv(t)
	t.Setenv("YANDEX_MCP_SITE_URL", "https://yandex.example.test")
	t.Setenv("YANDEX_MCP_ACCESS_TEAM", "example.cloudflareaccess.com")
	t.Setenv("YANDEX_MCP_ACCESS_AUD_SITE", strings.Repeat("a", 64))
	t.Setenv("YANDEX_MCP_ACCESS_AUD_MCP", strings.Repeat("c", 64))
	t.Setenv("YANDEX_MCP_LISTEN", "127.0.0.1:0")
	t.Setenv("YANDEX_MCP_HEALTH_LISTEN", "127.0.0.1:0")
}

func TestAWebServerWithNoKeyFileSaysWhichAndWhatToDo(t *testing.T) {
	webEnv(t)
	err := run(t.Context(), nil, nil, io.Discard, quiet)
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{os.Getenv("YANDEX_MCP_KEY_FILE"), "YANDEX_MCP_KEY_FILE", "put back", "cannot read saved accounts", "unfinished order"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q does not say %q", err, want)
		}
	}
}

func TestLinkChecksTheDataFolderBeforeItAsksForTheSignInValue(t *testing.T) {
	dir := localEnv(t)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	var out bytes.Buffer
	err := run(t.Context(), []string{"link"}, strings.NewReader("pasted"), &out, quiet)
	if err == nil || !strings.Contains(err.Error(), "YANDEX_MCP_DATA_DIR") || out.Len() != 0 {
		t.Fatalf("got %v after asking %q", err, out.String())
	}
}

func TestAStoppedSetSaysThatItChangedNothing(t *testing.T) {
	_, pretend := localYandex(t)
	linkLocal(t)
	pretend.slow(100 * time.Millisecond)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	go func() { pretend.waitForACall(t); stop() }()
	var out bytes.Buffer
	err := run(ctx, []string{"set", "address", "101"}, nil, &out, quiet)
	if !errors.Is(err, errSaid) || !strings.Contains(out.String(), "Nothing was changed") {
		t.Fatalf("got %v, said %q", err, out.String())
	}
}

func TestAStopWhileLinkAsksYandexLinksNothing(t *testing.T) {
	_, pretend := localYandex(t)
	pretend.slow(100 * time.Millisecond)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	go func() { pretend.waitForACall(t); stop() }()
	var out bytes.Buffer
	if err := run(ctx, []string{"link"}, strings.NewReader(cookies), &out, quiet); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "No account was linked") {
		t.Fatalf("said %q", out.String())
	}
}

func TestLinkWhileYandexRefusesTheServerBlamesNoCookieAndSavesNothing(t *testing.T) {
	_, pretend := localYandex(t)
	pretend.FailNext("/eats/v1/launch/v2/native", http.StatusForbidden)
	err := run(t.Context(), []string{"link"}, strings.NewReader(cookies), io.Discard, quiet)
	const said = "link: Yandex Eats is refusing this server for now, so the values could not be checked, and nothing was linked. Try again later"
	if err == nil || err.Error() != said {
		t.Fatalf("said %v", err)
	}
	if err := run(t.Context(), []string{"set", "address"}, nil, io.Discard, quiet); !errors.Is(err, accounts.ErrNotLinked) {
		t.Fatalf("after it: %v", err)
	}
}

func TestAStopThatCameTooLateForASetSaysThatTheChangeWasMade(t *testing.T) {
	localEnv(t)
	linkLocal(t)
	ctx, stop := context.WithCancel(t.Context())
	stop()
	var out bytes.Buffer
	if err := run(ctx, []string{"set", "limit", "2000", "KZT"}, nil, &out, quiet); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "the change was made") {
		t.Fatalf("said %q", out.String())
	}
}

// signalled gives the context that main hands on, and sends this process one SIGTERM a call.
func signalled(t *testing.T) (ctx context.Context, signal func()) {
	t.Helper()
	ctx, stop := untilSignalled()
	t.Cleanup(stop)
	return ctx, func() {
		t.Helper()
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
	}
}

// stdioClient speaks to a stdio server running in the test, over the program's own input and output.
type stdioClient struct {
	t     *testing.T
	in    io.Writer
	lines *bufio.Scanner
	ended chan error // what run gave
}

func startStdio(ctx context.Context, t *testing.T, log *slog.Logger) *stdioClient {
	t.Helper()
	in, client, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	answers, stdout, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	wasIn, wasOut := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = in, stdout
	t.Cleanup(func() {
		os.Stdin, os.Stdout = wasIn, wasOut
		_, _, _, _ = client.Close(), in.Close(), stdout.Close(), answers.Close()
	})
	c := &stdioClient{t: t, in: client, lines: bufio.NewScanner(answers), ended: make(chan error, 1)}
	c.lines.Buffer(nil, 1<<20)
	go func() { c.ended <- run(ctx, []string{"stdio"}, nil, io.Discard, log) }()
	c.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`) //nolint:misspell // protocol method name
	c.answer("1")
	c.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`) //nolint:misspell // protocol method name
	return c
}

func (c *stdioClient) send(message string) {
	c.t.Helper()
	if _, err := io.WriteString(c.in, message+"\n"); err != nil {
		c.t.Fatal(err)
	}
}

// call asks for a tool without waiting for its answer.
func (c *stdioClient) call(id, tool, args string) {
	c.t.Helper()
	c.send(`{"jsonrpc":"2.0","id":` + id + `,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`)
}

// answer waits for the answer to the call with this id.
func (c *stdioClient) answer(id string) string {
	c.t.Helper()
	for c.lines.Scan() {
		if strings.Contains(c.lines.Text(), `"id":`+id) {
			return c.lines.Text()
		}
	}
	c.t.Fatalf("no answer to %s: %v", id, c.lines.Err())
	return ""
}

func TestAStopOfStdioDoesNotWaitWithoutLimitForACallUnderWay(t *testing.T) {
	for name, tc := range map[string]struct {
		wait  time.Duration
		again bool // a second signal comes
	}{
		"up to its limit":         {100 * time.Millisecond, false},
		"nor after a second stop": {time.Minute, true},
	} {
		t.Run(name, func(t *testing.T) {
			_, pretend := localYandex(t)
			linkLocal(t)
			was := requestWait
			requestWait = tc.wait
			t.Cleanup(func() { requestWait = was })
			ctx, signal := signalled(t)
			// The lines the server logs when it leaves the call behind and when the call is over.
			var left atomic.Bool
			over := make(chan struct{})
			log := slog.New(slog.NewTextHandler(onWrite(func(p []byte) {
				if bytes.Contains(p, []byte("calls still under way")) {
					left.Store(true)
				}
				if bytes.Contains(p, []byte("tool=find_stores")) {
					close(over)
				}
			}), nil))
			c := startStdio(ctx, t, log)
			pretend.slow(time.Second)
			c.call("2", "find_stores", `{}`)
			pretend.waitForACall(t)
			signal()
			if tc.again {
				// Two of the same signal at once can arrive as one.
				<-ctx.Done()
				signal()
			}
			select {
			case err := <-c.ended:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(600 * time.Millisecond):
				t.Error("stdio waited for the call past its limit")
				<-c.ended
			}
			if !left.Load() {
				t.Error("nothing says that a call was cut off")
			}
			<-over // the call is left to itself: let it end before its folder is removed
		})
	}
}

// roundTripper is a function as an http.RoundTripper.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAStopThatEndsACallSaysHowManyAndNothingElse(t *testing.T) {
	t.Run("at its limit", func(t *testing.T) { stopWithACallUnderWay(t, 100*time.Millisecond, false, false) })
	t.Run("at a second signal", func(t *testing.T) { stopWithACallUnderWay(t, time.Minute, true, false) })
}

func TestAServerWhoseListenerFailsIsStoppingWhileItWaitsForACallUnderWay(t *testing.T) {
	stopWithACallUnderWay(t, time.Minute, true, true)
}

// stopWithACallUnderWay stops a server that waits up to limit for a call: with a signal, or two when twice, after
// one of its listeners failed when fails.
func stopWithACallUnderWay(t *testing.T, limit time.Duration, twice, fails bool) {
	const team, email = "example.cloudflareaccess.com", "ann@example.test"
	pretend, err := devaccess.New(team, map[access.Part]string{access.Site: strings.Repeat("a", 64), access.MCP: strings.Repeat("c", 64)})
	if err != nil {
		t.Fatal(err)
	}
	// The keys are fetched to check the proof, which shows that the call has reached the server.
	reached := make(chan struct{}, 1)
	was := http.DefaultTransport
	http.DefaultTransport = roundTripper(func(r *http.Request) (*http.Response, error) {
		select {
		case reached <- struct{}{}:
		default:
		}
		return pretend.RoundTrip(r)
	})
	t.Cleanup(func() { http.DefaultTransport = was })
	app := webApp(t)
	wait := [2]time.Duration{requestWait, drainWait}
	requestWait, drainWait = limit, 2*limit
	t.Cleanup(func() { requestWait, drainWait = wait[0], wait[1] })
	var logged bytes.Buffer
	app.Log = slog.New(slog.NewTextHandler(&logged, nil))
	proof, err := pretend.Proof(email, access.MCP)
	if err != nil {
		t.Fatal(err)
	}
	siteLn, healthLn := loopback(t)
	signals, signal := signalled(t)
	ctx, stop := context.WithCancel(signals)
	defer stop()
	served := make(chan error, 1)
	go func() { served <- serve(ctx, stop, app, siteLn, healthLn) }()
	call, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", siteLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = call.Close() }()
	// The body never comes, so the call stays under way.
	if _, err := io.WriteString(call, "POST /mcp HTTP/1.1\r\nHost: yandex.example.test\r\nContent-Length: 100\r\n"+
		access.Header+": "+proof+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	<-reached
	if fails {
		if err := healthLn.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
			t.Error("the server waits for the call without saying that it is stopping")
		}
	}
	signal()
	if twice {
		<-signals.Done()
		signal()
	}
	select {
	case err := <-served:
		if (err != nil) != fails {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server waited for the call past its limit")
	}
	said := logged.String()
	if strings.Count(said, "under way") != 1 || !strings.Contains(said, "calls=1\n") || strings.Contains(said, email) {
		t.Fatalf("logged %q", said)
	}
}

func TestBothServersLimitWhatARequestsHeadersMayTakeAndWeigh(t *testing.T) {
	web, well := newServers(http.NotFoundHandler(), http.NotFoundHandler())
	for name, s := range map[string]*http.Server{"site": web, "health": well} {
		if s.ReadHeaderTimeout <= 0 {
			t.Errorf("%s: no header read timeout", name)
		}
		if s.MaxHeaderBytes <= 0 || s.MaxHeaderBytes >= http.DefaultMaxHeaderBytes {
			t.Errorf("%s: header size limit %d", name, s.MaxHeaderBytes)
		}
	}
}

func TestStdioSettlesAnOrderThatWasWaitingWhenItWasStopped(t *testing.T) {
	dir, pretend := localYandex(t)
	pretend.SetPayment(devyandex.Payment{Script: devyandex.Cancelled})
	linkLocal(t)
	if err := run(t.Context(), []string{"set", "address", "101"}, nil, io.Discard, quiet); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YANDEX_MCP_ORDERING", "on")
	ctx, stop := context.WithCancel(t.Context())
	c := startStdio(ctx, t, quiet)
	const shop = `"store":"green_crate"`
	for id, call := range [][2]string{
		{"set_order_limit", `{"amount":"100000","currency":"KZT"}`},
		{"search_items", `{` + shop + `,"searches":["milk"]}`},
		{"update_basket", `{` + shop + `,"lines":[{"item_id":"00000000-0000-4000-8000-000000005001","quantity":10}]}`},
	} {
		c.call(strconv.Itoa(id+2), call[0], call[1])
		c.answer(strconv.Itoa(id + 2))
	}
	c.call("10", "prepare_order", `{`+shop+`}`)
	var quote struct {
		Result struct {
			Structured struct {
				Code  string          `json:"code"`
				Total json.RawMessage `json:"total"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(c.answer("10")), &quote); err != nil || quote.Result.Structured.Code == "" {
		t.Fatal("no quote", err)
	}
	// The answer waits for the payment; the stop cuts that wait.
	c.call("11", "place_order", `{"code":"`+quote.Result.Structured.Code+`",`+shop+`,"total":`+string(quote.Result.Structured.Total)+`}`)
	state := func() accounts.AttemptState {
		v, err := vault.OpenKeyFile(os.Getenv("YANDEX_MCP_KEY_FILE"))
		if err != nil {
			t.Fatal(err)
		}
		store := accounts.New(v, dir, 5)
		rec, err := store.Get(accounts.LocalID)
		if err != nil || len(rec.Attempts) != 1 {
			return ""
		}
		return rec.Attempts[0].State
	}
	until := func(want accounts.AttemptState) {
		t.Helper()
		for start := time.Now(); state() != want; time.Sleep(20 * time.Millisecond) {
			if time.Since(start) > 10*time.Second {
				t.Fatalf("state %q, want %q", state(), want)
			}
		}
	}
	until(accounts.AttemptWaiting)
	stop()
	if !strings.Contains(c.answer("11"), "waiting_for_bank") {
		t.Fatal("the order was not left waiting")
	}
	if err := <-c.ended; err != nil {
		t.Fatal(err)
	}
	if got := state(); got != accounts.AttemptWaiting {
		t.Fatalf("settled before the restart: %q", got)
	}
	// An error returned is logged, and this one holds the order's number.
	for _, args := range [][]string{{"set", "card"}, {"set", "card", "made-up-card"}} {
		var out bytes.Buffer
		if err := run(t.Context(), args, nil, &out, quiet); !errors.Is(err, errSaid) || !strings.Contains(out.String(), "waits for its payment") {
			t.Errorf("%v: %v, said %q", args, err, out.String())
		}
	}
	again, over := context.WithCancel(t.Context())
	second := startStdio(again, t, quiet)
	until(accounts.AttemptFailed)
	over()
	if err := <-second.ended; err != nil {
		t.Fatal(err)
	}
}

func TestSetWithAnEndedSignInSaysToLinkAgain(t *testing.T) {
	_, pretend := localYandex(t)
	linkLocal(t)
	pretend.AgeOut(devyandex.SessionA)
	for _, what := range []string{"address", "card"} {
		err := run(t.Context(), []string{"set", what}, nil, io.Discard, quiet)
		if !errors.Is(err, accounts.ErrExpired) || !strings.Contains(err.Error(), "run yandex-mcp link again") {
			t.Errorf("set %s: %v", what, err)
		}
	}
}
