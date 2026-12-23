package accounts

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/devwolt"
	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

const tokenPath = "/v1/wauth2/access_token"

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
	dev   *devwolt.Server
	store *Store
	sess  *Sessions
	clk   *clock
	id    string
	// beforeToken, when set, runs once before the next token call reaches the fake Yandex Eats.
	beforeToken atomic.Pointer[func()]
	hook        atomic.Pointer[pathHook]
	// everyToken, when set, runs before each token call reaches the fake Yandex Eats.
	everyToken atomic.Pointer[func()]
}

type pathHook struct {
	path string
	f    func()
}

// onPath runs f once, after the next list of that path was asked for and before it is answered.
func (e *env) onPath(path string, f func()) { e.hook.Store(&pathHook{path, f}) }

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{dev: devwolt.New(devwolt.Options{}), clk: &clock{t: noon}, id: "aa11bb22cc33dd44"}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == tokenPath {
			if f := e.beforeToken.Swap(nil); f != nil {
				(*f)()
			}
			if f := e.everyToken.Load(); f != nil {
				(*f)()
			}
		}
		if h := e.hook.Load(); h != nil && h.path == r.URL.Path && e.hook.CompareAndSwap(h, nil) {
			h.f()
		}
		e.dev.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	v, err := vault.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	e.store = New(v, t.TempDir(), 50)
	opts := []wolt.Option{wolt.WithClock(e.clk.Now), wolt.WithLimiter(wolt.NewLimiter(10000, 10000, time.Now))}
	for _, h := range []wolt.Host{wolt.HostAuth, wolt.HostConsumer, wolt.HostPayment, wolt.HostRestaurant} {
		opts = append(opts, wolt.WithBaseURL(h, ts.URL))
	}
	e.sess = NewSessions(e.store, wolt.New(opts...), Config{
		IdleAfter: 30 * 24 * time.Hour, PurgeAfter: 90 * 24 * time.Hour, Now: e.clk.Now,
	})
	if err := e.store.Create(e.id, noon); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) linked(t *testing.T) *env {
	t.Helper()
	if err := e.sess.LinkWithCookie(context.Background(), e.id, devwolt.DevRefreshToken, nil); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) tokenCalls() int {
	n := 0
	for _, c := range e.dev.Calls() {
		if c.Path == tokenPath {
			n++
		}
	}
	return n
}

