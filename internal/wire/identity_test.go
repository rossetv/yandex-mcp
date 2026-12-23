//go:build unported

package wire

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/config"
	"github.com/rossetv/yandex-mcp/internal/devwolt"
	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

const (
	identityAddress  = "927c76a4ada7c8ed0fa75d89"
	identityBasket   = `{"store":"northside-market","lines":[{"item_id":"8d3adf81d8bd50a1bfaf646f","quantity":8}]}`
	identityPurchase = "/v2/purchases"
	identityToken    = "/v1/wauth2/access_token"
	identityReason   = "Payment authorization failed"
)

// identityPerson is one person of the server; browser is nil for one whose browser is not known.
type identityPerson struct {
	email, signIn string
	browser       *accounts.Browser
}

func identityAnn() identityPerson {
	return identityPerson{"ann@example.test", "identity-sign-in-ann", &accounts.Browser{
		UserAgent: "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/150.0.0.0 Safari/537.36 AnnsBrowser",
		Language:  "en-GB", ScreenWidth: 2560, ScreenHeight: 1440, ColorDepth: 30, TimeZoneOffset: -180,
		Brands: `"Chromium";v="150"`, Mobile: "?0", Platform: `"Linux"`,
	}}
}

func identityBob() identityPerson {
	return identityPerson{"bob@example.test", "identity-sign-in-bob", &accounts.Browser{
		UserAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:140.0) Gecko/20100101 Firefox/140.0 BobsBrowser",
		Language:  "en-US", ScreenWidth: 1366, ScreenHeight: 768, ColorDepth: 32, TimeZoneOffset: 300,
	}}
}

// identityRig is the server as New builds it, with every request that leaves it on record.
type identityRig struct {
	app  *App
	web  http.Handler
	wolt *devwolt.Server

	// echo makes the stand-in's reason for a failed payment name the device and browser it saw.
	echo bool

	mu       sync.Mutex
	pictures []http.Header
	answers  []string // every answer a tool gave
}

// RoundTrip is the picture server: it notes what was asked with and gives a small picture.
func (r *identityRig) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.pictures = append(r.pictures, req.Header.Clone())
	r.mu.Unlock()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, 2, 2))); err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(&b), Request: req}, nil
}

// echoing adds to the reason of a failed payment the last order's device id, whole in capitals and
// bare, and the user agent asked with.
func (r *identityRig) echoing(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, req)
		body := rec.Body.Bytes()
		if sent := r.wolt.Purchases(); r.echo && len(sent) > 0 {
			var b identityBody
			_ = json.Unmarshal(sent[len(sent)-1], &b)
			words := identityReason + " " + strings.ToUpper(b.Device) + " " + strings.TrimPrefix(b.Device, "rjs-") + " " + req.UserAgent()
			body = bytes.ReplaceAll(body, []byte(identityReason), []byte(words))
		}
		maps.Copy(w.Header(), rec.Header())
		w.WriteHeader(rec.Code)
		_, _ = w.Write(body)
	})
}

// identityPictures serves the stand-in's picture addresses from a host the picture fetcher allows.
func identityPictures(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		maps.Copy(w.Header(), rec.Header())
		w.WriteHeader(rec.Code)
		_, _ = w.Write(bytes.ReplaceAll(rec.Body.Bytes(), []byte("images.example"), []byte("imageproxy.wolt.com")))
	})
}

func newIdentityRig(t *testing.T, clientVersion string) *identityRig {
	t.Helper()
	cfg := identityConfig(t)
	cfg.ClientVersion = clientVersion
	return startIdentityRig(t, cfg)
}

// identityConfig is the settings of a web server with ordering on, in a folder of its own.
func identityConfig(t *testing.T) config.Config {
	t.Helper()
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	if err := vault.GenerateKeyFile(key); err != nil {
		t.Fatal(err)
	}
	return config.Config{Mode: config.Web, Site: "https://yandex.example.test", Team: team,
		AudienceSite: audiences[access.Site], AudienceMCP: audiences[access.MCP], Language: "en", MaxAccounts: 5,
		IdleAfter: time.Hour, PurgeAfter: 2 * time.Hour, DataDir: dir, KeyFile: key, Ordering: true, QuoteTTL: 5 * time.Minute}
}

