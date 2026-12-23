//go:build unported

package site

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

func (f *fakeAccounts) Unlink(id string) error {
	return f.Update(id, func(r *accounts.Record) error { r.State = accounts.NotLinked; return nil })
}

func (f *fakeAccounts) Update(id string, fn func(*accounts.Record) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writeErr != nil {
		return f.writeErr
	}
	rec, ok := f.recs[id]
	if !ok {
		return accounts.ErrNotFound
	}
	if err := fn(&rec); err != nil {
		return err
	}
	f.recs[id] = rec
	return nil
}

type fakeLinker struct {
	mu    sync.Mutex
	err   error
	calls []string
	from  []*accounts.Browser // what each link was given
}

func (l *fakeLinker) note(call string, err error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, call)
	return err
}

func (l *fakeLinker) LinkWithSignInLink(_ context.Context, id, v string, b *accounts.Browser) error {
	l.mu.Lock()
	l.from = append(l.from, b)
	l.mu.Unlock()
	return l.note("link:"+id+":"+v, l.err)
}
func (l *fakeLinker) LinkWithCookie(_ context.Context, id, v string, b *accounts.Browser) error {
	l.mu.Lock()
	l.from = append(l.from, b)
	l.mu.Unlock()
	return l.note("cookie:"+id+":"+v, l.err)
}
func (l *fakeLinker) ChooseAddress(_ context.Context, id, v string) error {
	return l.note("address:"+id+":"+v, l.err)
}
func (l *fakeLinker) ChooseCard(_ context.Context, id, v string) error {
	return l.note("card:"+id+":"+v, l.err)
}

func (g rig) post(t *testing.T, email, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	return g.postFrom(t, email, path, form, nil)
}

// postFrom is post from a browser that sends these headers.
func (g rig) postFrom(t *testing.T, email, path string, form url.Values, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "https://yandex.example.test"+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://yandex.example.test")
	proof, err := pretend.Proof(email, access.Site)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(access.Header, proof)
	maps.Copy(req.Header, header)
	w := httptest.NewRecorder()
	g.h.ServeHTTP(w, req)
	return w
}

func wantNotice(t *testing.T, w *httptest.ResponseRecorder, code string) {
	t.Helper()
	u, err := url.Parse(w.Header().Get("Location"))
	if err != nil || w.Code != http.StatusSeeOther || u.Path != "/" || u.Query().Get("notice") != code {
		t.Errorf("got %d to %q, want a redirect with notice %q", w.Code, w.Header().Get("Location"), code)
	}
}

const alex = "idalexexample.com"

func TestLinkingSendsThePastedValueAndSaysSo(t *testing.T) {
	t.Parallel()
	g := newRig(t, false, fakeChoices{}, 5)
	wantNotice(t, g.post(t, "alex@example.com", "/link", url.Values{"link": {" https://yandex.example.test/x?t=abc "}}), "linked")
	wantNotice(t, g.post(t, "alex@example.com", "/cookie", url.Values{"cookie": {"cookiesecret"}}), "linked")
	if got := strings.Join(g.lk.calls, "|"); got != "link:"+alex+":https://yandex.example.test/x?t=abc|cookie:"+alex+":cookiesecret" {
		t.Errorf("calls %s", got)
	}
}

func TestLinkNoticesSayWhatWentWrong(t *testing.T) {
	t.Parallel()
	for err, want := range map[error]string{
		fmt.Errorf("x: %w", accounts.ErrBadLink):       "bad_link",
		fmt.Errorf("x: %w", accounts.ErrBadCookie):     "bad_cookie",
		fmt.Errorf("x: %w", accounts.ErrLinkRefused):   "link_refused",
		fmt.Errorf("x: %w", accounts.ErrLinkUnchecked): "link_unchecked",
		errString("Yandex Eats did not answer"):        "yandex_failed",
	} {
		g := newRig(t, false, fakeChoices{}, 5)
		g.lk.err = err
		wantNotice(t, g.post(t, "alex@example.com", "/link", url.Values{"link": {"x"}}), want)
		wantNotice(t, g.post(t, "alex@example.com", "/cookie", url.Values{"cookie": {"x"}}), want)
	}
}

