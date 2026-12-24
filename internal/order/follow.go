package order

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// Follow starts following one attempt that is waiting for its payment, or whose outcome is unknown.
// It returns at once and reads nothing itself, so it may be called under the store's lock.
func (p *Placer) Follow(account, key string) {
	if p.follow != nil {
		p.follow(account, key)
	}
}

const (
	// minPace and maxPace bound the time between two looks at an order, so that it is never asked
	// about more often than Yandex's own page asks.
	minPace = 3 * time.Second
	maxPace = 10 * time.Second
	// errorApart is how long a refused payment has to stand before the order is given up.
	errorApart = 5 * time.Second
	// afterCancel is how long an order is read on for what a cancel did to it.
	afterCancel = time.Minute
	// pastFor is how long, past its deadline, an order is tried again at what failed, such as before a
	// network is up; the pauses double up to maxPause.
	pastFor  = 5 * time.Minute
	maxPause = time.Minute
	// lookFor is how long an order that Yandex gave no number for is looked for.
	lookFor = 10 * time.Minute
	// emptyWithin bounds the emptying of an ordered basket.
	emptyWithin = time.Minute
	// rescanEvery is how often the records are gone through for an order that nobody follows.
	rescanEvery = time.Minute
	// giveOver is the wait after which there is nothing more for this process to do.
	giveOver time.Duration = -1
)

// What the record says of an attempt, in words that can be shown to the person as they stand. These are
// kept on disk and what is done about an order turns on them, so a word of one is never changed. A cancel
// is recorded before it leaves, so that no restart sends a second one; one that was not refused stays on
// the attempt however it is left.
const (
	cancelAsked = "a cancel was sent and not answered, so the order may be cancelled and charged all the same: " +
		"look at the bank, and ask Yandex Eats' support"
	paidCancelled = "the order was cancelled and may have been charged all the same: look at the bank, and ask Yandex Eats' support"
	cancelRefused = "Yandex Eats refused to cancel the order"
	// sentNoAnswer is on an attempt whose order certainly left, with what came of it not known.
	sentNoAnswer = "the order was sent and no clear answer came back"
	// foundSent and foundUnsure are on an order taken up by its basket and total.
	foundSent   = "this order was found by its basket and total after the answer to ours was lost"
	foundUnsure = "an order with the same basket and total was found, and it cannot be told whether it was made here or " +
		"by hand, so it is not cancelled here: look in the Yandex Eats app"
	// cancelledCharged is on an order that a cancel stopped and that may be paid all the same.
	cancelledCharged = "it was cancelled and may have been charged all the same: look at the bank, and ask Yandex Eats' " +
		"support for the money back"
	notPaid      = "not paid"
	notPaidGiven = "not paid, given up"
	// shownPaid and shownDelivered are on an order that a reading of Yandex settled as placed.
	shownPaid      = "Yandex Eats shows it paid"
	shownDelivered = "Yandex Eats shows it delivered"
	// cancelledSince is on an order that was placed and that Yandex shows cancelled since.
	cancelledSince = "Yandex Eats shows it cancelled since it was placed"
	// Why an order went unpaid, in Attempt.Cause: empty on records that did not keep it.
	causeRefused    = "refused"
	causeUnapproved = "unapproved"
	causeCancelled  = "cancelled"
	// causeSignedOut is on an order left unknown because it could no longer be read as its login.
	causeSignedOut = "signed out"
)

// cancelStood is true of an attempt whose order a cancel may have reached and stopped: that it is paid
// then does not say that it goes ahead.
func cancelStood(a accounts.Attempt) bool {
	return a.Outcome == cancelAsked || a.Outcome == paidCancelled
}

// givingUp is true of a waiting attempt for whose order the cancel was sent.
func givingUp(a accounts.Attempt) bool { return cancelStood(a) || a.Outcome == cancelRefused }

