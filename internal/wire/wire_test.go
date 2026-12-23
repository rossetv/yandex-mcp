package wire

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/config"
	"github.com/rossetv/yandex-mcp/internal/devaccess"
	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

const team = "example.cloudflareaccess.com"

var (
	audiences = map[access.Part]string{access.Site: strings.Repeat("a", 64), access.MCP: strings.Repeat("c", 64)}
	pretend   *devaccess.Access
)

func TestMain(m *testing.M) {
	var err error
	if pretend, err = devaccess.New(team, audiences); err != nil {
		panic(err)
	}
	http.DefaultTransport = pretend
	os.Exit(m.Run())
}

// testConfig is the settings of a web server with a key and a data folder of its own.
func testConfig(t *testing.T, ordering bool) config.Config {
	t.Helper()
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	if err := vault.GenerateKeyFile(key); err != nil {
		t.Fatal(err)
	}
	return config.Config{Mode: config.Web, Site: "https://yandex.example.test", Team: team,
		AudienceSite: audiences[access.Site], AudienceMCP: audiences[access.MCP], Host: "yandex.example.com", Language: "en",
		MaxAccounts: 5, PurgeAfter: 2 * time.Hour, DataDir: dir, KeyFile: key, Ordering: ordering}
}

// against points the client at a stand-in, with no pace to wait for.
func against(t *testing.T, standIn http.Handler) []yandex.ClientOption {
	t.Helper()
	fake := httptest.NewServer(standIn)
	t.Cleanup(fake.Close)
	return []yandex.ClientOption{yandex.WithBaseURL(fake.URL), yandex.WithPace(1000, 1000)}
}

func newApp(t *testing.T) *App {
	t.Helper()
	app, err := New(testConfig(t, false), Options{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Yandex: against(t, devyandex.New())})
	if err != nil {
		t.Fatal(err)
	}
	return app
}

