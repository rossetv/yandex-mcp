package accounts

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/rossetv/yandex-mcp/internal/wolt"
)

var (
	// ErrNotLinked means the person has no Yandex session: they should link their account on the site.
	ErrNotLinked = errors.New("accounts: no Yandex account is linked")
	// ErrExpired means Yandex Eats refused the stored session: they should link again on the site.
	ErrExpired = errors.New("accounts: the Yandex sign-in has expired")
	// ErrLinkRefused means Yandex Eats did not accept the pasted sign-in link or cookie, or refused the session it gave.
	ErrLinkRefused = errors.New("accounts: Yandex Eats did not accept that sign-in link or cookie; it may be used up or out of date")
	// ErrBadLink and ErrBadCookie mean the pasted text is not shaped like a Yandex sign-in link or cookie value.
	ErrBadLink   = errors.New("accounts: that is not a Yandex sign-in link")
	ErrBadCookie = errors.New("accounts: that is not a Yandex cookie value")
	// ErrLinkUnchecked means the account is linked, but Yandex Eats could not be reached to prove the session works.
	ErrLinkUnchecked = errors.New("accounts: linked, but Yandex Eats could not be reached to check it")
)

const (
	// maxNearExpiry caps how long before it ends an access token counts as spent.
	maxNearExpiry = 2 * time.Minute
	// keepAliveEvery is how often a linked, active session is refreshed on its own.
	keepAliveEvery = 24 * time.Hour
	// sweepEvery is how often Run looks for work.
	sweepEvery = time.Hour
	// linkLimit is how long a link may go on once it has started, whether or not the person is still waiting.
	linkLimit = 30 * time.Second
)

// Config is what Sessions needs besides the store and the Yandex Eats client.
type Config struct {
	IdleAfter  time.Duration    // no keep-alive for accounts unused this long
	PurgeAfter time.Duration    // accounts unused this long are deleted
	Now        func() time.Time // the clock; time.Now when nil
	Log        *slog.Logger     // slog.Default() when nil
	// KeepOrdering leaves Settings.Ordering alone at a link, for when it is not the person's choice to make again.
	KeepOrdering bool
}

// Sessions keeps each linked person's Yandex session working.
type Sessions struct {
	store *Store
	wolt  *wolt.Client
	cfg   Config
	flows singleflight.Group

	mu      sync.Mutex // guards what follows
	unsaved map[string]unsaved
	links   map[string]int // how many times each account was linked
	// clientIDs holds, by account, the web client id of a record that it could not be saved on.
	clientIDs map[string]string
	// sessionIDs is by account: the client id its requests last went out with, and that one's session id.
	sessionIDs map[string]webIDs
	busy       int           // refreshes and links under way
	idle       chan struct{} // closed when busy drops to zero; nil when nobody waits
	closing    bool
}

// unsaved is a renewed session that could not be written: losing it would sign the person out.
type unsaved struct {
	used    string // the refresh token it was renewed with: it is saved only while that one is still stored
	session Session
}

// NewSessions returns a Sessions over the store and the one shared Yandex Eats client.
func NewSessions(store *Store, client *wolt.Client, cfg Config) *Sessions {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	s := &Sessions{store: store, wolt: client, cfg: cfg, unsaved: map[string]unsaved{}, links: map[string]int{},
		clientIDs: map[string]string{}, sessionIDs: map[string]webIDs{}}
	store.onRemove = s.forget
	return s
}

// Client returns the shared Yandex Eats client.
func (s *Sessions) Client() *wolt.Client { return s.wolt }

func (s *Sessions) log(id string) *slog.Logger { return s.cfg.Log.With("account", ShortID(id)) }

// WithSession gives fn a valid access token. The token is refreshed first when it is missing or
// close to its end. If fn fails with wolt.ErrUnauthorized the token is refreshed once and fn runs
// once more. ErrNotLinked and ErrExpired say the person has to link on the site.
func (s *Sessions) WithSession(ctx context.Context, id string, fn func(ctx context.Context, token string) error) error {
	tok, rec, err := s.token(ctx, id, "")
	if err != nil {
		return err
	}
	_ = s.store.TouchUsed(id, s.cfg.Now())
	err = fn(s.as(ctx, rec), tok)
	if !errors.Is(err, wolt.ErrUnauthorized) {
		return err
	}
	tok, rec, err = s.token(ctx, id, tok)
	if err != nil {
		return err
	}
	return fn(s.as(ctx, rec), tok)
}