// Follower reads the payment of each order that is waiting, until it is settled or left unknown. One
// process at a time follows an order, among all that share the data folder.
type Follower struct {
	p     *Placer
	store *accounts.Store
	dir   string // of the records, and of the lease files beside them
	ctx   context.Context
	stop  context.CancelFunc

	mu      sync.Mutex
	running map[string]bool // by account and attempt key
	wg      sync.WaitGroup
	// sleep waits d, and reports false if the follower is to stop instead.
	sleep  func(time.Duration) bool
	rescan time.Duration
}

// StartFollowing follows what p.Follow names from now on, and takes up what is on record already: orders
// waiting or of unknown outcome, and ordered baskets still to be emptied. Call it once, after
// accounts.Store.MarkStaleSending, with p's store and the data folder that was made with. It stops when
// p.Stop closes or Close is called. The follower works even where an error is returned, and goes
// through the records again every minute.
func StartFollowing(p *Placer, store *accounts.Store, dataDir string) (*Follower, error) {
	f := newFollower(p, store, dataDir)
	return f, f.start()
}

func newFollower(p *Placer, store *accounts.Store, dataDir string) *Follower {
	ctx, stop := context.WithCancel(context.Background())
	f := &Follower{p: p, store: store, dir: filepath.Join(dataDir, "accounts"), ctx: ctx, stop: stop, running: map[string]bool{},
		rescan: rescanEvery}
	f.sleep = func(d time.Duration) bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(d):
			return true
		}
	}
	serverStops := p.Stop
	go func() {
		select {
		case <-serverStops:
			stop()
		case <-ctx.Done():
		}
	}()
	p.follow = f.follow
	return f
}

func (f *Follower) start() error {
	err := f.takeUp(true)
	f.sweep()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ctx.Err() != nil {
		return err
	}
	f.wg.Add(1)
	// An order can be left with nobody on it: its record did not open, or its process died.
	go func() {
		defer f.wg.Done()
		tick := time.NewTicker(f.rescan)
		defer tick.Stop()
		for {
			select {
			case <-f.ctx.Done():
				return
			case <-tick.C:
				if err := f.takeUp(false); err != nil {
					slog.Warn("order: the records could not be listed", "error", accounts.Pathless(err))
				}
			}
		}
	}()
	return err
}

// sweep follows whatever has a lease file, so that one nobody needs any more is removed by who holds it.
func (f *Follower) sweep() {
	files, err := os.ReadDir(f.dir)
	if err != nil {
		return // no records yet, or a folder that takeUp reports
	}
	for _, file := range files {
		name, ok := strings.CutSuffix(file.Name(), ".follow.lock")
		if account, key, cut := strings.Cut(name, "."); ok && cut {
			f.follow(account, key)
		}
	}
}

// takeUp follows every order on record that still wants it, and with baskets every basket to be emptied.
func (f *Follower) takeUp(baskets bool) error {
	ids, err := f.store.List()
	if err != nil {
		return err
	}
	for _, id := range ids {
		rec, err := f.store.Get(id)
		if err != nil {
			continue // the next rescan tries it again
		}
		for _, a := range rec.Attempts {
			// A send that may be under way is left to its sender, so that the bank's link is read where it is.
			if a.State == accounts.AttemptWaiting || a.State == accounts.AttemptSending && !f.p.now().Before(f.sendOver(a)) || f.sought(a) || baskets && a.State == accounts.AttemptPlaced && a.BasketPending {
				f.follow(id, a.Key)
			}
		}
	}
	return nil
}

// sought is true of an attempt without a number whose order is still looked for.
func (f *Follower) sought(a accounts.Attempt) bool {
	return a.State == accounts.AttemptUnknown && a.OrderNr == "" && f.p.lookLeft(a) > 0
}

// lookLeft is how much longer the order of an attempt is looked for.
func (p *Placer) lookLeft(a accounts.Attempt) time.Duration {
	since := a.FinishedAt
	if since.IsZero() {
		since = a.StartedAt
	}
	return lookFor - p.now().Sub(since)
}

