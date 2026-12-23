//go:build unported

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
	"github.com/rossetv/yandex-mcp/internal/devwolt"
	"github.com/rossetv/yandex-mcp/internal/order"
	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/wolt"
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

func newApp(t *testing.T) *App {
	t.Helper()
	app, _ := newOrderingApp(t, false)
	return app
}

func newOrderingApp(t *testing.T, ordering bool) (*App, *devwolt.Server) {
	t.Helper()
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	if err := vault.GenerateKeyFile(key); err != nil {
		t.Fatal(err)
	}
	pretendWolt := devwolt.New(devwolt.Options{})
	cfg := config.Config{Mode: config.Web, Site: "https://yandex.example.test", Team: team,
		AudienceSite: audiences[access.Site], AudienceMCP: audiences[access.MCP], Language: "en", MaxAccounts: 5,
		IdleAfter: time.Hour, PurgeAfter: 2 * time.Hour, DataDir: dir, KeyFile: key, Ordering: ordering, QuoteTTL: 5 * time.Minute}
	opts := []wolt.Option{wolt.WithLimiter(wolt.NewLimiter(1000, 1000, time.Now))}
	for h, name := range woltHosts {
		fake := httptest.NewServer(asHost(t, name, pretendWolt))
		t.Cleanup(fake.Close)
		opts = append(opts, wolt.WithBaseURL(h, fake.URL))
	}
	app, err := New(cfg, Options{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Wolt: opts})
	if err != nil {
		t.Fatal(err)
	}
	return app, pretendWolt
}

var woltHosts = map[wolt.Host]string{
	wolt.HostRestaurant: devwolt.HostRestaurant, wolt.HostConsumer: devwolt.HostConsumer,
	wolt.HostAuth: devwolt.HostAuth, wolt.HostPayment: devwolt.HostPayment,
}