// refreshResult is an access token and the record it belongs to, so that it is sent as that person.
type refreshResult struct {
	access string
	rec    Record
}

// token returns a usable access token and its record. With stale set, that token was just refused,
// so a stored token equal to it is not used.
func (s *Sessions) token(ctx context.Context, id, stale string) (string, Record, error) {
	rec, err := s.linkedRecord(id)
	if err != nil {
		return "", Record{}, err
	}
	if s.usable(rec.Session, stale) {
		return rec.Session.Access, rec, nil
	}
	r, err := s.refreshOnce(ctx, id, stale, false)
	return r.access, r.rec, err
}

// linkedRecord is the record of a linked account, given a web client id first when it has none. It is
// then read again: a link may come between, and a token must go out with the client id of its own login.
func (s *Sessions) linkedRecord(id string) (Record, error) {
	rec, err := s.store.Get(id)
	if err == nil && stateError(rec) == nil && rec.ClientID == "" {
		s.saveClientID(id)
		rec, err = s.store.Get(id)
	}
	if errors.Is(err, ErrNotFound) {
		s.forget(id)
		return Record{}, ErrNotLinked
	}
	if err != nil {
		return Record{}, err
	}
	return rec, stateError(rec)
}

func stateError(rec Record) error {
	switch {
	case rec.State == Expired:
		return ErrExpired
	case rec.State != Linked || rec.Session == nil || rec.Session.Refresh == "":
		return ErrNotLinked
	}
	return nil
}

func (s *Sessions) usable(ses *Session, stale string) bool {
	return ses.Access != "" && ses.Access != stale && s.cfg.Now().Add(nearExpiry(ses)).Before(ses.ExpiresAt)
}

// nearExpiry is how long before its end a token counts as spent: never more than a quarter of its
// life, so a short-lived fresh token is not refreshed on every call.
func nearExpiry(ses *Session) time.Duration {
	if life := ses.ExpiresAt.Sub(ses.RefreshedAt); life > 0 {
		return min(maxNearExpiry, life/4)
	}
	return maxNearExpiry
}

var errClosing = errors.New("accounts: shutting down")

// begin counts a refresh or a link as under way until the returned function is called.
// The sweep passes sweeping, and is refused once Drain has been called.
func (s *Sessions) begin(sweeping bool) (done func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sweeping && s.closing {
		return nil, errClosing
	}
	s.busy++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.busy--; s.busy == 0 && s.idle != nil {
			close(s.idle)
			s.idle = nil
		}
	}, nil
}