// Close stops following, and waits for what is under way until ctx ends.
func (f *Follower) Close(ctx context.Context) error {
	f.mu.Lock()
	f.stop()
	f.mu.Unlock()
	done := make(chan struct{})
	go func() {
		f.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// follow returns at once and leaves the record to another goroutine: its caller holds the store's lock.
func (f *Follower) follow(account, key string) {
	id := account + "." + key
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ctx.Err() != nil || f.running[id] {
		return
	}
	f.running[id] = true
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		defer func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			delete(f.running, id)
		}()
		f.leased(account, key, filepath.Join(f.dir, id+".follow"))
	}()
}

// leased follows the attempt while holding its lease file, which the system frees if the process dies.
func (f *Follower) leased(account, key, path string) {
	type lease struct {
		unlock func()
		err    error
	}
	for {
		got := make(chan lease, 1)
		go func() {
			unlock, err := vault.Lock(path)
			got <- lease{unlock, err}
		}()
		var l lease
		select {
		case l = <-got:
		case <-f.ctx.Done():
			// The wait for another process's lock cannot be broken off, so it is handed back when it comes.
			go func() {
				if l := <-got; l.err == nil {
					l.unlock()
				}
			}()
			return
		}
		if l.err != nil {
			logUnrecorded(account, "who follows an order", l.err)
			if !f.sleep(maxPace) {
				return
			}
			continue
		}
		defer l.unlock()
		if f.run(account, key) {
			// A settled attempt never changes again, so nobody needs its lease.
			_ = os.Remove(path + ".lock")
		}
		return
	}
}

// watch is what a follower remembers of one order between two readings.
type watch struct {
	refusedSince time.Time // of the readings saying error, one after another
	cancelSince  time.Time // when this process began to read for what the cancel did
	failedSince  time.Time // of the first try past the deadline that failed
	pause        time.Duration
	slow         time.Duration // the wait after the last reading, while they fail
}

// slower is the wait after a reading that would be usual: doubled each time readings fail, up to maxPause,
// and never less than a 429 asked for.
func (w *watch) slower(usual time.Duration, err error) time.Duration {
	if err == nil {
		w.slow = 0
		return usual
	}
	w.slow = min(2*max(w.slow, usual), maxPause)
	var passing *yandex.TransientError
	if errors.As(err, &passing) {
		return max(w.slow, passing.RetryAfter)
	}
	return w.slow
}

// again gives the wait before another try at what failed past the deadline; false once it has been
// tried for long enough.
func (w *watch) again(now time.Time) (time.Duration, bool) {
	if w.failedSince.IsZero() {
		w.failedSince = now
	}
	w.pause = min(max(2*w.pause, minPace), maxPause)
	return w.pause, now.Sub(w.failedSince) < pastFor
}

// within cuts a wait to what is left of pastFor since from, however long a 429 asked for.
func within(wait time.Duration, from, now time.Time) time.Duration {
	return min(wait, max(pastFor-now.Sub(from), minPace))
}

// run acts on the record as it stands, again and again, until there is nothing left to follow. It
// reports whether the attempt is settled or gone, for good.
func (f *Follower) run(account, key string) (settled bool) {
	var w watch
	// The bank's page goes with the following, however the order left it: somebody else may have moved it on.
	defer f.p.forgetURL(account, key)
	for f.ctx.Err() == nil {
		wait, settled := f.step(account, key, &w)
		if settled {
			return true
		}
		if wait == giveOver || wait > 0 && !f.sleep(wait) {
			break
		}
	}
	return false
}

