package site

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/devaccess"
	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

const (
	team          = "example.cloudflareaccess.com"
	origin        = "https://yandex.example.com"
	launchPath    = "/eats/v1/launch/v2/native"
	addressesPath = "/api/v3/user/addresses"
	alex, sam     = "alex@example.com", "sam@example.com"
	alexID, samID = "idalex", "idsam"
)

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

type fakeIDs struct{}

func (fakeIDs) AccountID(email string) string {
	name, _, _ := strings.Cut(email, "@")
	return "id" + name
}

// linker is the real sessions, which a test can make fail or wait.
type linker struct {
	*accounts.Sessions
	err  error
	wait func(id string)
}

func (l *linker) LinkWithCookie(ctx context.Context, id, one, two string, b *accounts.Browser) error {
	if l.wait != nil {
		l.wait(id)
	}
	if l.err != nil {
		return l.err
	}
	return l.Sessions.LinkWithCookie(ctx, id, one, two, b)
}

// settings is the real store, which a test can make fail to write.
type settings struct {
	*accounts.Store
	err error
}

func (s *settings) Update(id string, fn func(*accounts.Record) error) error {
	if s.err != nil {
		return s.err
	}
	return s.Store.Update(id, fn)
}

type rig struct {
	h       http.Handler
	site    *Site
	store   *accounts.Store
	dev     *devyandex.Server
	log     *bytes.Buffer
	link    *linker
	set     *settings
	cards   []accounts.Card
	cardErr error
}

func newRig(t *testing.T, ordering bool) *rig {
	t.Helper()
	g := &rig{dev: devyandex.New(), log: &bytes.Buffer{}}
	ts := httptest.NewServer(g.dev)
	t.Cleanup(ts.Close)
	v, err := vault.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	g.store = accounts.New(v, t.TempDir(), 2)
	client := yandex.New("yandex.example.com", yandex.WithBaseURL(ts.URL), yandex.WithPace(10000, 10000))
	logger := slog.New(slog.NewTextHandler(g.log, nil))
	sessions := accounts.NewSessions(g.store, client, accounts.Config{Now: func() time.Time { return noon }, Log: logger, PurgeAfter: time.Hour})
	cfg := Config{URL: origin, Host: "eda.yandex.example", Ordering: ordering, Cards: func(accounts.Record) accounts.CardList {
		return func(context.Context, string) ([]accounts.Card, error) { return g.cards, g.cardErr }
	}}
	if g.site, err = New(cfg, access.New(team, audiences), fakeIDs{}, g.store, sessions, logger); err != nil {
		t.Fatal(err)
	}
	g.site.now = func() time.Time { return noon }
	g.link, g.set = &linker{Sessions: sessions}, &settings{Store: g.store}
	g.site.HandleActions(g.link, g.set)
	if g.h, err = g.site.Handler(); err != nil {
		t.Fatal(err)
	}
	return g
}

func (g *rig) serve(t *testing.T, email string, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	if email != "" {
		proof, err := pretend.Proof(email, access.Site)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(access.Header, proof)
	}
	w := httptest.NewRecorder()
	g.h.ServeHTTP(w, req)
	return w
}

func (g *rig) get(t *testing.T, email, path string) *httptest.ResponseRecorder {
	t.Helper()
	return g.serve(t, email, httptest.NewRequest("GET", origin+path, nil))
}

func (g *rig) visit(t *testing.T, email, path string) string {
	t.Helper()
	w := g.get(t, email, path)
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: status %d\n%s", path, w.Code, w.Body)
	}
	return w.Body.String()
}

