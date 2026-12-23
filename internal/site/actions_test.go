package site

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

func TestLinkingGivesYandexTheBrowserThePersonUses(t *testing.T) {
	t.Parallel()
	g := newRig(t, false)
	g.visit(t, alex, "/")
	const agent = "Mozilla/5.0 (X11; Linux x86_64) Made-up/1.0"
	form := cookies(" "+devyandex.SessionA+" ", "two")
	wantNotice(t, g.serve(t, alex, postRequest("/link", form, http.Header{"User-Agent": {agent}})), "linked")
	b := g.record(t, alexID).Browser
	if b == nil || b.UserAgent != agent {
		t.Errorf("recorded %+v", b)
	}
}

func TestEachFailedLinkSaysWhyAndKeepsWhatWasLinked(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		cookie string
		status int
		err    error
		want   string
	}{
		"not signed in": {cookie: "made-up-stranger", want: "link_refused"},
		"wrong shape":   {cookie: "two words;", want: "bad_cookie"},
		"unreachable":   {cookie: devyandex.SessionB, status: http.StatusBadGateway, want: "yandex_failed"},
		"limiting":      {cookie: devyandex.SessionB, status: http.StatusTooManyRequests, want: "yandex_busy"},
		"refusing":      {cookie: devyandex.SessionB, status: http.StatusBadRequest, want: "yandex_refused"},
		"captcha":       {cookie: devyandex.SessionB, err: fmt.Errorf("x: %w", yandex.ErrCaptcha), want: "yandex_captcha"},
		"disk":          {cookie: devyandex.SessionB, err: &fs.PathError{Op: "open", Path: "/data/x", Err: syscall.ENOSPC}, want: "not_saved"},
	} {
		// A robot check or a 429 holds back the calls that follow it, so each has its own server.
		g := newRig(t, false).linked(t, alex, devyandex.SessionA)
		before := g.record(t, alexID)
		if c.status != 0 {
			g.dev.FailNext(launchPath, c.status)
		}
		g.link.err = c.err
		w := g.post(t, alex, "/link", cookies(c.cookie, "x"))
		wantNotice(t, w, c.want)
		has(t, g.visit(t, alex, w.Header().Get("Location")), true, notices[c.want], "<details open>")
		if after := g.record(t, alexID); after.LoginKey != before.LoginKey || after.Session == nil || *after.Session != *before.Session {
			t.Errorf("%s: the link changed", name)
		}
	}
}

// A first link that Yandex holds back, and a notice left in the address bar, say nothing of a link there is not.
func TestNoNoticeSaysAnUnlinkedAccountIsStillLinked(t *testing.T) {
	t.Parallel()
	g := newRig(t, false)
	g.visit(t, alex, "/")
	g.dev.FailNext(launchPath, http.StatusTooManyRequests)
	w := g.post(t, alex, "/link", cookies(devyandex.SessionA, "x"))
	wantNotice(t, w, "yandex_busy")
	page := g.visit(t, alex, w.Header().Get("Location"))
	has(t, page, true, "asking for fewer calls", "Try again in a few minutes")
	has(t, page, false, "still linked")
	for _, code := range []string{"yandex_forbidden", "yandex_captcha"} {
		has(t, g.visit(t, alex, "/?notice="+code), false, "still linked")
	}
}

// A refusal of the server is no word on the cookie, on a first link or a later one.
func TestALinkThatYandexRefusesTheServerForSaysSoAndSavesNothing(t *testing.T) {
	t.Parallel()
	const said = "Yandex Eats is refusing this server for now, so the values could not be checked, and nothing was linked. Try again later."
	for name, linked := range map[string]bool{"first": false, "again": true} {
		g := newRig(t, false)
		g.visit(t, alex, "/")
		if linked {
			g.linked(t, alex, devyandex.SessionA)
		}
		g.dev.FailNext(launchPath, http.StatusForbidden)
		w := g.post(t, alex, "/link", cookies(devyandex.SessionB, "x"))
		page := g.visit(t, alex, w.Header().Get("Location"))
		has(t, page, true, said)
		if linked {
			has(t, page, true, "<details open>")
		}
		has(t, page, false, "not signed in to Yandex Eats", "still linked")
		if got := g.record(t, alexID); (got.State == accounts.Linked) != linked || (got.Session != nil && got.Session.SessionID != devyandex.SessionA) {
			t.Errorf("%s: %v", name, got.State)
		}
	}
}

// A 403 on the login check says nothing of the cookie, and must not read as a failure to link.
func TestARefusedServerSaysSoAndThatTheAccountIsStillLinked(t *testing.T) {
	t.Parallel()
	g := newRig(t, false).linked(t, alex, devyandex.SessionA)
	g.dev.FailNext(launchPath, http.StatusForbidden)
	w := g.post(t, alex, "/address", url.Values{"address_id": {"101"}})
	wantNotice(t, w, "yandex_forbidden")
	has(t, g.visit(t, alex, w.Header().Get("Location")), true, notices["yandex_forbidden"])
}