// step acts once. It gives how long to wait before the next step, or giveOver.
func (f *Follower) step(account, key string, w *watch) (wait time.Duration, settled bool) {
	defer func() {
		if v := recover(); v != nil {
			slog.Error("order: following an order failed", "account", accounts.ShortID(account), "panic", fmt.Sprintf("%T", v))
			f.overdue(account, key)
			wait, settled = maxPace, false
		}
	}()
	rec, err := f.p.Attempts.Get(account)
	switch {
	case errors.Is(err, accounts.ErrNotFound):
		return giveOver, true
	case err != nil:
		return maxPace, false
	}
	a := accounts.FindAttempt(&rec, key)
	switch {
	case a == nil:
		return giveOver, true
	case a.State == accounts.AttemptWaiting:
		return f.read(account, *a, w), false
	case a.State == accounts.AttemptSending:
		return f.sending(account, *a), false
	case f.sought(*a):
		return f.look(account, *a, w), false
	case a.State == accounts.AttemptPlaced && a.BasketPending:
		ctx, cancel := context.WithTimeout(f.ctx, emptyWithin)
		defer cancel()
		// Left pending, it blocks the store until the next order there empties it.
		if err := f.p.EmptyOrdered(ctx, account, key); err != nil {
			slog.Warn("order: an ordered basket is not emptied", "account", accounts.ShortID(account))
			return giveOver, false
		}
		return giveOver, true
	}
	return giveOver, a.State == accounts.AttemptPlaced || a.State == accounts.AttemptFailed
}

// sendOver is when the sending of an order counts as over.
func (f *Follower) sendOver(a accounts.Attempt) time.Time {
	return a.StartedAt.Add(orDefault(f.p.SendTimeout, DefaultSendTimeout) + sendGrace)
}

// sending leaves alone an order that may still be on its way, since its sender may yet record what
// came of it, and after that takes it for one whose outcome nobody will.
func (f *Follower) sending(account string, a accounts.Attempt) time.Duration {
	left := f.sendOver(a).Sub(f.p.now())
	if left > 0 {
		return min(left, maxPace)
	}
	return f.leave(account, a, "")
}

// overdue leaves unknown an order that following keeps failing on past its deadline: waiting, it would
// block every store.
func (f *Follower) overdue(account, key string) {
	rec, err := f.p.Attempts.Get(account)
	if err != nil {
		return
	}
	a := accounts.FindAttempt(&rec, key)
	if a != nil && a.State == accounts.AttemptWaiting && f.p.now().Sub(a.Deadline) > afterCancel {
		f.leave(account, *a, "")
	}
}

// signedOut is true where Yandex can no longer be asked as the login that made the order.
func signedOut(err error) bool {
	return errors.Is(err, errOtherLogin) || errors.Is(err, accounts.ErrExpired) || errors.Is(err, accounts.ErrNotLinked) ||
		errors.Is(err, yandex.ErrSignedOut)
}

// readPayment reads the payment of a waiting attempt's order, only as the login that made it, and
// keeps the bank's page it names.
func (p *Placer) readPayment(ctx context.Context, account string, a accounts.Attempt) (pay yandex.Payment, pause time.Duration, err error) {
	var perr error
	err = p.Preparer.Accounts.WithSession(ctx, account, func(ctx context.Context, token string) error {
		rec, err := p.Attempts.Get(account)
		if err != nil {
			return err
		}
		if a.Login != "" && rec.LoginKey != a.Login {
			return errOtherLogin
		}
		pay, pause, perr = p.Preparer.Accounts.Client().PaymentStatus(ctx, token, a.OrderNr)
		return perr
	})
	if err != nil {
		return yandex.Payment{}, 0, err
	}
	if perr != nil {
		return yandex.Payment{}, 0, perr
	}
	p.SetVerifyURL(account, a.Key, pay.VerifyURL)
	if pay.State == yandex.PaymentBank {
		p.setBankAsked(account, a.Key)
	}
	return pay, pause, nil
}

