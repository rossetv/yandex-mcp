//go:build unported

package site

import (
	"context"
	"html"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

func (g rig) visit(t *testing.T, path string) string {
	t.Helper()
	req := httptest.NewRequest("GET", "https://yandex.example.test"+path, nil)
	proof, err := pretend.Proof("alex@example.com", access.Site)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(access.Header, proof)
	w := httptest.NewRecorder()
	g.h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: status %d\n%s", path, w.Code, w.Body.String())
	}
	return w.Body.String()
}

// after follows the redirect of a form post.
func (g rig) after(t *testing.T, path string, form url.Values) string {
	t.Helper()
	return g.visit(t, g.post(t, "alex@example.com", path, form).Header().Get("Location"))
}

func has(t *testing.T, body string, want bool, parts ...string) {
	t.Helper()
	for _, s := range parts {
		if strings.Contains(body, s) != want {
			t.Errorf("page holds %q: want %v\n%s", s, want, body)
		}
	}
}

func TestAChosenAddressThatIsGoneIsSaidSoAndAnotherCanBePicked(t *testing.T) {
	t.Parallel()
	gone := accounts.Settings{AddressID: "a0", AddressName: "Old place"}
	one := linkedRig(t, false, fakeChoices{addrs: []wolt.Address{{ID: "a1", Name: "Home"}}}, gone).visit(t, "/")
	has(t, one, true, "no longer saved", `action="/address"`, `value="" disabled selected`, `value="a1"`)
	none := linkedRig(t, false, fakeChoices{}, gone).visit(t, "/")
	has(t, none, true, "no longer saved", "no saved address")
	has(t, none, false, "Old place", "Deliver to:")
}

func TestASavedCardThatCannotPayIsSaidSoAndNoDefaultIsShownInItsPlace(t *testing.T) {
	t.Parallel()
	set := accounts.Settings{CardID: "c0", CardLabel: "Visa ·· 0000"}
	other := wolt.Card{ID: "c1", Scheme: "visa", Last4: "1234", Enabled: true, Default: true}
	for name, cards := range map[string][]wolt.Card{
		"removed":  {other},
		"disabled": {other, {ID: "c0", Scheme: "visa", Last4: "0000"}},
	} {
		body := linkedRig(t, true, fakeChoices{cards: cards}, set).visit(t, "/")
		has(t, body, true, "Visa ·· 0000 can&#39;t be used", `<option value="" disabled selected>Choose a card</option>`)
		if strings.Contains(body, `<option value="" selected>`) {
			t.Errorf("%s: Yandex Eats' default card is shown as chosen", name)
		}
	}
	noDefault := linkedRig(t, true, fakeChoices{cards: []wolt.Card{{ID: "c1", Enabled: true}}}, accounts.Settings{}).visit(t, "/")
	has(t, noDefault, true, `<option value="" disabled selected>Choose a card</option>`)
	has(t, noDefault, false, "default card</option>")
	none := linkedRig(t, true, fakeChoices{cards: []wolt.Card{{ID: "c0"}}}, set).visit(t, "/")
	has(t, none, true, "no card that can be used")
	has(t, none, false, "Pay with", `action="/card"`)
}

func TestSavingTheCardPlaceholderDoesNotChooseTheDefault(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, true, fakeChoices{}, accounts.Settings{})
	wantNotice(t, g.post(t, "alex@example.com", "/card", nil), "needs_choice")
	if len(g.lk.calls) != 0 {
		t.Errorf("calls %v", g.lk.calls)
	}
}

func TestALimitMayUseACommaForTheDecimalMark(t *testing.T) {
	t.Parallel()
	for typed, want := range map[string]int64{"25,50": 2550, " 25,5 ": 2550, "1,000": 0, "1.000,50": 0, "1,5,": 0, ",5": 0, "25,": 0} {
		g := linkedRig(t, true, fakeChoices{}, accounts.Settings{})
		g.post(t, "alex@example.com", "/limit", url.Values{"limit": {typed}, "currency": {"EUR"}})
		var got int64
		if l := g.accs.recs[alex].Settings.Limit; l != nil {
			got = l.Amount
		}
		if got != want {
			t.Errorf("%q saved %d, want %d", typed, got, want)
		}
	}
}

