package accounts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

const (
	launchPath    = "/eats/v1/launch/v2/native"
	addressesPath = "/api/v3/user/addresses"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type env struct {
	dev   *devyandex.Server
	url   string
	store *Store
	sess  *Sessions
	clk   *clock
	logs  *bytes.Buffer
	id    string
	// swapped makes the first person's cookie sign in the second person.
	swapped atomic.Bool
	// agesOut, when set, is a cookie that ages out as the addresses are asked for, which are then
	// answered as to an anonymous visitor who has none: an empty list, with a success.
	agesOut atomic.Pointer[string]
	// captcha, when set, is a path answered with a robot check.
	captcha atomic.Pointer[string]
	// refusesLaunch makes the login check answer with a refusal that says why.
	refusesLaunch atomic.Bool
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{dev: devyandex.New(), clk: &clock{t: noon}, id: "aa11bb22cc33dd44", logs: &bytes.Buffer{}}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if e.swapped.Load() {
			r.Header.Set("Cookie", strings.ReplaceAll(r.Header.Get("Cookie"), devyandex.SessionA, devyandex.SessionB))
		}
		if c := e.agesOut.Load(); c != nil && r.URL.Path == addressesPath {
			e.dev.AgeOut(*c)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[]"))
			return
		}
		if p := e.captcha.Load(); p != nil && r.URL.Path == *p {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"captcha"}`))
			return
		}
		if e.refusesLaunch.Load() && r.URL.Path == launchPath {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"BAD_REQUEST","message":"made-up refusal"}`))
			return
		}
		e.dev.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	e.url = ts.URL
	v, err := vault.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	e.store = New(v, t.TempDir(), 50)
	e.sess = e.sessions(Config{})
	if err := e.store.Create(e.id, noon); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) sessions(cfg Config) *Sessions {
	client := yandex.New("yandex.example.com", yandex.WithBaseURL(e.url), yandex.WithClock(e.clk.Now), yandex.WithPace(10000, 10000))
	cfg.PurgeAfter, cfg.Now, cfg.Log = 90*24*time.Hour, e.clk.Now, slog.New(slog.NewTextHandler(e.logs, nil))
	return NewSessions(e.store, client, cfg)
}

func (e *env) link(t *testing.T, id, cookie string) {
	t.Helper()
	if err := e.sess.LinkWithCookie(context.Background(), id, cookie, "", nil); err != nil {
		t.Fatal(err)
	}
}

func (e *env) linked(t *testing.T) *env {
	t.Helper()
	e.link(t, e.id, devyandex.SessionA)
	return e
}