// asHost is one of Yandex Eats' hosts on an address of its own: the stand-in hears the request under that
// host's name and so has no answer for another host's path, which fails the test even where the code
// under test would carry on without the answer.
func asHost(t *testing.T, name string, standIn http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = name
		seen := &statusWriter{ResponseWriter: w}
		standIn.ServeHTTP(seen, r)
		if seen.status == http.StatusNotFound {
			t.Errorf("%s has no answer for %s %s", name, r.Method, r.URL.Path)
		}
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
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

func TestMCPRefusesWithoutAProofAndServesToolsWithOne(t *testing.T) {
	app := newApp(t)
	web, err := app.Web()
	if err != nil {
		t.Fatal(err)
	}
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	if w := do(t, web, "POST", "/mcp", list, ""); w.Code != http.StatusForbidden {
		t.Fatalf("no proof: got %d", w.Code)
	}
	p, err := pretend.Proof("ann@example.test", access.MCP)
	if err != nil {
		t.Fatal(err)
	}
	w := do(t, web, "POST", "/mcp", list, p)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "search") {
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

func TestSettingsAndLimitAreSavedAndChecked(t *testing.T) {
	app := newApp(t)
	id := app.Vault.AccountID("ann@example.test")
	if err := app.Store.Create(id, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := app.Deps.Accounts.SetLimit(t.Context(), id, wolt.Money{Amount: 0, Currency: "EUR"}); err == nil {
		t.Fatal("a zero limit must be refused")
	}
	if err := app.Deps.Accounts.SetLimit(t.Context(), id, wolt.Money{Amount: 2500, Currency: "EUR"}); err != nil {
		t.Fatal(err)
	}
	s, err := app.Deps.Accounts.Settings(t.Context(), id)
	if err != nil || s.Limit == nil || s.Limit.Amount != 2500 {
		t.Fatalf("got %+v %v", s, err)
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
	cfg := config.Config{Mode: config.Local, Language: "en", MaxAccounts: 5, DataDir: data, KeyFile: key}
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
	cfg := config.Config{Mode: config.Local, Language: "en", MaxAccounts: 5, DataDir: dir, KeyFile: key}
	if _, err := New(cfg, Options{Log: slog.New(slog.NewTextHandler(&logs, nil))}); err != nil {
		t.Fatal(err)
	}
	got := logs.String()
	if !strings.Contains(got, "level=ERROR") || !strings.Contains(got, "count=1") || !strings.Contains(got, "012345") || strings.Contains(got, id) {
		t.Fatalf("log: %s", got)
	}
}

// tool calls one tool as ann and gives the structured answer and whether it was an error.
func tool(t *testing.T, web http.Handler, name, args string) (map[string]any, bool) {
	t.Helper()
	p, err := pretend.Proof("ann@example.test", access.MCP)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
	w := do(t, web, "POST", "/mcp", body, p)
	var r struct {
		Result struct {
			IsError    bool           `json:"isError"`
			Structured map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
		t.Fatalf("%s: %v: %.300s", name, err, w.Body)
	}
	return r.Result.Structured, r.Result.IsError
}

func TestOrderingToolsAreListedOnlyWhenTheServerHasOrderingOn(t *testing.T) {
	for _, ordering := range []bool{false, true} {
		app, _ := newOrderingApp(t, ordering)
		web, err := app.Web()
		if err != nil {
			t.Fatal(err)
		}
		p, _ := pretend.Proof("ann@example.test", access.MCP)
		w := do(t, web, "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, p)
		for _, name := range []string{"prepare_order", "place_order", "set_order_limit"} {
			if got := strings.Contains(w.Body.String(), `"`+name+`"`); got != ordering {
				t.Errorf("ordering %v: %s listed = %v", ordering, name, got)
			}
		}
	}
}

func TestWithOrderingOffABasketStillWarnsOfAnOrderThatMayHaveGoneThrough(t *testing.T) {
	app, pretendWolt := newOrderingApp(t, false)
	web, err := app.Web()
	if err != nil {
		t.Fatal(err)
	}
	id := app.Vault.AccountID("ann@example.test")
	if err := app.Store.Create(id, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := app.Sessions.LinkWithCookie(t.Context(), id, devwolt.DevRefreshToken, nil); err != nil {
		t.Fatal(err)
	}
	if err := app.Store.Update(id, func(r *accounts.Record) error {
		r.Settings.AddressID = "927c76a4ada7c8ed0fa75d89"
		return accounts.BeginAttempt(r, accounts.Attempt{Key: "k", Store: "8103c4446a50ecfeeda48265", StartedAt: time.Now()})
	}); err != nil {
		t.Fatal(err)
	}
	out, failed := tool(t, web, "update_basket", `{"store":"northside-market","lines":[{"item_id":"8d3adf81d8bd50a1bfaf646f","quantity":8}]}`)
	basket, _ := out["basket"].(map[string]any)
	if said, _ := basket["warning"].(string); failed || !strings.Contains(said, "may have gone through") || strings.Contains(said, "resolve_order") {
		t.Fatalf("failed %v: %v", failed, out)
	}
	if n := len(pretendWolt.Purchases()); n != 0 {
		t.Fatalf("%d purchases", n)
	}
}

func TestTheToolsAreToldWhenARecordThatCannotBeReadHoldsOrdering(t *testing.T) {
	app := newApp(t)
	damaged := filepath.Join(app.Config.DataDir, "accounts", "0123456789abcdef.json")
	if err := vault.WriteFileAtomic(damaged, []byte("damaged")); err != nil {
		t.Fatal(err)
	}
	var held *accounts.HeldError
	if err := app.Deps.OrderingHeld(app.Vault.AccountID("ann@example.test")); !errors.As(err, &held) {
		t.Fatalf("got %v", err)
	}
}

func TestTheOrderToolsSayWhatToDoWhenTheRecordCannotBeRead(t *testing.T) {
	app, pretendWolt := newOrderingApp(t, true)
	web, err := app.Web()
	if err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(app.Config.DataDir, "accounts", app.Vault.AccountID("ann@example.test")+".json")
	args := map[string]string{
		"prepare_order": `{"store":"northside-market"}`,
		"place_order":   `{"code":"ABCD","store_id":"8103c4446a50ecfeeda48265","total":{"amount":"15.50","currency":"EUR"}}`,
		"resolve_order": `{"store_id":"8103c4446a50ecfeeda48265","outcome":"ordered","evidence":"an email"}`,
	}
	says := func(name string, want ...string) {
		t.Helper()
		out, failed := tool(t, web, name, args[name])
		said, _ := out["error"].(string)
		// order_history cannot answer either while the record is like this.
		if !failed || strings.Contains(said, "Try again shortly") || strings.Contains(said, "order_history") {
			t.Errorf("%s: failed %v: %v", name, failed, out)
		}
		for _, s := range want {
			if !strings.Contains(said, s) {
				t.Errorf("%s: said %q, which lacks %q", name, said, s)
			}
		}
	}
	const orderedNothing, recordedNothing = "This call ordered nothing", "This call recorded nothing"
	const mayHave, look = "may have gone through", "check the order history in the Yandex Eats app before ordering again"
	link := "Link your Yandex account at " + app.Config.Site
	says("prepare_order", link)
	says("place_order", orderedNothing, mayHave, look, link)
	says("resolve_order", recordedNothing, mayHave, look, link)
	if err := vault.WriteFileAtomic(record, []byte("damaged")); err != nil {
		t.Fatal(err)
	}
	damaged := "cannot be read. Open " + app.Config.Site
	says("prepare_order", orderedNothing, mayHave, look, damaged)
	says("place_order", orderedNothing, mayHave, look, damaged)
	says("resolve_order", recordedNothing, mayHave, look, damaged)
	if n := len(pretendWolt.Purchases()); n != 0 {
		t.Fatalf("%d purchases", n)
	}
}

func TestAPreparedOrderIsPlacedOnceEvenWhenAskedTwice(t *testing.T) {
	app, pretendWolt := newOrderingApp(t, true)
	web, err := app.Web()
	if err != nil {
		t.Fatal(err)
	}
	id := app.Vault.AccountID("ann@example.test")
	if err := app.Store.Create(id, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := app.Sessions.LinkWithCookie(t.Context(), id, devwolt.DevRefreshToken, nil); err != nil {
		t.Fatal(err)
	}

	if out, failed := tool(t, web, "prepare_order", `{"store":"northside-market"}`); !failed {
		t.Fatalf("a person who has not turned ordering on got a quote: %v", out)
	}
	if out, failed := tool(t, web, "set_order_limit", `{"amount":"100","currency":"eur"}`); failed {
		t.Fatalf("limit: %v", out)
	}
	if err := app.Store.Update(id, func(r *accounts.Record) error {
		r.Settings.Ordering, r.Settings.AddressID = true, "927c76a4ada7c8ed0fa75d89"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if out, failed := tool(t, web, "find_stores", `{"query":"market"}`); failed {
		t.Fatalf("stores: %v", out)
	}
	if out, failed := tool(t, web, "search_items", `{"store":"northside-market","searches":["milk"]}`); failed {
		t.Fatalf("items: %v", out)
	}
	if out, failed := tool(t, web, "update_basket", `{"store":"northside-market","lines":[{"item_id":"8d3adf81d8bd50a1bfaf646f","quantity":8}]}`); failed {
		t.Fatalf("basket: %v", out)
	}

	q, failed := tool(t, web, "prepare_order", `{"store":"northside-market"}`)
	if failed {
		t.Fatalf("prepare: %v", q)
	}
	args, _ := json.Marshal(map[string]any{"code": q["code"], "store_id": q["store_id"], "total": q["total"]})
	var orderID any
	for i := range 2 {
		out, failed := tool(t, web, "place_order", string(args))
		if failed || out["status"] != "placed" || out["order_id"] == "" {
			t.Fatalf("place %d: %v %v", i, failed, out)
		}
		orderID = out["order_id"]
	}
	if n := len(pretendWolt.Purchases()); n != 1 {
		t.Fatalf("%d purchases were sent, want 1", n)
	}
	track, _ := json.Marshal(map[string]any{"order_id": orderID})
	for name, args := range map[string]string{"order_history": `{}`, "track_order": string(track)} {
		if out, failed := tool(t, web, name, args); failed {
			t.Errorf("%s: %v", name, out)
		}
	}
	reached := map[string]bool{}
	for _, c := range pretendWolt.Calls() {
		reached[c.Host] = true
	}
	if len(reached) != len(woltHosts) {
		t.Errorf("the flow must reach every host, and reached %v", reached)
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
	longest := 30*time.Second + order.DefaultSendTimeout
	if left := time.Until(send(p)); left <= longest || left > longest+time.Minute {
		t.Errorf("a call that was let in has %v to write its answer, and the longest takes %v", left, longest)
	}
	if until := send("no proof"); !until.IsZero() {
		t.Errorf("a refused request was given until %v", until)
	}
}