// read takes one reading of a waiting order's payment and does what it calls for. It gives how long to
// wait before the record is looked at again.
func (f *Follower) read(account string, a accounts.Attempt, w *watch) time.Duration {
	p := f.p
	start := p.now()
	pay, pause, err := p.readPayment(f.ctx, account, a)
	// A call broken off by stopping says nothing of the order.
	if f.ctx.Err() != nil {
		return 0
	}
	if signedOut(err) {
		return f.leaveSignedOut(account, a)
	}
	reading := ReadingOf(pay, err)
	cancelled := err == nil && pay.State == yandex.PaymentCancelled
	wait := w.slower(min(max(pause, minPace), maxPace), err)

	if givingUp(a) {
		if w.cancelSince.IsZero() {
			w.cancelSince = start
		}
		switch {
		case cancelled && pay.MaybeCharged:
			return f.settle(account, a, accounts.AttemptFailed, cancelledCharged)
		case cancelled && a.Outcome == paidCancelled:
			return f.settle(account, a, accounts.AttemptFailed, notPaidGiven)
		case cancelled:
			return f.settle(account, a, accounts.AttemptFailed, notPaid)
		case reading == ReadingPaid && a.Outcome == cancelRefused:
			return f.settle(account, a, accounts.AttemptPlaced, "")
		case reading == ReadingPaid:
			return f.leave(account, a, "")
		// Where the readings fail, they are waited for as long as past a deadline.
		case start.Sub(w.cancelSince) >= afterCancel && (err == nil || start.Sub(w.cancelSince) >= pastFor):
			return f.leave(account, a, "")
		}
		if err != nil {
			return within(wait, w.cancelSince, start)
		}
		return wait
	}

	switch {
	case reading == ReadingPaid:
		return f.settle(account, a, accounts.AttemptPlaced, "")
	case cancelled:
		// On the attempt first: once it is settled nothing says that this server cancelled nothing.
		if _, err := p.Attempts.ChangeAttempt(account, a.Key, a.State, a.OrderNr, func(x *accounts.Attempt) { x.Cause = causeCancelled }); err != nil {
			logUnrecorded(account, "why an order was not paid", err)
			return maxPace
		}
		if pay.MaybeCharged {
			return f.settle(account, a, accounts.AttemptFailed, cancelledCharged)
		}
		return f.settle(account, a, accounts.AttemptFailed, notPaid)
	case !start.Before(a.Deadline):
		switch {
		case err != nil:
			if retry, ok := w.again(start); ok {
				return within(max(retry, wait), w.failedSince, start)
			}
		// Only an order known to be this server's and not yet cancelled is given up.
		case reading == ReadingUnpaid && a.Outcome != "" && a.Outcome != foundSent:
			return f.leave(account, a, a.Outcome)
		case reading == ReadingUnpaid:
			return f.giveUp(account, a, w, pay)
		}
		return f.leave(account, a, "")
	// An order found by its basket may be one the person is paying by hand: only its deadline ends it.
	case a.Outcome != "":
	case err != nil || pay.State != yandex.PaymentRefused:
		w.refusedSince = time.Time{}
	case w.refusedSince.IsZero():
		w.refusedSince = start
		return errorApart
	case start.Sub(w.refusedSince) >= errorApart:
		return f.giveUp(account, a, w, pay)
	}
	// A failing reading must not put off what is due at the deadline.
	if err != nil {
		wait = min(wait, max(a.Deadline.Sub(start), minPace))
	}
	return wait
}

// settle ends a waiting attempt; a write that fails is tried again after a wait.
func (f *Follower) settle(account string, a accounts.Attempt, to accounts.AttemptState, outcome string) time.Duration {
	if _, _, err := f.p.Settle(account, a, to, outcome, ""); err != nil {
		return maxPace
	}
	return 0
}

// leave makes an open attempt unknown, for the person to settle. What the record already says of it, a
// cancel above all, stays on it, whatever outcome says.
func (f *Follower) leave(account string, a accounts.Attempt, outcome string) time.Duration {
	now := f.p.now()
	if _, err := f.p.Attempts.ChangeAttempt(account, a.Key, a.State, a.OrderNr, func(x *accounts.Attempt) {
		// Words this version does not know are kept too: they may speak of a cancel.
		if x.Outcome == "" || x.Outcome == foundSent || x.Outcome == foundUnsure {
			x.Outcome = outcome
		}
		x.State, x.FinishedAt = accounts.AttemptUnknown, now
	}); err != nil {
		logUnrecorded(account, "that an order is unknown", err)
		return maxPace
	}
	f.p.forgetURL(account, a.Key)
	return 0
}