func TestLinkingAgainSaysThePastedDeviceIDWasForgottenOnlyWhenALinkDroppedOne(t *testing.T) {
	t.Parallel()
	const forgot = "The device id you pasted was forgotten: paste it again if orders should still carry it."
	for _, path := range []string{"/link", "/cookie"} {
		for said, err := range map[string]error{"Your Yandex account is linked.": nil, "could not be reached to check it": accounts.ErrLinkUnchecked} {
			g := deviceRig(t, &accounts.PastedDevice{ID: deviceID, SavedAt: noon})
			g.lk.err = err
			to := g.post(t, "alex@example.com", path, nil).Header().Get("Location")
			// As a link leaves the record; the fake linker changes none.
			rec := g.accs.recs[alex]
			rec.Pasted = nil
			g.accs.recs[alex] = rec
			has(t, g.visit(t, to), true, said, forgot)
			has(t, to, false, "00000000-0000", "form=")

			has(t, g.visit(t, g.post(t, "alex@example.com", path, nil).Header().Get("Location")), false, "forgotten")
		}
		g := deviceRig(t, &accounts.PastedDevice{ID: deviceID, SavedAt: noon})
		g.lk.err = accounts.ErrLinkRefused
		wantNotice(t, g.post(t, "alex@example.com", path, nil), "link_refused")
	}
}

func TestAFailedLinkNeverEchoesOrLogsWhatWasPasted(t *testing.T) {
	t.Parallel()
	const secret = "SUPERSECRETTOKEN123"
	for name, err := range map[string]error{"refused": accounts.ErrLinkRefused, "down": errString(secret)} {
		g := newRig(t, false, fakeChoices{}, 5)
		g.lk.err = err
		for _, f := range []struct{ path, field string }{{"/link", "link"}, {"/cookie", "cookie"}} {
			w := g.post(t, "alex@example.com", f.path, url.Values{f.field: {secret}})
			want := "link_refused"
			if name == "down" {
				want = "yandex_failed"
			}
			wantNotice(t, w, want)
			if strings.Contains(w.Body.String()+w.Header().Get("Location"), secret) {
				t.Errorf("%s %s: the response echoes the value", name, f.path)
			}
		}
		if strings.Contains(g.log.String(), secret) {
			t.Errorf("%s: the log holds the value:\n%s", name, g.log)
		}
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestABigFormIsRefused(t *testing.T) {
	t.Parallel()
	g := newRig(t, false, fakeChoices{}, 5)
	w := g.post(t, "alex@example.com", "/link", url.Values{"link": {strings.Repeat("a", maxForm+1)}})
	if w.Code != http.StatusBadRequest || len(g.lk.calls) != 0 {
		t.Errorf("status %d, calls %v", w.Code, g.lk.calls)
	}
}

func TestUnlinkMarksTheAccountUnlinked(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, false, fakeChoices{}, accounts.Settings{})
	wantNotice(t, g.post(t, "alex@example.com", "/unlink", nil), "unlinked")
	if g.accs.recs[alex].State == accounts.Linked {
		t.Error("still linked")
	}
}

func TestChoosingAnAddressAndACard(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, true, fakeChoices{}, accounts.Settings{})
	wantNotice(t, g.post(t, "alex@example.com", "/address", url.Values{"address_id": {"a2"}}), "saved")
	wantNotice(t, g.post(t, "alex@example.com", "/card", url.Values{"card_id": {"c1"}}), "saved")
	wantNotice(t, g.post(t, "alex@example.com", "/address", nil), "needs_choice")
	g.lk.err = accounts.ErrNoSuchChoice
	wantNotice(t, g.post(t, "alex@example.com", "/address", url.Values{"address_id": {"zz"}}), "needs_choice")
	g.lk.err = accounts.ErrNeedBasket
	wantNotice(t, g.post(t, "alex@example.com", "/card", url.Values{"card_id": {"c1"}}), "needs_choice")
	g.lk.err = wolt.ErrUnauthorized
	wantNotice(t, g.post(t, "alex@example.com", "/address", url.Values{"address_id": {"a1"}}), "yandex_refused")
}

