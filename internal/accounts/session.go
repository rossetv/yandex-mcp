package accounts

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/rossetv/yandex-mcp/internal/yandex"
)

var (
	// ErrNotLinked means the person has no Yandex session: they should link their account on the site.
	ErrNotLinked = errors.New("accounts: no Yandex account is linked")
	// ErrExpired means Yandex Eats no longer accepts the stored cookie: they should link again on the site.
	ErrExpired = errors.New("accounts: the Yandex sign-in has expired")
	// ErrLinkRefused means the pasted cookie does not sign in at Yandex Eats.
	ErrLinkRefused = errors.New("accounts: Yandex Eats did not accept that cookie; copy both values again from a browser that is signed in")
	// ErrBadCookie means the pasted text is not shaped like a Yandex cookie value.
	ErrBadCookie = errors.New("accounts: that is not a Yandex cookie value")
)

// sweepEvery is how often Run looks for work.
const sweepEvery = time.Hour

// Config is what Sessions needs besides the store and the Yandex Eats client.
type Config struct {
	PurgeAfter time.Duration    // accounts unused this long are deleted
	Now        func() time.Time // the clock; time.Now when nil
	Log        *slog.Logger     // slog.Default() when nil
	// KeepOrdering leaves Settings.Ordering alone at a link, for when it is not the person's choice to make again.
	KeepOrdering bool
}

// Sessions uses each linked person's Yandex cookie.
type Sessions struct {
	store  *Store
	yandex *yandex.Client
	cfg    Config
}

// NewSessions returns a Sessions over the store and the one shared Yandex Eats client.
func NewSessions(store *Store, client *yandex.Client, cfg Config) *Sessions {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Sessions{store: store, yandex: client, cfg: cfg}
}

// Client returns the shared Yandex Eats client.
func (s *Sessions) Client() *yandex.Client { return s.yandex }

func (s *Sessions) log(id string) *slog.Logger { return s.cfg.Log.With("account", ShortID(id)) }

// WithSession gives fn the person's token, with their identity on the context. The login is checked
// first when the client says a check is due. fn runs once at most, since it may have changed
// something. ErrNotLinked and ErrExpired say the person has to link on the site.
func (s *Sessions) WithSession(ctx context.Context, id string, fn func(ctx context.Context, token string) error) error {
	return s.run(ctx, id, false, fn)
}

// WithFreshSession is WithSession that asks Yandex who the cookie is signed in as before fn runs,
// whether or not a check is due. Use it before an empty basket or address list is believed, since a
// cookie that aged out can be answered as an anonymous visitor, and before preparing or placing an order.
func (s *Sessions) WithFreshSession(ctx context.Context, id string, fn func(ctx context.Context, token string) error) error {
	return s.run(ctx, id, true, fn)
}

func (s *Sessions) run(ctx context.Context, id string, fresh bool, fn func(context.Context, string) error) error {
	rec, err := s.store.Get(id)
	if errors.Is(err, ErrNotFound) {
		return ErrNotLinked
	}
	if err != nil {
		return err
	}
	if err := stateError(rec); err != nil {
		return err
	}
	token, err := rec.Session.token()
	if err != nil {
		return err
	}
	who := identity(rec.Browser)
	who.DeviceID, who.LoginKey = rec.Devices[rec.LoginKey], rec.LoginKey
	ctx = yandex.WithIdentity(ctx, who)
	_ = s.store.TouchUsed(id, s.cfg.Now())
	if fresh || s.yandex.CheckDue(rec.LoginKey) {
		if err := s.check(ctx, id, rec.LoginKey, token); errors.Is(err, yandex.ErrPaused) {
			// The check is held back. fn may still settle an order already sent, and nothing else.
			ctx = yandex.SettlingOnly(ctx, err)
		} else if err != nil {
			return err
		}
	}
	err = fn(ctx, token)
	if !refused(err) {
		return err
	}
	if err := s.check(ctx, id, rec.LoginKey, token); err != nil {
		return afterCall{err}
	}
	return refusedOnce{}
}

// ErrUnchecked matches the error of a login check that failed after a refused call, so that nothing
// says the sign-in still holds, and an empty basket or list read in that call is not to be believed.
var ErrUnchecked = errors.New("accounts: the sign-in could not be checked")

// afterCall is the error of a login check made after fn. It says nothing of what fn sent, so it must
// match nothing that reads as "that was not done": yandex.ErrNotSent or a refusal of Yandex or of the
// client. It does not unwrap, so that nothing reaches those behind it.
type afterCall struct{ err error }

func (e afterCall) Error() string { return e.err.Error() }