func (e *env) state(t *testing.T) Record {
	t.Helper()
	r, err := e.store.Get(e.id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// token is the access token WithSession gives a call.
func (e *env) token(id string) (tok string, err error) {
	err = e.sess.WithSession(context.Background(), id, func(_ context.Context, got string) error {
		tok = got
		return nil
	})
	return tok, err
}

func probe(e *env) func(context.Context, string) error {
	return func(ctx context.Context, tok string) error {
		_, err := e.sess.wolt.DeliveryInfo(ctx, tok)
		return err
	}
}

func TestConcurrentCallsShareOneRefresh(t *testing.T) {
	e := newEnv(t).linked(t)
	e.clk.Advance(time.Hour)
	e.dev.Delay(30 * time.Millisecond)
	before := e.tokenCalls()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.sess.WithSession(context.Background(), e.id, probe(e)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := e.tokenCalls() - before; n != 1 {
		t.Fatalf("%d refreshes, want 1", n)
	}
}

func TestNewRefreshTokenIsStoredBeforeUse(t *testing.T) {
	e := newEnv(t).linked(t)
	old := e.state(t).Session
	e.clk.Advance(time.Hour)
	err := e.sess.WithSession(context.Background(), e.id, func(_ context.Context, tok string) error {
		s := e.state(t).Session
		if s.Access != tok || s.Refresh == old.Refresh {
			t.Error("the new session was not stored before fn ran")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestUnauthorizedRefreshesAndRetriesOnce(t *testing.T) {
	e := newEnv(t).linked(t)
	e.dev.FailNext("/v2/delivery/info", http.StatusUnauthorized)
	runs := 0
	err := e.sess.WithSession(context.Background(), e.id, func(ctx context.Context, tok string) error {
		runs++
		_, err := e.sess.wolt.DeliveryInfo(ctx, tok)
		return err
	})
	if err != nil || runs != 2 {
		t.Fatalf("err=%v runs=%d, want success on the second run", err, runs)
	}
	// A second refusal is final: fn is not run a third time.
	e.dev.FailNext("/v2/delivery/info", http.StatusUnauthorized)
	e.dev.FailNext("/v2/delivery/info", http.StatusUnauthorized)
	runs = 0
	err = e.sess.WithSession(context.Background(), e.id, func(ctx context.Context, tok string) error {
		runs++
		_, err := e.sess.wolt.DeliveryInfo(ctx, tok)
		return err
	})
	if !errors.Is(err, wolt.ErrUnauthorized) || runs != 2 {
		t.Fatalf("err=%v runs=%d, want ErrUnauthorized after two runs", err, runs)
	}
	if e.state(t).State != Linked {
		t.Fatal("an API 401 must not expire the account")
	}
}

func TestDefiniteRefusalMarksExpired(t *testing.T) {
	e := newEnv(t).linked(t)
	e.dev.SignOut()
	e.clk.Advance(time.Hour)
	err := e.sess.WithSession(context.Background(), e.id, probe(e))
	if !errors.Is(err, ErrExpired) {
		t.Fatalf("err = %v, want ErrExpired", err)
	}
	if r := e.state(t); r.State != Expired || r.Session != nil {
		t.Fatalf("record not expired: %v", r.State)
	}
	n := e.tokenCalls()
	if err := e.sess.WithSession(context.Background(), e.id, probe(e)); !errors.Is(err, ErrExpired) || e.tokenCalls() != n {
		t.Fatal("an expired account must answer at once without calling Yandex Eats")
	}
}

func TestTransientFailureDoesNotExpire(t *testing.T) {
	e := newEnv(t).linked(t)
	e.clk.Advance(time.Hour)
	for _, status := range []int{http.StatusBadGateway, http.StatusForbidden} {
		e.dev.FailNext(tokenPath, status)
		err := e.sess.WithSession(context.Background(), e.id, probe(e))
		var tr *wolt.TransientError
		if !errors.As(err, &tr) {
			t.Fatalf("status %d: err = %v, want a transient error", status, err)
		}
		if e.state(t).State != Linked {
			t.Fatalf("status %d expired the account", status)
		}
	}
	if err := e.sess.WithSession(context.Background(), e.id, probe(e)); err != nil {
		t.Fatalf("after the outage: %v", err)
	}
}

func TestStoredTokenChangedMeanwhileIsUsedNotExpired(t *testing.T) {
	e := newEnv(t).linked(t)
	e.clk.Advance(time.Hour)
	// Yandex Eats will refuse the stored refresh token; just before it does, another process stores a good one.
	if err := e.store.Update(e.id, func(r *Record) error { r.Session.Refresh = "stale-refresh-token-0000"; return nil }); err != nil {
		t.Fatal(err)
	}
	swap := func() {
		_ = e.store.Update(e.id, func(r *Record) error {
			r.Session = &Session{Refresh: devwolt.DevRefreshToken}
			return nil
		})
	}
	e.beforeToken.Store(&swap)
	if err := e.sess.WithSession(context.Background(), e.id, probe(e)); err != nil {
		t.Fatalf("err = %v, want the replacement session to be used", err)
	}
	if e.state(t).State != Linked {
		t.Fatal("the account was expired although its stored token had changed")
	}
}

func TestNotLinkedAndUnknownAccounts(t *testing.T) {
	e := newEnv(t)
	if err := e.sess.WithSession(context.Background(), e.id, probe(e)); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("not linked: %v", err)
	}
	if _, err := e.token("ffff0000ffff0000"); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("no record: %v", err)
	}
}

func TestATokenNearExpiryIsRefreshed(t *testing.T) {
	e := newEnv(t).linked(t)
	old := e.state(t).Session.Access
	tok, err := e.token(e.id)
	if err != nil || tok != old {
		t.Fatalf("a fresh token should be reused: %v", err)
	}
	e.clk.Advance(29 * time.Minute) // under two minutes left
	tok, err = e.token(e.id)
	if err != nil || tok == old {
		t.Fatalf("near expiry the token should be renewed: %v", err)
	}
}

func TestLinkWithSignInLink(t *testing.T) {
	e := newEnv(t)
	link := "https://wolt.com/en/me/magic_login?token=" + devwolt.DevSignInToken
	if err := e.sess.LinkWithSignInLink(context.Background(), e.id, link, nil); err != nil {
		t.Fatal(err)
	}
	r := e.state(t)
	if r.State != Linked || r.Session == nil || r.Session.Access == "" {
		t.Fatalf("not linked: %+v", r.State)
	}
}

func TestLinkFailuresSayWhyWithoutEchoingThePaste(t *testing.T) {
	e := newEnv(t)
	secret := "unknown-secret-value-1234"
	cases := map[string]func() error{
		"refused link": func() error {
			return e.sess.LinkWithSignInLink(context.Background(), e.id, "https://wolt.com/en/me/magic_login?token="+secret, nil)
		},
		"refused cookie": func() error { return e.sess.LinkWithCookie(context.Background(), e.id, secret, nil) },
		"wrong host": func() error {
			return e.sess.LinkWithSignInLink(context.Background(), e.id, "https://evil.example/en/me/magic_login?token="+secret, nil)
		},
		"bad cookie": func() error { return e.sess.LinkWithCookie(context.Background(), e.id, secret+" <>", nil) },
	}
	for name, f := range cases {
		err := f()
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
	if !errors.Is(cases["refused cookie"](), ErrLinkRefused) {
		t.Fatal("a refused cookie should say Yandex Eats refused it")
	}
	if !errors.Is(cases["wrong host"](), ErrBadLink) || !errors.Is(cases["bad cookie"](), ErrBadCookie) {
		t.Fatal("text that is not a link or a cookie should say so, not blame Yandex Eats")
	}
	if e.state(t).State != NotLinked {
		t.Fatal("a failed link must leave the account not linked")
	}
}

func TestLinkNeedsAnExistingRecord(t *testing.T) {
	e := newEnv(t)
	err := e.sess.LinkWithCookie(context.Background(), "ffff0000ffff0000", devwolt.DevRefreshToken, nil)
	if !errors.Is(err, ErrNotFound) || e.tokenCalls() != 0 {
		t.Fatalf("err=%v: a link must not be spent on a missing account", err)
	}
}

func TestSweepKeepsActiveAliveSkipsIdleAndPurges(t *testing.T) {
	e := newEnv(t).linked(t)
	add := func(id string, lastUsed, refreshedAt time.Time) {
		t.Helper()
		if err := e.store.Create(id, lastUsed); err != nil {
			t.Fatal(err)
		}
		_ = e.store.Update(id, func(r *Record) error {
			r.State = Linked
			r.Session = &Session{Access: "x", Refresh: devwolt.DevRefreshToken, RefreshedAt: refreshedAt}
			return nil
		})
	}
	day := 24 * time.Hour
	e.clk.Advance(100 * day)
	now := e.clk.Now()
	_ = e.store.Update(e.id, func(r *Record) error { r.LastUsed = now; return nil })
	add("0000000000000001", now.Add(-day), now.Add(-2*day))     // active, due
	add("0000000000000002", now.Add(-day), now.Add(-time.Hour)) // active, refreshed lately
	add("0000000000000003", now.Add(-40*day), now.Add(-5*day))  // idle
	add("0000000000000004", now.Add(-95*day), now.Add(-5*day))  // purge
	before := e.tokenCalls()
	e.sess.Sweep(context.Background())
	// The linked test account and account 1 are due; 2 is recent, 3 is idle, 4 is gone.
	if n := e.tokenCalls() - before; n != 2 {
		t.Fatalf("%d keep-alive refreshes, want 2", n)
	}
	if _, err := e.store.Get("0000000000000004"); !errors.Is(err, ErrNotFound) {
		t.Fatal("the account idle past the purge time was not deleted")
	}
	if r, _ := e.store.Get("0000000000000003"); r.Session.Access != "x" {
		t.Fatal("an idle account was refreshed")
	}
	if r, _ := e.store.Get("0000000000000001"); r.Session.Access == "x" {
		t.Fatal("a due account was not refreshed")
	}
}

func TestSweepLeavesExpiredAccountsAlone(t *testing.T) {
	e := newEnv(t).linked(t)
	e.dev.SignOut()
	e.clk.Advance(48 * time.Hour)
	e.sess.Sweep(context.Background())
	if e.state(t).State != Expired {
		t.Fatal("a refused keep-alive should expire the account")
	}
	n := e.tokenCalls()
	e.clk.Advance(48 * time.Hour)
	e.sess.Sweep(context.Background())
	if e.tokenCalls() != n {
		t.Fatal("an expired account must not be refreshed")
	}
}

func TestShortLivedFreshTokenIsNotRefreshedEveryCall(t *testing.T) {
	e := newEnv(t).linked(t)
	// A token whose whole life is under the old two-minute margin.
	if err := e.store.Update(e.id, func(r *Record) error {
		r.Session.RefreshedAt = noon
		r.Session.ExpiresAt = noon.Add(time.Minute)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := e.tokenCalls()
	for range 2 {
		if _, err := e.token(e.id); err != nil {
			t.Fatal(err)
		}
	}
	if n := e.tokenCalls() - before; n != 0 {
		t.Fatalf("%d refreshes of a token that had just been issued", n)
	}
	e.clk.Advance(50 * time.Second) // 10 s left, under a quarter of its life
	if _, err := e.token(e.id); err != nil {
		t.Fatal(err)
	}
	if n := e.tokenCalls() - before; n != 1 {
		t.Fatalf("%d refreshes near the end, want 1", n)
	}
}

func TestRefusalAfterUnlinkDuringRefreshLeavesRecordNotLinked(t *testing.T) {
	e := newEnv(t).linked(t)
	e.clk.Advance(time.Hour)
	e.dev.SignOut()
	unlink := func() { _ = e.store.Unlink(e.id) }
	e.beforeToken.Store(&unlink)
	_, err := e.token(e.id)
	if !errors.Is(err, ErrNotLinked) {
		t.Fatalf("err = %v, want ErrNotLinked", err)
	}
	if e.state(t).State != NotLinked {
		t.Fatalf("state = %v, want not linked", e.state(t).State)
	}
}

func TestLinkKeepsSessionWhenCheckFailsTransiently(t *testing.T) {
	e := newEnv(t)
	e.dev.FailNext("/v2/delivery/info", http.StatusBadGateway)
	if err := e.sess.LinkWithCookie(context.Background(), e.id, devwolt.DevRefreshToken, nil); !errors.Is(err, ErrLinkUnchecked) {
		t.Fatalf("err = %v, want it to say the session could not be checked", err)
	}
	if r := e.state(t); r.State != Linked || r.Session == nil {
		t.Fatal("the exchanged session was dropped")
	}
}

func TestLinkDropsSessionWhenWoltRefusesIt(t *testing.T) {
	e := newEnv(t)
	e.dev.FailNext("/v2/delivery/info", http.StatusUnauthorized)
	if err := e.sess.LinkWithCookie(context.Background(), e.id, devwolt.DevRefreshToken, nil); !errors.Is(err, ErrLinkRefused) {
		t.Fatalf("err = %v, want Yandex Eats' refusal", err)
	}
	if e.state(t).State != NotLinked {
		t.Fatal("a refused session was stored")
	}
}

func TestLinkClearsAddressAndCardChoices(t *testing.T) {
	e := newEnv(t)
	lim := &wolt.Money{Currency: "EUR", Amount: 5000}
	_ = e.store.Update(e.id, func(r *Record) error {
		r.Settings = Settings{AddressID: "a", AddressName: "Home", CardID: "c", CardLabel: "Visa", Ordering: true, Limit: lim}
		return nil
	})
	e.linked(t)
	s := e.state(t).Settings
	if s.AddressID != "" || s.AddressName != "" || s.CardID != "" || s.CardLabel != "" {
		t.Fatalf("old choices kept: %+v", s)
	}
	if s.Ordering {
		t.Fatal("ordering stayed on for what may be another Yandex account")
	}
	if s.Limit == nil {
		t.Fatal("the limit should stay")
	}
}

func TestPurgeSkipsAccountUsedSinceItWasListed(t *testing.T) {
	e := newEnv(t)
	now := noon.Add(100 * 24 * time.Hour)
	if del, err := e.store.DeleteIfUnused(e.id, now, 90*24*time.Hour); err != nil || !del {
		t.Fatalf("deleted=%v err=%v", del, err)
	}
	if _, err := e.store.Get(e.id); !errors.Is(err, ErrNotFound) {
		t.Fatal("an unused account was kept")
	}
	if err := e.store.Create(e.id, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if del, err := e.store.DeleteIfUnused(e.id, now, 90*24*time.Hour); err != nil || del {
		t.Fatalf("deleted=%v err=%v", del, err)
	}
	if _, err := e.store.Get(e.id); err != nil {
		t.Fatal("a recently used account was deleted")
	}
}

// touchOnDelete touches every other record whenever a deletion is logged, so a record is used
// between Sweep listing it and Sweep trying to delete it.
type touchOnDelete struct {
	slog.Handler
	touch func()
	msgs  *[]string
}

func (h touchOnDelete) Handle(ctx context.Context, r slog.Record) error {
	*h.msgs = append(*h.msgs, r.Message)
	if r.Message == "idle account deleted" {
		h.touch()
	}
	return h.Handler.Handle(ctx, r)
}

func TestSweepKeepsAccountUsedAfterItWasListed(t *testing.T) {
	e := newEnv(t)
	old := noon.Add(-100 * 24 * time.Hour)
	ids := []string{"0000000000000001", "0000000000000002"}
	for _, id := range ids {
		if err := e.store.Create(id, old); err != nil {
			t.Fatal(err)
		}
	}
	_ = e.store.Update(e.id, func(r *Record) error { r.LastUsed = noon; return nil })
	var msgs []string
	var deleted []string
	h := touchOnDelete{Handler: slog.NewTextHandler(io.Discard, nil), msgs: &msgs}
	h.touch = func() {
		for _, id := range ids {
			if _, err := e.store.Get(id); err == nil {
				_ = e.store.Update(id, func(r *Record) error { r.LastUsed = noon; return nil })
			}
		}
	}
	e.sess.cfg.Log = slog.New(h)
	e.sess.Sweep(context.Background())
	for _, id := range ids {
		if _, err := e.store.Get(id); err != nil {
			deleted = append(deleted, id)
		}
	}
	if len(deleted) != 1 {
		t.Fatalf("%d of 2 listed accounts deleted, want only the one nobody used", len(deleted))
	}
	n := 0
	for _, m := range msgs {
		if m == "idle account deleted" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d deletions logged, want 1", n)
	}
}

func (h touchOnDelete) WithAttrs(a []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(a)
	return h
}

func TestAKeepAliveThatFailsIsRetriedAtMostOncePerDay(t *testing.T) {
	e := newEnv(t).linked(t)
	e.clk.Advance(25 * time.Hour)
	_ = e.store.Update(e.id, func(r *Record) error { r.LastUsed = e.clk.Now(); return nil })
	e.dev.FailNext(tokenPath, http.StatusBadGateway)
	before := e.tokenCalls()
	e.sess.Sweep(context.Background())
	if e.tokenCalls()-before != 1 {
		t.Fatal("the first sweep should try the keep-alive")
	}
	for range 3 {
		e.clk.Advance(time.Hour)
		_ = e.store.Update(e.id, func(r *Record) error { r.LastUsed = e.clk.Now(); return nil })
		e.sess.Sweep(context.Background())
	}
	if e.tokenCalls()-before != 1 {
		t.Fatalf("%d tries within a day, want 1", e.tokenCalls()-before)
	}
	e.clk.Advance(24 * time.Hour)
	_ = e.store.Update(e.id, func(r *Record) error { r.LastUsed = e.clk.Now(); return nil })
	e.sess.Sweep(context.Background())
	if e.tokenCalls()-before != 2 {
		t.Fatal("the keep-alive was not tried again a day later")
	}
}

func TestARefreshWaitsForAnotherProcessAndUsesWhatItStored(t *testing.T) {
	e := newEnv(t).linked(t)
	valid := e.state(t).Session.Access
	e.clk.Advance(time.Hour)
	unlock, err := e.store.LockRefresh(e.id) // another process is refreshing
	if err != nil {
		t.Fatal(err)
	}
	before := e.tokenCalls()
	done := make(chan error, 1)
	go func() { done <- e.sess.WithSession(context.Background(), e.id, probe(e)) }()
	time.Sleep(50 * time.Millisecond)
	_ = e.store.Update(e.id, func(r *Record) error {
		r.Session = &Session{Access: valid, Refresh: "newer", ExpiresAt: e.clk.Now().Add(time.Hour), RefreshedAt: e.clk.Now()}
		return nil
	})
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := e.tokenCalls() - before; n != 0 {
		t.Fatalf("%d refreshes: the stored token of the other process was spent again", n)
	}
}

func TestAPairFetchedWhileAnotherWasStoredLeavesTheStoredOne(t *testing.T) {
	e := newEnv(t).linked(t)
	now := e.clk.Now()
	theirs := &Session{Access: "theirs", Refresh: "theirs-r", ExpiresAt: now.Add(time.Hour), RefreshedAt: now}
	_ = e.store.Update(e.id, func(r *Record) error { r.Session = theirs; return nil })
	got, err := e.sess.persist(e.id, "used-long-ago", wolt.Tokens{Access: "ours", Refresh: "ours-r", ExpiresAt: now.Add(2 * time.Hour)})
	if err != nil || got.access != "theirs" || got.rec.Session.Access != got.access || e.state(t).Session.Refresh != "theirs-r" {
		t.Fatalf("a refresh overwrote a session stored meanwhile: %q %v", got.access, err)
	}
}

func TestALinkDuringARefreshIsNotOverwrittenByIt(t *testing.T) {
	e := newEnv(t).linked(t)
	e.clk.Advance(time.Hour)
	linkDone := make(chan error, 1)
	// The refresh is at Yandex Eats; the person links meanwhile. The link must wait for the refresh, so it lands last.
	relink := func() {
		go func() {
			linkDone <- e.sess.LinkWithSignInLink(context.Background(), e.id, "https://wolt.com/en/me/magic_login?token="+devwolt.DevSignInToken, nil)
		}()
		select {
		case err := <-linkDone:
			linkDone <- err
		case <-time.After(300 * time.Millisecond):
		}
		e.clk.Advance(time.Minute)
	}
	e.beforeToken.Store(&relink)
	var refreshed string
	err := e.sess.WithSession(context.Background(), e.id, func(_ context.Context, tok string) error { refreshed = tok; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := <-linkDone; err != nil {
		t.Fatal(err)
	}
	if r := e.state(t); r.State != Linked || r.Session == nil || r.Session.Access == refreshed {
		t.Fatalf("the refresh overwrote the new link: %+v", r.Session)
	}
}

func TestSweepLeavesOldUnreadableRecordFilesInPlace(t *testing.T) {
	e := newEnv(t).linked(t)
	b, err := os.ReadFile(e.store.path(e.id))
	if err != nil {
		t.Fatal(err)
	}
	lost := e.store.path("lostlostlost0001")
	if err := os.WriteFile(lost, b, 0o600); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(100 * 24 * time.Hour)
	if err := os.Chtimes(lost, noon, noon); err != nil {
		t.Fatal(err)
	}
	e.sess.Sweep(context.Background())
	if _, err := os.Stat(lost); err != nil {
		t.Fatalf("a sweep removed an unreadable file, which may hold an open order under another key: %v", err)
	}
}

// breakWrites makes every write of a record fail until the returned function is called.
func (e *env) breakWrites(t *testing.T) (restore func()) {
	t.Helper()
	dir := filepath.Dir(e.store.path(e.id))
	restore = func() { _ = os.Chmod(dir, 0o700) }
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	return restore
}

func TestRenewedTokensThatCouldNotBeSavedAreSavedBeforeWoltIsCalledAgain(t *testing.T) {
	e := newEnv(t).linked(t)
	e.clk.Advance(time.Hour)
	// An ordinary refresh first: the token it stores works only once.
	if _, err := e.token(e.id); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(time.Hour)
	var restore func()
	fail := func() { restore = e.breakWrites(t) }
	e.beforeToken.Store(&fail)
	if _, err := e.token(e.id); err == nil {
		t.Fatal("a failed save should be an error")
	}
	before := e.tokenCalls()
	if _, err := e.token(e.id); err == nil || e.tokenCalls() != before {
		t.Fatalf("err=%v: Yandex Eats must not be called while the new tokens are unsaved", err)
	}
	restore()
	if err := e.sess.WithSession(context.Background(), e.id, probe(e)); err != nil {
		t.Fatalf("after the disk recovered: %v", err)
	}
	if e.tokenCalls() != before {
		t.Fatal("the kept tokens were good; Yandex Eats should not have been asked again")
	}
}

// keepRenewal leaves the linked account with a renewed session that could not be written, on a
// disk that works again, and returns the session still stored.
func (e *env) keepRenewal(t *testing.T) Session {
	t.Helper()
	e.clk.Advance(time.Hour)
	var restore func()
	fail := func() { restore = e.breakWrites(t) }
	e.beforeToken.Store(&fail)
	if _, err := e.token(e.id); err == nil {
		t.Fatal("a failed save should be an error")
	}
	restore()
	return *e.state(t).Session
}

func (e *env) kept() int {
	e.sess.mu.Lock()
	defer e.sess.mu.Unlock()
	return len(e.sess.unsaved)
}

func TestAFailedSaveOrPurgeIsLoggedWithoutThePathOrTheFullID(t *testing.T) {
	e := newEnv(t).linked(t)
	var logged bytes.Buffer
	e.sess.cfg.Log = slog.New(slog.NewTextHandler(&logged, nil))
	e.keepRenewal(t)
	e.breakWrites(t)
	e.clk.Advance(100 * 24 * time.Hour)
	e.sess.Sweep(context.Background())
	got := logged.String()
	for _, want := range []string{"saving the renewed yandex session failed", "purging account failed", "permission denied"} {
		if !strings.Contains(got, want) {
			t.Errorf("the log lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, e.id) || strings.Contains(got, e.store.dir) {
		t.Errorf("the log holds the full id or the data folder:\n%s", got)
	}
}

func TestShutdownSavesAKeptRenewal(t *testing.T) {
	e := newEnv(t).linked(t)
	old := e.keepRenewal(t)
	if err := e.sess.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.state(t).Session.Refresh == old.Refresh || e.kept() != 0 {
		t.Fatal("the renewed session was not saved")
	}
}

func TestShutdownSavesAKeptRenewalWhileAnotherRefreshHangs(t *testing.T) {
	e := newEnv(t).linked(t)
	other := "ee55ff6600112233"
	if err := e.store.Create(other, noon); err != nil {
		t.Fatal(err)
	}
	if err := e.sess.LinkWithSignInLink(context.Background(), other, "https://wolt.com/en/me/magic_login?token="+devwolt.DevSignInToken, nil); err != nil {
		t.Fatal(err)
	}
	old := e.keepRenewal(t)
	atWolt, release := make(chan struct{}), make(chan struct{})
	hold := func() { close(atWolt); <-release }
	e.beforeToken.Store(&hold)
	refreshed := make(chan struct{})
	go func() {
		defer close(refreshed)
		_, _ = e.token(other)
	}()
	defer func() { close(release); <-refreshed }()
	<-atWolt
	ctx, cancel := context.WithCancel(context.Background())
	drained := make(chan error, 1)
	go func() { drained <- e.sess.Drain(ctx) }()
	for deadline := time.Now().Add(2 * time.Second); e.state(t).Session.Refresh == old.Refresh; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Error("the renewed session was not saved while another refresh hung")
			break
		}
	}
	cancel()
	if err := <-drained; !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want Drain to give up while a refresh is under way", err)
	}
}

func TestTheSweepSavesAKeptRenewal(t *testing.T) {
	e := newEnv(t).linked(t)
	old := e.keepRenewal(t)
	e.sess.Sweep(context.Background())
	if e.state(t).Session.Refresh == old.Refresh || e.kept() != 0 {
		t.Fatal("the renewed session was not saved")
	}
}

func TestALinkThatCouldNotBeSavedKeepsNothing(t *testing.T) {
	e := newEnv(t).linked(t)
	old := *e.state(t).Session
	var restore func()
	fail := func() { restore = e.breakWrites(t) }
	e.beforeToken.Store(&fail)
	if err := e.sess.LinkWithCookie(context.Background(), e.id, devwolt.DevRefreshToken, nil); err == nil {
		t.Fatal("a failed save should be an error")
	}
	restore()
	if e.kept() != 0 {
		t.Fatal("a session the person was told had failed was kept")
	}
	if got := e.state(t).Session.Refresh; got != old.Refresh {
		t.Fatal("the session that was there before did not stay")
	}
}

func TestAnUnlinkDropsAKeptRenewal(t *testing.T) {
	e := newEnv(t).linked(t)
	e.keepRenewal(t)
	if err := e.store.Unlink(e.id); err != nil {
		t.Fatal(err)
	}
	e.sess.Sweep(context.Background())
	if r := e.state(t); r.State != NotLinked || r.Session != nil || e.kept() != 0 {
		t.Fatalf("state = %v, kept = %d: the unlinked account still has a session", r.State, e.kept())
	}
}

func TestAKeptRenewalOfADeletedAccountIsDropped(t *testing.T) {
	e := newEnv(t).linked(t)
	e.keepRenewal(t)
	if err := e.store.Delete(e.id); err != nil {
		t.Fatal(err)
	}
	if _, err := e.token(e.id); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("err = %v, want ErrNotLinked", err)
	}
	if e.kept() != 0 {
		t.Fatal("the session of a deleted account stayed in memory")
	}
}

func TestADisconnectDuringALinkStillSavesIt(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	hook := func() { cancel() }
	e.beforeToken.Store(&hook)
	if err := e.sess.LinkWithCookie(ctx, e.id, devwolt.DevRefreshToken, nil); err != nil {
		t.Fatal(err)
	}
	if e.state(t).State != Linked {
		t.Fatal("the link was lost")
	}
}

func TestShutdownWaitsForARefreshAndTheSweepStartsNoMore(t *testing.T) {
	e := newEnv(t).linked(t)
	old := e.state(t).Session.Access
	e.clk.Advance(25 * time.Hour)
	_ = e.store.Update(e.id, func(r *Record) error { r.LastUsed = e.clk.Now(); return nil })
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	hold := func() { cancel(); <-release }
	e.beforeToken.Store(&hold)
	e.sess.Sweep(ctx) // returns on the cancel, with the refresh still at Yandex Eats
	if !e.state(t).Session.RefreshTried.IsZero() {
		t.Error("a cancelled keep-alive counted as a failed one")
	}
	spent, stop := context.WithCancel(context.Background())
	stop()
	if err := e.sess.Drain(spent); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want Drain to give up at its limit while a refresh is under way", err)
	}
	close(release)
	if err := e.sess.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.state(t).Session.Access == old {
		t.Fatal("Drain returned before the new tokens were stored")
	}
	e.clk.Advance(25 * time.Hour)
	_ = e.store.Update(e.id, func(r *Record) error { r.LastUsed = e.clk.Now(); return nil })
	before := e.tokenCalls()
	e.sess.Sweep(context.Background())
	if e.tokenCalls() != before || !e.state(t).Session.RefreshTried.IsZero() {
		t.Fatal("the sweep started a refresh after shutdown began")
	}
}

func TestTwoAccountsRefreshingAtOnceEachGetTheirOwnToken(t *testing.T) {
	e := newEnv(t).linked(t)
	other := "ee55ff6600112233"
	if err := e.store.Create(other, noon); err != nil {
		t.Fatal(err)
	}
	link := "https://wolt.com/en/me/magic_login?token=" + devwolt.DevSignInToken
	if err := e.sess.LinkWithSignInLink(context.Background(), other, link, nil); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(time.Hour)
	// Neither token call is answered until both are at Yandex Eats.
	var arrived atomic.Int32
	both := make(chan struct{})
	meet := func() {
		if arrived.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
		case <-time.After(5 * time.Second):
			t.Error("the two refreshes were not at Yandex Eats at once")
		}
	}
	e.everyToken.Store(&meet)
	ids := []string{e.id, other}
	got := make([]string, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			if got[i], err = e.token(id); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	for i, id := range ids {
		r, err := e.store.Get(id)
		if err != nil || got[i] != r.Session.Access {
			t.Fatalf("account %d got a token that is not its own (%v)", i, err)
		}
	}
}

func TestAnUnlinkDuringARefreshStoresNoSession(t *testing.T) {
	e := newEnv(t).linked(t)
	e.clk.Advance(time.Hour)
	unlink := func() { _ = e.store.Unlink(e.id) }
	e.beforeToken.Store(&unlink)
	if _, err := e.token(e.id); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("err = %v, want ErrNotLinked", err)
	}
	if r := e.state(t); r.State != NotLinked || r.Session != nil {
		t.Fatalf("state = %v, a session was stored for an unlinked account", r.State)
	}
}

// sentAs is the headers of the requests made to the fake Yandex Eats while f ran, token calls and others apart.
func (e *env) sentAs(t *testing.T, f func() error) (token, other []http.Header) {
	t.Helper()
	from := len(e.dev.Calls())
	if err := f(); err != nil {
		t.Fatal(err)
	}
	for _, c := range e.dev.Calls()[from:] {
		if c.Path == tokenPath {
			token = append(token, c.Header)
		} else {
			other = append(other, c.Header)
		}
	}
	return token, other
}

// ids makes one call for the account and returns the two ids it was sent with.
func (e *env) ids(t *testing.T, sess *Sessions, id string) (client, session string) {
	t.Helper()
	_, other := e.sentAs(t, func() error { return sess.WithSession(context.Background(), id, probe(e)) })
	return other[0].Get("X-Wolt-Web-Clientid"), other[0].Get("W-Wolt-Session-Id")
}

func (e *env) edit(t *testing.T, id string, f func(*Record)) {
	t.Helper()
	if err := e.store.Update(id, func(r *Record) error { f(r); return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestEveryRequestForAPersonCarriesTheirBrowserAndTheirIDs(t *testing.T) {
	e := newEnv(t).linked(t)
	b := madeUpBrowser()
	e.edit(t, e.id, func(r *Record) { r.Browser = &b })
	ctx := context.Background()
	var client, session string
	for name, step := range map[string]struct {
		after time.Duration
		do    func() error
	}{
		"a call":                  {0, func() error { return e.sess.WithSession(ctx, e.id, probe(e)) }},
		"a refresh before a call": {time.Hour, func() error { return e.sess.WithSession(ctx, e.id, probe(e)) }},
		"a keep-alive refresh":    {25 * time.Hour, func() error { e.sess.Sweep(ctx); return nil }},
		"a refresh after a refusal": {0, func() error {
			e.dev.FailNext("/v2/delivery/info", http.StatusUnauthorized)
			return e.sess.WithSession(ctx, e.id, probe(e))
		}},
	} {
		e.clk.Advance(step.after)
		token, other := e.sentAs(t, step.do)
		if len(token)+len(other) == 0 || step.after > 0 && len(token) == 0 {
			t.Errorf("%s: %d token calls and %d others", name, len(token), len(other))
		}
		for _, h := range append(token, other...) {
			if h.Get("User-Agent") != b.UserAgent || h.Get("Sec-Ch-Ua-Platform") != b.Platform {
				t.Errorf("%s: sent as %q %q", name, h.Get("User-Agent"), h.Get("Sec-Ch-Ua-Platform"))
			}
		}
		for _, h := range other {
			if client == "" {
				client, session = e.state(t).ClientID, h.Get("W-Wolt-Session-Id")
			}
			if client == "" || h.Get("X-Wolt-Web-Clientid") != client || session == "" || h.Get("W-Wolt-Session-Id") != session {
				t.Errorf("%s: ids %q %q, want %q %q", name, h.Get("X-Wolt-Web-Clientid"), h.Get("W-Wolt-Session-Id"), client, session)
			}
		}
	}
}

func TestTwoAccountsNeverShareABrowserOrAnID(t *testing.T) {
	e := newEnv(t).linked(t)
	other := "ee55ff6600112233"
	if err := e.store.Create(other, noon); err != nil {
		t.Fatal(err)
	}
	link := "https://wolt.com/en/me/magic_login?token=" + devwolt.DevSignInToken
	if err := e.sess.LinkWithSignInLink(context.Background(), other, link, nil); err != nil {
		t.Fatal(err)
	}
	b := madeUpBrowser()
	e.edit(t, e.id, func(r *Record) { r.Browser = &b })
	c1, s1 := e.ids(t, e.sess, e.id)
	_, sent := e.sentAs(t, func() error { return e.sess.WithSession(context.Background(), other, probe(e)) })
	c2, s2 := sent[0].Get("X-Wolt-Web-Clientid"), sent[0].Get("W-Wolt-Session-Id")
	if c1 == "" || s1 == "" || c2 == "" || s2 == "" || c1 == c2 || s1 == s2 {
		t.Fatalf("ids %q %q and %q %q", c1, s1, c2, s2)
	}
	if got, want := sent[0].Get("User-Agent"), wolt.Standard(noon).Browser.UserAgent; got != want {
		t.Fatalf("an account with no browser of its own was sent as %q", got)
	}
}

func TestARecordWithoutAClientIDGetsOneThatSurvivesARestart(t *testing.T) {
	e := newEnv(t).linked(t)
	e.edit(t, e.id, func(r *Record) { r.ClientID = "" })
	first, _ := e.ids(t, e.sess, e.id)
	if first == "" || e.state(t).ClientID != first {
		t.Fatalf("sent %q, saved %q", first, e.state(t).ClientID)
	}
	restarted := NewSessions(e.store, e.sess.wolt, e.sess.cfg)
	if again, _ := e.ids(t, restarted, e.id); again != first {
		t.Fatalf("after a restart %q, before it %q", again, first)
	}
}

func TestAClientIDThatCannotBeSavedStaysTheSame(t *testing.T) {
	e := newEnv(t).linked(t)
	e.edit(t, e.id, func(r *Record) { r.ClientID = "" })
	var logged bytes.Buffer
	e.sess.cfg.Log = slog.New(slog.NewTextHandler(&logged, nil))
	restore := e.breakWrites(t)
	first, _ := e.ids(t, e.sess, e.id)
	second, _ := e.ids(t, e.sess, e.id)
	if first == "" || second != first {
		t.Fatalf("ids %q then %q", first, second)
	}
	if got := logged.String(); !strings.Contains(got, "saving the web client id failed") || strings.Contains(got, first) {
		t.Errorf("log:\n%s", got)
	}
	restore()
	if third, _ := e.ids(t, e.sess, e.id); third != first || e.state(t).ClientID != first {
		t.Fatalf("once the disk recovered: sent %q, saved %q, want %q", third, e.state(t).ClientID, first)
	}
}

func TestLinkingAgainMakesNewIDsAndForgetsThePastedDevice(t *testing.T) {
	e := newEnv(t).linked(t)
	b := madeUpBrowser()
	e.edit(t, e.id, func(r *Record) {
		r.Browser, r.Pasted = &b, &PastedDevice{ID: "rjs-00000000-1111-4222-8333-444444444444"}
	})
	kept := func(when string) {
		t.Helper()
		r := e.state(t)
		if r.Browser == nil || r.ClientID == "" || r.Pasted == nil {
			t.Fatalf("%s: browser %v, client id %q, pasted %v", when, r.Browser, r.ClientID, r.Pasted)
		}
	}
	c1, s1 := e.ids(t, e.sess, e.id)
	if err := e.store.Unlink(e.id); err != nil {
		t.Fatal(err)
	}
	// Unlinking forgets a pasted id, so one is put back for linking again to forget.
	e.edit(t, e.id, func(r *Record) {
		r.Pasted = &PastedDevice{ID: "rjs-00000000-1111-4222-8333-444444444444"}
		r.State = Expired
	})
	kept("after expiry")
	e.linked(t)
	r := e.state(t)
	if r.Pasted != nil || r.Browser == nil || *r.Browser != b {
		t.Fatalf("after linking again: pasted %v, browser %v", r.Pasted, r.Browser)
	}
	if c2, s2 := e.ids(t, e.sess, e.id); c2 == c1 || s2 == s1 || c2 != r.ClientID {
		t.Fatalf("ids %q %q before, %q %q after", c1, s1, c2, s2)
	}
}

func TestATokenNeverGoesOutWithTheClientIDOfALaterLink(t *testing.T) {
	e := newEnv(t).linked(t)
	e.edit(t, e.id, func(r *Record) { r.ClientID = "" })
	old := "Bearer " + e.state(t).Session.Access
	now, relinked := e.sess.cfg.Now, false
	// The clock is read after the record and before the request goes out: another account is linked there.
	e.sess.cfg.Now = func() time.Time {
		if !relinked {
			relinked = true
			e.linked(t)
		}
		return now()
	}
	_, sent := e.sentAs(t, func() error { return e.sess.WithSession(context.Background(), e.id, probe(e)) })
	theirs := e.state(t).ClientID
	oldSent := 0
	for _, h := range sent {
		if h.Get("Authorization") != old {
			continue
		}
		oldSent++
		if got := h.Get("X-Wolt-Web-Clientid"); got == "" || got == theirs {
			t.Errorf("the old login's token went out with client id %q; the new link's is %q", got, theirs)
		}
	}
	if theirs == "" || oldSent == 0 {
		t.Fatalf("new client id %q, %d requests with the old token", theirs, oldSent)
	}
}

// idsKept is how many ids are held in memory.
func (e *env) idsKept() int {
	e.sess.mu.Lock()
	defer e.sess.mu.Unlock()
	return len(e.sess.sessionIDs) + len(e.sess.clientIDs)
}

func TestARefusedLinkLeavesNoIDInMemoryAndARelinkReplacesTheOldOnes(t *testing.T) {
	e := newEnv(t).linked(t)
	e.ids(t, e.sess, e.id)
	for range 3 {
		if err := e.sess.LinkWithCookie(context.Background(), e.id, "made-up-refused-value", nil); !errors.Is(err, ErrLinkRefused) {
			t.Fatalf("err = %v, want ErrLinkRefused", err)
		}
	}
	if n := e.idsKept(); n != 1 {
		t.Fatalf("after refused links %d entries are kept, want 1", n)
	}
	e.linked(t)
	e.ids(t, e.sess, e.id)
	if n := e.idsKept(); n != 1 {
		t.Fatalf("after a relink %d entries are kept, want 1", n)
	}
}

func TestADeletedAccountsIDsLeaveMemory(t *testing.T) {
	for name, remove := range map[string]func(*testing.T, *env){
		"deleted": func(t *testing.T, e *env) {
			if err := e.store.Delete(e.id); err != nil {
				t.Fatal(err)
			}
		},
		"purged": func(_ *testing.T, e *env) {
			e.clk.Advance(91 * 24 * time.Hour)
			e.sess.Sweep(context.Background())
		},
		"deleted by another process": func(t *testing.T, e *env) {
			if err := New(e.store.v, filepath.Dir(e.store.dir), 50).Delete(e.id); err != nil {
				t.Fatal(err)
			}
			if err := e.sess.WithSession(context.Background(), e.id, probe(e)); !errors.Is(err, ErrNotLinked) {
				t.Fatalf("err = %v, want ErrNotLinked", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t).linked(t)
			e.ids(t, e.sess, e.id)
			remove(t, e)
			if n := e.idsKept(); n != 0 {
				t.Fatalf("%d entries are still kept", n)
			}
		})
	}
}

func TestAClientIDThatWasSavedIsNotAlsoKeptInMemory(t *testing.T) {
	e := newEnv(t).linked(t)
	e.edit(t, e.id, func(r *Record) { r.ClientID = "" })
	e.ids(t, e.sess, e.id)
	if n := e.idsKept(); n != 1 {
		t.Fatalf("%d entries are kept, want only the one in use", n)
	}
}

func TestLinkingSendsAndRecordsTheBrowserThePersonLinksFrom(t *testing.T) {
	e := newEnv(t)
	old := madeUpBrowser()
	old.UserAgent += " (old)"
	e.edit(t, e.id, func(r *Record) { r.Browser = &old })
	linkFrom := func(b *Browser) (sent []string) {
		t.Helper()
		token, other := e.sentAs(t, func() error {
			return e.sess.LinkWithCookie(context.Background(), e.id, devwolt.DevRefreshToken, b)
		})
		if len(token) == 0 || len(other) == 0 {
			t.Fatalf("%d token calls and %d others", len(token), len(other))
		}
		for _, h := range append(token, other...) {
			sent = append(sent, h.Get("User-Agent"))
		}
		return sent
	}
	for name, step := range map[string]*Browser{"no browser": nil, "a tool": {UserAgent: "curl/8.0"}} {
		for _, ua := range linkFrom(step) {
			if ua != old.UserAgent {
				t.Fatalf("%s: sent as %q", name, ua)
			}
		}
		if r := e.state(t); r.Browser == nil || *r.Browser != old {
			t.Fatalf("%s changed what is recorded: %+v", name, r.Browser)
		}
	}
	b := madeUpBrowser()
	for _, ua := range linkFrom(&b) {
		if ua != b.UserAgent {
			t.Fatalf("sent as %q", ua)
		}
	}
	b.RecordedAt = e.clk.Now()
	if r := e.state(t); r.Browser == nil || *r.Browser != b {
		t.Fatalf("recorded %+v", r.Browser)
	}
}