func TestOrderingOnWithoutALimitIsSavedButSaysItIsRefused(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, true, fakeChoices{}, accounts.Settings{})
	wantNotice(t, g.post(t, "alex@example.com", "/ordering", url.Values{"ordering": {"on"}}), "needs_limit")
	if !g.accs.recs[alex].Settings.Ordering {
		t.Error("ordering not saved as on")
	}
	wantNotice(t, g.post(t, "alex@example.com", "/limit", url.Values{"limit": {"20"}, "currency": {"eur"}}), "saved")
	wantNotice(t, g.post(t, "alex@example.com", "/ordering", url.Values{"ordering": {"on"}}), "saved")
	wantNotice(t, g.post(t, "alex@example.com", "/ordering", url.Values{"ordering": {"off"}}), "saved")
	if g.accs.recs[alex].Settings.Ordering {
		t.Error("ordering not saved as off")
	}
	wantNotice(t, g.post(t, "alex@example.com", "/ordering", url.Values{"ordering": {"maybe"}}), "needs_choice")
}

func TestOrderingAndCardFormsDoNotExistWhenOrderingIsOff(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, false, fakeChoices{}, accounts.Settings{})
	for _, p := range []string{"/ordering", "/card"} {
		if w := g.post(t, "alex@example.com", p, url.Values{"ordering": {"on"}, "card_id": {"c1"}}); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
	if g.accs.recs[alex].Settings.Ordering {
		t.Error("ordering turned on")
	}
}

func TestLimitIsReadWithTheCurrencysOwnDecimals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		amount, cur string
		want        int64
		ok          bool
	}{
		{"25.50", "EUR", 2550, true},
		{"25", "EUR", 2500, true},
		{" 0.5 ", "KZT", 50, true},
		{"1500", "JPY", 1500, true},
		{"1500.5", "JPY", 0, false},
		{"25.505", "EUR", 0, false},
		{"25.", "EUR", 0, false},
		{".5", "EUR", 0, false},
		{"-5", "EUR", 0, false},
		{"+5", "EUR", 0, false},
		{"1e3", "EUR", 0, false},
		{"", "EUR", 0, false},
		{"5", "XXX", 0, false},
		{"5", "", 0, false},
		{"99999999999999999999", "EUR", 0, false},
	}
	for _, tc := range tests {
		got, ok := ParseAmount(tc.amount, tc.cur)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("ParseAmount(%q, %q) = %d, %v", tc.amount, tc.cur, got, ok)
		}
	}
}

func TestLimitFormStoresMinorUnitsAndRefusesBadOnes(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, true, fakeChoices{}, accounts.Settings{})
	wantNotice(t, g.post(t, "alex@example.com", "/limit", url.Values{"limit": {"1500"}, "currency": {"jpy"}}), "saved")
	if l := g.accs.recs[alex].Settings.Limit; l == nil || *l != (wolt.Money{Amount: 1500, Currency: "JPY"}) {
		t.Errorf("limit %+v", l)
	}
	for _, bad := range []string{"0", "0.00", "abc", "-1"} {
		wantNotice(t, g.post(t, "alex@example.com", "/limit", url.Values{"limit": {bad}, "currency": {"EUR"}}), "bad_limit")
	}
	if l := g.accs.recs[alex].Settings.Limit; l == nil || l.Amount != 1500 {
		t.Errorf("a refused limit changed the saved one: %+v", l)
	}
	if !strings.Contains(g.get(t, "alex@example.com", access.Site).Body.String(), `value="1500"`) {
		t.Error("the page does not show a JPY limit without decimals")
	}
}

