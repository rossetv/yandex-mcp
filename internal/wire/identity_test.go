package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/config"
	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/order"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// identityPerson is one person of the server; browser is nil for one whose browser is not known.
type identityPerson struct {
	email, session, address string
	browser                 *accounts.Browser
}

func identityAnn() identityPerson {
	return identityPerson{"ann@example.test", devyandex.SessionA, "102", &accounts.Browser{
		UserAgent: "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/150.0.0.0 Safari/537.36 AnnsBrowser",
		Language:  "en-GB", ScreenWidth: 2560, ScreenHeight: 1440, ColorDepth: 30, TimeZoneOffset: -180,
		Brands: `"Chromium";v="150"`, Mobile: "?0", Platform: `"Linux"`,
	}}
}

func identityBob() identityPerson {
	return identityPerson{"bob@example.test", devyandex.SessionB, "201", &accounts.Browser{
		UserAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:140.0) Gecko/20100101 Firefox/140.0 BobsBrowser",
		Language:  "en-US", ScreenWidth: 1366, ScreenHeight: 768, ColorDepth: 32, TimeZoneOffset: 300,
	}}
}

// identityRig is the server as New builds it, with every request that leaves it on record.
type identityRig struct {
	app    *App
	web    http.Handler
	yandex *devyandex.Server

	// ahead is how far the ordering clock runs before the real one.
	ahead atomic.Int64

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

func startIdentityRig(t *testing.T, cfg config.Config) *identityRig {
	t.Helper()
	return startRig(t, cfg, devyandex.New(), io.Discard)
}

// startRig is startIdentityRig over a made-up Yandex that may have served an earlier run.
func startRig(t *testing.T, cfg config.Config, fake *devyandex.Server, log io.Writer) *identityRig {
	t.Helper()
	r := &identityRig{yandex: fake}
	var err error
	r.app, err = New(cfg, Options{Log: slog.New(slog.NewTextHandler(log, nil)), Yandex: against(t, r.yandex), Pictures: r})
	if err != nil {
		t.Fatal(err)
	}
	if placer, ok := r.app.Deps.Orders.(*order.Placer); ok {
		placer.Now = func() time.Time { return time.Now().Add(time.Duration(r.ahead.Load())) }
		placer.PlaceWait, placer.CheckWait = 50*time.Millisecond, 50*time.Millisecond
	}
	if r.web, err = r.app.Web(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.close(t) })
	return r
}