func (e *env) state(t *testing.T) Record {
	t.Helper()
	r, err := e.store.Get(e.id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (e *env) edit(t *testing.T, id string, f func(*Record)) {
	t.Helper()
	if err := e.store.Update(id, func(r *Record) error { f(r); return nil }); err != nil {
		t.Fatal(err)
	}
}

func (e *env) launches() int { return e.dev.Count("POST", launchPath) }

func (e *env) use(fn func(context.Context, string) error) error {
	return e.sess.WithSession(context.Background(), e.id, fn)
}

func nothing(context.Context, string) error { return nil }

func (e *env) read(ctx context.Context, token string) error {
	_, err := e.sess.Client().Addresses(ctx, token)
	return err
}

func TestACookieThatDoesNotSignInIsNotSaved(t *testing.T) {
	e := newEnv(t).linked(t)
	if err := e.store.Update(e.id, func(r *Record) error {
		r.Settings = Settings{AddressID: "101", CardID: "made-up-card", Ordering: true}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := e.state(t)
	e.dev.AgeOut("dev-aged")
	for name, c := range map[string]struct {
		cookie string
		break_ func()
		want   error
	}{
		"unknown cookie":     {"dev-session-nobody", nil, ErrLinkRefused},
		"anonymous answer":   {"dev-aged", nil, ErrLinkRefused},
		"malformed":          {"two words", nil, ErrBadCookie},
		"launch is down":     {devyandex.SessionB, func() { e.dev.FailNext(launchPath, http.StatusBadGateway) }, nil},
		"launch forbidden":   {devyandex.SessionB, func() { e.dev.FailNext(launchPath, http.StatusForbidden) }, yandex.ErrForbidden},
		"addresses are down": {devyandex.SessionB, func() { e.dev.FailNext(addressesPath, http.StatusBadGateway) }, nil},
		"addresses refused":  {devyandex.SessionB, func() { e.dev.FailNext(addressesPath, http.StatusUnauthorized) }, ErrLinkRefused},
	} {
		if c.break_ != nil {
			c.break_()
		}
		err := e.sess.LinkWithCookie(context.Background(), e.id, c.cookie, "", nil)
		if err == nil || c.want != nil && !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", name, err, c.want)
		}
		if errors.Is(c.want, yandex.ErrForbidden) && errors.Is(err, ErrLinkRefused) {
			t.Errorf("%s: the cookie is blamed: %v", name, err)
		}
		after := e.state(t)
		if after.State != Linked || *after.Session != *before.Session || after.Settings != before.Settings || after.LoginKey != before.LoginKey || len(after.Devices) != 1 {
			t.Errorf("%s: the earlier link changed: %v %v", name, after.State, after.Devices)
		}
	}
}

func TestACookieThatEndsWhileTheAddressesAreReadIsNotSaved(t *testing.T) {
	e := newEnv(t)
	cookie := devyandex.SessionA
	e.agesOut.Store(&cookie)
	err := e.sess.LinkWithCookie(context.Background(), e.id, cookie, "", nil)
	if r := e.state(t); !errors.Is(err, ErrLinkRefused) || r.State != NotLinked || r.Session != nil {
		t.Fatalf("err = %v, state %v", err, r.State)
	}
}

func TestTheCookieIsInNoErrorLogOrPrintedValue(t *testing.T) {
	e := newEnv(t)
	const secret = "dev-secret-cookie"
	bad := e.sess.LinkWithCookie(context.Background(), e.id, secret, secret+"2", nil)
	shaped := e.sess.LinkWithCookie(context.Background(), e.id, secret+" x", "", nil)
	e.linked(t)
	e.edit(t, e.id, func(r *Record) { r.Session.SessionID, r.Session.SessionID2 = secret, secret+"2" })
	ended := e.use(nothing)
	rec := Record{Session: &Session{SessionID: secret, SessionID2: secret}}
	said := fmt.Sprintf("%v %v %v %+v %+v %#v %s", bad, shaped, ended, rec, rec.Session, *rec.Session, e.logs.String())
	if bad == nil || shaped == nil || !errors.Is(ended, ErrExpired) || strings.Contains(said, secret) {
		t.Fatalf("err %v / %v / %v, said %s", bad, shaped, ended, said)
	}
}

func TestARecordNeverOpensAsAnotherPersons(t *testing.T) {
	e := newEnv(t).linked(t)
	const other = "bb22cc33dd44ee55"
	if err := e.store.Create(other, noon); err != nil {
		t.Fatal(err)
	}
	sealed, err := os.ReadFile(e.store.path(e.id))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte(devyandex.SessionA)) {
		t.Fatal("the cookie is on disk in the clear")
	}
	if err := vault.WriteFileAtomic(e.store.path(other), sealed); err != nil {
		t.Fatal(err)
	}
	err = e.sess.WithSession(context.Background(), other, func(context.Context, string) error {
		t.Error("another person's cookie was given out")
		return nil
	})
	if !errors.Is(err, ErrUnreadable) {
		t.Fatalf("err = %v, want ErrUnreadable", err)
	}
}

func TestEachPersonGetsTheirOwnCookie(t *testing.T) {
	e := newEnv(t).linked(t)
	const other = "bb22cc33dd44ee55"
	if err := e.store.Create(other, noon); err != nil {
		t.Fatal(err)
	}
	e.link(t, other, devyandex.SessionB)
	for id, want := range map[string]string{e.id: devyandex.SessionA, other: devyandex.SessionB} {
		err := e.sess.WithSession(context.Background(), id, func(_ context.Context, token string) error {
			if token != "Session_id="+want {
				t.Errorf("%s got %q", id, token)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestARefusedCallExpiresTheAccountAndIsNotRepeated(t *testing.T) {
	for name, end := range map[string]func(e *env){
		"signed out":                      func(e *env) { e.dev.AgeOut(devyandex.SessionA) },
		"another login behind the cookie": func(e *env) { e.swapped.Store(true) },
	} {
		e := newEnv(t).linked(t)
		if err := e.use(nothing); err != nil {
			t.Fatal(err)
		}
		runs := 0
		err := e.use(func(context.Context, string) error {
			runs++
			end(e)
			return yandex.ErrUnauthorized
		})
		if !errors.Is(err, ErrExpired) || runs != 1 {
			t.Errorf("%s: err = %v, %d runs", name, err, runs)
		}
		if r := e.state(t); r.State != Expired || r.Session != nil {
			t.Errorf("%s: state %v", name, r.State)
		}
		calls := len(e.dev.Calls())
		if err := e.use(nothing); !errors.Is(err, ErrExpired) || len(e.dev.Calls()) != calls {
			t.Errorf("%s: an expired account must answer without calling Yandex: %v", name, err)
		}
	}
}

func TestADueCheckThatFindsNobodyStopsTheCall(t *testing.T) {
	e := newEnv(t).linked(t)
	e.dev.AgeOut(devyandex.SessionA)
	err := e.use(func(context.Context, string) error {
		t.Error("fn ran on a signed-out cookie")
		return nil
	})
	if !errors.Is(err, ErrExpired) {
		t.Fatalf("err = %v", err)
	}
}

func TestAPassingFaultOrACaptchaNeverExpires(t *testing.T) {
	e := newEnv(t).linked(t)
	if err := e.use(nothing); err != nil {
		t.Fatal(err)
	}
	// Refused although Yandex still says who is signed in.
	err := e.use(func(context.Context, string) error { return yandex.ErrUnauthorized })
	var passing *yandex.TransientError
	if !errors.As(err, &passing) || errors.Is(err, yandex.ErrUnauthorized) {
		t.Errorf("err = %v, want a passing fault", err)
	}
	// The check after a refusal fails, or meets a captcha.
	e.dev.FailNext(launchPath, http.StatusBadGateway)
	if err := e.use(func(context.Context, string) error { return yandex.ErrSignedOut }); !errors.As(err, &passing) {
		t.Errorf("err = %v", err)
	}
	if err := e.use(func(context.Context, string) error { return yandex.ErrCaptcha }); !errors.Is(err, yandex.ErrCaptcha) {
		t.Errorf("err = %v", err)
	}
	if r := e.state(t); r.State != Linked {
		t.Fatalf("state %v", r.State)
	}
}

func TestAForbiddenCheckKeepsTheLink(t *testing.T) {
	e := newEnv(t).linked(t)
	limit := yandex.Money{Amount: 5000, Currency: "EUR"}
	e.edit(t, e.id, func(r *Record) {
		r.Settings = Settings{AddressID: "101", CardID: "made-up-card", Ordering: true, Limit: &limit}
	})
	before := e.state(t)
	kept := func(when string, err error) {
		t.Helper()
		var passing *yandex.TransientError
		if !errors.As(err, &passing) || !errors.Is(err, yandex.ErrForbidden) || errors.Is(err, ErrExpired) ||
			errors.Is(err, yandex.ErrUnauthorized) {
			t.Errorf("%s: err = %v, want a passing refusal of the server", when, err)
		}
		r := e.state(t)
		if r.State != Linked || r.Session == nil || *r.Session != *before.Session || !reflect.DeepEqual(r.Settings, before.Settings) {
			t.Fatalf("%s: the link changed: %v %+v", when, r.State, r.Settings)
		}
	}

	// Each call asks once and no more, however often Yandex refuses.
	for range 3 {
		launches := e.launches()
		e.dev.FailNext(launchPath, http.StatusForbidden)
		kept("due check", e.use(func(context.Context, string) error {
			t.Error("fn ran unchecked")
			return nil
		}))
		if n := e.launches() - launches; n != 1 {
			t.Fatalf("%d checks for one refused call", n)
		}
	}
	if err := e.use(e.read); err != nil {
		t.Fatalf("once Yandex answers again: %v", err)
	}

	kept("check after a refused call", e.use(func(context.Context, string) error {
		e.dev.FailNext(launchPath, http.StatusForbidden)
		return yandex.ErrUnauthorized
	}))

	e.dev.FailNext(launchPath, http.StatusUnauthorized)
	if err := e.sess.WithFreshSession(context.Background(), e.id, nothing); !errors.Is(err, ErrExpired) {
		t.Errorf("a 401 on the check: err = %v", err)
	}
}

func TestExpiryMarksOnlyTheCookieThatWasRefused(t *testing.T) {
	e := newEnv(t).linked(t)
	if err := e.use(nothing); err != nil {
		t.Fatal(err)
	}
	err := e.use(func(context.Context, string) error {
		e.link(t, e.id, devyandex.SessionB)
		e.dev.AgeOut(devyandex.SessionA)
		return yandex.ErrSignedOut
	})
	var passing *yandex.TransientError
	if r := e.state(t); !errors.As(err, &passing) || r.State != Linked || r.Session.SessionID != devyandex.SessionB {
		t.Fatalf("err = %v, state %v", err, r.State)
	}
}

func TestAFreshSessionChecksWhenNoCheckIsDue(t *testing.T) {
	e := newEnv(t).linked(t)
	if err := e.use(nothing); err != nil {
		t.Fatal(err)
	}
	before := e.launches()
	if err := e.use(nothing); err != nil || e.launches() != before {
		t.Fatalf("a check that is not due was made: %v", err)
	}
	e.dev.AgeOut(devyandex.SessionA)
	err := e.sess.WithFreshSession(context.Background(), e.id, func(context.Context, string) error {
		t.Error("fn ran")
		return nil
	})
	if !errors.Is(err, ErrExpired) {
		t.Fatalf("err = %v", err)
	}
}

func TestAnEmptyAddressListIsNotBelievedFromASignedOutCookie(t *testing.T) {
	e := newEnv(t).linked(t)
	if err := e.use(nothing); err != nil {
		t.Fatal(err)
	}
	cookie := devyandex.SessionA
	e.agesOut.Store(&cookie)
	if c, err := e.sess.Addresses(context.Background(), e.id); !errors.Is(err, ErrExpired) {
		t.Fatalf("addresses %+v, err = %v", c, err)
	}
}

func TestRelinkingResetsTheChoicesAndKeepsTheRest(t *testing.T) {
	e := newEnv(t).linked(t)
	limit := &yandex.Money{Amount: 500000, Currency: "KZT"}
	waiting := Attempt{Key: "w", Store: "s", State: AttemptWaiting, OrderNr: "123456-123456", Deadline: noon, StartedAt: noon}
	unclear := Attempt{Key: "u", Store: "t", State: AttemptUnknown, StartedAt: noon}
	e.edit(t, e.id, func(r *Record) {
		r.Settings = Settings{AddressID: "101", AddressName: "home", CardID: "c", CardLabel: "Card", Ordering: true, Limit: limit}
		waiting.Login = r.LoginKey
		r.Attempts = []Attempt{waiting, unclear}
	})
	e.link(t, e.id, devyandex.SessionA)
	r := e.state(t)
	if want := (Settings{Limit: limit}); fmt.Sprint(r.Settings.AddressID, r.Settings.AddressName, r.Settings.CardID, r.Settings.CardLabel, r.Settings.Ordering) !=
		fmt.Sprint(want.AddressID, want.AddressName, want.CardID, want.CardLabel, want.Ordering) || r.Settings.Limit == nil || *r.Settings.Limit != *limit {
		t.Errorf("settings %+v", r.Settings)
	}
	if len(r.Attempts) != 2 || r.Attempts[0] != waiting || r.Attempts[1] != unclear {
		t.Errorf("attempts changed: %+v", r.Attempts)
	}
}

func TestKeepOrderingLeavesTheSwitchAtALink(t *testing.T) {
	e := newEnv(t)
	e.sess = e.sessions(Config{KeepOrdering: true})
	e.edit(t, e.id, func(r *Record) { r.Settings.Ordering = true })
	e.linked(t)
	if !e.state(t).Settings.Ordering {
		t.Fatal("ordering was turned off")
	}
}

func TestEachLoginHasOneDeviceID(t *testing.T) {
	e := newEnv(t).linked(t)
	first := e.state(t)
	mine := first.Devices[first.LoginKey]
	e.link(t, e.id, devyandex.SessionB)
	second := e.state(t)
	theirs := second.Devices[second.LoginKey]
	if mine == "" || theirs == "" || mine == theirs || first.LoginKey == second.LoginKey {
		t.Fatalf("device ids %q and %q", mine, theirs)
	}
	e.link(t, e.id, devyandex.SessionA)
	if r := e.state(t); r.LoginKey != first.LoginKey || r.Devices[r.LoginKey] != mine {
		t.Fatalf("the first login's device id changed: %v", r.Devices)
	}
	calls := len(e.dev.Calls())
	if err := e.use(e.read); err != nil {
		t.Fatal(err)
	}
	for _, c := range e.dev.Calls()[calls:] {
		if got := c.Header.Get("X-Device-Id"); got != mine {
			t.Errorf("%s went out with device id %q", c.Path, got)
		}
	}
}

func TestLinkingAgainShowsYandexNoNewDevice(t *testing.T) {
	e := newEnv(t).linked(t)
	first := e.state(t)
	mine := first.Devices[first.LoginKey]
	sentAs := func(cookie string) (devices []string) {
		calls := len(e.dev.Calls())
		e.link(t, e.id, cookie)
		for _, c := range e.dev.Calls()[calls:] {
			devices = append(devices, c.Header.Get("X-Device-Id"))
		}
		return devices
	}
	for _, got := range sentAs(devyandex.SessionA) {
		if got != mine {
			t.Errorf("linking again went out as %q, want %q", got, mine)
		}
	}
	other := sentAs(devyandex.SessionB)
	second := e.state(t)
	theirs := second.Devices[second.LoginKey]
	if other[0] != mine || other[len(other)-1] != theirs || theirs == mine {
		t.Errorf("another login went out as %v: its own id %q", other, theirs)
	}
	if back := sentAs(devyandex.SessionA); back[0] != theirs || back[len(back)-1] != mine {
		t.Errorf("back to the first login went out as %v", back)
	}
}

func TestARobotCheckStillLetsAnOrderBeSettled(t *testing.T) {
	const awaiting = "/api/v1/orders/awaiting-payment"
	e := newEnv(t).linked(t)
	e.captcha.Store(new(addressesPath))
	if err := e.use(e.read); !errors.Is(err, yandex.ErrCaptcha) {
		t.Fatal(err)
	}
	e.captcha.Store(nil)
	calls := len(e.dev.Calls())
	err := e.sess.WithFreshSession(context.Background(), e.id, func(ctx context.Context, token string) error {
		if _, err := e.sess.Client().AwaitingPayment(ctx, token, "KZT"); err != nil {
			t.Errorf("awaiting payment: %v", err)
		}
		// The login was not checked, so nothing else may go even once the pause is over.
		e.clk.Advance(time.Hour)
		return e.read(ctx, token)
	})
	if !errors.Is(err, yandex.ErrCaptcha) || !errors.Is(err, yandex.ErrNotSent) {
		t.Errorf("err = %v", err)
	}
	if sent := e.dev.Calls()[calls:]; len(sent) != 1 || sent[0].Path != awaiting {
		t.Errorf("sent %v", sent)
	}
}

func TestCallsGoOutAsTheBrowserThePersonLinkedFrom(t *testing.T) {
	e := newEnv(t)
	b := madeUpBrowser()
	if err := e.sess.LinkWithCookie(context.Background(), e.id, devyandex.SessionA, "", &b); err != nil {
		t.Fatal(err)
	}
	if err := e.use(e.read); err != nil {
		t.Fatal(err)
	}
	for _, c := range e.dev.Calls() {
		if c.Header.Get("User-Agent") != madeUpAgent || c.Header.Get("Sec-Ch-Ua") != b.Brands || c.Header.Get("X-Device-Id") == "" {
			t.Errorf("%s: %v", c.Path, c.Header)
		}
	}
	if r := e.state(t); r.Browser == nil || !r.Browser.RecordedAt.Equal(noon) {
		t.Errorf("recorded %+v", r.Browser)
	}
}

func TestUnlinkRemovesTheCookieAndLosesNoOrder(t *testing.T) {
	e := newEnv(t).linked(t)
	b := madeUpBrowser()
	e.edit(t, e.id, func(r *Record) {
		r.Browser = &b
		r.Settings.CardID = "c"
		r.Attempts = []Attempt{
			{Key: "w", State: AttemptWaiting, OrderNr: "123456-123456"},
			{Key: "s", State: AttemptSending},
			{Key: "u", State: AttemptUnknown},
		}
	})
	if err := e.sess.Unlink(e.id); err != nil {
		t.Fatal(err)
	}
	r := e.state(t)
	if r.Session != nil || r.State != NotLinked || r.Settings.CardID != "c" || r.Browser == nil || len(r.Devices) != 1 {
		t.Fatalf("%v %+v", r.State, r.Settings)
	}
	var got []string
	for _, a := range r.Attempts {
		got = append(got, fmt.Sprint(a.Key, " ", a.State, " ", a.OrderNr))
	}
	if want := "w unknown 123456-123456,s sending ,u unknown "; strings.Join(got, ",") != want {
		t.Errorf("attempts %q, want %q", got, want)
	}
	if err := e.use(nothing); !errors.Is(err, ErrNotLinked) {
		t.Errorf("err = %v", err)
	}
}

func TestLinkingAnotherLoginLetsGoOfAWaitingOrder(t *testing.T) {
	for name, c := range map[string]struct {
		cookie  string
		expired bool
		unnamed bool
		want    AttemptState
	}{
		"another login":                          {cookie: devyandex.SessionB, want: AttemptUnknown},
		"another login after the sign-in ended":  {cookie: devyandex.SessionB, expired: true, want: AttemptUnknown},
		"an order whose login was not known":     {cookie: devyandex.SessionA, unnamed: true, want: AttemptUnknown},
		"the same login again":                   {cookie: devyandex.SessionA, want: AttemptWaiting},
		"the same login after the sign-in ended": {cookie: devyandex.SessionA, expired: true, want: AttemptWaiting},
	} {
		e := newEnv(t).linked(t)
		e.edit(t, e.id, func(r *Record) {
			login := r.LoginKey
			if c.unnamed {
				login = ""
			}
			r.Attempts = []Attempt{{Key: "k", Store: "a-shop", State: AttemptWaiting, OrderNr: "111111-222222", Deadline: noon.Add(time.Hour), Login: login}}
			if c.expired {
				r.State, r.Session = Expired, nil
			}
		})
		e.link(t, e.id, c.cookie)
		r := e.state(t)
		a := r.Attempts[0]
		if a.State != c.want || a.OrderNr != "111111-222222" || a.FinishedAt.IsZero() != (c.want == AttemptWaiting) {
			t.Errorf("%s: %+v", name, a)
		}
		err := BeginAttempt(&r, Attempt{Key: "next", Store: "another-shop"})
		if (err == nil) != (c.want == AttemptUnknown) {
			t.Errorf("%s: an order at another store: %v", name, err)
		}
	}
}

func TestACheckAfterTheCallNeverSaysNothingWasSent(t *testing.T) {
	e := newEnv(t).linked(t)
	if err := e.use(nothing); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	err := e.sess.WithSession(ctx, e.id, func(context.Context, string) error {
		cancel()
		return yandex.ErrUnauthorized
	})
	if !errors.Is(err, context.Canceled) || errors.Is(err, yandex.ErrNotSent) || yandex.SortOrderError(err) != yandex.OrderUnknown {
		t.Errorf("after fn: %v", err)
	}
	// Before fn nothing has gone out, and the error may say so.
	err = e.sess.WithFreshSession(ctx, e.id, nothing)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, yandex.ErrNotSent) {
		t.Errorf("before fn: %v", err)
	}
	// A refusal of the check is not a refusal of what fn sent.
	err = e.use(func(context.Context, string) error {
		e.refusesLaunch.Store(true)
		return yandex.ErrUnauthorized
	})
	if err == nil || yandex.SortOrderError(err) != yandex.OrderUnknown {
		t.Errorf("a refused check: %v", err)
	}
}

func TestSweepDeletesOnlyIdleAccountsWithNoOrderOpen(t *testing.T) {
	e := newEnv(t)
	for _, id := range []string{"idle", "waits"} {
		if err := e.store.Create(id, noon); err != nil {
			t.Fatal(err)
		}
	}
	e.edit(t, "waits", func(r *Record) { r.Attempts = []Attempt{{Key: "k", State: AttemptWaiting}} })
	e.clk.Advance(91 * 24 * time.Hour)
	e.edit(t, e.id, func(r *Record) { r.LastUsed = e.clk.Now() })
	e.sess.Sweep(context.Background())
	ids, err := e.store.List()
	if err != nil || fmt.Sprint(ids) != fmt.Sprint([]string{e.id, "waits"}) {
		t.Fatalf("left %v (%v)", ids, err)
	}
}

func TestAnUnknownAccountIsNotLinked(t *testing.T) {
	e := newEnv(t)
	for _, id := range []string{e.id, "nobody"} {
		if err := e.sess.WithSession(context.Background(), id, nothing); !errors.Is(err, ErrNotLinked) {
			t.Errorf("%s: %v", id, err)
		}
	}
	if err := e.sess.LinkWithCookie(context.Background(), "nobody", devyandex.SessionA, "", nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("linking with no record: %v", err)
	}
}

func TestAFailedCheckAfterACallSaysNothingOfTheCall(t *testing.T) {
	for _, refusal := range []error{yandex.ErrNotSent, yandex.ErrUnauthorized, yandex.ErrSignedOut} {
		if err := error(afterCall{refusal}); errors.Is(err, refusal) || !errors.Is(err, ErrUnchecked) {
			t.Error(refusal, errors.Is(err, refusal), errors.Is(err, ErrUnchecked))
		}
	}
}

func TestTheRecordedBrowserIsBroughtUpToDateOnlyByOneOfItsKind(t *testing.T) {
	e := newEnv(t)
	agent := func(os, version string) string {
		return "Mozilla/5.0 (" + os + ") Example/" + version
	}
	linkedFrom := madeUpBrowser()
	linkedFrom.UserAgent = agent("X11; Linux x86_64", "1.0")
	if err := e.sess.LinkWithCookie(context.Background(), e.id, devyandex.SessionA, "", &linkedFrom); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(24 * time.Hour)
	seen := func(userAgent string) Browser {
		t.Helper()
		if err := e.sess.RefreshBrowser(e.id, Browser{UserAgent: userAgent, Language: "de", Brands: `"Example";v="2"`, Mobile: "?0", Platform: `"Linux"`}); err != nil {
			t.Fatal(err)
		}
		return *e.state(t).Browser
	}
	before := *e.state(t).Browser
	for name, other := range map[string]string{
		"another system":  agent("Windows NT 10.0; Win64; x64", "2.0"),
		"another browser": agent("X11; Linux x86_64", "2.0") + " Edg/2.0",
		"a script":        "curl/8.0",
	} {
		if got := seen(other); got != before {
			t.Errorf("%s: recorded %+v", name, got)
		}
	}
	newer := agent("X11; Linux x86_64", "12.3")
	got := seen(newer)
	if got.UserAgent != newer || got.Brands != `"Example";v="2"` || got.Language != "de" || !got.RecordedAt.Equal(noon.Add(24*time.Hour)) ||
		got.ScreenWidth != before.ScreenWidth {
		t.Errorf("recorded %+v", got)
	}
}

func TestSeeingABrowserMakesNoRecordAndGivesNoneToOneWithout(t *testing.T) {
	e := newEnv(t).linked(t)
	b := Browser{UserAgent: madeUpAgent}
	for _, id := range []string{e.id, "ee55ff66"} {
		if err := e.sess.RefreshBrowser(id, b); err != nil {
			t.Errorf("%s: %v", id, err)
		}
	}
	if _, err := e.store.Get("ee55ff66"); !errors.Is(err, ErrNotFound) || e.state(t).Browser != nil {
		t.Errorf("err=%v browser=%+v", err, e.state(t).Browser)
	}
}

func TestARobotCheckMetWhileLinkingHoldsBackOnlyThatPerson(t *testing.T) {
	e := newEnv(t)
	other := "ee55ff66"
	if err := e.store.Create(other, noon); err != nil {
		t.Fatal(err)
	}
	link := func(id string) error {
		return e.sess.LinkWithCookie(context.Background(), id, devyandex.SessionB, "", nil)
	}
	e.captcha.Store(new(launchPath))
	if err := link(e.id); !errors.Is(err, yandex.ErrCaptcha) {
		t.Fatalf("err = %v", err)
	}
	e.captcha.Store(nil)
	launches := e.launches()
	if err := link(e.id); !errors.Is(err, yandex.ErrPaused) || e.launches() != launches {
		t.Errorf("the same person again: %v, %d more checks", err, e.launches()-launches)
	}
	if err := link(other); err != nil {
		t.Errorf("another person: %v", err)
	}
}

func TestLinkingAgainDuringTheLoginsPauseSendsNothing(t *testing.T) {
	e := newEnv(t).linked(t)
	// The pause is the login's own, met after its check had passed.
	e.captcha.Store(new(addressesPath))
	if err := e.sess.LinkWithCookie(context.Background(), e.id, devyandex.SessionA, "", nil); !errors.Is(err, yandex.ErrCaptcha) {
		t.Fatalf("err = %v", err)
	}
	e.captcha.Store(nil)
	sent := len(e.dev.Calls())
	err := e.sess.LinkWithCookie(context.Background(), e.id, devyandex.SessionA, "", nil)
	if !errors.Is(err, yandex.ErrCaptcha) || !errors.Is(err, yandex.ErrNotSent) || len(e.dev.Calls()) != sent {
		t.Errorf("err = %v, %d more sent", err, len(e.dev.Calls())-sent)
	}
	e.clk.Advance(6 * time.Minute)
	e.link(t, e.id, devyandex.SessionA)
}