// leaveSignedOut leaves unknown an order that can no longer be read as its login, and records that.
func (f *Follower) leaveSignedOut(account string, a accounts.Attempt) time.Duration {
	if _, err := f.p.Attempts.ChangeAttempt(account, a.Key, a.State, a.OrderNr, func(x *accounts.Attempt) {
		// Why a payment failed is worth more.
		if x.Cause == "" {
			x.Cause = causeSignedOut
		}
	}); err != nil {
		logUnrecorded(account, "why an order is unknown", err)
		return maxPace
	}
	return f.leave(account, a, "")
}

// giveUp sends the one cancel of a waiting attempt's order, which pay shows unpaid, under a sign-in
// checked just before. Where it could not be sent for a passing reason it is tried again, past the
// deadline for pastFor, and the order is then left unknown.
func (f *Follower) giveUp(account string, a accounts.Attempt, w *watch, pay yandex.Payment) time.Duration {
	cause, words := causeUnapproved, ""
	if pay.State == yandex.PaymentRefused {
		cause, words = causeRefused, pay.Words
	}
	// Stopping does not break off a cancel on its way: its answer is worth having.
	ctx, done := context.WithTimeout(context.WithoutCancel(f.ctx), DefaultSendTimeout)
	defer done()
	note := func(to string) (bool, error) {
		return f.p.Attempts.ChangeAttempt(account, a.Key, a.State, a.OrderNr, func(x *accounts.Attempt) {
			x.Outcome, x.Cause, x.BankWords = to, cause, words
		})
	}
	var sent, moved bool
	var cerr error
	err := f.p.ofLogin(ctx, account, a, func(ctx context.Context, token string) error {
		if sent || f.ctx.Err() != nil {
			return nil
		}
		applied, err := note(cancelAsked)
		if err != nil || !applied {
			moved = err == nil
			return err
		}
		sent = true
		cerr = f.p.Preparer.Accounts.Client().CancelUnpaid(yandex.WithGiveUp(ctx, a.OrderNr), token, a.OrderNr)
		return cerr
	})
	switch {
	case !sent && (moved || f.ctx.Err() != nil):
		return 0
	case signedOut(err):
		return f.leaveSignedOut(account, a)
	case !sent:
		now := f.p.now()
		if now.Before(a.Deadline) {
			return maxPace
		}
		if wait, ok := w.again(now); ok {
			return wait
		}
		return f.leave(account, a, "")
	}
	var refused *yandex.StatusError
	answer := cancelAsked
	switch {
	case cerr == nil:
		answer = paidCancelled
	case errors.As(cerr, &refused) || errors.Is(cerr, yandex.ErrNotSent):
		answer = cancelRefused
	}
	// Unrecorded, the cancel counts as unanswered, under which nothing is called paid.
	if _, err := note(answer); err != nil {
		logUnrecorded(account, "the answer to a cancel", err)
	}
	return minPace
}

// look asks Yandex for the order it gave no number for, and takes it to be the attempt's only if both
// its basket and its total are. Finding none proves nothing.
func (f *Follower) look(account string, a accounts.Attempt, w *watch) time.Duration {
	p, c := f.p, f.p.Preparer.Accounts.Client()
	var found *yandex.LastOrder
	err := p.ofLogin(f.ctx, account, a, func(ctx context.Context, token string) (err error) {
		// Also one that is paid already: its payment is read next.
		found, err = c.LastOrder(ctx, token, a.Total.Currency)
		return err
	})
	if f.ctx.Err() == nil && signedOut(err) {
		// A later start looks again, if there is still time and the login is back.
		return giveOver
	}
	// A long wait must still leave a last look.
	wait := min(w.slower(maxPace, err), max(p.lookLeft(a)-minPace, maxPace))
	// A cancelled one may be an earlier order of the same basket: taking it for this one would call this one
	// not ordered.
	if err != nil || found == nil || found.Cancelled || a.BasketID == "" || found.CartID != a.BasketID || found.Total == nil || *found.Total != a.Total {
		return wait
	}
	rec, err := p.Attempts.Get(account)
	if err != nil || slices.ContainsFunc(rec.Attempts, func(x accounts.Attempt) bool { return x.OrderNr == found.Number }) {
		return maxPace
	}
	deadline := p.now().Add(payWithin)
	// Only an order that is known to have left can be the one found.
	mark := foundUnsure
	if a.Outcome == sentNoAnswer {
		mark = foundSent
	}
	if _, err := p.Attempts.ChangeAttempt(account, a.Key, a.State, "", func(x *accounts.Attempt) {
		x.State, x.OrderNr, x.Deadline, x.FinishedAt, x.Outcome = accounts.AttemptWaiting, found.Number, deadline, time.Time{}, mark
	}); err != nil {
		logUnrecorded(account, "that an order was found", err)
		return maxPace
	}
	return 0
}