// Drain is for shutting down: from now on the sweep starts no refresh. Drain tries to save the kept
// sessions, waits until no refresh or link is under way and tries again, or gives up when ctx ends.
func (s *Sessions) Drain(ctx context.Context) error {
	s.mu.Lock()
	s.closing = true
	var idle chan struct{}
	if s.busy > 0 {
		if s.idle == nil {
			s.idle = make(chan struct{})
		}
		idle = s.idle
	}
	s.mu.Unlock()
	// Before the wait too: a hung renewal may use up ctx, and a kept session is the only good one.
	if err := s.saveKeptWithin(ctx); err != nil {
		return err
	}
	if idle != nil {
		select {
		case <-idle:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.saveKeptWithin(ctx)
}

// saveKeptWithin is saveKept that gives up when ctx ends: a record's lock or the disk may hang.
func (s *Sessions) saveKeptWithin(ctx context.Context) error {
	if len(s.keptIDs()) == 0 {
		return nil
	}
	saved := make(chan struct{})
	go func() {
		defer close(saved)
		s.saveKept(ctx)
	}()
	select {
	case <-saved:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// refreshOnce runs one refresh for the account, however many callers ask at once. The work is cut
// off from the first caller's context, so one caller giving up does not fail the others.
// force is the sweep's keep-alive.
func (s *Sessions) refreshOnce(ctx context.Context, id, stale string, force bool) (refreshResult, error) {
	done, err := s.begin(force)
	if err != nil {
		return refreshResult{}, err
	}
	work := context.WithoutCancel(ctx)
	ch := s.flows.DoChan(id, func() (any, error) {
		return s.refresh(work, id, stale, force)
	})
	select {
	case r := <-ch:
		done()
		if r.Err != nil {
			return refreshResult{}, r.Err
		}
		return r.Val.(refreshResult), nil
	case <-ctx.Done():
		go func() { // the refresh goes on
			<-ch
			done()
		}()
		return refreshResult{}, ctx.Err()
	}
}

// refresh trades the stored refresh token for new tokens and stores them before returning the access token.
func (s *Sessions) refresh(ctx context.Context, id, stale string, force bool) (refreshResult, error) {
	// Another process (local mode runs one per client) may refresh the same session: only one at a time
	// spends the refresh token, and the next finds the new tokens stored.
	unlock, err := s.store.LockRefresh(id)
	if err != nil {
		return refreshResult{}, err
	}
	defer unlock()
	if err := s.saveUnsaved(id); err != nil {
		return refreshResult{}, err
	}
	// A second round happens only when the stored token changed while Yandex Eats was refusing the old one.
	for range 2 {
		rec, err := s.linkedRecord(id)
		if err != nil {
			return refreshResult{}, err
		}
		// Someone else refreshed since the caller looked.
		if !force && s.usable(rec.Session, stale) {
			return refreshResult{rec.Session.Access, rec}, nil
		}
		used := rec.Session.Refresh
		t, err := s.wolt.Refresh(s.as(ctx, rec), used)
		switch {
		case err == nil:
			return s.persist(id, used, t)
		case errors.Is(err, wolt.ErrSignedOut):
			changed, notLinked, err := s.expire(id, used)
			if err != nil {
				return refreshResult{}, err
			}
			if notLinked {
				return refreshResult{}, ErrNotLinked
			}
			if !changed {
				s.log(id).Warn("yandex session refused; marked expired")
				return refreshResult{}, ErrExpired
			}
			force = false
		default:
			s.log(id).Warn("yandex session refresh failed", "err", err)
			return refreshResult{}, err
		}
	}
	return refreshResult{}, errors.New("accounts: the stored session kept changing")
}

// persist stores the new tokens. When the stored refresh token is no longer the one that was used,
// someone else stored a session meanwhile (a new link): theirs is kept. Tokens that cannot be
// written are kept in memory.
func (s *Sessions) persist(id, used string, t wolt.Tokens) (refreshResult, error) {
	ses := Session{Access: t.Access, Refresh: t.Refresh, ExpiresAt: t.ExpiresAt, RefreshedAt: s.cfg.Now()}
	got := refreshResult{access: t.Access}
	err := s.store.Update(id, func(r *Record) error {
		got.rec = *r
		if r.Session != nil && r.Session.Refresh != used && r.State == Linked {
			got.access = r.Session.Access
			return errNoChange
		}
		if r.State != Linked {
			return ErrNotLinked
		}
		saved := ses
		r.Session = &saved
		return nil
	})
	switch {
	case err == nil || errors.Is(err, errNoChange):
		return got, nil
	case !errors.Is(err, ErrNotLinked) && !errors.Is(err, ErrNotFound):
		s.keep(id, unsaved{used: used, session: ses})
	}
	return refreshResult{}, err
}

func (s *Sessions) keep(id string, u unsaved) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unsaved[id] = u
}

func (s *Sessions) drop(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.unsaved, id)
}

// forget removes what is held in memory for an account that is gone.
func (s *Sessions) forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.unsaved, id)
	delete(s.clientIDs, id)
	delete(s.sessionIDs, id)
}

func (s *Sessions) keptIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Collect(maps.Keys(s.unsaved))
}