func (e afterCall) Is(target error) bool {
	switch target {
	case ErrUnchecked:
		return true
	case yandex.ErrNotSent, yandex.ErrUnauthorized, yandex.ErrSignedOut:
		return false
	}
	return errors.Is(e.err, target)
}

func (e afterCall) As(target any) bool {
	switch target.(type) {
	case **yandex.StatusError, **yandex.RefusedError:
		return false
	}
	return errors.As(e.err, target)
}

// refused is true for an answer that says the cookie may no longer sign in.
func refused(err error) bool {
	return errors.Is(err, yandex.ErrUnauthorized) || errors.Is(err, yandex.ErrSignedOut)
}

// refusedOnce is a call that Yandex refused although it still says who is signed in. It is a passing
// failure, and deliberately does not wrap the refusal, which would read as an ended sign-in.
type refusedOnce struct{}

const refusedOnceWords = "Yandex Eats refused one call although the sign-in still holds; try again"

func (refusedOnce) Error() string { return "accounts: " + refusedOnceWords }

// Cause is what a log line may say.
func (refusedOnce) Cause() string { return refusedOnceWords }

func (refusedOnce) Unwrap() error { return &yandex.TransientError{Reason: refusedOnceWords} }

// check asks Yandex who the token is signed in as, and marks the account expired when the answer is
// nobody or somebody else. Any other failure says nothing of the sign-in.
func (s *Sessions) check(ctx context.Context, id, login, token string) error {
	err := s.yandex.CheckLogin(ctx, token, login)
	if !refused(err) {
		return err
	}
	return s.expire(id, token)
}

var errNoChange = errors.New("no change")

// expire marks the account expired, unless its stored cookie is no longer the one Yandex refused: the
// person may have linked again or unlinked meanwhile. It returns what the caller is to be told.
func (s *Sessions) expire(id, used string) error {
	told, login := ErrExpired, ""
	err := s.store.Update(id, func(r *Record) error {
		if err := stateError(*r); err != nil {
			told = err
			return errNoChange
		}
		if now, err := r.Session.token(); err != nil || now != used {
			told = &yandex.TransientError{Reason: "the account was linked again meanwhile; try again"}
			return errNoChange
		}
		r.State, r.Session, login = Expired, nil, r.LoginKey
		return nil
	})
	switch {
	case errors.Is(err, errNoChange):
		return told
	case errors.Is(err, ErrNotFound):
		return ErrNotLinked
	case err != nil:
		return err
	}
	s.yandex.Forget(login)
	s.log(id).Warn("yandex cookie no longer signs in; marked expired")
	return ErrExpired
}

func stateError(rec Record) error {
	switch {
	case rec.State == Expired:
		return ErrExpired
	case rec.State != Linked || rec.Session == nil:
		return ErrNotLinked
	}
	return nil
}

// LinkWithCookie links the account from the pasted Session_id and sessionid2 cookie values. They are
// tried at Yandex first, and nothing is saved unless they sign in; an earlier link then stays as it
// was. b, when given and usable, is the browser the person links from: it is recorded, and Yandex sees
// it. An order waiting for the bank that was made under another login, or one not known, becomes unknown,
// keeping its number, since the new cookie cannot follow it.
func (s *Sessions) LinkWithCookie(ctx context.Context, id, sessionID, sessionID2 string, b *Browser) error {
	rec, err := s.store.Get(id)
	if err != nil {
		return err
	}
	token, err := yandex.SessionToken(sessionID, sessionID2)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBadCookie, err)
	}
	// The login check would go out, only for what follows it to be held back.
	if rec.LoginKey != "" {
		if err := s.yandex.PausedError(rec.LoginKey); err != nil {
			return linkError(err)
		}
	}
	var recorded *Browser
	if b != nil {
		if clean, ok := CleanBrowser(*b); ok {
			clean.RecordedAt = s.cfg.Now()
			recorded = &clean
		}
	}
	// Whose login this is is not known yet, and linking again must not look like a new device: it is
	// asked under the last login's device id, and only a first link makes one.
	who := identity(cmp.Or(recorded, rec.Browser))
	who.DeviceID = cmp.Or(rec.Devices[rec.LoginKey], yandex.NewDeviceID())
	// The prefix keeps it apart from every login key.
	who.LinkKey = "link:" + id
	login, err := s.yandex.Launch(yandex.WithIdentity(ctx, who), token)
	if err != nil {
		return linkError(err)
	}
	switch {
	case rec.Devices[login] != "":
		who.DeviceID = rec.Devices[login]
	case rec.LoginKey != "" && login != rec.LoginKey:
		who.DeviceID = yandex.NewDeviceID()
	}
	who.LoginKey = login
	s.yandex.Forget(login)
	mine := yandex.WithIdentity(ctx, who)
	addresses, err := s.yandex.Addresses(mine, token)
	// A cookie no longer signed in can be answered with an empty list and a success.
	if err == nil && len(addresses) == 0 {
		err = s.yandex.CheckLogin(mine, token, login)
	}
	if err != nil {
		return linkError(err)
	}
	now := s.cfg.Now()
	var before string
	err = s.store.Update(id, func(r *Record) error {
		before = r.LoginKey
		r.Session = &Session{SessionID: strings.TrimSpace(sessionID), SessionID2: strings.TrimSpace(sessionID2), SavedAt: now}
		r.State, r.LastUsed, r.LoginKey = Linked, now, login
		if r.Devices[login] == "" {
			if r.Devices == nil {
				r.Devices = map[string]string{}
			}
			r.Devices[login] = who.DeviceID
		}
		// It may be another Yandex account: its addresses and cards are not these, and on the site ordering is a new choice.
		r.Settings.AddressID, r.Settings.AddressName = "", ""
		r.Settings.CardID, r.Settings.CardLabel = "", ""
		if !s.cfg.KeepOrdering {
			r.Settings.Ordering = false
		}
		if recorded != nil {
			r.Browser = recorded
		}
		loseWaiting(r, now, func(a Attempt) bool { return a.Login != login })
		return nil
	})
	if err != nil {
		return err
	}
	if before != login {
		s.yandex.Forget(before)
	}
	s.log(id).Info("yandex account linked")
	return nil
}

