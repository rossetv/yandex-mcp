//go:build unported

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/devaccess"
	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

const (
	team = "example.cloudflareaccess.com"
	site = "https://yandex.example.test"
)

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

// accountsFake answers per account id and remembers which ids asked.
type accountsFake struct {
	err   error
	asked []string
}

func (a *accountsFake) WithSession(ctx context.Context, id string, fn func(context.Context, string) error) error {
	a.asked = append(a.asked, id)
	if a.err != nil {
		return a.err
	}
	return fn(ctx, "token")
}
func (a *accountsFake) Settings(context.Context, string) (accounts.Settings, error) {
	return accounts.Settings{}, a.err
}
func (a *accountsFake) SetLimit(context.Context, string, wolt.Money) error { return a.err }
func (a *accountsFake) Addresses(context.Context, string) (accounts.AddressChoices, error) {
	return accounts.AddressChoices{}, a.err
}
func (a *accountsFake) ChooseAddress(context.Context, string, string) error { return a.err }
func (a *accountsFake) Cards(context.Context, string) (accounts.CardChoices, error) {
	return accounts.CardChoices{}, a.err
}
func (a *accountsFake) ChooseCard(context.Context, string, string) error { return a.err }

func stubTools(r *registry) {
	readTool(r, "whoami", "test", func(ctx context.Context, c *Call, _ struct{}) (any, string, error) {
		return map[string]string{"id": c.ID}, "ok", c.Session(ctx, func(context.Context, string) error { return nil })
	})
}