func postRequest(path string, form url.Values, header http.Header) *http.Request {
	req := httptest.NewRequest("POST", origin+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", origin)
	maps.Copy(req.Header, header)
	return req
}

func (g *rig) post(t *testing.T, email, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	return g.serve(t, email, postRequest(path, form, nil))
}

// after follows the redirect of a form post.
func (g *rig) after(t *testing.T, path string, form url.Values) string {
	t.Helper()
	return g.visit(t, alex, g.post(t, alex, path, form).Header().Get("Location"))
}

func cookies(one, two string) url.Values {
	return url.Values{"Session_id": {one}, "sessionid2": {two}}
}

// linked signs the person in with a cookie of the made-up Yandex.
func (g *rig) linked(t *testing.T, email, cookie string) *rig {
	t.Helper()
	g.visit(t, email, "/")
	wantNotice(t, g.post(t, email, "/link", cookies(cookie, "second-"+cookie)), "linked")
	return g
}

func (g *rig) record(t *testing.T, id string) accounts.Record {
	t.Helper()
	rec, err := g.store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func (g *rig) edit(t *testing.T, fn func(*accounts.Record)) {
	t.Helper()
	if err := g.store.Update(alexID, func(r *accounts.Record) error { fn(r); return nil }); err != nil {
		t.Fatal(err)
	}
}

func wantNotice(t *testing.T, w *httptest.ResponseRecorder, code string) {
	t.Helper()
	u, err := url.Parse(w.Header().Get("Location"))
	if err != nil || w.Code != http.StatusSeeOther || u.Path != "/" || u.Query().Get("notice") != code {
		t.Errorf("got %d to %q, want a redirect with notice %q", w.Code, w.Header().Get("Location"), code)
	}
}

func has(t *testing.T, body string, want bool, parts ...string) {
	t.Helper()
	for _, s := range parts {
		if strings.Contains(body, s) != want {
			t.Errorf("page holds %q: want %v\n%s", s, want, body)
		}
	}
}

func TestAFirstVisitShowsTheStepsForTheConfiguredSiteAndTwoUnrememberedFields(t *testing.T) {
	t.Parallel()
	g := newRig(t, false)
	body := g.visit(t, alex, "/")
	has(t, body, true, "Signed in as alex@example.com", "Link your Yandex account", "Not linked", "This signs in to your whole Yandex account",
		"<b>eda.yandex.example</b>", "https://eda.yandex.example</b>", "Link account",
		`<input id="Session_id" name="Session_id" type="password" required autocomplete="one-time-code" autocapitalize="off" spellcheck="false">`,
		`<input id="sessionid2" name="sessionid2" type="password" required autocomplete="one-time-code" autocapitalize="off" spellcheck="false">`)
	// The page runs no script, and its policy allows none.
	has(t, body, false, "<script", `type="hidden"`)
}

func TestARequestWithoutAProofForTheSiteShowsAndChangesNothing(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	before := g.record(t, alexID)
	mcp, err := pretend.Proof(alex, access.MCP)
	if err != nil {
		t.Fatal(err)
	}
	requests := []*http.Request{
		httptest.NewRequest("GET", origin+"/", nil),
		httptest.NewRequest("GET", origin+"/static/site.css", nil),
		httptest.NewRequest("GET", origin+"/nothing-here", nil),
		postRequest("/unlink", nil, nil),
		postRequest("/link", cookies(devyandex.SessionB, "x"), nil),
		postRequest("/address", url.Values{"address_id": {"102"}}, nil),
		postRequest("/ordering", url.Values{"ordering": {"on"}}, nil),
		postRequest("/limit", url.Values{"limit": {"9"}, "currency": {"KZT"}}, nil),
		postRequest("/unlink", nil, http.Header{access.Header: {mcp}}),
	}
	for _, req := range requests {
		w := g.serve(t, "", req)
		if w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "alex") {
			t.Errorf("%s %s: %d %s", req.Method, req.URL.Path, w.Code, w.Body)
		}
	}
	if after := g.record(t, alexID); after.State != accounts.Linked || after.LoginKey != before.LoginKey || after.Settings != before.Settings {
		t.Errorf("the record changed: %+v", after)
	}
}

func TestAPostFromAnotherSiteIsRefused(t *testing.T) {
	t.Parallel()
	g := newRig(t, false).linked(t, alex, devyandex.SessionA)
	header := http.Header{"Origin": {"https://evil.example.com"}}
	if w := g.serve(t, alex, postRequest("/unlink", nil, header)); w.Code != http.StatusForbidden || g.record(t, alexID).State != accounts.Linked {
		t.Errorf("cross-origin post: %d", w.Code)
	}
}

func TestOnePersonNeverSeesOrChangesAnothersRecord(t *testing.T) {
	t.Parallel()
	g := newRig(t, false).linked(t, alex, devyandex.SessionA).linked(t, sam, devyandex.SessionB)
	has(t, g.visit(t, sam, "/"), false, "Paper Kite", "Copper Spoon", alex)
	before := g.record(t, alexID)
	wantNotice(t, g.post(t, sam, "/address", url.Values{"address_id": {"102"}}), "needs_choice")
	wantNotice(t, g.post(t, sam, "/unlink", nil), "unlinked")
	if after := g.record(t, alexID); after.State != accounts.Linked || after.Settings != before.Settings {
		t.Errorf("another person's record changed: %+v", after)
	}
}

func TestEveryAnswerIsNotCachedAndCarriesThePolicy(t *testing.T) {
	t.Parallel()
	g := newRig(t, false)
	for _, w := range []*httptest.ResponseRecorder{g.get(t, alex, "/"), g.get(t, "", "/")} {
		h := w.Header()
		// The whole of it: default-src does not cover where a form may be sent, so a lost part goes unnoticed.
		const policy = "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
		if h.Get("Cache-Control") != "no-store" || h.Get("X-Frame-Options") != "DENY" || h.Get("Referrer-Policy") != "no-referrer" ||
			h.Get("Content-Security-Policy") != policy {
			t.Errorf("headers %v", h)
		}
	}
}

func TestPastTheCapThePageSaysSoAndOffersNoForm(t *testing.T) {
	t.Parallel()
	g := newRig(t, false)
	g.visit(t, alex, "/")
	g.visit(t, sam, "/")
	w := g.get(t, "kim@example.com", "/")
	if w.Code != http.StatusForbidden {
		t.Errorf("status %d", w.Code)
	}
	has(t, w.Body.String(), true, "No room for another account")
	has(t, w.Body.String(), false, "<form")
}

func TestAnAccountThatCannotBeReadIsLoggedWithoutItsFile(t *testing.T) {
	t.Parallel()
	g := newRig(t, false)
	const path = "/data/accounts/idalex.json"
	g.site.accounts = brokenAccounts{g.store, &fs.PathError{Op: "open", Path: path, Err: syscall.ENOSPC}}
	g.get(t, alex, "/")
	if strings.Contains(g.log.String(), path) || !strings.Contains(g.log.String(), "no space left") {
		t.Errorf("log:\n%s", g.log)
	}
}

type brokenAccounts struct {
	*accounts.Store
	err error
}

func (b brokenAccounts) Get(string) (accounts.Record, error) { return accounts.Record{}, b.err }

// history says an earlier record was lost.
type history struct{ *accounts.Store }

func (history) CheckHistory(string) bool { return true }

func TestTheLinkedPageShowsTheAccountsAddressesCardAndLimit(t *testing.T) {
	t.Parallel()
	g := newRig(t, true)
	g.cards = []accounts.Card{{ID: "c1", Label: "Visa ·· 1234"}, {ID: "c2", Label: "<b>x</b>"}}
	g.linked(t, alex, devyandex.SessionA)
	g.edit(t, func(r *accounts.Record) {
		r.Settings = accounts.Settings{AddressID: "102", CardID: "c1", Ordering: true, Limit: &yandex.Money{Amount: 1000000, Currency: "KZT"}}
		r.LastUsed = noon.Add(-time.Minute)
	})
	body := g.visit(t, alex, "/")
	has(t, body, true, "last used a minute ago", `<option value="101">home · Paper Kite Street, 4</option>`,
		`<option value="102" selected>work · Copper Spoon Avenue, 17</option>`, `<option value="c1" selected>Visa ·· 1234</option>`,
		"&lt;b&gt;x&lt;/b&gt;", `value="10000"`, `value="KZT"`, "Turn ordering off", "Unlink Yandex account",
		"Link again, or link another Yandex account", "<details>")
	has(t, body, false, "No limit is set", "<b>x</b>")
}

func TestAChosenAddressThatIsGoneIsSaidAndNoAddressSaysToAddOne(t *testing.T) {
	t.Parallel()
	g := newRig(t, false).linked(t, alex, devyandex.SessionB)
	has(t, g.visit(t, alex, "/"), true, "Deliver to: <b>home · Glass Marble Lane, 9</b>")
	g.edit(t, func(r *accounts.Record) { r.Settings.AddressID = "999" })
	has(t, g.visit(t, alex, "/"), true, "no longer saved", `value="" disabled selected`, `value="201"`)
	g.site.choices = noAddresses{g.link.Sessions}
	has(t, g.visit(t, alex, "/"), true, "no saved address. Add one in Yandex Eats")
}

type noAddresses struct{ *accounts.Sessions }

func (noAddresses) Addresses(context.Context, string) (accounts.AddressChoices, error) {
	return accounts.AddressChoices{}, nil
}

func TestListsThatCannotBeReadLeaveTheRestOfThePage(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	g.edit(t, func(r *accounts.Record) { r.Settings.CardID, r.Settings.CardLabel = "c1", "Visa ·· 1234" })
	g.cardErr = errors.New("down")
	g.dev.FailNext(addressesPath, http.StatusBadGateway)
	has(t, g.visit(t, alex, "/"), true, "saved addresses can't be read", "saved cards can't be read", "Pay with: <b>Visa ·· 1234</b>",
		"Turn ordering on", "Save limit", "Unlink Yandex account")
}

func TestCardsThatCannotBeListedOrPayAreSaidSo(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	g.edit(t, func(r *accounts.Record) { r.Settings.CardID, r.Settings.CardLabel = "c0", "Visa ·· 0000" })
	g.cardErr = accounts.ErrNeedBasket
	body := g.visit(t, alex, "/")
	has(t, body, true, "lists cards only while there is a basket", "Pay with: <b>Visa ·· 0000</b>")
	has(t, body, false, `action="/card"`)

	g.cardErr, g.cards = nil, []accounts.Card{{ID: "c1", Label: "Visa ·· 1234"}}
	has(t, g.visit(t, alex, "/"), true, "Visa ·· 0000 can&#39;t be used", `<option value="" disabled selected>Choose a card</option>`)

	g.cards = nil
	has(t, g.visit(t, alex, "/"), true, "no card that can be used")
}

func TestASignInThatEndsWhileThePageLoadsIsShownAsExpiredWithTheFormToLinkAgain(t *testing.T) {
	t.Parallel()
	g := newRig(t, false).linked(t, alex, devyandex.SessionA)
	g.dev.AgeOut(devyandex.SessionA)
	body := g.visit(t, alex, "/?notice=linked")
	has(t, body, true, "Sign-in expired", "Your carts on Yandex are untouched", "<b>eda.yandex.example</b>", "Link again", `name="Session_id"`)
	has(t, body, false, ">Linked<", notices["linked"])
}

func TestAnOrderWaitingForTheBankIsToldAndOnlyItsOwnChoicesStay(t *testing.T) {
	t.Parallel()
	g := newRig(t, true)
	g.cards = []accounts.Card{{ID: "c1", Label: "Visa ·· 1234"}}
	g.linked(t, alex, devyandex.SessionA)
	g.edit(t, func(r *accounts.Record) {
		r.Settings = accounts.Settings{AddressID: "101", CardID: "c1", CardLabel: "Visa ·· 1234", Ordering: true}
		r.Attempts = []accounts.Attempt{{Key: "k", Store: "s1", StoreName: "Example Market", State: accounts.AttemptWaiting, OrderNr: "n",
			Total: yandex.Money{Amount: 500000, Currency: "KZT"}}}
	})
	body := g.visit(t, alex, "/")
	has(t, body, true, "An order at Example Market is not yet paid.</b> If your banking app shows a prompt, approve 5,000 KZT there",
		"checkout meanwhile", "Deliver to: <b>home · Paper Kite Street, 4</b>",
		"Pay with: <b>Visa ·· 1234</b>", "Turn ordering off", "Unlink Yandex account", `action="/link"`)
	has(t, body, false, `action="/address"`, `action="/card"`, `action="/limit"`)

	// Unlinking is allowed, and leaves the order unclear rather than forgotten.
	has(t, g.after(t, "/unlink", nil), true, "Not linked", "Ordering at store Example Market is on hold", "resolve_order")
}

func TestAWaitingOrderNamesTheCardItWasPlacedWith(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	g.edit(t, func(r *accounts.Record) {
		r.Settings.CardID, r.Settings.CardLabel = "c2", "Visa ·· 9999"
		r.Attempts = []accounts.Attempt{{Key: "k", Store: "s1", State: accounts.AttemptWaiting, OrderNr: "n", CardLabel: "Visa ·· 1234",
			Total: yandex.Money{Amount: 500000, Currency: "KZT"}}}
	})
	has(t, g.visit(t, alex, "/"), true, "Pay with: <b>Visa ·· 1234</b>")
}

func TestTheOnlyCardIsShownAsChosenAndOfSeveralOneIsAskedFor(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	g.cards = []accounts.Card{{ID: "c1", Label: "Visa ·· 1234"}}
	body := g.visit(t, alex, "/")
	has(t, body, true, `<option value="c1" selected>Visa ·· 1234</option>`)
	has(t, body, false, "Choose a card")

	g.cards = append(g.cards, accounts.Card{ID: "c2", Label: "Visa ·· 5678"})
	body = g.visit(t, alex, "/")
	has(t, body, true, `<option value="" disabled selected>Choose a card</option>`)
	has(t, body, false, `"c1" selected`, `"c2" selected`)
}

func TestAnOrderBeingGivenUpIsNotToBeApprovedOnThePage(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	g.edit(t, func(r *accounts.Record) {
		r.Attempts = []accounts.Attempt{{Key: "k", Store: "s1", StoreName: "Example Market", State: accounts.AttemptWaiting, OrderNr: "n",
			Total: yandex.Money{Amount: 500000, Currency: "KZT"}, Outcome: "Yandex Eats refused to cancel the order"}}
	})
	body := g.visit(t, alex, "/")
	has(t, body, true, "An order at Example Market is being given up.", "Do not approve 5,000 KZT")
	has(t, body, false, "shows a prompt, approve", "not yet paid")
}

func TestOnlyAnUnsettledOrderPutsItsStoreOnHold(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	g.edit(t, func(r *accounts.Record) {
		r.Attempts = []accounts.Attempt{
			{Key: "k1", Store: "store-77", State: accounts.AttemptUnknown},
			{Key: "k2", Store: "store-88", State: accounts.AttemptPlaced},
		}
	})
	body := g.visit(t, alex, "/")
	has(t, body, true, "Ordering at store store-77 is on hold")
	has(t, body, false, "store-88")
}

func TestWhileALostRecordStandsAndOrderingIsOffThePageSaysToCheckTheHistory(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	const line = "Check your Yandex Eats order history"
	has(t, g.visit(t, alex, "/"), false, line)
	g.site.accounts = history{g.store}
	has(t, g.visit(t, alex, "/"), true, line)
	g.edit(t, func(r *accounts.Record) { r.Settings.Ordering = true })
	has(t, g.visit(t, alex, "/"), false, line)
}

func TestANoticeShowsOnlyWhileTrueAndNothingFromTheQueryComesBack(t *testing.T) {
	t.Parallel()
	g := newRig(t, true)
	for _, code := range []string{"linked", "saved", "needs_limit", "expired", "needs_basket", "nonsense"} {
		has(t, g.visit(t, alex, "/?notice="+code), false, `role="status"`)
	}
	has(t, g.visit(t, alex, "/?notice=link_refused&Session_id=SECRETVALUE"), false, "SECRETVALUE")
	has(t, g.log.String(), false, "SECRETVALUE")
	g.linked(t, alex, devyandex.SessionA)
	for _, code := range []string{"unlinked", "needs_limit", "not_linked", "expired"} {
		has(t, g.visit(t, alex, "/?notice="+code), false, `role="status"`)
	}
	has(t, g.visit(t, alex, "/?notice=saved"), true, notices["saved"])
}

type stuck struct{ *accounts.Sessions }

func (stuck) Addresses(ctx context.Context, _ string) (accounts.AddressChoices, error) {
	<-ctx.Done()
	return accounts.AddressChoices{}, ctx.Err()
}

func TestASlowYandexStillGivesAPageWithANotice(t *testing.T) {
	t.Parallel()
	g := newRig(t, false).linked(t, alex, devyandex.SessionA)
	g.site.choices, g.site.budget = stuck{g.link.Sessions}, 20*time.Millisecond
	has(t, g.visit(t, alex, "/"), true, notices["yandex_slow"], "Unlink Yandex account")
}

func TestAmountsAndAgesAreWrittenForAPerson(t *testing.T) {
	t.Parallel()
	for minor, want := range map[int64]string{500000: "5,000", 123456750: "1,234,567.50", 5: "0.05", 10000: "100"} {
		if got := grouped(money(yandex.Money{Amount: minor, Currency: "KZT"})); got != want {
			t.Errorf("%d: %q, want %q", minor, got, want)
		}
	}
	for d, want := range map[time.Duration]string{0: "just now", time.Minute: "a minute ago", 5 * time.Minute: "5 minutes ago",
		3 * time.Hour: "today", 30 * time.Hour: "a day ago", 72 * time.Hour: "3 days ago"} {
		if got := ago(d); got != want {
			t.Errorf("%s: %q, want %q", d, got, want)
		}
	}
}

func TestCardsNotReadForAWaitingOrderSayWhy(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	g.cardErr = fmt.Errorf("order 1-1: %w", shop.ErrOrderAwaits)
	body := g.visit(t, alex, "/")
	has(t, body, true, "waits for its payment")
	has(t, body, false, "saved cards can't be read")
	has(t, g.after(t, "/card", url.Values{"card_id": {"c1"}}), true, "waits for its payment")
}

func TestCardsNotReadForWantOfAnAddressAreNotCalledUnreadable(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	g.cardErr = shop.ErrChooseAddress
	body := g.visit(t, alex, "/")
	has(t, body, true, "Choose a delivery address first", "Choose an address")
	has(t, body, false, "saved cards can't be read")

	g.cardErr = shop.ErrNoAddress
	has(t, g.visit(t, alex, "/"), false, "saved cards can't be read", "Choose a delivery address first")
}

// Chrome reports a feature it does not know in its console.
func TestThePermissionsPolicyNamesNoFeatureABrowserDoesNotKnow(t *testing.T) {
	t.Parallel()
	got := newRig(t, false).get(t, alex, "/").Header().Get("Permissions-Policy")
	if strings.Contains(got, "interest-cohort") || !strings.Contains(got, "payment=()") {
		t.Errorf("policy %q", got)
	}
}

func TestAnExpiredSignInStillTellsOfTheOrderThatWaitsForTheBank(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	g.edit(t, func(r *accounts.Record) {
		r.State, r.Session = accounts.Expired, nil
		r.Attempts = []accounts.Attempt{{Key: "k", Store: "s1", StoreName: "Example Market", State: accounts.AttemptWaiting, OrderNr: "n",
			Total: yandex.Money{Amount: 500000, Currency: "KZT"}}}
	})
	has(t, g.visit(t, alex, "/"), true, "Sign-in expired", "An order at Example Market is not yet paid.</b>", "approve 5,000 KZT there")
}

func TestAChoiceOfCardThatLacksAnAddressSaysToChooseOne(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	g.cardErr = shop.ErrChooseAddress
	w := g.post(t, alex, "/card", url.Values{"card_id": {"c1"}})
	wantNotice(t, w, "choose_address")
	g.cardErr = nil
	has(t, g.visit(t, alex, w.Header().Get("Location")), true, notices["choose_address"])
}

// The address outlives the wait, so after it is paid the listed cards would still stand beside the notice.
func TestTheNoticeOfAnAwaitedPaymentComesOnlyFromReadingTheCards(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	const said = "waits for its payment"
	has(t, g.visit(t, alex, "/?notice=order_awaits"), false, said)
	g.cardErr = shop.ErrOrderAwaits
	if body := g.after(t, "/card", url.Values{"card_id": {"c1"}}); strings.Count(body, said) != 1 {
		t.Errorf("said %d times\n%s", strings.Count(body, said), body)
	}
}

func TestTheCurrencyExamplesAreTheHostsOwn(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	for host, want := range map[string]string{"eda.yandex.kz": "KZT", "eda.yandex.ru": "RUB", "eats.yandex.com": "AMD"} {
		g.site.cfg.Host = host
		has(t, g.visit(t, alex, "/"), true, `placeholder="`+want+`"`)
		has(t, g.after(t, "/limit", url.Values{"limit": {"9"}, "currency": {"EURO"}}), true, "such as "+want+", and")
	}
}

func TestWithNoBasketAndNoSavedCardThePageDoesNotSpeakOfChangingOne(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	g.cardErr = accounts.ErrNeedBasket
	body := g.visit(t, alex, "/")
	has(t, body, true, "Add a basket to see your cards")
	has(t, body, false, "change the card", "Pay with")
}