// Reading is what one look at an order's payment says of the person's money.
type Reading int

const (
	// ReadingNeither says nothing either way, as a failed read does: no order is given up or
	// called paid on it.
	ReadingNeither Reading = iota
	ReadingUnpaid
	ReadingPaid
)

// ReadingOf reads what Client.PaymentStatus gave. A cancelled order is neither: it is told by its state.
func ReadingOf(pay yandex.Payment, err error) Reading {
	if err != nil {
		return ReadingNeither
	}
	switch pay.State {
	case yandex.PaymentDone:
		return ReadingPaid
	case yandex.PaymentWaiting, yandex.PaymentBank, yandex.PaymentRefused:
		return ReadingUnpaid
	}
	return ReadingNeither
}

// SetVerifyURL keeps the bank's page for the answers given while the attempt waits. It is held in
// memory only; "" leaves the one kept.
func (p *Placer) SetVerifyURL(account, key, url string) {
	if url == "" {
		return
	}
	p.links.mu.Lock()
	defer p.links.mu.Unlock()
	if p.links.urls == nil {
		p.links.urls = map[string]string{}
	}
	p.links.urls[account+" "+key] = strings.Clone(url)
}

func (p *Placer) setBankAsked(account, key string) {
	p.links.mu.Lock()
	defer p.links.mu.Unlock()
	if p.links.asked == nil {
		p.links.asked = map[string]bool{}
	}
	p.links.asked[account+" "+key] = true
}

func (p *Placer) bankAsked(account, key string) bool {
	p.links.mu.Lock()
	defer p.links.mu.Unlock()
	return p.links.asked[account+" "+key]
}

func (p *Placer) verifyURL(account, key string) string {
	p.links.mu.Lock()
	defer p.links.mu.Unlock()
	return p.links.urls[account+" "+key]
}

func (p *Placer) forgetURL(account, key string) {
	p.links.mu.Lock()
	defer p.links.mu.Unlock()
	delete(p.links.urls, account+" "+key)
	delete(p.links.asked, account+" "+key)
}

// Settle ends an open attempt as placed or failed, by compare-and-set from the state and order number
// that a has. applied is false when the record moved on meanwhile, and the attempt given is then the
// record's. A placed one's basket is to be emptied (EmptyOrdered). The store's unused codes are dropped.
func (p *Placer) Settle(account string, a accounts.Attempt, to accounts.AttemptState, outcome, evidence string) (accounts.Attempt, bool, error) {
	now := p.now()
	applied, err := p.Attempts.ChangeAttempt(account, a.Key, a.State, a.OrderNr, func(x *accounts.Attempt) {
		x.State, x.FinishedAt, x.Outcome, x.Evidence = to, now, outcome, evidence
		x.BasketPending = to == accounts.AttemptPlaced && x.BasketID != ""
	})
	if err != nil {
		logUnrecorded(account, "the end of an attempt", err)
		return accounts.Attempt{}, false, err
	}
	kept, err := p.attempt(account, a.Key)
	if applied {
		p.forgetURL(account, a.Key)
		if p.Preparer != nil {
			p.Preparer.Quotes.DropStore(account, a.Store)
		}
	}
	return kept, applied, err
}