func TestARefusedLimitNamesTheFormAndCurrencyAndKeepsWhatWasTyped(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, true, fakeChoices{}, accounts.Settings{})
	body := g.after(t, "/limit", url.Values{"limit": {"€20"}, "currency": {"eur"}})
	has(t, body, true, "in EUR", "25.50", `value="€20"`, `value="eur"`, "No limit is set")
	has(t, g.after(t, "/limit", url.Values{"limit": {"9.5"}, "currency": {"JPY"}}), true, "in JPY", "whole number", `value="9.5"`)
	has(t, g.after(t, "/limit", url.Values{"limit": {"9"}, "currency": {"EURO"}}), true, "three-letter", `value="EURO"`)
	// A link from elsewhere cannot fill the form with an amount that one click would save.
	has(t, g.visit(t, "/?notice=bad_limit&limit=9999&currency=EUR"), false, `value="9999"`)
	has(t, g.visit(t, "/?notice=bad_limit&limit=9999&currency=EURO"), false, `value="9999"`)
	// A browser drops line breaks from a text field, which would turn a refused value into an accepted one.
	for _, q := range []string{"limit=99%0A99&currency=EUR", "limit=99%0D99&currency=EUR", "limit=9999&currency=EU%0AR"} {
		has(t, g.visit(t, "/?notice=bad_limit&"+q), true, `value="" placeholder="25.00"`, `value="" placeholder="EUR"`)
	}
}

func TestARefusedCurrencyIsNotShownBesideTheSavedAmount(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, true, fakeChoices{}, accounts.Settings{Limit: &wolt.Money{Amount: 10000, Currency: "EUR"}})
	has(t, g.after(t, "/limit", url.Values{"limit": {"20"}, "currency": {"EURO"}}), true, `value="" placeholder="25.00"`, `value="EURO"`)
}

func TestAFailedActionSaysWhatReallyFailedAndLogsItWithoutSecrets(t *testing.T) {
	t.Parallel()
	const path = "/data/accounts/idalexexample.com.json"
	disk := &fs.PathError{Op: "open", Path: path, Err: syscall.ENOSPC}
	for _, tc := range []struct {
		err  error
		want string
	}{{accounts.ErrExpired, "expired"}, {accounts.ErrNotLinked, "not_linked"}, {disk, "not_saved"}} {
		g := newRig(t, true, fakeChoices{}, 5)
		g.lk.err = tc.err
		for p, form := range map[string]url.Values{"/link": {"link": {"x"}}, "/cookie": {"cookie": {"x"}}, "/address": {"address_id": {"a"}}, "/card": {"card_id": {"c"}}} {
			wantNotice(t, g.post(t, "alex@example.com", p, form), tc.want)
		}
		if strings.Contains(g.log.String(), path) || !strings.Contains(g.log.String(), "error=") {
			t.Errorf("log for %s:\n%s", tc.want, g.log)
		}
	}
	g := linkedRig(t, true, fakeChoices{}, accounts.Settings{})
	g.accs.writeErr = disk
	wantNotice(t, g.post(t, "alex@example.com", "/unlink", nil), "not_saved")
	wantNotice(t, g.post(t, "alex@example.com", "/ordering", url.Values{"ordering": {"on"}}), "not_saved")
	wantNotice(t, g.post(t, "alex@example.com", "/limit", url.Values{"limit": {"9"}, "currency": {"EUR"}}), "not_saved")
	if !strings.Contains(g.log.String(), "no space left") || strings.Contains(g.log.String(), path) {
		t.Errorf("log:\n%s", g.log)
	}
}

func TestAnAccountThatCannotBeMadeOrReadIsLoggedWithoutItsFile(t *testing.T) {
	t.Parallel()
	const path = "/data/accounts/idalexexample.com.json"
	disk := &fs.PathError{Op: "open", Path: path, Err: syscall.ENOSPC}
	for name, fail := range map[string]func(*fakeAccounts){
		"made": func(f *fakeAccounts) { f.createErr = disk },
		"read": func(f *fakeAccounts) { f.readErr = disk },
	} {
		g := newRig(t, true, fakeChoices{}, 5)
		fail(g.accs)
		g.get(t, "alex@example.com", access.Site)
		if strings.Contains(g.log.String(), path) || !strings.Contains(g.log.String(), "no space left") {
			t.Errorf("%s, log:\n%s", name, g.log)
		}
	}
}