func TestOnePersonCannotChangeAnothersSettings(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, true, fakeChoices{}, accounts.Settings{})
	g.get(t, "sam@example.com", access.Site)
	g.post(t, "sam@example.com", "/limit", url.Values{"limit": {"9"}, "currency": {"EUR"}, "id": {alex}})
	g.post(t, "sam@example.com", "/ordering", url.Values{"ordering": {"on"}, "id": {alex}})
	if s := g.accs.recs[alex].Settings; s.Limit != nil || s.Ordering {
		t.Errorf("another person's settings changed: %+v", s)
	}
	if s := g.accs.recs["idsamexample.com"].Settings; s.Limit == nil || !s.Ordering {
		t.Errorf("own settings not saved: %+v", s)
	}
}

func TestActionsNeedAnAccessProof(t *testing.T) {
	t.Parallel()
	g := newRig(t, false, fakeChoices{}, 5)
	req := httptest.NewRequest("POST", "https://yandex.example.test/link", strings.NewReader("link=x"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://yandex.example.test")
	w := httptest.NewRecorder()
	g.h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized || len(g.lk.calls) != 0 {
		t.Errorf("status %d, calls %v", w.Code, g.lk.calls)
	}
}

func TestAHeldAccountIsToldWhyOrderingStaysOffAndWhenItCanBeTurnedOn(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, true, fakeChoices{}, accounts.Settings{})
	g.accs.held = &accounts.HeldError{Until: time.Date(2026, 3, 2, 9, 30, 0, 0, time.UTC)}
	g.accs.writeErr = g.accs.held
	wantNotice(t, g.post(t, "alex@example.com", "/ordering", url.Values{"ordering": {"on"}}), "order_held")
	req := httptest.NewRequest("GET", "https://yandex.example.test/?notice=order_held", nil)
	proof, err := pretend.Proof("alex@example.com", access.Site)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(access.Header, proof)
	w := httptest.NewRecorder()
	g.h.ServeHTTP(w, req)
	contains(t, w, "order history", "2 March 2026 at 09:30 UTC")
}

const chrome = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/158.0.0.0 Safari/537.36"

func browserHeader(userAgent string) http.Header {
	h := http.Header{}
	h.Set("User-Agent", userAgent)
	h.Set("Accept-Language", "en-GB;q=0.9, pt;q=0.8")
	h.Set("Sec-CH-UA", `"Chromium";v="158"`)
	h.Set("Sec-CH-UA-Mobile", "?0")
	h.Set("Sec-CH-UA-Platform", `"Linux"`)
	return h
}

func screenForm() url.Values {
	return url.Values{"screen_width": {"2560"}, "screen_height": {"1440"}, "colour_depth": {"30"}, "tz_offset": {"-60"}}
}

func sentBrowser() accounts.Browser {
	return accounts.Browser{
		UserAgent: chrome, Language: "en-GB", ScreenWidth: 2560, ScreenHeight: 1440, ColorDepth: 30, TimeZoneOffset: -60,
		Brands: `"Chromium";v="158"`, Mobile: "?0", Platform: `"Linux"`,
	}
}

func TestLinkingByLinkAndByCookiePassesTheBrowserItIsDoneFrom(t *testing.T) {
	t.Parallel()
	g := newRig(t, false, fakeChoices{}, 5)
	for _, path := range []string{"/link", "/cookie"} {
		wantNotice(t, g.postFrom(t, "alex@example.com", path, screenForm(), browserHeader(chrome)), "linked")
	}
	if len(g.lk.from) != 2 {
		t.Fatalf("links %d", len(g.lk.from))
	}
	for _, b := range g.lk.from {
		if b == nil || *b != sentBrowser() {
			t.Errorf("browser %+v, want %+v", b, sentBrowser())
		}
	}
	if strings.Contains(g.log.String(), "Mozilla") {
		t.Errorf("the log holds the user agent:\n%s", g.log)
	}
}

func TestUsingThisBrowserKeepsItsZoneByName(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, false, fakeChoices{}, accounts.Settings{})
	form := screenForm()
	form.Set("tz_name", "Europe/Berlin")
	wantNotice(t, g.postFrom(t, "alex@example.com", "/browser", form, browserHeader(chrome)), "browser_saved")
	if b := g.accs.recs[alex].Browser; b == nil || b.TimeZoneName != "Europe/Berlin" {
		t.Errorf("browser %+v", b)
	}
	if strings.Contains(g.log.String(), "Berlin") {
		t.Errorf("the log holds the zone:\n%s", g.log)
	}
}

