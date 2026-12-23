//go:build unported

package site

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/devaccess"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

const team = "example.cloudflareaccess.com"

var (
	audiences = map[access.Part]string{access.Site: strings.Repeat("a", 64), access.MCP: strings.Repeat("c", 64)}
	pretend   *devaccess.Access
	noon      = time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
)

func TestMain(m *testing.M) {
	var err error
	if pretend, err = devaccess.New(team, audiences); err != nil {
		panic(err)
	}
	http.DefaultTransport = pretend
	os.Exit(m.Run())
}

type fakeAccounts struct {
	mu   sync.Mutex
	recs map[string]accounts.Record
	max  int

	writeErr  error
	readErr   error
	createErr error
	held      error
	lost      bool
}

func (f *fakeAccounts) OrderingHeld(string) error { return f.held }
func (f *fakeAccounts) CheckHistory(string) bool  { return f.lost }

func (f *fakeAccounts) Create(id string, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.recs[id]; ok {
		return nil
	}
	if f.createErr != nil {
		return f.createErr
	}
	if len(f.recs) >= f.max {
		return accounts.ErrTooManyAccounts
	}
	f.recs[id] = accounts.Record{ID: id, State: accounts.NotLinked, LastUsed: now}
	return nil
}

func (f *fakeAccounts) Get(id string) (accounts.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.recs[id], f.readErr
}

type fakeIDs struct{}

func (fakeIDs) AccountID(email string) string { return "id" + strings.ReplaceAll(email, "@", "") }

type fakeChoices struct {
	addrs []wolt.Address
	cards []wolt.Card
	err   error
}

func (c fakeChoices) Addresses(context.Context, string) ([]wolt.Address, error) { return c.addrs, nil }
func (c fakeChoices) Cards(context.Context, string) ([]wolt.Card, error)        { return c.cards, c.err }

type rig struct {
	h    http.Handler
	accs *fakeAccounts
	log  *strings.Builder
	lk   *fakeLinker
	site *Site
}

func newRig(t *testing.T, ordering bool, ch Choices, max int) rig {
	t.Helper()
	accs := &fakeAccounts{recs: map[string]accounts.Record{}, max: max}
	var logs strings.Builder
	s, err := New(Config{URL: "https://yandex.example.test", Ordering: ordering, Language: "en"}, access.New(team, audiences), fakeIDs{}, accs, ch,
		slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return noon }
	lk := &fakeLinker{}
	s.HandleActions(lk, accs)
	h, err := s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	return rig{h, accs, &logs, lk, s}
}

func (g rig) get(t *testing.T, email string, part access.Part) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", "https://yandex.example.test/", nil)
	if email != "" {
		proof, err := pretend.Proof(email, part)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(access.Header, proof)
	}
	w := httptest.NewRecorder()
	g.h.ServeHTTP(w, req)
	return w
}

func contains(t *testing.T, w *httptest.ResponseRecorder, want ...string) {
	t.Helper()
	body := w.Body.String()
	for _, s := range want {
		if !strings.Contains(body, s) {
			t.Errorf("page lacks %q:\n%s", s, body)
		}
	}
}

func TestFirstVisitCreatesTheAccountAndShowsTheLinkSteps(t *testing.T) {
	t.Parallel()
	g := newRig(t, false, fakeChoices{}, 5)
	w := g.get(t, "Alex@Example.com", access.Site)
	if w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	contains(t, w, "Signed in as alex@example.com", "Link your Yandex account", "Not linked", "Link account", "__wrtoken", `name="link"`, `name="cookie"`)
	if len(g.accs.recs) != 1 {
		t.Errorf("accounts made: %d", len(g.accs.recs))
	}
	g.get(t, "alex@example.com", access.Site)
	if len(g.accs.recs) != 1 {
		t.Errorf("the same person made a second account")
	}
}