func linkError(err error) error {
	// A 403 says nothing of the cookie, so it stays yandex.ErrForbidden below.
	if refused(err) {
		return ErrLinkRefused
	}
	return fmt.Errorf("accounts: could not sign in at Yandex Eats: %w", err)
}

// RefreshBrowser records anew the browser a person opens the site in, so that the calls do not name a
// version long replaced. Only one of the same kind as the recorded one replaces it, and only what a
// request's headers say is taken.
func (s *Sessions) RefreshBrowser(id string, b Browser) error {
	seen, ok := CleanBrowser(b)
	if !ok {
		return nil
	}
	err := s.store.Update(id, func(r *Record) error {
		if r.Browser == nil || kind(r.Browser.UserAgent) != kind(seen.UserAgent) {
			return errNoChange
		}
		now := *r.Browser
		now.UserAgent, now.Brands, now.Mobile, now.Platform = seen.UserAgent, seen.Brands, seen.Mobile, seen.Platform
		now.Language = cmp.Or(seen.Language, now.Language)
		if now == *r.Browser {
			return errNoChange
		}
		now.RecordedAt = s.cfg.Now()
		r.Browser = &now
		return nil
	})
	if errors.Is(err, errNoChange) || errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// Unlink removes the cookie and what the client holds for the login. Attempts, settings, device ids
// and the recorded browser stay. An order waiting for the bank can no longer be followed, so it becomes
// unknown, keeping its number; one being sent is left to whoever is sending it.
func (s *Sessions) Unlink(id string) error {
	var login string
	now := s.cfg.Now()
	err := s.store.Update(id, func(r *Record) error {
		login = r.LoginKey
		r.Session, r.State = nil, NotLinked
		loseWaiting(r, now, func(Attempt) bool { return true })
		return nil
	})
	if err != nil {
		return err
	}
	s.yandex.Forget(login)
	return nil
}

// loseWaiting makes unknown the waiting orders that lost says can no longer be followed.
func loseWaiting(r *Record, now time.Time, lost func(Attempt) bool) {
	for i := range r.Attempts {
		if a := &r.Attempts[i]; a.State == AttemptWaiting && lost(*a) {
			a.State, a.FinishedAt = AttemptUnknown, now
		}
	}
}

// Run deletes idle accounts until ctx ends: at once and then every hour.
func (s *Sessions) Run(ctx context.Context) {
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		s.Sweep(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Sweep deletes accounts idle past PurgeAfter.
func (s *Sessions) Sweep(ctx context.Context) {
	now := s.cfg.Now()
	purge, err := s.store.PurgeDue(now, s.cfg.PurgeAfter)
	if err != nil {
		s.cfg.Log.Warn("listing accounts to purge failed", "err", Pathless(err))
	}
	for _, id := range purge {
		if ctx.Err() != nil {
			return
		}
		deleted, err := s.store.DeleteIfUnused(id, now, s.cfg.PurgeAfter)
		if err != nil {
			s.log(id).Warn("purging account failed", "err", Pathless(err))
		} else if deleted {
			s.log(id).Info("idle account deleted")
		}
	}
}