func do(t *testing.T, h http.Handler, method, path, body, proof string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if proof != "" {
		req.Header.Set(access.Header, proof)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestHealthGivesCountsOnly(t *testing.T) {
	app := newApp(t)
	if err := app.Store.Create(app.Vault.AccountID("ann@example.test"), time.Now()); err != nil {
		t.Fatal(err)
	}
	w := do(t, app.Health(), "GET", "/health", "", "")
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"accounts":1,"linked":0,"expired":0}` {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
}

func TestAFailedHealthCheckIsLoggedWithoutTheDataFolder(t *testing.T) {
	app := newApp(t)
	var logged bytes.Buffer
	app.Log = slog.New(slog.NewTextHandler(&logged, nil))
	// A file in place of the folder of records, so that they cannot be listed.
	records := filepath.Join(app.Config.DataDir, "accounts")
	if err := errors.Join(os.RemoveAll(records), os.WriteFile(records, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	if w := do(t, app.Health(), "GET", "/health", "", ""); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d", w.Code)
	}
	if said := logged.String(); !strings.Contains(said, "counting accounts failed") || strings.Contains(said, app.Config.DataDir) {
		t.Fatalf("logged %q", said)
	}
}

func TestMCPAndTheSiteAnswerNobodyWithoutTheirOwnProof(t *testing.T) {
	app := newApp(t)
	web, err := app.Web()
	if err != nil {
		t.Fatal(err)
	}
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	proof := func(part access.Part) string {
		p, err := pretend.Proof("ann@example.test", part)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, c := range []struct {
		method, path, proof string
		want                int
	}{
		{"POST", "/mcp", "", http.StatusForbidden},
		{"POST", "/mcp", proof(access.Site), http.StatusForbidden},
		{"POST", "/mcp", "abc.def.ghi", http.StatusForbidden},
		{"GET", "/", "", http.StatusUnauthorized},
		{"GET", "/", proof(access.MCP), http.StatusUnauthorized},
		{"POST", "/link", "", http.StatusUnauthorized},
		{"GET", "/static/site.css", "", http.StatusUnauthorized},
	} {
		if w := do(t, web, c.method, c.path, list, c.proof); w.Code != c.want {
			t.Errorf("%s %s with proof %.10q: got %d, want %d", c.method, c.path, c.proof, w.Code, c.want)
		}
	}
	if n, _ := app.Store.Counts(); n.Accounts != 0 {
		t.Fatalf("a refused request made an account: %+v", n)
	}
	if w := do(t, web, "POST", "/mcp", list, proof(access.MCP)); w.Code != 200 || !strings.Contains(w.Body.String(), "find_stores") {
		t.Fatalf("with proof: got %d %.200s", w.Code, w.Body)
	}
}

func TestSiteRendersForASignedInPerson(t *testing.T) {
	app := newApp(t)
	web, err := app.Web()
	if err != nil {
		t.Fatal(err)
	}
	p, err := pretend.Proof("ann@example.test", access.Site)
	if err != nil {
		t.Fatal(err)
	}
	w := do(t, web, "GET", "/", "", p)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "<html") {
		t.Fatalf("got %d %.200s", w.Code, w.Body)
	}
	if n, _ := app.Store.Counts(); n.Accounts != 1 {
		t.Fatalf("the first visit should make the account: %+v", n)
	}
}

func TestAMissingKeyFileStopsTheStart(t *testing.T) {
	_, err := New(config.Config{Mode: config.Web, KeyFile: filepath.Join(t.TempDir(), "none")}, Options{})
	if err == nil {
		t.Fatal("expected an error")
	}
}

func TestADataFolderThatCannotBeWrittenStopsTheStart(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write anywhere")
	}
	key, data := filepath.Join(t.TempDir(), "key"), t.TempDir()
	if err := vault.GenerateKeyFile(key); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(data, 0o500); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Mode: config.Local, Host: "yandex.example.com", MaxAccounts: 5, DataDir: data, KeyFile: key}
	if _, err := New(cfg, Options{}); err == nil || !strings.Contains(err.Error(), "YANDEX_MCP_DATA_DIR") {
		t.Fatalf("got %v, want an error that names the setting", err)
	}
}

func TestRecordsThatWillNotOpenAreLoggedByCountAndShortIdAtStart(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	if err := vault.GenerateKeyFile(key); err != nil {
		t.Fatal(err)
	}
	other, _ := vault.New([]byte("0123456789abcdef0123456789abcdef"))
	const id = "0123456789abcdef"
	sealed, _ := other.Seal([]byte(`{}`), []byte(id))
	if err := vault.WriteFileAtomic(filepath.Join(dir, "accounts", id+".json"), sealed); err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	cfg := config.Config{Mode: config.Local, Host: "yandex.example.com", MaxAccounts: 5, DataDir: dir, KeyFile: key}
	if _, err := New(cfg, Options{Log: slog.New(slog.NewTextHandler(&logs, nil))}); err != nil {
		t.Fatal(err)
	}
	got := logs.String()
	if !strings.Contains(got, "level=ERROR") || !strings.Contains(got, "count=1") || !strings.Contains(got, "012345") || strings.Contains(got, id) {
		t.Fatalf("log: %s", got)
	}
}

func TestABodyThatDoesNotArriveIsRefused(t *testing.T) {
	app := newApp(t)
	web, err := app.Web()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(web)
	srv.Config.ReadTimeout = time.Second
	srv.Start()
	t.Cleanup(srv.Close)
	for _, c := range []struct {
		path    string
		part    access.Part
		hangsUp bool
		want    int
	}{
		{"/mcp", access.MCP, false, http.StatusRequestTimeout},
		{"/limit", access.Site, false, http.StatusRequestTimeout},
		{"/mcp", access.MCP, true, http.StatusBadRequest},
	} {
		p, err := pretend.Proof("ann@example.test", c.part)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: 127.0.0.1\r\n%s: %s\r\nContent-Length: 50\r\n\r\nlimit=", c.path, access.Header, p)
		if c.hangsUp {
			_ = conn.(*net.TCPConn).CloseWrite()
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != c.want {
			t.Errorf("%s, client hangs up %v: got %d, want %d", c.path, c.hangsUp, resp.StatusCode, c.want)
		}
		_ = resp.Body.Close()
		_ = conn.Close()
	}
}

// neverSent is a body that says when it is first read, and then does not arrive until the test is over.
type neverSent struct {
	asked chan<- struct{}
	over  <-chan struct{}
}

func (b neverSent) Read([]byte) (int, error) {
	select {
	case b.asked <- struct{}{}:
	case <-b.over:
	}
	<-b.over
	return 0, io.ErrUnexpectedEOF
}

func TestABusyMCPAnswersInJSONRPCWithTheCallsOwnID(t *testing.T) {
	app := newApp(t)
	web, err := app.Web()
	if err != nil {
		t.Fatal(err)
	}
	p, err := pretend.Proof("ann@example.test", access.MCP)
	if err != nil {
		t.Fatal(err)
	}
	asked, over := make(chan struct{}), make(chan struct{})
	var waiting sync.WaitGroup
	defer waiting.Wait()
	defer close(over)
	for range 20 {
		req := httptest.NewRequestWithContext(t.Context(), "POST", "/mcp", neverSent{asked, over})
		req.Header.Set(access.Header, p)
		waiting.Go(func() { web.ServeHTTP(httptest.NewRecorder(), req) })
		<-asked
	}
	long := strings.Repeat("x", 500)
	for body, id := range map[string]string{
		`{"jsonrpc":"2.0","id":7,"method":"tools/list"}`:                              `7`,
		`{"jsonrpc":"2.0","id":"a-7","method":"tools/call","params":{"x":"PRIVATE"}}`: `"a-7"`,
		`{"jsonrpc":"2.0","id":"` + long + `","method":"tools/list"}`:                 `null`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`:                      `null`, //nolint:misspell // protocol method name
		`[{"jsonrpc":"2.0","id":7,"method":"tools/list"}]`:                            `null`,
		`PRIVATE`: `null`,
	} {
		w := do(t, web, "POST", "/mcp", body, p)
		var got struct {
			ID    json.RawMessage
			Error struct {
				Code    int
				Message string
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Errorf("%.60s: got %q: %v", body, w.Body, err)
			continue
		}
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || string(got.ID) != id ||
			got.Error.Code == 0 || !strings.Contains(got.Error.Message, "not started") || strings.Contains(w.Body.String(), "PRIVATE") {
			t.Errorf("%.60s: got %d %v %s, want id %s", body, w.Code, w.Header(), w.Body, id)
		}
	}
}

// timedWriter keeps the last write deadline that was set.
type timedWriter struct {
	*httptest.ResponseRecorder
	until time.Time
}

func (w *timedWriter) SetWriteDeadline(t time.Time) error {
	w.until = t
	return nil
}

func TestOnlyARequestThatWasLetInGetsTimeToWriteTheLongestCall(t *testing.T) {
	app := newApp(t)
	web, err := app.Web()
	if err != nil {
		t.Fatal(err)
	}
	p, err := pretend.Proof("ann@example.test", access.MCP)
	if err != nil {
		t.Fatal(err)
	}
	send := func(proof string) time.Time {
		req := httptest.NewRequestWithContext(t.Context(), "POST", "/mcp", strings.NewReader(`{}`))
		req.Header.Set(access.Header, proof)
		w := &timedWriter{ResponseRecorder: httptest.NewRecorder()}
		web.ServeHTTP(w, req)
		return w.until
	}
	// An order may be priced for 30 seconds before it is sent.
	longest := 30*time.Second + 20*time.Second
	if left := time.Until(send(p)); left <= longest || left > longest+time.Minute {
		t.Errorf("a call that was let in has %v to write its answer, and the longest takes %v", left, longest)
	}
	if until := send("no proof"); !until.IsZero() {
		t.Errorf("a refused request was given until %v", until)
	}
}

func TestAnOrderBeingSentWhenTheServerStoppedIsUnclearAtTheNextStart(t *testing.T) {
	cfg := testConfig(t, true)
	start := func() *App {
		app, err := New(cfg, Options{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Yandex: against(t, devyandex.New())})
		if err != nil {
			t.Fatal(err)
		}
		return app
	}
	first := start()
	id := first.Vault.AccountID("ann@example.test")
	if err := first.Store.Create(id, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := first.Sessions.LinkWithCookie(t.Context(), id, devyandex.SessionA, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := first.Store.Update(id, func(r *accounts.Record) error {
		return accounts.BeginAttempt(r, accounts.Attempt{Key: "k", Store: "green_crate", StartedAt: time.Now(), Login: r.LoginKey,
			Total: yandex.Money{Amount: 100, Currency: "KZT"}})
	}); err != nil {
		t.Fatal(err)
	}
	rec, err := start().Store.Get(id)
	if err != nil || len(rec.Attempts) != 1 || rec.Attempts[0].State != accounts.AttemptUnknown {
		t.Errorf("%+v %v", rec.Attempts, err)
	}
}

// The router would send each of these to another address before anything had asked who is calling.
func TestAnAddressTheRouterWouldRewriteIsRefusedWithoutAProof(t *testing.T) {
	app := newApp(t)
	web, err := app.Web()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"//mcp", "/static", "/a/../b", "//static/site.css", "/mcp/.", "/./"} {
		w := do(t, web, "GET", path, "", "")
		if w.Code != http.StatusUnauthorized || w.Header().Get("Content-Security-Policy") == "" || w.Header().Get("Location") != "" {
			t.Errorf("%s: %d to %q, headers %v", path, w.Code, w.Header().Get("Location"), w.Header())
		}
	}
}