// saveKept tries once to save every kept session.
func (s *Sessions) saveKept(ctx context.Context) {
	for _, id := range s.keptIDs() {
		if ctx.Err() != nil {
			return
		}
		unlock, err := s.store.LockRefresh(id)
		if err == nil {
			err = s.saveUnsaved(id)
			unlock()
		}
		if err != nil {
			s.log(id).Warn("saving the renewed yandex session failed", "err", Pathless(err))
		}
	}
}

// saveUnsaved writes the session kept for the account, or drops it when the account is gone, was
// unlinked or got another session since. The caller holds the refresh lock.
func (s *Sessions) saveUnsaved(id string) error {
	s.mu.Lock()
	u, ok := s.unsaved[id]
	s.mu.Unlock()
	if !ok {
		return nil
	}
	err := s.store.Update(id, func(r *Record) error {
		if r.State != Linked || r.Session == nil || r.Session.Refresh != u.used {
			return errNoChange
		}
		r.Session = &u.session
		return nil
	})
	if err != nil && !errors.Is(err, errNoChange) && !errors.Is(err, ErrNotFound) {
		return err
	}
	s.drop(id)
	return nil
}

var errNoChange = errors.New("no change")

// expire marks a linked account expired unless its stored refresh token is no longer the one Yandex Eats
// refused. changed is true when the token had been replaced meanwhile; notLinked when the person
// unlinked meanwhile, which leaves the record as it is.
func (s *Sessions) expire(id, refused string) (changed, notLinked bool, err error) {
	err = s.store.Update(id, func(r *Record) error {
		if r.State != Linked || r.Session == nil {
			notLinked = true
			return errNoChange
		}
		if r.Session.Refresh != refused {
			changed = true
			return errNoChange
		}
		r.State = Expired
		r.Session = nil
		return nil
	})
	if errors.Is(err, errNoChange) {
		err = nil
	}
	return changed, notLinked, err
}

// LinkWithSignInLink links the account from a pasted sign-in link. The link is only parsed, never opened.
// b, when given and usable, is the browser the person links from: it is recorded, and Yandex Eats sees it.
func (s *Sessions) LinkWithSignInLink(ctx context.Context, id, link string, b *Browser) error {
	token, err := wolt.ParseSignInLink(link)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBadLink, err)
	}
	return s.link(ctx, id, b, func(ctx context.Context) (wolt.Tokens, error) { return s.wolt.ExchangeSignInToken(ctx, token) })
}

// LinkWithCookie links the account from a pasted __wrtoken cookie value; b is as for LinkWithSignInLink.
func (s *Sessions) LinkWithCookie(ctx context.Context, id, cookie string, b *Browser) error {
	refresh, err := wolt.ParseRefreshCookie(cookie)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBadCookie, err)
	}
	return s.link(ctx, id, b, func(ctx context.Context) (wolt.Tokens, error) { return s.wolt.Refresh(ctx, refresh) })
}