func TestACookieValueNeverComesBackToThePageTheAddressOrTheLog(t *testing.T) {
	t.Parallel()
	g := newRig(t, false)
	g.visit(t, alex, "/")
	var seen strings.Builder
	for _, form := range []url.Values{
		cookies("SECRET-stranger", "SECRET-two"),
		cookies("SECRET shape", "SECRET-two"),
		cookies(devyandex.SessionA, "SECRET;two"),
		cookies(devyandex.SessionA, "SECRET-two"),
	} {
		w := g.post(t, alex, "/link", form)
		to := w.Header().Get("Location")
		seen.WriteString(to + w.Body.String() + g.visit(t, alex, to))
	}
	g.link.err = errors.New("SECRET-in-an-error")
	seen.WriteString(g.after(t, "/link", cookies("SECRET-one", "SECRET-two")))
	if g.record(t, alexID).State != accounts.Linked {
		t.Fatal("the good pair did not link")
	}
	has(t, seen.String()+g.log.String(), false, "SECRET", devyandex.SessionA)
}

func TestASecondLinkingByTheSamePersonIsRefusedWhileOneRuns(t *testing.T) {
	t.Parallel()
	g := newRig(t, false)
	g.visit(t, alex, "/")
	g.visit(t, sam, "/")
	started, release := make(chan struct{}), make(chan struct{})
	first := true
	g.link.wait = func(id string) {
		if id == alexID && first {
			first = false
			close(started)
			<-release
		}
	}
	done := make(chan struct{})
	req := postRequest("/link", cookies(devyandex.SessionA, "x"), nil)
	go func() {
		defer close(done)
		wantNotice(t, g.serve(t, alex, req), "linked")
	}()
	<-started
	wantNotice(t, g.post(t, alex, "/link", cookies(devyandex.SessionA, "x")), "link_busy")
	wantNotice(t, g.post(t, sam, "/link", cookies(devyandex.SessionB, "x")), "linked")
	close(release)
	<-done
	wantNotice(t, g.post(t, alex, "/link", cookies(devyandex.SessionA, "x")), "linked")
}

func TestABigFormIsRefused(t *testing.T) {
	t.Parallel()
	g := newRig(t, false)
	w := g.post(t, alex, "/link", cookies(strings.Repeat("a", maxForm+1), "x"))
	if w.Code != http.StatusBadRequest {
		t.Errorf("status %d", w.Code)
	}
}

func TestTheAddressAndTheCardChosenAreSaved(t *testing.T) {
	t.Parallel()
	g := newRig(t, true)
	g.cards = []accounts.Card{{ID: "c1", Label: "Visa ·· 1234"}}
	g.linked(t, alex, devyandex.SessionA)
	wantNotice(t, g.post(t, alex, "/address", url.Values{"address_id": {"102"}}), "saved")
	wantNotice(t, g.post(t, alex, "/card", url.Values{"card_id": {"c1"}}), "saved")
	wantNotice(t, g.post(t, alex, "/card", url.Values{"card_id": {"c9"}}), "needs_choice")
	wantNotice(t, g.post(t, alex, "/card", nil), "needs_choice")
	g.cardErr = accounts.ErrNeedBasket
	wantNotice(t, g.post(t, alex, "/card", url.Values{"card_id": {"c1"}}), "needs_basket")
	if set := g.record(t, alexID).Settings; set.AddressID != "102" || set.CardID != "c1" || set.CardLabel != "Visa ·· 1234" {
		t.Errorf("settings %+v", set)
	}
}

func TestOrderingIsTurnedOnAndOffAndSaysWhenItStillLacksALimit(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	on := url.Values{"ordering": {"on"}}
	has(t, g.after(t, "/ordering", on), true, "Set a limit first", "Turn ordering off")
	wantNotice(t, g.post(t, alex, "/ordering", url.Values{"ordering": {"off"}}), "saved")
	wantNotice(t, g.post(t, alex, "/ordering", url.Values{"ordering": {"maybe"}}), "needs_choice")
	g.set.err = &accounts.HeldError{}
	wantNotice(t, g.post(t, alex, "/ordering", on), "order_held")
	if g.record(t, alexID).Settings.Ordering {
		t.Error("ordering is on")
	}
}