func TestOnlyTheSiteAudienceIsAccepted(t *testing.T) {
	t.Parallel()
	g := newRig(t, false, fakeChoices{}, 5)
	for name, w := range map[string]*httptest.ResponseRecorder{
		"mcp proof": g.get(t, "alex@example.com", access.MCP),
		"no proof":  g.get(t, "", access.Site),
	} {
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d", name, w.Code)
		}
		if strings.Contains(w.Body.String(), "alex") {
			t.Errorf("%s: a refusal named someone", name)
		}
	}
	if len(g.accs.recs) != 0 {
		t.Error("a refused request made an account")
	}
}

func TestEveryAnswerIsNotCachedAndCarriesThePolicy(t *testing.T) {
	t.Parallel()
	g := newRig(t, false, fakeChoices{}, 5)
	for _, w := range []*httptest.ResponseRecorder{g.get(t, "alex@example.com", access.Site), g.get(t, "", access.Site)} {
		h := w.Header()
		if h.Get("Cache-Control") != "no-store" {
			t.Errorf("cache control %q", h.Get("Cache-Control"))
		}
		rules := map[string]string{}
		for _, rule := range strings.Split(h.Get("Content-Security-Policy"), ";") {
			name, value, _ := strings.Cut(strings.TrimSpace(rule), " ")
			rules[name] = value
		}
		// The one script is the site's own file: no host, nothing inline, nothing evaluated.
		if rules["default-src"] != "'none'" || rules["script-src"] != "'self'" || strings.Contains(h.Get("Content-Security-Policy"), "unsafe-") {
			t.Errorf("policy %q", h.Get("Content-Security-Policy"))
		}
	}
}

func TestEveryStateOfThePageHoldsTheOneScriptAndNoInlineOne(t *testing.T) {
	t.Parallel()
	for name, g := range map[string]rig{
		"unlinked": newRig(t, false, fakeChoices{}, 5),
		"linked":   linkedRig(t, true, fakeChoices{}, accounts.Settings{}),
	} {
		body := g.visit(t, "/")
		if strings.Count(body, "<script") != 1 || !strings.Contains(body, `<script src="/static/browser.js" defer></script>`) {
			t.Errorf("%s:\n%s", name, body)
		}
	}
}

// The answers forbid sniffing, so a browser runs the script only when it is served as one.
func TestTheScriptIsServedAsAScript(t *testing.T) {
	t.Parallel()
	g := newRig(t, false, fakeChoices{}, 5)
	req := httptest.NewRequest("GET", "https://yandex.example.test/static/browser.js", nil)
	proof, err := pretend.Proof("alex@example.com", access.Site)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(access.Header, proof)
	w := httptest.NewRecorder()
	g.h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Header().Get("Content-Type"), "javascript") {
		t.Errorf("status %d, type %q", w.Code, w.Header().Get("Content-Type"))
	}
}

func TestBothLinkFormsCarryTheFieldsTheScriptFills(t *testing.T) {
	t.Parallel()
	body := newRig(t, false, fakeChoices{}, 5).visit(t, "/")
	for _, name := range []string{"screen_width", "screen_height", "colour_depth", "tz_offset", "tz_name"} {
		if strings.Count(body, `<input type="hidden" name="`+name+`">`) != 2 {
			t.Errorf("both link forms need %s:\n%s", name, body)
		}
	}
}

func TestAPostFromAnotherSiteIsRefusedAndOneFromThisSiteIsNot(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, false, fakeChoices{}, accounts.Settings{})
	req := httptest.NewRequest("POST", "https://yandex.example.test/unlink", nil)
	req.Header.Set("Origin", "https://evil.example.test")
	proof, err := pretend.Proof("alex@example.com", access.Site)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(access.Header, proof)
	w := httptest.NewRecorder()
	g.h.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden || g.accs.recs["idalexexample.com"].State != accounts.Linked {
		t.Errorf("cross-origin post: %d", w.Code)
	}
	wantNotice(t, g.post(t, "alex@example.com", "/unlink", nil), "unlinked")
}