func TestWithoutTheScriptTheScreenAndTimeZoneAreTheStandardBrowsers(t *testing.T) {
	t.Parallel()
	g := newRig(t, false, fakeChoices{}, 5)
	empty := url.Values{"screen_width": {""}, "screen_height": {""}, "colour_depth": {""}, "tz_offset": {""}}
	g.postFrom(t, "alex@example.com", "/link", empty, browserHeader(chrome))
	b, std := g.lk.from[0], wolt.Standard(time.Now()).Browser
	if b == nil || b.UserAgent != chrome || b.ScreenWidth != std.ScreenWidth || b.ScreenHeight != std.ScreenHeight ||
		b.ColorDepth != std.ColorDepth || b.TimeZoneOffset != std.TimeZoneOffset {
		t.Errorf("browser %+v", b)
	}
}

func TestWhatIsNotABrowsersUserAgentRecordsNothing(t *testing.T) {
	t.Parallel()
	for _, agent := range []string{"curl/8.0", chrome + "\x01", ""} {
		g := newRig(t, false, fakeChoices{}, 5)
		wantNotice(t, g.postFrom(t, "alex@example.com", "/cookie", screenForm(), browserHeader(agent)), "linked")
		if g.lk.from[0] != nil {
			t.Errorf("%q: passed %+v", agent, g.lk.from[0])
		}
	}
}

func TestUsingThisBrowserReplacesOnlyTheRecordedBrowser(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, true, fakeChoices{}, accounts.Settings{AddressID: "a1", CardID: "c1", Ordering: true, Limit: &wolt.Money{Amount: 2550, Currency: "EUR"}})
	before := g.accs.recs[alex]
	before.ClientID, before.Pasted = "made-up-client", &accounts.PastedDevice{ID: "rjs-made-up"}
	before.Browser = &accounts.Browser{UserAgent: "Mozilla/5.0 (old)"}
	g.accs.recs[alex] = before

	wantNotice(t, g.postFrom(t, "alex@example.com", "/browser", screenForm(), browserHeader(chrome)), "browser_saved")
	after := g.accs.recs[alex]
	want := sentBrowser()
	want.RecordedAt = noon
	if after.Browser == nil || *after.Browser != want {
		t.Errorf("browser %+v, want %+v", after.Browser, want)
	}
	after.Browser = before.Browser
	if !reflect.DeepEqual(after, before) {
		t.Errorf("more than the browser changed: %+v", after)
	}

	// Another person's post lands on their own record, whatever it names.
	form := screenForm()
	form.Set("id", alex)
	g.postFrom(t, "sam@example.com", "/browser", form, browserHeader(chrome+" sam"))
	if got := g.accs.recs[alex].Browser.UserAgent; got != chrome {
		t.Errorf("alex's browser became %q", got)
	}
	if b := g.accs.recs["idsamexample.com"].Browser; b == nil || b.UserAgent != chrome+" sam" {
		t.Errorf("sam's browser %+v", b)
	}
	if strings.Contains(g.log.String(), "Mozilla") {
		t.Errorf("the log holds the user agent:\n%s", g.log)
	}
	has(t, g.visit(t, "/?notice=browser_saved"), true, "This browser is now the one Yandex Eats sees.")
}