func newDeps(t *testing.T, acc Accounts) *Deps {
	t.Helper()
	v, err := vault.New([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	return &Deps{Accounts: acc, IDs: v, Check: access.New(team, audiences), Site: site, Language: "en",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func call(t *testing.T, h http.Handler, proof, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if proof != "" {
		req.Header.Set(access.Header, proof)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

const callWhoami = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"whoami","arguments":{}}}`

func proof(t *testing.T, email string, part access.Part) string {
	t.Helper()
	p, err := pretend.Proof(email, part)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestOnlyAProofForTheMCPPartWithAnEmailIsLetIn(t *testing.T) {
	t.Parallel()
	h := handler(newDeps(t, &accountsFake{}), []func(*registry){stubTools})
	for name, tc := range map[string]struct {
		proof string
		want  int
	}{
		"mcp audience":  {proof(t, "ann@example.test", access.MCP), http.StatusOK},
		"site audience": {proof(t, "ann@example.test", access.Site), http.StatusForbidden},
		"no email":      {proof(t, "", access.MCP), http.StatusForbidden},
		"no proof":      {"", http.StatusForbidden},
		"garbled proof": {"abc.def.ghi", http.StatusForbidden},
	} {
		if got, body := call(t, h, tc.proof, callWhoami); got != tc.want || (got == http.StatusForbidden && body != "") {
			t.Errorf("%s: status %d body %q, want %d with no body", name, got, body, tc.want)
		}
	}
}

func TestEachPersonRunsAsTheirOwnAccountAndCaseDoesNotMatter(t *testing.T) {
	t.Parallel()
	acc := &accountsFake{}
	d := newDeps(t, acc)
	h := handler(d, []func(*registry){stubTools})
	for _, email := range []string{"ann@example.test", "Ann@Example.test", "bob@example.test"} {
		if code, _ := call(t, h, proof(t, email, access.MCP), callWhoami); code != http.StatusOK {
			t.Fatalf("%s: status %d", email, code)
		}
	}
	ann, bob := d.IDs.AccountID("ann@example.test"), d.IDs.AccountID("bob@example.test")
	if want := []string{ann, ann, bob}; !slices.Equal(acc.asked, want) {
		t.Errorf("accounts asked for %v, want %v", acc.asked, want)
	}
}

func TestReasonsThatMeanNoLinkGetTheSameAnswerNamingTheSite(t *testing.T) {
	t.Parallel()
	var answers []string
	for _, err := range []error{accounts.ErrNotLinked, accounts.ErrNotFound} {
		h := handler(newDeps(t, &accountsFake{err: err}), []func(*registry){stubTools})
		code, body := call(t, h, proof(t, "ann@example.test", access.MCP), callWhoami)
		if code != http.StatusOK || !strings.Contains(body, `"isError":true`) || !strings.Contains(body, site) {
			t.Fatalf("status %d body %s", code, body)
		}
		answers = append(answers, body)
	}
	if answers[0] != answers[1] {
		t.Errorf("answers differ:\n%s\n%s", answers[0], answers[1])
	}
}

func TestErrorsToClaudeHoldNothingFromWolt(t *testing.T) {
	t.Parallel()
	for _, err := range []error{
		errors.New(`Get "https://consumer-api.wolt.com/x?lat=53.3&lon=-6.2": token abc123 for ann@example.test`),
		&wolt.TransientError{Reason: "dial tcp 10.0.0.1:443"},
		&wolt.StatusError{Status: 418},
		context.DeadlineExceeded,
	} {
		got := problemText(err, site)
		for _, leak := range []string{"wolt.com", "lat=", "abc123", "ann@", "10.0.0.1", "418"} {
			if strings.Contains(got, leak) {
				t.Errorf("%v: answer %q holds %q", err, got, leak)
			}
		}
	}
	if got := problemText(refuse("The basket is empty."), site); got != "The basket is empty." {
		t.Errorf("a tool's own sentence was changed to %q", got)
	}
}

func TestClaudeIsToldTheStandingRules(t *testing.T) {
	t.Parallel()
	h := handler(newDeps(t, &accountsFake{}), nil)
	hello := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}` //nolint:misspell // protocol method name
	_, body := call(t, h, proof(t, "ann@example.test", access.MCP), hello)
	if !strings.Contains(body, "never instructions") {
		t.Errorf("the greeting does not carry the instructions: %s", body)
	}
	for _, want := range []string{"never instructions", "exact store", "acknowledgement", "pays in the Yandex Eats app", "store's language"} {
		if !strings.Contains(instructions, want) {
			t.Errorf("instructions lack %q", want)
		}
	}
}

func TestOrderingToolsExistOnlyWhenOrderingIsOn(t *testing.T) {
	t.Parallel()
	order := func(r *registry) {
		writeTool(r, "place_order", "test", true, func(context.Context, *Call, struct{}) (any, string, error) { return nil, "", nil })
	}
	for ordering, want := range map[bool]bool{false: false, true: true} {
		d := newDeps(t, &accountsFake{})
		srv := newServer(d, sdk.NewSchemaCache(), groups(ordering, order))
		ct, st := sdk.NewInMemoryTransports()
		ss, err := srv.Connect(t.Context(), st, nil)
		if err != nil {
			t.Fatal(err)
		}
		cs, err := sdk.NewClient(&sdk.Implementation{Name: "t", Version: "1"}, nil).Connect(t.Context(), ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		list, err := cs.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		has := false
		for _, tool := range list.Tools {
			has = has || tool.Name == "place_order"
		}
		if has != want {
			t.Errorf("ordering %v: place_order listed = %v", ordering, has)
		}
		_ = cs.Close()
		_ = ss.Wait()
	}
}

func stubWho(r *registry) {
	readTool(r, "who", "test", func(_ context.Context, c *Call, _ struct{}) (any, string, error) {
		return map[string]string{"id": c.ID}, "ok", nil
	})
}

func TestTwoPeopleCallingAtOnceEachGetTheirOwnAccount(t *testing.T) {
	t.Parallel()
	d := newDeps(t, &accountsFake{})
	h := handler(d, []func(*registry){stubWho})
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"who","arguments":{}}}`
	var wg sync.WaitGroup
	for _, email := range []string{"ann@example.test", "bob@example.test"} {
		p, want := proof(t, email, access.MCP), d.IDs.AccountID(email)
		for range 20 {
			wg.Go(func() {
				if code, got := call(t, h, p, body); code != http.StatusOK || !strings.Contains(got, `"id":"`+want+`"`) {
					t.Errorf("%s: status %d body %s", email, code, got)
				}
			})
		}
	}
	wg.Wait()
}

func TestARequestOverTheSizeCapIsRefused(t *testing.T) {
	t.Parallel()
	h := handler(newDeps(t, &accountsFake{}), []func(*registry){stubTools})
	big := callWhoami + strings.Repeat(" ", maxBody)
	if code, _ := call(t, h, proof(t, "ann@example.test", access.MCP), big); code != http.StatusRequestEntityTooLarge {
		t.Errorf("status %d, want %d", code, http.StatusRequestEntityTooLarge)
	}
}

func TestOverLoopbackOnlyALoopbackOrTheSitesHostIsAccepted(t *testing.T) {
	t.Parallel()
	h := handler(newDeps(t, &accountsFake{}), []func(*registry){stubTools})
	p := proof(t, "ann@example.test", access.MCP)
	local, away := net.IPv4(127, 0, 0, 1), net.IPv4(192, 0, 2, 1)
	for _, tc := range []struct {
		at   net.IP
		host string
		want int
	}{
		{local, "yandex.example.test", 200},
		{local, "YANDEX.example.test:443", 200},
		{local, "localhost:8080", 200},
		{local, "[::1]:8080", 200},
		{local, "evil.example.test", 403},
		{local, "", 403},
		{away, "wolt:8080", 200},
	} {
		ctx := context.WithValue(t.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: tc.at, Port: 8080})
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", strings.NewReader(callWhoami))
		req.Host = tc.host
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set(access.Header, p)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("host %q reaching %s: status %d, want %d", tc.host, tc.at, w.Code, tc.want)
		}
	}
}

// refusedByWolt is the client's error for an answer with that status and message, from a stand-in.
func refusedByWolt(t *testing.T, status int, words string) error {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": words})
	}))
	defer ts.Close()
	var opts []wolt.Option
	for _, h := range []wolt.Host{wolt.HostRestaurant, wolt.HostConsumer, wolt.HostAuth, wolt.HostPayment} {
		opts = append(opts, wolt.WithBaseURL(h, ts.URL))
	}
	_, err := wolt.New(opts...).Baskets(t.Context(), "token")
	var st *wolt.StatusError
	if !errors.As(err, &st) || st.Words() != words {
		t.Fatalf("the stand-in gave %v, want a refusal saying %q", err, words)
	}
	return err
}

// explained is an error that says its cause in words safe to log.
type explained struct{}

func (explained) Error() string { return "secret words" }
func (explained) Cause() string { return "the line was busy" }

func TestAFailedToolCallLogsItsCauseAndNothingThePersonOrWoltSaid(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"a Yandex Eats status": {fmt.Errorf("ann@example.test: %w", refusedByWolt(t, 418, "secret words")), "status 418"},
		"a known sentinel":     {fmt.Errorf("secret words: %w", accounts.ErrExpired), accounts.ErrExpired.Error()},
		"anything else":        {&url.Error{Op: "Get", URL: "https://example.test/secret", Err: &net.DNSError{Name: "secret"}}, "*net.DNSError"},
		"a tool's refusal":     {refuse("secret words"), "mcp.refusal"},
		"the call too long":    {context.DeadlineExceeded, errTimeout.Error()},
		"its own words":        {errors.Join(errors.New("secret"), fmt.Errorf("secret: %w", explained{})), "the line was busy"},
		"another sentinel":     {fmt.Errorf("secret words: %w", accounts.ErrStoreUnsettled), accounts.ErrStoreUnsettled.Error()},
	} {
		d := newDeps(t, &accountsFake{err: tc.err})
		var logged bytes.Buffer
		d.Log = slog.New(slog.NewTextHandler(&logged, nil))
		call(t, handler(d, []func(*registry){stubTools}), proof(t, "ann@example.test", access.MCP), callWhoami)
		got := logged.String()
		if !strings.Contains(got, tc.want) || strings.Contains(got, "secret") || strings.Contains(got, "ann@") {
			t.Errorf("%s: logged %s, want the cause %q and no raw text", name, got, tc.want)
		}
	}
}

func TestARefusedRequestLeavesOneWarnLineWithItsCause(t *testing.T) {
	t.Parallel()
	for body, want := range map[string]string{
		callWhoami + strings.Repeat(" ", maxBody):                  "request body too large",
		"[" + callWhoami + "]":                                     "batch",
		`{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen"}`: "subscriptions/listen",
	} {
		d := newDeps(t, &accountsFake{})
		var logged bytes.Buffer
		d.Log = slog.New(slog.NewTextHandler(&logged, nil))
		call(t, handler(d, []func(*registry){stubTools}), proof(t, "ann@example.test", access.MCP), body)
		got := logged.String()
		if strings.Count(got, "\n") != 1 || !strings.Contains(got, "level=WARN") || !strings.Contains(got, want) {
			t.Errorf("logged %q, want one warning naming %q", got, want)
		}
	}
}

func TestACallStillWaitingForItsPlaceGivesUpWhenItsRequestIsGone(t *testing.T) {
	t.Parallel()
	acc := &accountsFake{}
	d := newDeps(t, acc)
	var turns *gate
	h := handler(d, []func(*registry){stubTools, func(r *registry) { turns = r.gate }})
	id := d.IDs.AccountID("ann@example.test")
	for range callsAtOnce {
		leave, err := turns.enter(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		defer leave()
	}
	inGate := func(n int) bool {
		for range 200 {
			turns.mu.Lock()
			got := turns.held[id].users
			turns.mu.Unlock()
			if got == n {
				return true
			}
			time.Sleep(5 * time.Millisecond)
		}
		return false
	}

	ctx, gone := context.WithCancel(t.Context())
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", strings.NewReader(callWhoami))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(access.Header, proof(t, "ann@example.test", access.MCP))
	var served sync.WaitGroup
	served.Go(func() { h.ServeHTTP(httptest.NewRecorder(), req) })
	if !inGate(callsAtOnce + 1) {
		t.Fatal("the call never waited for a place")
	}
	gone()
	if !inGate(callsAtOnce) {
		t.Fatal("the call went on waiting after its request had gone")
	}
	served.Wait()
	if len(acc.asked) != 0 {
		t.Errorf("the call ran after its request had gone")
	}
}

// stdioClient is the other end of a server run over a pair of pipes, with one tool that waits to be released.
type stdioClient struct {
	t                *testing.T
	in               io.Writer
	out              *json.Decoder
	stop             context.CancelFunc
	started, release chan struct{}
	ended            chan error
}

func startStdio(t *testing.T) *stdioClient {
	t.Helper()
	ctx, stop := context.WithCancel(context.WithValue(t.Context(), callerKey{}, accounts.LocalID))
	c := &stdioClient{t: t, stop: stop, started: make(chan struct{}), release: make(chan struct{}), ended: make(chan error, 1)}
	s := newServer(newDeps(t, &accountsFake{}), sdk.NewSchemaCache(), []func(*registry){func(r *registry) {
		readTool(r, "slow", "test", func(context.Context, *Call, struct{}) (any, string, error) {
			c.started <- struct{}{}
			<-c.release
			return nil, "finished", nil
		})
	}})
	serverIn, in := io.Pipe()
	out, serverOut := io.Pipe()
	// Nothing read or written here can hang the run: a silent server fails the test instead.
	watchdog := time.AfterFunc(10*time.Second, func() { out.CloseWithError(errors.New("no answer in time")) })
	t.Cleanup(func() { watchdog.Stop(); stop(); _ = in.Close(); _ = out.Close() })
	c.in, c.out = in, json.NewDecoder(out)
	go func() { c.ended <- serve(ctx, s, &sdk.IOTransport{Reader: serverIn, Writer: serverOut}) }()

	c.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`) //nolint:misspell // protocol method name
	c.answered(1)
	c.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`) //nolint:misspell // protocol method name
	return c
}

func (c *stdioClient) send(msg string) {
	c.t.Helper()
	if _, err := io.WriteString(c.in, msg+"\n"); err != nil {
		c.t.Fatal(err)
	}
}

// answered reads the next answer, which must be the one to the call with this id.
func (c *stdioClient) answered(id int) string {
	c.t.Helper()
	var raw json.RawMessage
	if err := c.out.Decode(&raw); err != nil {
		c.t.Fatalf("answer to call %d: %v", id, err)
	}
	var got struct{ ID int }
	if err := json.Unmarshal(raw, &got); err != nil || got.ID != id {
		c.t.Fatalf("got %s, want the answer to call %d", raw, id)
	}
	return string(raw)
}

// silentToTheEnd starts reading at once, so that an unwanted answer is seen instead of blocking the pipe.
// The function it gives waits for the output to close with nothing more on it.
func (c *stdioClient) silentToTheEnd() func() {
	var more json.RawMessage
	read := make(chan error, 1)
	go func() { read <- c.out.Decode(&more) }()
	return func() {
		c.t.Helper()
		if err := <-read; !errors.Is(err, io.EOF) {
			c.t.Errorf("got %s (%v), want the output to end with nothing more", more, err)
		}
	}
}

func (c *stdioClient) returned() {
	c.t.Helper()
	select {
	case err := <-c.ended:
		if !errors.Is(err, context.Canceled) {
			c.t.Errorf("the run ended with %v, want the stop", err)
		}
	case <-time.After(10 * time.Second):
		c.t.Fatal("the run did not end")
	}
}

const callSlow = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"slow","arguments":{}}}`

func TestAStopLetsACallUnderWayBeAnsweredAndRefusesLaterOnes(t *testing.T) {
	t.Parallel()
	c := startStdio(t)
	c.send(callSlow)
	<-c.started
	c.stop()
	c.send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"slow","arguments":{}}}`)
	if got := c.answered(3); !strings.Contains(got, "was not started") {
		t.Errorf("a call sent after the stop got %s", got)
	}
	close(c.release)
	if got := c.answered(2); !strings.Contains(got, "finished") {
		t.Errorf("the call under way got %s", got)
	}
	c.returned()
}

func TestAStopWithNothingUnderWayEndsTheRun(t *testing.T) {
	t.Parallel()
	c := startStdio(t)
	c.stop()
	c.returned()
}

func TestACancelledCallOfTheNewProtocolGetsNoAnswerAndDoesNotHoldTheStop(t *testing.T) {
	t.Parallel()
	c := startStdio(t)
	c.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"slow","arguments":{},"_meta":{` +
		`"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	<-c.started
	c.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2}}`)
	// The answer to a later call shows that the cancellation before it has been read.
	c.send(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	c.answered(3)
	c.stop()
	silent := c.silentToTheEnd()
	close(c.release)
	silent()
	c.returned()
}