func TestPastTheCapThePageSaysSoPlainly(t *testing.T) {
	t.Parallel()
	g := newRig(t, false, fakeChoices{}, 1)
	g.get(t, "alex@example.com", access.Site)
	w := g.get(t, "sam@example.com", access.Site)
	if w.Code != http.StatusForbidden {
		t.Errorf("status %d", w.Code)
	}
	contains(t, w, "No room for another account")
	if strings.Contains(w.Body.String(), "Link account") {
		t.Error("a refused person was offered the form")
	}
}

func TestExpiredPageSaysBasketsAreUntouchedAndOffersLinkAgain(t *testing.T) {
	t.Parallel()
	g := newRig(t, false, fakeChoices{}, 5)
	g.accs.recs["idalexexample.com"] = accounts.Record{State: accounts.Expired}
	contains(t, g.get(t, "alex@example.com", access.Site), "Sign-in expired", "Your baskets on Yandex Eats are untouched", "Link again", "ask for a sign-in email", `name="link"`)
}

func TestPasteFieldsAreNotOfferedToTheBrowsersPasswordManager(t *testing.T) {
	t.Parallel()
	g := newRig(t, false, fakeChoices{}, 5)
	body := g.get(t, "alex@example.com", access.Site).Body.String()
	if strings.Count(body, `autocomplete="one-time-code"`) != 2 {
		t.Errorf("both paste fields need autocomplete=one-time-code:\n%s", body)
	}
}

func TestEveryPathNeedsTheProofIncludingStaticFilesAndMissingPaths(t *testing.T) {
	t.Parallel()
	g := newRig(t, false, fakeChoices{}, 5)
	for _, path := range []string{"/static/site.css", "/nothing-here", "/link"} {
		w := httptest.NewRecorder()
		g.h.ServeHTTP(w, httptest.NewRequest("GET", "https://yandex.example.test"+path, nil))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s without a proof: status %d", path, w.Code)
		}
	}
}

func TestCardListOffersWoltsDefaultCardAndSelectsItWhenNoneIsChosen(t *testing.T) {
	t.Parallel()
	ch := fakeChoices{cards: []wolt.Card{{ID: "c1", Scheme: "visa", Last4: "1234", Enabled: true, Default: true}}}
	none := linkedRig(t, true, ch, accounts.Settings{}).get(t, "alex@example.com", access.Site)
	contains(t, none, `<option value="" selected>Yandex Eats' default card</option>`)
	chosen := linkedRig(t, true, ch, accounts.Settings{CardID: "c1"}).get(t, "alex@example.com", access.Site)
	contains(t, chosen, `<option value="">Yandex Eats' default card</option>`, `value="c1" selected`)
}

func TestTheOnlySavedAddressIsShownAsTheChosenOne(t *testing.T) {
	t.Parallel()
	ch := fakeChoices{addrs: []wolt.Address{{ID: "a1", Name: "Home"}}}
	for _, set := range []accounts.Settings{{}, {AddressID: "a1", AddressName: "Old name"}} {
		contains(t, linkedRig(t, false, ch, set).get(t, "alex@example.com", access.Site), "Deliver to: <b>Home</b>")
	}
}

func TestAStoreBlockedByAnUnclearOrderIsShownWithHowToSettleIt(t *testing.T) {
	t.Parallel()
	set := accounts.Settings{Ordering: true}
	g := linkedRig(t, true, fakeChoices{}, set)
	rec := g.accs.recs["idalexexample.com"]
	rec.Attempts = []accounts.Attempt{
		{Key: "k1", Store: "store-77", State: accounts.AttemptUnknown},
		{Key: "k2", Store: "store-88", State: accounts.AttemptPlaced},
	}
	g.accs.recs["idalexexample.com"] = rec
	w := g.get(t, "alex@example.com", access.Site)
	contains(t, w, "store-77", "resolve_order")
	if strings.Contains(w.Body.String(), "store-88") {
		t.Error("a settled order was shown as blocking")
	}
}