func TestABrowserThatCannotBeReadOrSavedChangesNothingAndSaysSo(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, false, fakeChoices{}, accounts.Settings{})
	has(t, g.visit(t, g.postFrom(t, "alex@example.com", "/browser", screenForm(), browserHeader("curl/8.0")).Header().Get("Location")),
		true, "This browser&#39;s details could not be read, so nothing changed.")
	g.accs.writeErr = syscall.ENOSPC
	wantNotice(t, g.postFrom(t, "alex@example.com", "/browser", screenForm(), browserHeader(chrome)), "not_saved")
	if b := g.accs.recs[alex].Browser; b != nil {
		t.Errorf("saved %+v", b)
	}
}

func TestABrowserCannotBeReplacedFromAnotherSite(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, false, fakeChoices{}, accounts.Settings{})
	header := browserHeader(chrome)
	header.Set("Origin", "https://evil.example.test")
	if w := g.postFrom(t, "alex@example.com", "/browser", screenForm(), header); w.Code != http.StatusForbidden || g.accs.recs[alex].Browser != nil {
		t.Errorf("cross-origin post: %d", w.Code)
	}
}

const deviceID = "rjs-00000000-0000-4000-8000-000000000001"

func deviceRig(t *testing.T, pasted *accounts.PastedDevice) rig {
	g := linkedRig(t, true, fakeChoices{}, accounts.Settings{AddressID: "a1", CardID: "c1", Ordering: true, Limit: &wolt.Money{Amount: 2550, Currency: "EUR"}})
	rec := g.accs.recs[alex]
	rec.Browser, rec.Pasted = &accounts.Browser{UserAgent: chrome}, pasted
	g.accs.recs[alex] = rec
	return g
}

func saveDevice(value string) url.Values { return url.Values{"device": {value}, "do": {"save"}} }

func TestSavingADeviceIDStoresItAndTouchesNothingElse(t *testing.T) {
	t.Parallel()
	g := deviceRig(t, nil)
	before := g.accs.recs[alex]

	w := g.post(t, "alex@example.com", "/device", saveDevice(` "ravelinDeviceId=`+deviceID+`" `))
	wantNotice(t, w, "device_saved")
	after := g.accs.recs[alex]
	if after.Pasted == nil || *after.Pasted != (accounts.PastedDevice{ID: deviceID, SavedAt: noon}) {
		t.Errorf("pasted %+v", after.Pasted)
	}
	after.Pasted = nil
	if !reflect.DeepEqual(after, before) {
		t.Errorf("more than the device id changed: %+v", after)
	}
	body := g.visit(t, w.Header().Get("Location"))
	has(t, body, true, "Orders now carry the device id of your browser.")
	if strings.Contains(body+w.Header().Get("Location")+w.Body.String()+g.log.String(), "00000000-0000") {
		t.Errorf("the device id left the record:\n%s\n%s", body, g.log)
	}
}

func TestWhatIsNotADeviceIDIsRefusedWithoutBeingRepeatedAndThePartStaysOpen(t *testing.T) {
	t.Parallel()
	g := deviceRig(t, nil)
	w := g.post(t, "alex@example.com", "/device", saveDevice("https://yandex.example.test/me/magic_login?token=SECRETVALUE"))
	wantNotice(t, w, "device_bad")
	if p := g.accs.recs[alex].Pasted; p != nil {
		t.Errorf("saved %+v", p)
	}
	body := g.visit(t, w.Header().Get("Location"))
	has(t, body, true, "That is not a ravelinDeviceId cookie value, so nothing was saved.", "<details open>")
	if strings.Contains(body+w.Header().Get("Location")+w.Body.String()+g.log.String(), "SECRETVALUE") {
		t.Errorf("the pasted value came back:\n%s\n%s", body, g.log)
	}
}

func TestAnOversizedDevicePasteGetsThePagesNoticeAndIsNotRepeated(t *testing.T) {
	t.Parallel()
	g := deviceRig(t, nil)
	has(t, g.visit(t, "/"), true, `maxlength="200"`)
	w := g.post(t, "alex@example.com", "/device", saveDevice("SECRETVALUE"+strings.Repeat("a", maxForm)))
	wantNotice(t, w, "device_bad")
	if p := g.accs.recs[alex].Pasted; p != nil {
		t.Errorf("saved %+v", p)
	}
	if strings.Contains(w.Header().Get("Location")+w.Body.String()+g.log.String(), "SECRETVALUE") {
		t.Errorf("the pasted value came back:\n%s", g.log)
	}
}