// close stops the server as a stop of the program does.
func (r *identityRig) close(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.app.Close(ctx); err != nil {
		t.Error(err)
	}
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

// link links p from their browser and chooses where their deliveries go.
func (r *identityRig) link(t *testing.T, p identityPerson) {
	t.Helper()
	id := r.account(p)
	if err := r.app.Store.Create(id, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := r.app.Sessions.LinkWithCookie(t.Context(), id, p.session, "", p.browser); err != nil {
		t.Fatal(err)
	}
	if err := r.app.Sessions.ChooseAddress(t.Context(), id, p.address); err != nil {
		t.Fatal(err)
	}
}

// request sends p's message to the tools and keeps the answer.
func (r *identityRig) request(t *testing.T, p identityPerson, message string) []byte {
	t.Helper()
	proof, err := pretend.Proof(p.email, access.MCP)
	if err != nil {
		t.Fatal(err)
	}
	w := do(t, r.web, "POST", "/mcp", message, proof)
	r.mu.Lock()
	defer r.mu.Unlock()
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

// page gets p's page of the site.
func (r *identityRig) page(t *testing.T, p identityPerson) string {
	t.Helper()
	proof, err := pretend.Proof(p.email, access.Site)
	if err != nil {
		t.Fatal(err)
	}
	w := do(t, r.web, "GET", "/", "", proof)
	if w.Code != http.StatusOK {
		t.Fatalf("page: %d", w.Code)
	}
	return w.Body.String()
}

// basket puts one product in a shop, so that the page has a checkout to read the cards from.
func (r *identityRig) basket(t *testing.T, p identityPerson) {
	t.Helper()
	if err := r.app.Sessions.WithSession(t.Context(), r.account(p), func(ctx context.Context, token string) error {
		_, _, err := r.app.Client.AddLine(ctx, token, yandex.Point{Lat: 51.1283, Lon: 71.4305}, "green_crate", yandex.KindShop,
			"00000000-0000-4000-8000-000000005001", 1, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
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
	call := func(name, args string) {
		t.Helper()
		called[name] = true
		r.call(t, p, name, args)
	}
	call("find_stores", `{}`)
	call("find_stores", `{"query":"market"}`)

	r.basket(t, p)
	if page := r.page(t, p); !strings.Contains(page, "card_id") {
		t.Fatalf("the page offers no card: %s", page)
	}

	const shop, milk = `"store":"green_crate"`, `00000000-0000-4000-8000-000000005001`
	call("search_items", `{`+shop+`,"searches":["milk"]}`)
	call("search_all_stores", `{"query":"milk"}`)
	call("get_item_images", `{`+shop+`,"item_ids":["`+milk+`"]}`)
	call("item_options", `{"store":"paper_lantern_north","item_ids":["1003"]}`)
	call("update_basket", `{`+shop+`,"lines":[{"item_id":"`+milk+`","quantity":10}]}`)
	call("view_baskets", `{}`)
	call("order_history", `{}`)
	call("track_order", `{}`)
	if r.app.Config.Ordering {
		call("set_order_limit", `{"amount":"100000","currency":"KZT"}`)
		if err := r.app.Store.Update(r.account(p), func(rec *accounts.Record) error { rec.Settings.Ordering = true; return nil }); err != nil {
			t.Fatal(err)
		}
		quote := r.call(t, p, "prepare_order", `{`+shop+`}`)
		called["prepare_order"] = true
		total, err := json.Marshal(quote["total"])
		if err != nil {
			t.Fatal(err)
		}
		// An answer that is lost leaves the order unclear at once, with nothing to wait for.
		r.yandex.LoseOrderAnswer(http.StatusInternalServerError, devyandex.NeverListed)
		call("place_order", fmt.Sprintf(`{"code":%q,%s,"total":%s}`, quote["code"], shop, total))
		call("check_payment", `{}`)
		r.ahead.Add(int64(time.Minute)) // past the time in which the order may still be on its way
		call("resolve_order", `{`+shop+`,"outcome":"ordered","evidence":"a receipt"}`)
	}
	call("clear_baskets", `{"all":true}`)

	for _, tool := range listed.Result.Tools {
		if !called[tool.Name] {
			t.Errorf("%s is listed and was not driven", tool.Name)
		}
	}
}

// identitySentAs checks that every call carried p's cookie and no other, p's browser and p's device, and,
// once linked, one client session id, which it gives.
func (r *identityRig) identitySentAs(t *testing.T, p identityPerson, linking, after []devyandex.Call) string {
	t.Helper()
	rec := r.record(t, p)
	userAgent := yandex.Standard().UserAgent
	if p.browser != nil {
		userAgent = p.browser.UserAgent
	}
	device := rec.Devices[rec.LoginKey]
	if len(linking) == 0 || len(after) == 0 || device == "" {
		t.Fatalf("%d and %d calls, device %q", len(linking), len(after), device)
	}
	session := after[0].Header.Get("X-Client-Session")
	for i, c := range append(slices.Clone(linking), after...) {
		h := c.Header
		if got := cookieOf(h, "Session_id"); got != p.session {
			t.Errorf("%s %s: cookie of %q, want %q", c.Method, c.Path, got, p.session)
		}
		if got := h.Get("User-Agent"); got != userAgent {
			t.Errorf("%s %s: user agent %q, want %q", c.Method, c.Path, got, userAgent)
		}
		if got := h.Get("X-Device-Id"); got != device {
			t.Errorf("%s %s: device %q, want %q", c.Method, c.Path, got, device)
		}
		if got := h.Get("X-Client-Session"); i >= len(linking) && (got == "" || got != session) {
			t.Errorf("%s %s: session %q, want %q", c.Method, c.Path, got, session)
		}
	}
	return session
}

func cookieOf(h http.Header, name string) string {
	c, err := (&http.Request{Header: h}).Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}

func TestIdentityOfTwoPeopleStaysTheirOwnAcrossEveryTool(t *testing.T) {
	r := startIdentityRig(t, testConfig(t, true))
	people := []identityPerson{identityAnn(), identityBob()}
	since := func(from int) []devyandex.Call { return r.yandex.Calls()[from:] }
	// Both link before either shops, so that a server holding on to the last one seen is caught.
	linked := map[string][]devyandex.Call{}
	for _, p := range people {
		from := len(r.yandex.Calls())
		r.link(t, p)
		linked[p.email] = since(from)
	}
	sessions := map[string]string{}
	for _, p := range people {
		from := len(r.yandex.Calls())
		r.everyTool(t, p)
		sessions[p.email] = r.identitySentAs(t, p, linked[p.email], since(from))
	}
	if sessions[people[0].email] == sessions[people[1].email] {
		t.Error("two people share a session id")
	}
	// Ann delivers to her work and Bob to his home.
	for p, want := range map[*identityPerson]string{&people[0]: "work", &people[1]: "home"} {
		got := r.call(t, *p, "find_stores", `{}`)["delivered_to"].(map[string]any)["name"]
		if got != want {
			t.Errorf("%s: delivered to %v, want %s", p.email, got, want)
		}
	}

	secrets := []string{people[0].session, people[1].session}
	for _, p := range people {
		rec := r.record(t, p)
		secrets = append(secrets, p.browser.UserAgent, sessions[p.email], rec.Devices[rec.LoginKey])
	}
	for _, answer := range r.answers {
		for _, secret := range secrets {
			if secret == "" || strings.Contains(strings.ToLower(answer), strings.ToLower(secret)) {
				t.Errorf("an answer holds %q: %.600s", secret, answer)
			}
		}
	}
}

func TestIdentityOfSomeoneWithNoRecordedBrowserIsTheStandardOne(t *testing.T) {
	r := startIdentityRig(t, testConfig(t, false))
	ann := identityAnn()
	ann.browser = nil
	r.link(t, ann)
	linking := r.yandex.Calls()
	r.call(t, ann, "find_stores", `{}`)
	r.identitySentAs(t, ann, linking, r.yandex.Calls()[len(linking):])
}

func TestIdentityGoesWithAPictureFetchAndNoCookieDoes(t *testing.T) {
	r := startIdentityRig(t, testConfig(t, false))
	people := []identityPerson{identityAnn(), identityBob()}
	for _, p := range people {
		r.link(t, p)
	}
	for i, p := range people {
		picture := []string{"https://avatars.mds.yandex.net/get-dev/1/orig", "https://eda.yandex/images/1/a-200x200.jpeg"}[i]
		if err := r.app.Sessions.WithSession(t.Context(), r.account(p), func(ctx context.Context, _ string) error {
			_, err := r.app.Images.Fetch(ctx, picture)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(r.pictures) != i+1 {
			t.Fatalf("%d pictures were fetched, want %d", len(r.pictures), i+1)
		}
		h := r.pictures[i]
		if got := h.Get("User-Agent"); got != p.browser.UserAgent {
			t.Errorf("%s's picture was asked for as %q", p.email, got)
		}
		if h.Get("Cookie") != "" || h.Get("Sec-Fetch-Dest") != "image" {
			t.Errorf("a picture was asked for with %v", h)
		}
	}
}

func TestTheSettingsHostAndAppVersionReachTheClientTheSiteAndTheTools(t *testing.T) {
	// The settings of whoever runs the tests must not get in.
	for _, pair := range os.Environ() {
		if name, _, _ := strings.Cut(pair, "="); strings.HasPrefix(name, "YANDEX_MCP_") {
			t.Setenv(name, "")
		}
	}
	base := testConfig(t, false)
	for name, value := range map[string]string{
		"SITE_URL": base.Site, "ACCESS_TEAM": team,
		"ACCESS_AUD_SITE": audiences[access.Site], "ACCESS_AUD_MCP": audiences[access.MCP],
		"DATA_DIR": t.TempDir(), "KEY_FILE": base.KeyFile, "HOST": "eats.yandex.com", "APP_VERSION": "9.8.7",
	} {
		t.Setenv("YANDEX_MCP_"+name, value)
	}
	cfg, err := config.Load(config.Web)
	if err != nil {
		t.Fatal(err)
	}
	r := startIdentityRig(t, cfg)
	if got := fmt.Sprint(r.app.Client); got != "yandex client of https://eats.yandex.com" {
		t.Errorf("the cookie goes to the %s", got)
	}
	ann := identityAnn()
	r.link(t, ann)
	found := r.call(t, ann, "find_stores", `{}`)
	link, _ := found["stores"].([]any)[0].(map[string]any)["open_in_yandex"].(string)
	if !strings.HasPrefix(link, "https://eats.yandex.com/") {
		t.Errorf("a store link %q", link)
	}
	if page := r.page(t, ann); !strings.Contains(page, "eats.yandex.com") {
		t.Error("the page does not name the site the server talks to")
	}
	for _, c := range r.yandex.Calls() {
		if v, from := c.Header.Get("X-App-Version"), c.Header.Get("Referer"); v != "9.8.7" || from != "https://eats.yandex.com/" {
			t.Errorf("%s: version %q, from %q", c.Path, v, from)
		}
	}
}

func TestTheCookieDoesNotFollowARedirectElsewhere(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("%s reached another host with cookie %q", r.URL.Path, r.Header.Get("Cookie"))
	}))
	t.Cleanup(elsewhere.Close)
	cfg := testConfig(t, false)
	app, err := New(cfg, Options{Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Yandex: against(t, http.RedirectHandler(elsewhere.URL+"/", http.StatusFound))})
	if err != nil {
		t.Fatal(err)
	}
	id := app.Vault.AccountID("ann@example.test")
	if err := app.Store.Create(id, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := app.Sessions.LinkWithCookie(t.Context(), id, devyandex.SessionA, "", nil); err == nil {
		t.Error("linked through a redirect")
	}
}