func TestWhileALostRecordStandsAndOrderingIsOffThePageSaysToCheckTheHistory(t *testing.T) {
	t.Parallel()
	const line = "Check your Yandex Eats order history"
	for _, c := range []struct{ lost, on, want bool }{{true, false, true}, {true, true, false}, {false, false, false}} {
		g := linkedRig(t, true, fakeChoices{}, accounts.Settings{Ordering: c.on})
		g.accs.lost = c.lost
		if got := strings.Contains(g.visit(t, "/"), line); got != c.want {
			t.Errorf("record lost %v, ordering on %v: said %v, want %v", c.lost, c.on, got, c.want)
		}
	}
}

func linkedRig(t *testing.T, ordering bool, ch fakeChoices, set accounts.Settings) rig {
	g := newRig(t, ordering, ch, 5)
	g.accs.recs["idalexexample.com"] = accounts.Record{State: accounts.Linked, Session: &accounts.Session{Refresh: "made-up"}, LastUsed: noon.Add(-2 * time.Hour), Settings: set}
	return g
}

func TestLinkedPageShowsUseConnectorUrlAndChoices(t *testing.T) {
	t.Parallel()
	ch := fakeChoices{
		addrs: []wolt.Address{{ID: "a1", Name: "Home"}, {ID: "a2", Name: "Office"}},
		cards: []wolt.Card{{ID: "c1", Scheme: "visa", Last4: "1234", Enabled: true}},
	}
	g := linkedRig(t, true, ch, accounts.Settings{AddressID: "a2", Ordering: true, Limit: &wolt.Money{Amount: 2550, Currency: "EUR"}})
	w := g.get(t, "alex@example.com", access.Site)
	contains(t, w, "last used 2 hours ago", "Deliver to", `value="a2" selected`, "Visa ·· 1234", "https://yandex.example.test/mcp",
		"Unlink Yandex account", `value="25.50"`, `value="off"`, "Settings → Connectors")
}

func TestOrderingControlsAppearOnlyWhenOrderingIsOn(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, false, fakeChoices{}, accounts.Settings{})
	w := g.get(t, "alex@example.com", access.Site)
	contains(t, w, "Unlink Yandex account")
	for _, s := range []string{`action="/ordering"`, `action="/limit"`, `action="/card"`} {
		if strings.Contains(w.Body.String(), s) {
			t.Errorf("ordering is off but the page has %s", s)
		}
	}
}

func TestWithoutABasketTheCardCannotBeChangedAndSaysWhy(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, true, fakeChoices{err: ErrNoBasket}, accounts.Settings{CardID: "c1", CardLabel: "Visa ·· 1234"})
	w := g.get(t, "alex@example.com", access.Site)
	contains(t, w, "Visa ·· 1234", "Add a basket to change the card")
	if strings.Contains(w.Body.String(), `action="/card"`) {
		t.Error("a card form without cards")
	}
}

func TestPageEscapesWhatWoltCalledAnAddress(t *testing.T) {
	t.Parallel()
	ch := fakeChoices{addrs: []wolt.Address{{ID: "a1", Name: "<b>x</b>"}, {ID: "a2", Name: "Work"}}}
	g := linkedRig(t, false, ch, accounts.Settings{})
	w := g.get(t, "alex@example.com", access.Site)
	if strings.Contains(w.Body.String(), "<b>x</b>") {
		t.Error("an address name was not escaped")
	}
	contains(t, w, "Choose an address")
}

func TestNoticeShowsOnlyKnownCodesAndNeverEchoesTheQuery(t *testing.T) {
	t.Parallel()
	g := newRig(t, false, fakeChoices{}, 5)
	req := httptest.NewRequest("GET", "https://yandex.example.test/?notice=link_refused&link=SECRETVALUE", nil)
	proof, _ := pretend.Proof("alex@example.com", access.Site)
	req.Header.Set(access.Header, proof)
	w := httptest.NewRecorder()
	g.h.ServeHTTP(w, req)
	contains(t, w, "Yandex Eats refused that sign-in")
	if strings.Contains(w.Body.String(), "SECRETVALUE") || strings.Contains(g.log.String(), "SECRETVALUE") {
		t.Error("a pasted value came back")
	}
}