func TestForgettingTheDeviceIDRemovesItAndSaysSo(t *testing.T) {
	t.Parallel()
	g := deviceRig(t, &accounts.PastedDevice{ID: deviceID, SavedAt: noon})
	body := g.after(t, "/device", url.Values{"do": {"forget"}})
	if p := g.accs.recs[alex].Pasted; p != nil {
		t.Errorf("still saved: %+v", p)
	}
	has(t, body, true, "Orders carry an id made on this server again.")
}

func TestADeviceIDThatCannotBeSavedSaysSo(t *testing.T) {
	t.Parallel()
	g := deviceRig(t, nil)
	g.accs.writeErr = syscall.ENOSPC
	wantNotice(t, g.post(t, "alex@example.com", "/device", saveDevice(deviceID)), "not_saved")
}

// A tab left open can post after the account was unlinked or its sign-in ended.
func TestADeviceIDIsNotSavedOnAnAccountThatIsNotLinkedButCanStillBeForgotten(t *testing.T) {
	t.Parallel()
	for name, state := range map[string]accounts.State{"unlinked": accounts.NotLinked, "expired": accounts.Expired} {
		g := deviceRig(t, nil)
		rec := g.accs.recs[alex]
		rec.State = state
		g.accs.recs[alex] = rec
		has(t, g.after(t, "/device", saveDevice(deviceID)), true, "Nothing was saved: your Yandex account is not linked.")
		if p := g.accs.recs[alex].Pasted; p != nil {
			t.Errorf("%s: saved %+v", name, p)
		}
		rec.Pasted = &accounts.PastedDevice{ID: deviceID, SavedAt: noon}
		g.accs.recs[alex] = rec
		wantNotice(t, g.post(t, "alex@example.com", "/device", url.Values{"do": {"forget"}}), "device_forgotten")
		if p := g.accs.recs[alex].Pasted; p != nil {
			t.Errorf("%s: still saved: %+v", name, p)
		}
	}
}

func TestWithOrderingOffNoDeviceIDIsAskedForOrSaved(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, false, fakeChoices{}, accounts.Settings{})
	has(t, g.visit(t, "/"), false, `name="device"`, "ravelinDeviceId", "Forget device id")
	if w := g.post(t, "alex@example.com", "/device", saveDevice(deviceID)); w.Code != http.StatusNotFound {
		t.Errorf("save: %d", w.Code)
	}
	if p := g.accs.recs[alex].Pasted; p != nil {
		t.Errorf("saved %+v", p)
	}
}

func TestADeviceIDSavedBeforeOrderingWasTurnedOffCanStillBeForgotten(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, false, fakeChoices{}, accounts.Settings{})
	rec := g.accs.recs[alex]
	rec.Pasted = &accounts.PastedDevice{ID: deviceID, SavedAt: noon}
	g.accs.recs[alex] = rec
	has(t, g.visit(t, "/"), true, `value="forget">Forget device id</button>`)
	has(t, g.visit(t, "/?notice=device_saved"), false, "Orders now carry")
	has(t, g.after(t, "/device", url.Values{"do": {"forget"}}), true, "Orders carry an id made on this server again.")
	if p := g.accs.recs[alex].Pasted; p != nil {
		t.Errorf("still saved: %+v", p)
	}
}

func TestADeviceIDCannotBeSetFromAnotherSite(t *testing.T) {
	t.Parallel()
	g := deviceRig(t, nil)
	header := http.Header{}
	header.Set("Origin", "https://evil.example.test")
	if w := g.postFrom(t, "alex@example.com", "/device", saveDevice(deviceID), header); w.Code != http.StatusForbidden || g.accs.recs[alex].Pasted != nil {
		t.Errorf("cross-origin post: %d", w.Code)
	}
}