// The errors come from the real client, so a change to how it words a 429 is caught.
func TestWoltLimitingASignInIsNotCalledSilence(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }))
	t.Cleanup(srv.Close)
	var opts []wolt.Option
	for _, h := range []wolt.Host{wolt.HostAuth, wolt.HostRestaurant, wolt.HostConsumer, wolt.HostPayment} {
		opts = append(opts, wolt.WithBaseURL(h, srv.URL))
	}
	c := wolt.New(opts...)
	_, signIn := c.ExchangeSignInToken(context.Background(), "made-up")
	_, call := c.DeliveryInfo(context.Background(), "made-up")
	for _, err := range []error{signIn, call} {
		g := newRig(t, false, fakeChoices{}, 5)
		g.lk.err = err
		wantNotice(t, g.post(t, "alex@example.com", "/link", url.Values{"link": {"x"}}), "yandex_busy")
	}
}

type expiringChoices struct {
	fakeChoices
	accs *fakeAccounts
}

func (c *expiringChoices) Addresses(context.Context, string) ([]wolt.Address, error) {
	err := c.accs.Update(alex, func(r *accounts.Record) error { r.State = accounts.Expired; return nil })
	if err != nil {
		return nil, err
	}
	return nil, accounts.ErrExpired
}

func TestASignInThatExpiresWhileThePageLoadsIsShownAsExpired(t *testing.T) {
	t.Parallel()
	ch := &expiringChoices{}
	g := newRig(t, false, ch, 5)
	ch.accs = g.accs
	g.accs.recs[alex] = accounts.Record{State: accounts.Linked, LastUsed: noon}
	body := g.visit(t, "/?notice=linked")
	has(t, body, true, "Sign-in expired")
	has(t, body, false, ">Linked<", notices["linked"])
}

func TestANoticeFromTheAddressBarShowsOnlyWhenItIsStillTrue(t *testing.T) {
	t.Parallel()
	unlinked := newRig(t, true, fakeChoices{}, 5)
	for _, code := range []string{"linked", "saved", "needs_limit", "expired", "link_unchecked", "yandex_slow"} {
		has(t, unlinked.visit(t, "/?notice="+code), false, `class="notice"`)
	}
	linked := linkedRig(t, true, fakeChoices{}, accounts.Settings{Limit: &wolt.Money{Amount: 1, Currency: "EUR"}})
	for _, code := range []string{"unlinked", "needs_limit", "not_linked", "expired", "bad_link"} {
		has(t, linked.visit(t, "/?notice="+code), false, `class="notice"`)
	}
	has(t, linked.visit(t, "/?notice=saved"), true, notices["saved"])
}

func TestTheCookieFormStaysOpenAfterAnyFailureOfIt(t *testing.T) {
	t.Parallel()
	g := newRig(t, false, fakeChoices{}, 5)
	for _, err := range []error{accounts.ErrLinkRefused, errString("down"), accounts.ErrBadCookie} {
		g.lk.err = err
		has(t, g.after(t, "/cookie", url.Values{"cookie": {"x"}}), true, "<details open>")
	}
	g.lk.err = accounts.ErrLinkRefused
	has(t, g.after(t, "/link", url.Values{"link": {"x"}}), false, "<details open>")
}

// A browser treats the empty value of Yandex Eats' default card as nothing chosen, and would not send a required list.
func TestTheCardListIsRequiredOnlyWhileNothingInItIsChosen(t *testing.T) {
	t.Parallel()
	ch := fakeChoices{cards: []wolt.Card{{ID: "c1", Enabled: true, Default: true}}}
	chosen := linkedRig(t, true, ch, accounts.Settings{CardID: "c1"}).visit(t, "/")
	has(t, chosen, true, `<select id="card_id" name="card_id">`, "default card</option>")
	unset := linkedRig(t, true, ch, accounts.Settings{CardID: "c0"}).visit(t, "/")
	has(t, unset, true, `<select id="card_id" name="card_id" required>`, "Choose a card")
}

func TestARefusalByWoltIsNotCalledSilence(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, true, fakeChoices{}, accounts.Settings{})
	for _, err := range []error{&wolt.StatusError{Status: http.StatusUnprocessableEntity}, wolt.ErrUnauthorized} {
		g.lk.err = err
		body := g.after(t, "/address", url.Values{"address_id": {"a1"}})
		has(t, body, true, "Yandex Eats refused")
		has(t, body, false, "did not answer")
	}
}