// startIdentityRig builds the server from cfg, with Yandex Eats and the picture server stood in for.
func startIdentityRig(t *testing.T, cfg config.Config) *identityRig {
	t.Helper()
	r := &identityRig{wolt: devwolt.New(devwolt.Options{SignInTokens: []string{identityAnn().signIn, identityBob().signIn}})}
	opts := []wolt.Option{wolt.WithLimiter(wolt.NewLimiter(1000, 1000, time.Now))}
	for h, name := range woltHosts {
		fake := httptest.NewServer(identityPictures(r.echoing(asHost(t, name, r.wolt))))
		t.Cleanup(fake.Close)
		opts = append(opts, wolt.WithBaseURL(h, fake.URL))
	}
	var err error
	if r.app, err = New(cfg, Options{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Wolt: opts, Pictures: r}); err != nil {
		t.Fatal(err)
	}
	if r.web, err = r.app.Web(); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *identityRig) account(p identityPerson) string { return r.app.Vault.AccountID(p.email) }

func (r *identityRig) record(t *testing.T, p identityPerson) accounts.Record {
	t.Helper()
	rec, err := r.app.Store.Get(r.account(p))
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func (r *identityRig) update(t *testing.T, p identityPerson, change func(*accounts.Record)) {
	t.Helper()
	if err := r.app.Store.Update(r.account(p), func(rec *accounts.Record) error {
		change(rec)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// link links p from their browser and lets them order.
func (r *identityRig) link(t *testing.T, p identityPerson) {
	t.Helper()
	if err := r.app.Store.Create(r.account(p), time.Now()); err != nil {
		t.Fatal(err)
	}
	link := "https://wolt.com/en/me/magic_login?token=" + p.signIn
	if err := r.app.Sessions.LinkWithSignInLink(t.Context(), r.account(p), link, p.browser); err != nil {
		t.Fatal(err)
	}
	r.update(t, p, func(rec *accounts.Record) {
		rec.Settings.Ordering, rec.Settings.AddressID = true, identityAddress
		rec.Settings.Limit = &wolt.Money{Amount: 10000, Currency: "EUR"}
	})
}

// request sends p's message to the tools and keeps the answer.
func (r *identityRig) request(t *testing.T, p identityPerson, message string) []byte {
	t.Helper()
	proof, err := pretend.Proof(p.email, access.MCP)
	if err != nil {
		t.Fatal(err)
	}
	w := do(t, r.web, "POST", "/mcp", message, proof)
	r.answers = append(r.answers, w.Body.String())
	return w.Body.Bytes()
}

// call calls one tool as p, which must succeed, and gives its structured answer.
func (r *identityRig) call(t *testing.T, p identityPerson, name, args string) map[string]any {
	t.Helper()
	raw := r.request(t, p, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
	var a struct {
		Result struct {
			IsError    bool           `json:"isError"`
			Structured map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &a); err != nil || a.Result.IsError || a.Result.Structured == nil {
		t.Fatalf("%s as %s: %v: %.600s", name, p.email, err, raw)
	}
	return a.Result.Structured
}

// order fills p's basket, prepares it and places it, and gives the answer to the placing.
func (r *identityRig) order(t *testing.T, p identityPerson) map[string]any {
	t.Helper()
	r.call(t, p, "update_basket", identityBasket)
	q := r.call(t, p, "prepare_order", `{"store":"northside-market"}`)
	args, err := json.Marshal(map[string]any{"code": q["code"], "store_id": q["store_id"], "total": q["total"]})
	if err != nil {
		t.Fatal(err)
	}
	return r.call(t, p, "place_order", string(args))
}

// everyTool drives every tool the server lists, and the page that lists addresses and cards, as p.
func (r *identityRig) everyTool(t *testing.T, p identityPerson) {
	t.Helper()
	var listed struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(r.request(t, p, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), &listed); err != nil {
		t.Fatal(err)
	}
	called := map[string]bool{}
	call := func(name, args string) map[string]any {
		t.Helper()
		called[name] = true
		return r.call(t, p, name, args)
	}

	call("set_order_limit", `{"amount":"100","currency":"EUR"}`)
	call("find_stores", `{"query":"market"}`)
	call("search_items", `{"store":"northside-market","searches":["milk"]}`)
	call("get_item_images", `{"store":"northside-market","item_ids":["8d3adf81d8bd50a1bfaf646f"]}`)
	call("update_basket", identityBasket)
	call("view_baskets", `{}`)

	proof, err := pretend.Proof(p.email, access.Site)
	if err != nil {
		t.Fatal(err)
	}
	before := len(r.wolt.Calls())
	if w := do(t, r.web, "GET", "/", "", proof); w.Code != http.StatusOK {
		t.Fatalf("page: %d", w.Code)
	}
	var page []string
	for _, c := range r.wolt.Calls()[before:] {
		page = append(page, c.Path)
	}
	for _, path := range []string{"/v2/delivery/info", "/v1/payment-methods/checkout"} {
		if !slices.Contains(page, path) {
			t.Fatalf("the page did not ask for %s: %v", path, page)
		}
	}

	called["prepare_order"], called["place_order"] = true, true
	placed := r.order(t, p)
	if placed["status"] != "placed" {
		t.Fatalf("place: %v", placed)
	}
	call("order_history", `{}`)
	track, err := json.Marshal(map[string]any{"order_id": placed["order_id"]})
	if err != nil {
		t.Fatal(err)
	}
	call("track_order", string(track))

	// resolve_order is for an order whose answer says nothing of what became of it.
	r.wolt.FailNext(identityPurchase, http.StatusServiceUnavailable)
	lost := r.order(t, p)
	if lost["status"] == "placed" {
		t.Fatalf("the failed order was placed: %v", lost)
	}
	call("resolve_order", `{"store_id":"8103c4446a50ecfeeda48265","outcome":"ordered","evidence":"an order email"}`)

	call("update_basket", identityBasket)
	call("clear_baskets", `{"all":true}`)

	for _, tool := range listed.Result.Tools {
		if !called[tool.Name] {
			t.Errorf("%s is listed and was not driven", tool.Name)
		}
	}
}

// identitySentAs checks that every call went out with the user agent, and every call but a token one
// with the client id too, under one session id, and gives that session id. A browser names no web app
// ids when it asks for a token, so neither may one of those calls.
func identitySentAs(t *testing.T, calls []devwolt.Call, userAgent, clientID string) string {
	t.Helper()
	if len(calls) == 0 || clientID == "" {
		t.Fatalf("%d calls, client id %q", len(calls), clientID)
	}
	session := ""
	for _, c := range calls {
		if got := c.Header.Get("User-Agent"); got != userAgent {
			t.Errorf("%s %s: user agent %q, want %q", c.Method, c.Path, got, userAgent)
		}
		client, id := c.Header.Get("X-Wolt-Web-Clientid"), c.Header.Get("W-Wolt-Session-Id")
		if c.Path == identityToken {
			if client != "" || id != "" {
				t.Errorf("%s: a token call named client id %q and session id %q", c.Path, client, id)
			}
			continue
		}
		if session == "" {
			session = id
		}
		if client != clientID {
			t.Errorf("%s %s: client id %q, want %q", c.Method, c.Path, client, clientID)
		}
		if id == "" || id != session {
			t.Errorf("%s %s: session id %q, want %q", c.Method, c.Path, id, session)
		}
	}
	return session
}

// identityBody is what an order body says of the browser and device.
type identityBody struct {
	Browser wolt.BrowserInfo `json:"browser_info"`
	Device  string           `json:"ravelin_device_id"`
}

func (r *identityRig) lastOrderBody(t *testing.T) identityBody {
	t.Helper()
	sent := r.wolt.Purchases()
	if len(sent) == 0 {
		t.Fatal("no order was sent")
	}
	var b identityBody
	if err := json.Unmarshal(sent[len(sent)-1], &b); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestIdentityOfTwoPeopleStaysTheirOwnAcrossEveryTool(t *testing.T) {
	r := newIdentityRig(t, "")
	people := []identityPerson{identityAnn(), identityBob()}
	sessions := map[string]string{}
	since := func(from int) []devwolt.Call { return r.wolt.Calls()[from:] }
	// Both link before either shops, so that a server holding on to the last browser seen is caught.
	linked := map[string][]devwolt.Call{}
	for _, p := range people {
		from := len(r.wolt.Calls())
		r.link(t, p)
		linked[p.email] = since(from)
	}
	for _, p := range people {
		from := len(r.wolt.Calls())
		r.everyTool(t, p)
		calls := append(linked[p.email], since(from)...)
		sessions[p.email] = identitySentAs(t, calls, p.browser.UserAgent, r.record(t, p).ClientID)
	}
	if sessions[people[0].email] == sessions[people[1].email] {
		t.Error("two people share a session id")
	}
}

func TestIdentityIsOneAcrossThePricingConsentAndPurchaseOfAnOrder(t *testing.T) {
	r := newIdentityRig(t, "")
	ann := identityAnn()
	r.link(t, ann)
	from := len(r.wolt.Calls())
	r.order(t, ann)

	calls := r.wolt.Calls()[from:]
	var order []devwolt.Call
	seen := map[string]bool{}
	for _, c := range calls {
		if c.Path == "/order-xp/web/v2/pages/checkout" || c.Path == "/v1/post-checkout-config" || c.Path == identityPurchase {
			order = append(order, c)
			seen[c.Path] = true
		}
		if got := c.Header.Get("X-Adyen-Checkout-Sdk-Version"); (got != "") != (c.Path == identityPurchase) {
			t.Errorf("%s: checkout SDK version %q", c.Path, got)
		}
	}
	if len(seen) != 3 {
		t.Fatalf("want pricing, consent check and purchase, saw %v", seen)
	}
	identitySentAs(t, order, ann.browser.UserAgent, r.record(t, ann).ClientID)

	b := ann.browser
	want := wolt.BrowserInfo{ColorDepth: b.ColorDepth, Language: b.Language, ScreenHeight: b.ScreenHeight,
		ScreenWidth: b.ScreenWidth, TimeZoneOffset: b.TimeZoneOffset, UserAgent: b.UserAgent}
	if got := r.lastOrderBody(t).Browser; got != want {
		t.Errorf("browser_info %+v, want %+v", got, want)
	}
}

func TestIdentityOfSomeoneWithNoRecordedBrowserIsTheStandardOne(t *testing.T) {
	r := newIdentityRig(t, "")
	ann := identityAnn()
	ann.browser = nil
	r.link(t, ann)
	r.order(t, ann)

	std := wolt.Standard(time.Now())
	identitySentAs(t, r.wolt.Calls(), std.Browser.UserAgent, r.record(t, ann).ClientID)
	for _, c := range r.wolt.Calls() {
		if got := c.Header.Get("Sec-Ch-Ua"); got != std.Brands {
			t.Errorf("%s: brands %q", c.Path, got)
		}
	}
	want := std.Browser
	want.Language = "en"
	if got := r.lastOrderBody(t).Browser; got != want {
		t.Errorf("browser_info %+v, want %+v", got, want)
	}
}

func TestIdentityOfAPastedDeviceReplacesTheLoginsUntilCleared(t *testing.T) {
	r := newIdentityRig(t, "")
	ann := identityAnn()
	r.link(t, ann)
	device := func() string {
		t.Helper()
		r.order(t, ann)
		return r.lastOrderBody(t).Device
	}
	own := device()
	const pasted = "rjs-00000000-0000-4000-8000-00000000000a"
	r.update(t, ann, func(rec *accounts.Record) { rec.Pasted = &accounts.PastedDevice{ID: pasted, SavedAt: time.Now()} })
	if got := device(); got != pasted {
		t.Errorf("with a pasted id the order was sent from %q", got)
	}
	r.update(t, ann, func(rec *accounts.Record) { rec.Pasted = nil })
	if got := device(); got != own || got == "" {
		t.Errorf("with the pasted id cleared the order was sent from %q, want %q", got, own)
	}
}

func TestIdentityGoesWithATokenRefresh(t *testing.T) {
	r := newIdentityRig(t, "")
	ann, bob := identityAnn(), identityBob()
	r.link(t, ann)
	r.link(t, bob)
	for name, due := range map[string]struct {
		age   func(*accounts.Session)
		renew func()
	}{
		"for a call": {
			func(s *accounts.Session) { s.ExpiresAt = time.Now().Add(-time.Hour) },
			func() { r.call(t, ann, "find_stores", `{"query":"market"}`) },
		},
		"to keep it alive": {
			func(s *accounts.Session) { s.RefreshedAt = time.Now().Add(-48 * time.Hour) },
			func() { r.app.Sessions.Sweep(t.Context()) },
		},
	} {
		r.update(t, ann, func(rec *accounts.Record) { due.age(rec.Session) })
		from := len(r.wolt.Calls())
		due.renew()
		calls := r.wolt.Calls()[from:]
		if !slices.ContainsFunc(calls, func(c devwolt.Call) bool { return c.Path == identityToken }) {
			t.Fatalf("%s: no refresh: %v", name, calls)
		}
		identitySentAs(t, calls, ann.browser.UserAgent, r.record(t, ann).ClientID)
	}
}

func TestIdentityGoesWithAPictureFetch(t *testing.T) {
	r := newIdentityRig(t, "")
	people := []identityPerson{identityAnn(), identityBob()}
	for _, p := range people {
		r.link(t, p)
	}
	for i, p := range people {
		r.call(t, p, "get_item_images", `{"store":"northside-market","item_ids":["8d3adf81d8bd50a1bfaf646f"]}`)
		if len(r.pictures) != i+1 {
			t.Fatalf("%d pictures were fetched, want %d", len(r.pictures), i+1)
		}
		if got := r.pictures[i].Get("User-Agent"); got != p.browser.UserAgent {
			t.Errorf("%s's picture was asked for as %q", p.email, got)
		}
	}
}

func TestIdentityNamesTheConfiguredWebAppVersionOrTheBuiltInOne(t *testing.T) {
	const configured = "9.8.7-test"
	for _, set := range []string{configured, ""} {
		r := newIdentityRig(t, set)
		ann := identityAnn()
		r.link(t, ann)
		r.order(t, ann)
		calls := r.wolt.Calls()
		want := set
		if want == "" {
			want = calls[slices.IndexFunc(calls, func(c devwolt.Call) bool { return c.Path != identityToken })].Header.Get("Client-Version")
			if want == "" || want == configured {
				t.Fatalf("built-in version %q", want)
			}
		}
		for _, c := range calls {
			if c.Path == identityToken {
				continue
			}
			if a, b := c.Header.Get("Client-Version"), c.Header.Get("ClientVersionNumber"); a != want || b != want {
				t.Errorf("configured %q, %s: versions %q and %q, want %q", set, c.Path, a, b, want)
			}
		}
	}
}

func TestIdentityIsNeverInAToolAnswer(t *testing.T) {
	r := newIdentityRig(t, "")
	ann, bob := identityAnn(), identityBob()
	r.link(t, ann)
	r.link(t, bob)
	const pasted = "rjs-00000000-0000-4000-8000-00000000000b"
	r.update(t, bob, func(rec *accounts.Record) { rec.Pasted = &accounts.PastedDevice{ID: pasted, SavedAt: time.Now()} })
	r.everyTool(t, ann)
	r.everyTool(t, bob)
	// Yandex Eats' words for a failed payment are passed on, so make them name the device and the browser.
	r.wolt.SetPurchaseMode(devwolt.PurchaseUnpaid)
	r.echo = true
	for _, p := range []identityPerson{ann, bob} {
		for what, a := range map[string]map[string]any{"place_order": r.order(t, p), "order_history": r.call(t, p, "order_history", `{}`)} {
			if answer, err := json.Marshal(a); err != nil || !bytes.Contains(answer, []byte(identityReason)) {
				t.Fatalf("%s as %s does not pass on why the payment failed: %s", what, p.email, answer)
			}
		}
	}

	secrets := map[string]bool{ann.browser.UserAgent: true, bob.browser.UserAgent: true, pasted: true}
	for _, p := range []identityPerson{ann, bob} {
		rec := r.record(t, p)
		secrets[rec.ClientID] = true
		for _, id := range rec.Devices {
			secrets[strings.TrimPrefix(id, "rjs-")] = true
		}
	}
	for _, c := range r.wolt.Calls() {
		if id := c.Header.Get("W-Wolt-Session-Id"); id != "" {
			secrets[id] = true
		}
	}
	// Both user agents, both client ids, both session ids, ann's device id and bob's pasted one.
	if len(secrets) != 8 || secrets[""] {
		t.Fatalf("looking for %d values: %v", len(secrets), secrets)
	}
	for _, answer := range r.answers {
		for secret := range secrets {
			if strings.Contains(strings.ToLower(answer), strings.ToLower(secret)) {
				t.Errorf("an answer holds %q: %.600s", secret, answer)
			}
		}
	}
}

func TestIdentityOnAServerInAnotherLanguageIsTheWholeHeaderSetOfEachKindOfRequest(t *testing.T) {
	cfg := identityConfig(t)
	cfg.Language, cfg.ClientVersion = "de", "9.8.7-test"
	r := startIdentityRig(t, cfg)
	ann := identityAnn()
	r.link(t, ann)
	rec := r.record(t, ann)
	// What the browser itself puts on every request.
	browser := func(dest, mode string, more map[string]string) http.Header {
		h := http.Header{}
		for name, value := range map[string]string{
			"User-Agent": ann.browser.UserAgent, "Accept-Language": "de", "Referer": "https://wolt.com/",
			"Sec-Ch-Ua": ann.browser.Brands, "Sec-Ch-Ua-Mobile": ann.browser.Mobile, "Sec-Ch-Ua-Platform": ann.browser.Platform,
			"Sec-Fetch-Dest": dest, "Sec-Fetch-Mode": mode, "Sec-Fetch-Site": "same-site",
		} {
			h.Set(name, value)
		}
		for name, value := range more {
			h.Set(name, value)
		}
		return h
	}
	same := func(kind string, got, want http.Header) {
		t.Helper()
		if !maps.EqualFunc(got, want, slices.Equal) {
			t.Errorf("%s went out with\n%v\nwant\n%v", kind, got, want)
		}
	}

	linking := r.wolt.Calls()
	i := slices.IndexFunc(linking, func(c devwolt.Call) bool { return c.Path == identityToken })
	if i < 0 {
		t.Fatalf("linking made no token call: %v", linking)
	}
	token := linking[i].Header
	same("a token call", token, browser("empty", "cors", map[string]string{
		"Origin": "https://wolt.com", "Accept": "application/json", "Accept-Encoding": "gzip",
		"Content-Type": "application/x-www-form-urlencoded", "Content-Length": token.Get("Content-Length"),
	}))

	from := len(r.wolt.Calls())
	if _, err := r.app.Sessions.Addresses(t.Context(), r.account(ann)); err != nil {
		t.Fatal(err)
	}
	calls := r.wolt.Calls()[from:]
	if len(calls) != 1 {
		t.Fatalf("listing addresses made %d calls: %v", len(calls), calls)
	}
	session := calls[0].Header.Get("W-Wolt-Session-Id")
	if session == "" || rec.ClientID == "" {
		t.Fatalf("session id %q, client id %q", session, rec.ClientID)
	}
	same("an API call", calls[0].Header, browser("empty", "cors", map[string]string{
		"Origin": "https://wolt.com", "Accept": "application/json, text/plain, */*", "Accept-Encoding": "gzip",
		"Platform": "Web", "App-Language": "de", "App-Currency-Format": "wqQxLDIzNC41Ng==",
		"Client-Version": "9.8.7-test", "ClientVersionNumber": "9.8.7-test",
		"X-Wolt-Web-Clientid": rec.ClientID, "W-Wolt-Session-Id": session,
		"Authorization": "Bearer " + rec.Session.Access,
	}))

	r.call(t, ann, "get_item_images", `{"store":"northside-market","item_ids":["8d3adf81d8bd50a1bfaf646f"]}`)
	if len(r.pictures) != 1 {
		t.Fatalf("%d pictures were fetched, want 1", len(r.pictures))
	}
	same("a picture fetch", r.pictures[0], browser("image", "no-cors", nil))
}

func TestIdentityOfABrowserThatSendsNoClientHintsGoesOutWithNone(t *testing.T) {
	r := newIdentityRig(t, "")
	bob := identityBob() // a Firefox
	r.link(t, bob)
	r.order(t, bob)
	r.call(t, bob, "get_item_images", `{"store":"northside-market","item_ids":["8d3adf81d8bd50a1bfaf646f"]}`)
	calls := r.wolt.Calls()
	if !slices.ContainsFunc(calls, func(c devwolt.Call) bool { return c.Path == identityToken }) || len(r.pictures) != 1 {
		t.Fatalf("want a token call and one picture, saw %d pictures and %v", len(r.pictures), calls)
	}
	sent := slices.Clone(r.pictures)
	for _, c := range calls {
		sent = append(sent, c.Header)
	}
	for _, h := range sent {
		if got := h.Get("User-Agent"); got != bob.browser.UserAgent {
			t.Errorf("a request went out as %q", got)
		}
		for name := range h {
			if strings.HasPrefix(name, "Sec-Ch-Ua") {
				t.Errorf("a request carries %s: %q", name, h[name])
			}
		}
	}
}

func TestIdentityNamesTheWebAppVersionThatTheEnvironmentSets(t *testing.T) {
	// The settings of whoever runs the tests must not get in.
	for _, pair := range os.Environ() {
		if name, _, _ := strings.Cut(pair, "="); strings.HasPrefix(name, "YANDEX_MCP_") {
			t.Setenv(name, "")
		}
	}
	key := filepath.Join(t.TempDir(), "key")
	if err := vault.GenerateKeyFile(key); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"SITE_URL": "https://yandex.example.test", "ACCESS_TEAM": team,
		"ACCESS_AUD_SITE": audiences[access.Site], "ACCESS_AUD_MCP": audiences[access.MCP],
		"DATA_DIR": t.TempDir(), "KEY_FILE": key, "ORDERING": "on", "CLIENT_VERSION": "9.8.7-test",
	} {
		t.Setenv("YANDEX_MCP_"+name, value)
	}
	cfg, err := config.Load(config.Web)
	if err != nil {
		t.Fatal(err)
	}
	r := startIdentityRig(t, cfg)
	ann := identityAnn()
	r.link(t, ann)
	from := len(r.wolt.Calls())
	r.order(t, ann)
	calls := r.wolt.Calls()[from:]
	if len(calls) == 0 {
		t.Fatal("ordering made no call")
	}
	for _, c := range calls {
		if c.Path == identityToken {
			continue
		}
		if got := c.Header.Get("Client-Version"); got != "9.8.7-test" {
			t.Errorf("%s: version %q", c.Path, got)
		}
	}
}

func TestIdentityShownOnThePageNamesTheConfiguredLanguageWoltIsSent(t *testing.T) {
	cfg := identityConfig(t)
	cfg.Language = "de"
	r := startIdentityRig(t, cfg)
	ann := identityAnn() // her browser asks for en-GB, which an order to a server in German must not name
	r.link(t, ann)
	proof, err := pretend.Proof(ann.email, access.Site)
	if err != nil {
		t.Fatal(err)
	}
	w := do(t, r.web, "GET", "/", "", proof)
	if page := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(page, "· language de ·") {
		t.Fatalf("status %d, the page does not say that Yandex Eats is sent de: %s", w.Code, page)
	}
}