func (s *Sessions) link(ctx context.Context, id string, b *Browser, exchange func(context.Context) (wolt.Tokens, error)) error {
	rec, err := s.store.Get(id)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The exchange spends the link or cookie, so from here a caller who goes away stops nothing.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), linkLimit)
	defer cancel()
	// New ids at every link: the account being linked may not be the one linked before. They are kept
	// only once the link succeeds.
	ids := webIDs{newID(), newID()}
	done, err := s.begin(false)
	if err != nil {
		return err
	}
	defer done()
	var recorded *Browser
	if b != nil {
		if clean, ok := CleanBrowser(*b); ok {
			clean.RecordedAt = s.cfg.Now()
			recorded = &clean
		}
	}
	ctx = s.withIdentity(ctx, rec, cmp.Or(recorded, rec.Browser), ids)
	t, err := exchange(ctx)
	if errors.Is(err, wolt.ErrSignedOut) {
		return ErrLinkRefused
	}
	if err != nil {
		return fmt.Errorf("accounts: could not sign in at Yandex Eats: %w", err)
	}
	// The one-time link or cookie is spent, and a cookie exchange rotates the token, so the new
	// session is kept unless Yandex Eats plainly refuses it.
	unchecked := false
	if _, err := s.wolt.DeliveryInfo(ctx, t.Access); err != nil {
		if errors.Is(err, wolt.ErrUnauthorized) || errors.Is(err, wolt.ErrSignedOut) {
			return fmt.Errorf("%w: the new session did not work at Yandex Eats: %w", ErrLinkRefused, err)
		}
		s.log(id).Warn("could not check the new yandex session; keeping it", "err", Pathless(err))
		unchecked = true
	}
	now := s.cfg.Now()
	// A refresh that began with the old refresh token must not store its result over this link.
	unlock, err := s.store.LockRefresh(id)
	if err != nil {
		return err
	}
	defer unlock()
	err = s.store.Update(id, func(r *Record) error {
		r.Session = &Session{Access: t.Access, Refresh: t.Refresh, ExpiresAt: t.ExpiresAt, RefreshedAt: now}
		r.State = Linked
		r.LastUsed = now
		// It may be another Yandex account: its addresses and cards are not these, and on the site ordering is a new choice.
		r.Settings.AddressID, r.Settings.AddressName = "", ""
		r.Settings.CardID, r.Settings.CardLabel = "", ""
		r.ClientID, r.Pasted = ids.client, nil
		if recorded != nil {
			r.Browser = recorded
		}
		if !s.cfg.KeepOrdering {
			r.Settings.Ordering = false
		}
		s.mu.Lock()
		s.links[id]++
		s.mu.Unlock()
		return nil
	})
	if err != nil {
		return err
	}
	s.drop(id)
	s.mu.Lock()
	s.sessionIDs[id] = ids
	delete(s.clientIDs, id)
	s.mu.Unlock()
	s.log(id).Info("yandex account linked")
	if unchecked {
		return ErrLinkUnchecked
	}
	return nil
}

// Run keeps sessions alive until ctx ends: it sweeps at once and then every hour.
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

// Sweep saves the kept sessions, deletes accounts idle past PurgeAfter and refreshes each linked,
// active account whose session has not been refreshed for a day. Accounts idle past IdleAfter, and
// expired ones, are left alone.
func (s *Sessions) Sweep(ctx context.Context) {
	s.saveKept(ctx)
	now := s.cfg.Now()
	purge, err := s.store.PurgeDue(now, s.cfg.PurgeAfter)
	if err != nil {
		s.cfg.Log.Warn("listing accounts to purge failed", "err", Pathless(err))
	}
	gone := map[string]bool{}
	for _, id := range purge {
		deleted, err := s.store.DeleteIfUnused(id, now, s.cfg.PurgeAfter)
		if err != nil {
			gone[id] = true
			s.log(id).Warn("purging account failed", "err", Pathless(err))
			continue
		}
		if deleted {
			gone[id] = true
			s.log(id).Info("idle account deleted")
		}
	}
	idle, err := s.store.Idle(now, s.cfg.IdleAfter)
	if err != nil {
		s.cfg.Log.Warn("listing idle accounts failed", "err", Pathless(err))
		return
	}
	for _, id := range idle {
		gone[id] = true
	}
	ids, err := s.store.List()
	if err != nil {
		s.cfg.Log.Warn("listing accounts failed", "err", Pathless(err))
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if gone[id] {
			continue
		}
		rec, err := s.store.Get(id)
		if err != nil || stateError(rec) != nil || now.Sub(rec.Session.RefreshedAt) < keepAliveEvery ||
			now.Sub(rec.Session.RefreshTried) < keepAliveEvery {
			continue
		}
		if _, err := s.refreshOnce(ctx, id, "", true); err != nil {
			// Cut off by shutdown, not failed: the next start tries again.
			if ctx.Err() != nil || errors.Is(err, errClosing) {
				return
			}
			s.log(id).Warn("keep-alive refresh failed", "err", Pathless(err))
			_ = s.store.Update(id, func(r *Record) error {
				if r.State != Linked || r.Session == nil {
					return errNoChange
				}
				r.Session.RefreshTried = now
				return nil
			})
		}
	}
}