func TestARefusedTwoDecimalLimitAsksForNoThousandsSeparators(t *testing.T) {
	t.Parallel()
	g := linkedRig(t, true, fakeChoices{}, accounts.Settings{})
	for _, currency := range []string{"EUR", "EURO"} {
		has(t, g.after(t, "/limit", url.Values{"limit": {"1,000.00"}, "currency": {currency}}), true, "thousands separators")
	}
}

func TestAnAccountSavedAsLinkedWithoutASessionIsToldToLinkAgain(t *testing.T) {
	t.Parallel()
	for _, session := range []*accounts.Session{nil, {Access: "made-up"}} {
		g := newRig(t, false, fakeChoices{}, 5)
		g.accs.recs[alex] = accounts.Record{State: accounts.Linked, Session: session, LastUsed: noon}
		g.lk.err = accounts.ErrNotLinked
		has(t, g.after(t, "/address", url.Values{"address_id": {"a1"}}), true, `class="notice"`, "link it again", "Unlink Yandex account")
	}
}

func recordedRig(t *testing.T, b *accounts.Browser) rig {
	g := linkedRig(t, true, fakeChoices{addrs: []wolt.Address{{ID: "a1", Name: "Home"}}}, accounts.Settings{})
	rec := g.accs.recs[alex]
	rec.Browser = b
	g.accs.recs[alex] = rec
	return g
}

func TestTheBrowserSectionShowsWhatWoltSeesBetweenTheAddressAndTheConnector(t *testing.T) {
	t.Parallel()
	b := sentBrowser()
	b.RecordedAt = noon
	body := recordedRig(t, &b).visit(t, "/")
	has(t, html.UnescapeString(body), true, "Yandex Eats sees Claude as this browser:", `<div class="field">`+chrome+`</div>`,
		"Screen 2560 × 1440 · language en-GB · time zone UTC+1 · recorded 5 Jan 2026",
		`<button class="btn" type="submit">Use the browser I'm in now</button>`)
	has(t, body, false, "No browser is recorded yet")
	address, browser, connector := strings.Index(body, "Deliver to"), strings.Index(body, "<h2>Browser</h2>"), strings.Index(body, "Claude connector URL")
	if address < 0 || browser < address || connector < browser {
		t.Errorf("sections at %d, %d, %d", address, browser, connector)
	}
	_, form, _ := strings.Cut(body, `action="/browser"`)
	form, _, _ = strings.Cut(form, "</form>")
	has(t, form, true, `name="screen_width"`, `name="screen_height"`, `name="colour_depth"`, `name="tz_offset"`)
}

func TestWithNoBrowserRecordedThePageSaysWoltSeesAStandardOne(t *testing.T) {
	t.Parallel()
	body := recordedRig(t, nil).visit(t, "/")
	has(t, body, true, "No browser is recorded yet, so Yandex Eats sees a standard one.",
		`<button class="btn p" type="submit">Use the browser I&#39;m in now</button>`, `action="/browser"`)
	has(t, body, false, "Yandex Eats sees Claude as this browser")
}

func TestTheBrowserLineNamesTheConfiguredLanguageWhenTheBrowsersIsNotSent(t *testing.T) {
	t.Parallel()
	for _, theirs := range []string{"fr-FR", ""} {
		b := sentBrowser()
		b.Language, b.RecordedAt = theirs, noon
		body := recordedRig(t, &b).visit(t, "/")
		has(t, body, true, "1440 · language en · time zone")
		has(t, body, false, "fr-FR")
	}
}

// The stored offset is JavaScript's, which counts westwards.
func TestTheTimeZoneIsShownEastOfUTCAndAnUnknownLanguageIsLeftOut(t *testing.T) {
	t.Parallel()
	for offset, want := range map[int]string{0: "UTC", -330: "UTC+5:30", 300: "UTC-5", 210: "UTC-3:30"} {
		b := sentBrowser()
		b.Language, b.TimeZoneOffset, b.RecordedAt = "", offset, noon
		g := recordedRig(t, &b)
		g.site.cfg.Language = ""
		body := g.visit(t, "/")
		// The + may reach the page as a character reference.
		has(t, html.UnescapeString(body), true, "1440 · time zone "+want+" · recorded")
	}
}