func TestWithoutOrderingOnThisServerItsFormsNeitherShowNorWork(t *testing.T) {
	t.Parallel()
	g := newRig(t, false).linked(t, alex, devyandex.SessionA)
	body := g.visit(t, alex, "/")
	has(t, body, true, "Unlink Yandex account")
	has(t, body, false, `action="/ordering"`, `action="/limit"`, `action="/card"`, "turns ordering off")
	for path, form := range map[string]url.Values{"/ordering": {"ordering": {"on"}}, "/card": {"card_id": {"c1"}}} {
		if w := g.post(t, alex, path, form); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d", path, w.Code)
		}
	}
	if g.record(t, alexID).Settings.Ordering {
		t.Error("ordering is on")
	}
}

func TestALimitIsSavedInMinorUnitsAndMayUseACommaForTheDecimalMark(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	for typed, want := range map[string]int64{"10000": 1000000, "25,50": 2550, " 25,5 ": 2550, "1,000": 0, "1.000,50": 0, "1,5,": 0, "25,": 0, "0": 0, "-5": 0} {
		g.edit(t, func(r *accounts.Record) { r.Settings.Limit = nil })
		g.post(t, alex, "/limit", url.Values{"limit": {typed}, "currency": {"KZT"}})
		var got int64
		if l := g.record(t, alexID).Settings.Limit; l != nil {
			got = l.Amount
		}
		if got != want {
			t.Errorf("%q saved %d, want %d", typed, got, want)
		}
	}
}

func TestARefusedLimitKeepsWhatWasTypedAndALinkCannotFillOneIn(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	has(t, g.after(t, "/limit", url.Values{"limit": {"€20"}, "currency": {"kzt"}}), true, "in KZT", `value="€20"`, `value="kzt"`)
	has(t, g.after(t, "/limit", url.Values{"limit": {"9"}, "currency": {"EURO"}}), true, "three-letter", `value="EURO"`)
	has(t, g.visit(t, alex, "/?notice=bad_limit&limit=9999&currency=KZT"), false, `value="9999"`)
	// A browser drops line breaks from a text field, which would turn a refused value into an accepted one.
	has(t, g.visit(t, alex, "/?notice=bad_limit&limit=99%0A99&currency=KZT"), true, `value="" placeholder="10000"`)
}

func TestAWriteThatFailsSaysSoAndIsLoggedWithoutItsFile(t *testing.T) {
	t.Parallel()
	g := newRig(t, true).linked(t, alex, devyandex.SessionA)
	const path = "/data/accounts/idalex.json"
	g.set.err = &fs.PathError{Op: "open", Path: path, Err: syscall.ENOSPC}
	wantNotice(t, g.post(t, alex, "/ordering", url.Values{"ordering": {"on"}}), "not_saved")
	wantNotice(t, g.post(t, alex, "/limit", url.Values{"limit": {"9"}, "currency": {"KZT"}}), "not_saved")
	has(t, g.log.String(), true, "no space left")
	has(t, g.log.String(), false, path)
}

func TestAYandexFailureWhileChoosingIsLoggedInFixedWords(t *testing.T) {
	t.Parallel()
	g := newRig(t, false).linked(t, alex, devyandex.SessionA)
	g.dev.FailNext(addressesPath, http.StatusBadGateway)
	wantNotice(t, g.post(t, alex, "/address", url.Values{"address_id": {"102"}}), "yandex_failed")
	has(t, g.log.String(), true, "yandex answered 502")
}

func TestOpeningThePageRecordsTheBrowserAsItIsNow(t *testing.T) {
	t.Parallel()
	g := newRig(t, false)
	g.visit(t, alex, "/")
	agent := func(version string) http.Header {
		return http.Header{"User-Agent": {"Mozilla/5.0 (X11; Linux x86_64) Made-up/" + version}}
	}
	wantNotice(t, g.serve(t, alex, postRequest("/link", cookies(devyandex.SessionA, "x"), agent("1.0"))), "linked")
	open := func() *http.Request {
		req := httptest.NewRequest("GET", origin+"/", nil)
		req.Header = agent("2.0")
		return req
	}
	g.serve(t, alex, open())
	if b := g.record(t, alexID).Browser; b == nil || b.UserAgent != agent("2.0").Get("User-Agent") {
		t.Errorf("recorded %+v", b)
	}

	// A record that cannot be written costs only the log a line.
	const path = "/data/accounts/idalex.json"
	g.site.choices = unrecorded{g.link.Sessions, &fs.PathError{Op: "open", Path: path, Err: syscall.ENOSPC}}
	if w := g.serve(t, alex, open()); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Unlink Yandex account") {
		t.Errorf("status %d\n%s", w.Code, w.Body)
	}
	has(t, g.log.String(), true, "no space left")
	has(t, g.log.String(), false, path)
}

type unrecorded struct {
	*accounts.Sessions
	err error
}

func (u unrecorded) RefreshBrowser(string, accounts.Browser) error { return u.err }