func TestMoneyWritesNegativesAndEachCurrencysDecimals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		minor int64
		cur   string
		want  string
	}{
		{-50, "EUR", "-0.50"}, {-150, "EUR", "-1.50"}, {1234, "EUR", "12.34"}, {-7, "JPY", "-7"}, {500, "ISK", "500"}, {250, "XXX", "2.50"},
	} {
		if got := money(tc.minor, tc.cur); got != tc.want {
			t.Errorf("money(%d, %s) = %q, want %q", tc.minor, tc.cur, got, tc.want)
		}
	}
}

type stuckChoices struct{ fakeChoices }

func (stuckChoices) Addresses(ctx context.Context, _ string) ([]wolt.Address, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestASlowWoltStillGivesAPageWithANotice(t *testing.T) {
	t.Parallel()
	accs := &fakeAccounts{recs: map[string]accounts.Record{}, max: 5}
	s, err := New(Config{URL: "https://yandex.example.test"}, access.New(team, audiences), fakeIDs{}, accs, stuckChoices{},
		slog.New(slog.NewTextHandler(&strings.Builder{}, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s.budget = 20 * time.Millisecond
	h, err := s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	accs.recs["idalexexample.com"] = accounts.Record{ID: "idalexexample.com", State: accounts.Linked, LastUsed: noon}
	g := rig{h: h, accs: accs}
	has(t, g.visit(t, "/?notice=saved"), true, notices["saved"], notices["yandex_slow"])
}

func TestABlockedStoreIsNamedWhenTheAttemptKeptItsName(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, true, fakeChoices{}, accounts.Settings{Ordering: true})
	rec := g.accs.recs["idalexexample.com"]
	rec.Attempts = []accounts.Attempt{{Key: "k1", Store: "store-77", StoreName: "Pizza Place", State: accounts.AttemptUnknown}}
	g.accs.recs["idalexexample.com"] = rec
	w := g.get(t, "alex@example.com", access.Site)
	contains(t, w, "Ordering at store Pizza Place is on hold")
	if strings.Contains(w.Body.String(), "store-77") {
		t.Error("the id was shown beside the name")
	}
}

func TestTheLimitCaptionNeverContradictsALimitThatIsSet(t *testing.T) {
	t.Parallel()
	set := accounts.Settings{Ordering: true, Limit: &wolt.Money{Amount: 2550, Currency: "EUR"}}
	w := linkedRig(t, true, fakeChoices{}, set).get(t, "alex@example.com", access.Site)
	if strings.Contains(w.Body.String(), "ordering is refused") {
		t.Error("a limit is set but the page says ordering is refused")
	}
	contains(t, linkedRig(t, true, fakeChoices{}, accounts.Settings{}).get(t, "alex@example.com", access.Site), "No limit is set, so ordering is refused")
}

func TestTheCookieFormIsOpenAfterABadCookieAndFoldedOtherwise(t *testing.T) {
	t.Parallel()
	g := newRig(t, false, fakeChoices{}, 5)
	body := func(url string) string {
		req := httptest.NewRequest("GET", url, nil)
		proof, _ := pretend.Proof("alex@example.com", access.Site)
		req.Header.Set(access.Header, proof)
		w := httptest.NewRecorder()
		g.h.ServeHTTP(w, req)
		return w.Body.String()
	}
	if !strings.Contains(body("https://yandex.example.test/?notice=bad_cookie"), "<details open>") {
		t.Error("the cookie form stayed folded after a bad cookie")
	}
	if strings.Contains(body("https://yandex.example.test/"), "<details open>") {
		t.Error("the cookie form was open without a reason")
	}
}