func TestThePageSaysWhenThePersonIsInAnotherBrowserThanTheRecordedOne(t *testing.T) {
	t.Parallel()
	const line = "You are in a different browser, or a newer version of this one, right now."
	for name, tt := range map[string]struct {
		recorded *accounts.Browser
		now      string
		want     bool
	}{
		"the same":      {&accounts.Browser{UserAgent: chrome}, chrome, false},
		"another":       {&accounts.Browser{UserAgent: chrome}, chrome + " newer", true},
		"none recorded": {nil, chrome, false},
	} {
		req := httptest.NewRequest("GET", "https://yandex.example.test/", nil)
		req.Header.Set("User-Agent", tt.now)
		proof, err := pretend.Proof("alex@example.com", access.Site)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(access.Header, proof)
		w := httptest.NewRecorder()
		recordedRig(t, tt.recorded).h.ServeHTTP(w, req)
		if strings.Contains(w.Body.String(), `<p class="cap">`+line+`</p>`) != tt.want {
			t.Errorf("%s: want the line %v:\n%s", name, tt.want, w.Body)
		}
	}
}

func TestTheTimeZoneShownFollowsTheNamedZonesClock(t *testing.T) {
	t.Parallel()
	b := sentBrowser()
	b.TimeZoneName, b.RecordedAt = "Europe/Berlin", noon
	g := recordedRig(t, &b)
	for want, at := range map[string]time.Time{"UTC+1": noon, "UTC+2": time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)} {
		g.site.now = func() time.Time { return at }
		body := html.UnescapeString(g.visit(t, "/"))
		has(t, body, true, "time zone "+want+" · recorded")
		has(t, body, false, "Berlin")
	}
}

func TestPageEscapesTheRecordedUserAgent(t *testing.T) {
	t.Parallel()
	body := recordedRig(t, &accounts.Browser{UserAgent: "Mozilla/5.0 <b>x</b>"}).visit(t, "/")
	has(t, body, true, "Mozilla/5.0 &lt;b&gt;x&lt;/b&gt;")
	has(t, body, false, "<b>x</b>")
}

func TestThePageAPersonLinksFromWarnsAgainstASecondAccountAndThatACookieIsUsedUp(t *testing.T) {
	t.Parallel()
	for name, state := range map[string]accounts.State{"unlinked": accounts.NotLinked, "expired": accounts.Expired} {
		g := newRig(t, false, fakeChoices{}, 5)
		g.accs.recs[alex] = accounts.Record{State: state}
		body := html.UnescapeString(g.visit(t, "/"))
		steps, cookie, ok := strings.Cut(body, "</summary>")
		_, afterPrefer, preferred := strings.Cut(cookie, "Prefer the sign-in link: it gives this server a sign-in of its own.</p>")
		if !ok || !strings.Contains(steps, "Link the Yandex account you already order with. Yandex Eats treats a second account as a duplicate and can ban you for it.") ||
			!preferred || !strings.Contains(afterPrefer, "This uses up that browser's sign-in. Close Yandex Eats there and do not open it again in that browser, or Yandex Eats may end this link.") ||
			strings.Contains(body, "shared with this server") {
			t.Errorf("%s:\n%s", name, body)
		}
	}
}

func TestASavedDeviceIDIsSaidWithItsDateAndNeverShown(t *testing.T) {
	t.Parallel()
	g := deviceRig(t, &accounts.PastedDevice{ID: deviceID, SavedAt: noon})
	body := g.visit(t, "/")
	has(t, body, true, "Orders carry the device id of your browser, saved 5 Jan 2026.",
		`<button class="btn" type="submit" name="do" value="forget">Forget device id</button>`)
	has(t, body, false, "00000000-0000", "<details", `name="device"`)
}

func TestWithoutASavedDeviceIDTheFoldedPartOffersToPasteOne(t *testing.T) {
	t.Parallel()
	for name, b := range map[string]*accounts.Browser{"recorded": {UserAgent: chrome}, "not recorded": nil} {
		body := recordedRig(t, b).visit(t, "/")
		_, section, _ := strings.Cut(body, "<h2>Browser</h2>")
		section, _, _ = strings.Cut(section, "</section>")
		_, part, folded := strings.Cut(section, "<details>")
		if !folded {
			t.Errorf("%s: no folded part in the Browser section:\n%s", name, section)
		}
		has(t, part, true, "Optional: paste the <code>ravelinDeviceId</code> cookie", `action="/device"`,
			`<input id="device" name="device" type="password" required autocomplete="one-time-code" autocapitalize="off" spellcheck="false" maxlength="200" placeholder="rjs-…">`,
			"Paste it only from a browser where you use this same Yandex account.", `name="do" value="save">Save device id</button>`)
		has(t, body, false, "Forget device id")
	}
}
