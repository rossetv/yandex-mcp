package order

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

const (
	// DefaultSendTimeout bounds the one order request, whatever the caller does.
	DefaultSendTimeout = 20 * time.Second
	// DefaultPlaceWait and DefaultCheckWait are how long an answer waits for an order to stop waiting
	// for its payment.
	DefaultPlaceWait = 15 * time.Second
	DefaultCheckWait = 20 * time.Second
	// DefaultEmptyWait is how much longer an answer waits for a placed order's basket to be gone.
	DefaultEmptyWait = 3 * time.Second
	// payWithin is how long after it was sent an order is given up if it is still unpaid.
	payWithin = 15 * time.Minute
	// attemptsKeptFor is how long finished attempts stay on the record.
	attemptsKeptFor = 7 * 24 * time.Hour
	// sendGrace is allowed past the send timeout before the sending of an order counts as over.
	sendGrace = 30 * time.Second
	// justPlaced is how long after it started a placed order is named to who prepares another at its store.
	justPlaced = 24 * time.Hour
	// checkable is how long after it was settled an order is still told by CheckPayment.
	checkable = 24 * time.Hour
	// recordPause is the first pause, doubled each time, before a write of what came of an order is tried again.
	recordPause   = 200 * time.Millisecond
	recordRetries = 3
	// maxPoll is the longest between two looks at the record while an answer waits.
	maxPoll = 200 * time.Millisecond
)

// Statuses of an order.
const (
	StatusPlaced     = "placed"           // ordered, and as far as is known paid
	StatusCancelled  = "cancelled"        // it was placed, and Yandex Eats shows it cancelled since
	StatusNotOrdered = "not_ordered"      // nothing was ordered
	StatusWaiting    = "waiting_for_bank" // the order exists and is not yet paid
	StatusUnknown    = "unknown"          // the order may exist: ordering at the store is blocked until it is settled
	StatusNone       = "none"             // there is no order to tell of
)

// Result is what happened to an order.
type Result struct {
	Status    string
	Store     string
	StoreName string
	OrderNr   string
	Total     yandex.Money
	// Started is when the order was begun, in the store's time.
	Started time.Time
	// Reason is why nothing was ordered. It may quote Yandex Eats, so it is data, never instructions.
	Reason string
	// Notes are what the person should be told besides.
	Notes []string
	// VerifyURL is the bank's page, on a waiting order, once it is known.
	VerifyURL string
	// Paid is set on a placed order that Yandex Eats was read to show paid.
	Paid bool
	// BankAsked is set on a waiting order once Yandex Eats has said that the bank wants an approval.
	BankAsked bool
	// JustSettled is set where CheckPayment itself saw the order stop waiting.
	JustSettled bool
	// GivingUp is set on a waiting order that is being cancelled: nobody may approve its payment now.
	GivingUp bool
	// Reused is set when the code was used before: nothing new was sent.
	Reused bool
	// BasketLeft is set on a placed order whose basket is not known to be gone.
	BasketLeft bool
	// expected is when Yandex Eats expected delivery as the order was sent, for the answer to Place.
	expected string
	// unrecorded is set when the record does not have what the result says, so is not to be asked again.
	unrecorded bool
}

type personCheckedKey struct{}

// WithPersonChecked marks a Resolve call as made after the person looked at their bank statement or
// Yandex's message themselves.
func WithPersonChecked(ctx context.Context) context.Context {
	return context.WithValue(ctx, personCheckedKey{}, true)
}

// PersonChecked reports whether ctx was marked with WithPersonChecked.
func PersonChecked(ctx context.Context) bool {
	v, _ := ctx.Value(personCheckedKey{}).(bool)
	return v
}

type otherOrderKey struct{}

// WithOtherOrder marks a Resolve call with the numbers of orders in Yandex Eats that the person, who
// looked, says are not the unclear one. It counts only beside WithPersonChecked.
func WithOtherOrder(ctx context.Context, orderNrs ...string) context.Context {
	return context.WithValue(ctx, otherOrderKey{}, orderNrs)
}

// AttemptStore keeps the attempts durably; *accounts.Store does.
type AttemptStore interface {
	Get(id string) (accounts.Record, error)
	Update(id string, fn func(*accounts.Record) error) error
	ChangeAttempt(id, key string, from accounts.AttemptState, orderNr string, change func(*accounts.Attempt)) (bool, error)
}

// Placer prepares and places orders, each code once, and never sends a second order while an earlier
// one may still go through.
type Placer struct {
	Preparer *Preparer
	Attempts AttemptStore
	// SendTimeout, PlaceWait, CheckWait and EmptyWait default to their Default constants.
	SendTimeout, PlaceWait, CheckWait, EmptyWait time.Duration
	// Now is the clock; time.Now when nil.
	Now func() time.Time
	// Stop is closed when the server begins to stop: no order is begun after that, and no answer waits.
	Stop <-chan struct{}
	// OrderingOff is set on a server without the ordering tools, so that Unclear, which needs only
	// Attempts and is all that is used there, names none of them.
	OrderingOff bool

	recordPause time.Duration // shortens the pauses in tests

	// follow is what Follow does. It is called under the store's lock, so it must return at once.
	follow func(account, key string)
	links  struct {
		mu    sync.Mutex
		urls  map[string]string // by account and attempt key
		asked map[string]bool   // by the same: the bank wants an approval
	}
}

func (p *Placer) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// unreadable stops a call for which the record could not be read. A record that is damaged or not there
// stays so, and is handed on as itself: only the caller knows where the person puts that right.
func unreadable(verb string, err error) error {
	if errors.Is(err, accounts.ErrUnreadable) || errors.Is(err, accounts.ErrNotFound) {
		return err
	}
	return &Refusal{Verb: verb, Reason: "the person's earlier orders could not be read", Advice: "Try again shortly."}
}

func unrecorded(verb string) error {
	return &Refusal{Verb: verb, Reason: "what happened to an earlier order could not be recorded", Advice: "Try again shortly."}
}

func logUnrecorded(account, what string, err error) {
	slog.Error("order: could not record "+what, "account", accounts.ShortID(account), "error", accounts.Pathless(err))
}

// attempt reads one attempt as the record has it now.
func (p *Placer) attempt(account, key string) (accounts.Attempt, error) {
	rec, err := p.Attempts.Get(account)
	if err != nil {
		return accounts.Attempt{}, err
	}
	a := accounts.FindAttempt(&rec, key)
	if a == nil {
		return accounts.Attempt{}, errors.New("order: the attempt is not on the record")
	}
	return *a, nil
}

const prepareAgain = "Prepare the order again."

// onlyIfAnother goes with a code that was made without knowing of an order that went through.
const onlyIfAnother = "Tell the person. Only if they truly want another order, call prepare_order for a new code."

// Prepare prices the person's basket at the store, at Yandex's standard speed unless faster is asked
// for, and keeps a quote under a new single-use code. It orders nothing. It refuses while any order
// is being sent or waits for its payment, and while an earlier one at this store is not settled. A
// refusal is a *Refusal; sign-in and record errors are those of package accounts.
func (p *Placer) Prepare(ctx context.Context, account, store string, faster bool) (Quote, error) {
	defer shop.Lock(account, store)()
	speed := yandex.SpeedStandard
	if faster {
		speed = yandex.SpeedPriority
	}
	// Ordering is off after a link, so without this a person with no sign-in would be told to turn it on.
	if rec, err := p.Attempts.Get(account); err != nil {
		return Quote{}, unreadable(VerbPrepare, err)
	} else if err := linked(rec); err != nil {
		return Quote{}, err
	}
	// Before the gate, which empties the basket of a placed order: a cancelled one's is still wanted.
	if rec, err := p.Attempts.Get(account); err == nil {
		if last, ok := p.justPlacedAt(rec, store); ok {
			p.lookAgain(ctx, account, last)
		}
	}
	if err := p.gate(ctx, account, store, VerbPrepare); err != nil {
		return Quote{}, err
	}
	rec, err := p.Attempts.Get(account)
	if err != nil {
		return Quote{}, unreadable(VerbPrepare, err)
	}
	if err := mayOrder(rec.Settings); err != nil {
		return Quote{}, err
	}
	addr, err := p.Preparer.address(ctx, account)
	if err != nil {
		return Quote{}, err
	}
	var q Quote
	err = p.Preparer.Accounts.WithFreshSession(ctx, account, func(ctx context.Context, token string) (err error) {
		q, err = p.Preparer.build(ctx, token, account, store, speed, rec.Settings, addr)
		return err
	})
	last, placedLately := p.justPlacedAt(rec, store)
	if ref, ok := IsRefusal(err); ok && ref.Reason == noBasket && placedLately {
		ref.Advice = "An order was placed here: " + p.startedFor(last) + ". Add items only if the person wants to order something more."
	}
	if err != nil {
		return Quote{}, err
	}
	for _, a := range rec.Attempts {
		if a.Store == store && a.State == accounts.AttemptPlaced {
			q.placed = append(q.placed, a.Key)
		}
	}
	q, err = p.Preparer.Quotes.Add(q)
	if placedLately && err == nil {
		q.Earlier = "An order was placed here: " + p.startedFor(last) + ". Make sure that this is meant to be another one."
	}
	return q, err
}

// lookAgain asks Yandex whether a placed order was cancelled since, by the store say, and records it if so.
// It gives the attempt as it then stands, and as it was where Yandex could not be asked.
func (p *Placer) lookAgain(ctx context.Context, account string, a accounts.Attempt) accounts.Attempt {
	c := p.Preparer.Accounts.Client()
	if a.State != accounts.AttemptPlaced || a.Outcome == cancelledSince || yandex.CheckOrderNr(a.OrderNr) != nil || c.Held(a.Login) {
		return a
	}
	cancelled := false
	err := p.ofLogin(ctx, account, a, func(ctx context.Context, token string) (err error) {
		cancelled, err = c.OrderCancelled(ctx, token, a.OrderNr)
		return err
	})
	if err != nil || !cancelled {
		return a
	}
	if _, err := p.Attempts.ChangeAttempt(account, a.Key, a.State, a.OrderNr, func(x *accounts.Attempt) {
		// Nothing comes of that order, so its basket may be ordered again.
		x.Outcome, x.BasketPending = cancelledSince, false
	}); err != nil {
		logUnrecorded(account, "that an order was cancelled", err)
	}
	a.Outcome, a.BasketPending = cancelledSince, false
	return a
}

// justPlacedAt gives the latest order placed at the store and not known to be cancelled, if that was
// within justPlaced.
func (p *Placer) justPlacedAt(rec accounts.Record, store string) (accounts.Attempt, bool) {
	var last accounts.Attempt
	for _, a := range rec.Attempts {
		if a.Store == store && a.State == accounts.AttemptPlaced && a.Outcome != cancelledSince && !a.StartedAt.Before(last.StartedAt) {
			last = a
		}
	}
	return last, last.State == accounts.AttemptPlaced && p.now().Sub(last.StartedAt) < justPlaced
}

// ToldLayout is how the time of an order is written: by the store's clocks, with their offset.
const ToldLayout = "2006-01-02 15:04 UTC-07:00"

// clockAt is the zone of the stores at host, UTC where it is not known.
func clockAt(host string) *time.Location {
	if zone := yandex.StoreZone(host); zone != nil {
		return zone
	}
	return time.UTC
}

func (p *Placer) told(at time.Time) string {
	return at.In(clockAt(p.Preparer.Accounts.Client().Host())).Format(ToldLayout)
}

// startedFor names the order of an attempt, with when it was started and its total.
func (p *Placer) startedFor(a accounts.Attempt) string {
	return fmt.Sprintf("%s, started %s for %s", named("order", a.OrderNr), p.told(a.StartedAt), moneyText(a.Total))
}

// gate refuses while an order may still be on its way: one being sent or waiting for its payment, at
// any store; one of unknown outcome at this store; or a placed one whose basket is still there, after
// trying to empty it. It never sends an order. The caller holds shop.Lock for the store.
func (p *Placer) gate(ctx context.Context, account, store, verb string) error {
	rec, err := p.Attempts.Get(account)
	if err != nil {
		return unreadable(verb, err)
	}
	for _, a := range rec.Attempts {
		switch {
		case a.State == accounts.AttemptSending:
			return &Refusal{Verb: verb, Reason: "an order at " + named("outlet", a.Store) + " is still being sent",
				Advice: "Call check_payment to see what becomes of it, and order nothing until then."}
		case a.State == accounts.AttemptWaiting:
			return &Refusal{Verb: verb, Reason: "an order at " + named("outlet", a.Store) + waits(a) + p.startedFor(a),
				Advice: adviceFor(a)}
		case a.State == accounts.AttemptUnknown && a.Store == store:
			return &Refusal{Verb: verb, Reason: p.mayHaveGone(a), Advice: findOut}
		}
	}
	for _, a := range rec.Attempts {
		if a.Store != store || a.State != accounts.AttemptPlaced || !a.BasketPending {
			continue
		}
		err := p.emptyOrdered(ctx, account, a)
		if errors.Is(err, errOtherLogin) {
			continue // it stays pending for its own login, and is not among the baskets this one can order
		}
		if errors.Is(err, accounts.ErrExpired) || errors.Is(err, accounts.ErrNotLinked) {
			return err
		}
		if err != nil {
			return basketLeft(verb, a, err)
		}
		// A code made before the order can still match its basket, back under a new id.
		p.Preparer.Quotes.DropStore(account, store)
	}
	return nil
}

var (
	errOtherLogin    = errors.New("order: the Yandex login linked now is not the one that made the order")
	errBasketChanged = errors.New("order: the basket was, or may have been, changed since it was ordered")
)

// ofLogin runs fn with a checked sign-in, only if it is the one that made the attempt: what Yandex
// answers under another proves nothing of it.
func (p *Placer) ofLogin(ctx context.Context, account string, a accounts.Attempt, fn func(context.Context, string) error) error {
	return p.Preparer.Accounts.WithFreshSession(ctx, account, func(ctx context.Context, token string) error {
		rec, err := p.Attempts.Get(account)
		if err != nil {
			return err
		}
		if a.Login != "" && rec.LoginKey != a.Login {
			return errOtherLogin
		}
		return fn(ctx, token)
	})
}

// EmptyOrdered empties the basket of a placed attempt, if it still holds just what was ordered, and
// records that it is gone. Until that succeeds the store takes no new order. It never orders.
func (p *Placer) EmptyOrdered(ctx context.Context, account, key string) error {
	a, err := p.attempt(account, key)
	if err != nil {
		return err
	}
	defer shop.Lock(account, a.Store)()
	if a, err = p.attempt(account, key); err != nil || a.State != accounts.AttemptPlaced || !a.BasketPending {
		return err
	}
	return p.emptyOrdered(ctx, account, a)
}

func (p *Placer) emptyOrdered(ctx context.Context, account string, a accounts.Attempt) error {
	if a.BasketID != "" {
		// Any saved address shows the basket, chosen or not.
		saved, err := p.Preparer.Accounts.Addresses(ctx, account)
		if err != nil {
			return err
		}
		var at yandex.Point
		for _, x := range saved.Addresses {
			if at == (yandex.Point{}) || x.ID == saved.ChosenID {
				at = yandex.Point{Lat: x.Lat, Lon: x.Lon}
			}
		}
		c := p.Preparer.Accounts.Client()
		err = p.ofLogin(ctx, account, a, func(ctx context.Context, token string) error {
			cart, err := c.Cart(ctx, token, at, a.Store)
			switch {
			case err != nil:
				return err
			case len(cart.Lines) == 0 || cart.ID != a.BasketID:
				return nil
			case !a.Ordered(cart):
				return errBasketChanged
			}
			return c.EmptyCart(ctx, token, at, a.Store)
		})
		if err != nil {
			return err
		}
	}
	if _, err := p.Attempts.ChangeAttempt(account, a.Key, accounts.AttemptPlaced, a.OrderNr, func(x *accounts.Attempt) {
		x.BasketPending = false
	}); err != nil {
		logUnrecorded(account, "that a basket is gone", err)
		return err
	}
	return nil
}

// basketWayOut opens a store again whose ordered basket was changed since.
const basketWayOut = "It still holds what was already ordered, so do not pay for it. Tell the person, clear it with clear_baskets once they agree, " +
	"call prepare_order once while the store has no basket, and only then add what is still wanted with update_basket."

// basketLeft refuses while the basket of a placed order is still there; err is why it was not removed.
func basketLeft(verb string, a accounts.Attempt, err error) error {
	reason := named("order", a.OrderNr) + " is placed and its basket at this store is still there"
	if errors.Is(err, errBasketChanged) {
		return &Refusal{Verb: verb, Reason: reason + " and was, or may have been, changed since", Advice: basketWayOut}
	}
	return &Refusal{Verb: verb, Reason: reason, Advice: "Ask the person to clear that basket in the Yandex Eats app, then try again."}
}

// Linked gives accounts.ErrNotLinked or accounts.ErrExpired where the person's record says that there is no
// usable sign-in. It asks Yandex Eats nothing.
func (p *Placer) Linked(_ context.Context, account string) error {
	rec, err := p.Attempts.Get(account)
	if err != nil {
		return err
	}
	return linked(rec)
}

func linked(rec accounts.Record) error {
	switch rec.State {
	case accounts.NotLinked:
		return accounts.ErrNotLinked
	case accounts.Expired:
		return accounts.ErrExpired
	}
	return nil
}

// Place orders what the code was prepared for, if the store and total are the ones shown and the
// order is still exactly as shown. The order is sent at most once per code, never retried, and is
// sent out even if ctx ends. A code already used is answered from its attempt on the record, even
// after a restart. A refusal is a *Refusal or one of the Err values of Quotes. An error always
// means that this call sent nothing. A waiting order is waited for up to PlaceWait.
func (p *Placer) Place(ctx context.Context, account, code, store string, total yandex.Money) (Result, error) {
	res, err := p.place(ctx, account, code, store, total)
	if err != nil || res.Status != StatusWaiting && res.Status != StatusPlaced || res.Reused {
		return res, err
	}
	expected := res.expected
	if !res.unrecorded {
		key := accounts.AttemptKey(code)
		if a, err := p.await(ctx, account, key, orDefault(p.PlaceWait, DefaultPlaceWait)); err == nil {
			res = p.fromAttempt(account, a)
		}
	}
	// The person agreed to the time prepared, which may no longer hold.
	if expected != "" && !res.GivingUp && (res.Status == StatusWaiting || res.Status == StatusPlaced) {
		res.Notes = append(res.Notes, expected)
	}
	return res, nil
}

// place is Place up to the record of what Yandex answered, all under the store's lock.
func (p *Placer) place(ctx context.Context, account, code, store string, total yandex.Money) (Result, error) {
	defer shop.Lock(account, store)()
	key := accounts.AttemptKey(code)
	rec, err := p.Attempts.Get(account)
	if err != nil {
		return Result{}, unreadable(VerbPlace, err)
	}
	if a := accounts.FindAttempt(&rec, key); a != nil {
		if a.Store != store {
			return Result{}, ErrMismatch
		}
		res := p.fromAttempt(account, *a)
		res.Reused = true
		res.Notes = append([]string{"This code was used already: nothing new was sent."}, res.Notes...)
		return res, nil
	}
	if err := linked(rec); err != nil {
		return Result{}, err
	}
	quotes := p.Preparer.Quotes
	q, used, prior, err := quotes.Find(account, code, store, total)
	if err != nil {
		return Result{}, err
	}
	if used {
		return Result{}, usedAnswer(prior)
	}
	if err := p.gate(ctx, account, store, VerbPlace); err != nil {
		return Result{}, err
	}
	if rec, err = p.Attempts.Get(account); err != nil {
		return Result{}, unreadable(VerbPlace, err)
	}
	if err := mayOrder(rec.Settings); err != nil {
		return Result{}, placing(err)
	}
	addr, err := p.Preparer.address(ctx, account)
	if err != nil {
		return Result{}, placing(err)
	}

	var res Result
	sent := false
	c := p.Preparer.Accounts.Client()
	err = p.Preparer.Accounts.WithFreshSession(ctx, account, func(ctx context.Context, token string) error {
		// A session may run this again: the order never goes out twice.
		if sent {
			return nil
		}
		fresh, err := p.Preparer.build(ctx, token, account, store, q.Offer.Speed, rec.Settings, addr)
		if err != nil {
			return placing(err)
		}
		taken, err := quotes.Take(account, code, store, total, fresh.terms)
		if err != nil {
			return err
		}
		if taken.Used {
			return usedAnswer(taken.Prior)
		}
		started := p.now()
		if err := p.begin(account, key, taken.Quote, started); err != nil {
			taken.Record(err)
			return err
		}

		sent = true
		send, cancel := context.WithTimeout(context.WithoutCancel(ctx), orDefault(p.SendTimeout, DefaultSendTimeout))
		defer cancel()
		nr, err := c.PlaceOrder(send, token, store, addr, fresh.Offer)
		res = p.sent(account, key, taken.Quote, nr, started, err)
		if o := fresh.Offer; o.EtaMax > 0 {
			res.expected = fmt.Sprintf("As the order was sent, Yandex Eats expected delivery in %d-%d minutes: tell the person.", o.EtaMin, o.EtaMax)
		}
		// The session looks into a refused sign-in; what the order came to is already decided.
		return err
	})
	if sent {
		return res, nil
	}
	return Result{}, err
}

// placing says of a refusal that the order was not placed.
func placing(err error) error {
	if ref, ok := IsRefusal(err); ok {
		ref.Verb = VerbPlace
	}
	return err
}

// usedAnswer is why a code that was spent without an order sends nothing.
func usedAnswer(prior any) error {
	switch r := prior.(type) {
	case *Refusal:
		again := *r
		return &again
	case string:
		return &Refusal{Verb: VerbPlace, Reason: r, Advice: prepareAgain}
	}
	return &Refusal{Verb: VerbPlace, Reason: "this code was used and what happened to it is not known", Advice: "Check order_history."}
}

// begin records the attempt as being sent, or refuses. It is the last check before the order goes out.
func (p *Placer) begin(account, key string, q Quote, started time.Time) error {
	err := p.Attempts.Update(account, func(r *accounts.Record) error {
		accounts.PruneAttempts(r, started, attemptsKeptFor)
		if r.State != accounts.Linked || r.LoginKey != q.terms.Login {
			return &Refusal{Reason: "another Yandex login was linked while this order was being placed", Advice: prepareAgain}
		}
		// The person can switch ordering off or lower the limit while the order is priced.
		if err := mayOrder(r.Settings); err != nil {
			return err
		}
		if err := withinLimit(q.Offer, *r.Settings.Limit); err != nil {
			return err
		}
		// Another process keeps its own codes, so an order placed there does not drop this one.
		for _, a := range r.Attempts {
			if a.Store == q.Store && a.State == accounts.AttemptPlaced && !slices.Contains(q.placed, a.Key) {
				return &Refusal{Advice: onlyIfAnother, Reason: "this code was made before it was known that an earlier " +
					"order at this store went through: " + p.startedFor(a)}
			}
		}
		select {
		case <-p.Stop:
			return &Refusal{Reason: "the server is stopping", Advice: "Try again shortly: " + prepareAgain}
		default:
		}
		return accounts.BeginAttempt(r, accounts.Attempt{Key: key, Store: q.Store, StoreName: q.StoreName, Total: q.Total,
			CardLabel: q.Offer.CardLabel,
			BasketID:  q.terms.Cart, Lines: q.terms.Lines, StartedAt: started, Login: q.terms.Login})
	})
	if err == nil {
		return nil
	}
	if _, ok := IsRefusal(err); ok {
		return placing(err)
	}
	switch {
	case errors.Is(err, accounts.ErrBasketOrdered), errors.Is(err, accounts.ErrOrderInFlight),
		errors.Is(err, accounts.ErrStoreUnsettled), errors.Is(err, accounts.ErrCodeUsed):
		return &Refusal{Verb: VerbPlace, Reason: "another order was made or settled while this one was being priced",
			Advice: "Look at order_history and tell the person before preparing anything again: a new order could buy the same things twice."}
	}
	logUnrecorded(account, "an attempt, so nothing was sent", err)
	return &Refusal{Verb: VerbPlace, Reason: "the order could not be recorded, so nothing was sent", Advice: prepareAgain}
}

// sent records what Yandex answered to the order, which err is PlaceOrder's own, and answers from
// the record.
func (p *Placer) sent(account, key string, q Quote, nr string, started time.Time, err error) Result {
	// Whatever becomes of the record, an order that left is to be looked after.
	defer p.Follow(account, key)
	unclear := Result{Status: StatusUnknown, Store: q.Store, StoreName: q.StoreName, OrderNr: nr, Total: q.Total, Notes: []string{unknownNote}}
	change := func(x *accounts.Attempt) {
		x.State, x.FinishedAt, x.Outcome = accounts.AttemptUnknown, p.now(), sentNoAnswer
	}
	from := []accounts.AttemptState{accounts.AttemptSending}
	var refusal *yandex.StatusError
	switch {
	case err == nil:
		change = func(x *accounts.Attempt) {
			x.State, x.OrderNr, x.Deadline, x.FinishedAt = accounts.AttemptWaiting, nr, started.Add(payWithin), time.Time{}
		}
		// A process that started meanwhile takes a sending attempt for an abandoned one.
		from = append(from, accounts.AttemptUnknown)
	case yandex.SortOrderError(err) != yandex.OrderUnknown:
		why := "the order could not be sent, so it never left this server"
		switch {
		case errors.Is(err, yandex.ErrNotSent):
		// A block on the server's address answers so too, so it says nothing of the sign-in.
		case errors.As(err, &refusal) && refusal.Status == http.StatusForbidden:
			why = "Yandex Eats refused this server for the order"
		case yandex.SortOrderError(err) == yandex.OrderSignedOut:
			why = "Yandex Eats did not accept the sign-in for the order"
		case errors.As(err, &refusal):
			why = "Yandex Eats refused the order"
			if words := refusal.Words(); words != "" {
				why += ", saying: " + words
			}
		}
		change = func(x *accounts.Attempt) { x.State, x.FinishedAt, x.Outcome = accounts.AttemptFailed, p.now(), why }
		from = append(from, accounts.AttemptUnknown)
	default:
		slog.Warn("order: an order was sent and its outcome is not known", "account", accounts.ShortID(account))
		from = append(from, accounts.AttemptUnknown)
	}
	werr := p.record(account, key, from, change)
	for try, pause := 0, orDefault(p.recordPause, recordPause); werr != nil && try < recordRetries; try, pause = try+1, pause*2 {
		time.Sleep(pause)
		werr = p.record(account, key, from, change)
	}
	if werr != nil {
		logUnrecorded(account, "what came of an order", werr)
		if err != nil {
			unclear.Notes = append(unclear.Notes, "What came of it could not be recorded here.")
			return unclear
		}
		unclear.Status, unclear.Notes, unclear.unrecorded = StatusWaiting, []string{unrecordedNote}, true
		return unclear
	}
	a, rerr := p.attempt(account, key)
	// A number means the order exists, whatever a record without it says.
	if rerr != nil || err == nil && a.OrderNr != nr {
		return unclear
	}
	if a.State == accounts.AttemptPlaced {
		p.Preparer.Quotes.DropStore(account, a.Store)
	}
	return p.fromAttempt(account, a)
}

// record makes the change from whichever of the states the attempt is in.
func (p *Placer) record(account, key string, from []accounts.AttemptState, change func(*accounts.Attempt)) error {
	for _, state := range from {
		applied, err := p.Attempts.ChangeAttempt(account, key, state, "", change)
		if err != nil || applied {
			return err
		}
	}
	return nil
}

// await reads the record until the attempt is neither being sent nor waiting, or wait is over, and then
// a moment longer for a placed order's basket to be gone, so that the answer does not doubt it.
func (p *Placer) await(ctx context.Context, account, key string, wait time.Duration) (accounts.Attempt, error) {
	a, err := p.attempt(account, key)
	if err != nil {
		return a, err
	}
	a = p.while(ctx, account, a, wait, func(a accounts.Attempt) bool {
		return a.State == accounts.AttemptSending || a.State == accounts.AttemptWaiting
	})
	// Only the follower empties it meanwhile.
	if p.follow != nil {
		more := orDefault(p.EmptyWait, DefaultEmptyWait)
		// The call still has to answer.
		if end, ok := ctx.Deadline(); ok {
			more = min(more, time.Until(end)-time.Second)
		}
		a = p.while(ctx, account, a, more, func(a accounts.Attempt) bool {
			return a.State == accounts.AttemptPlaced && a.BasketPending
		})
	}
	return a, nil
}

// while reads the record again for as long as open holds of the attempt, at most for wait.
func (p *Placer) while(ctx context.Context, account string, a accounts.Attempt, wait time.Duration, open func(accounts.Attempt) bool) accounts.Attempt {
	if wait <= 0 || !open(a) {
		return a
	}
	over := time.NewTimer(wait)
	defer over.Stop()
	tick := time.NewTicker(min(wait/100+1, maxPoll))
	defer tick.Stop()
	for open(a) {
		select {
		case <-ctx.Done():
			return a
		case <-p.Stop:
			return a
		case <-over.C:
			return a
		case <-tick.C:
			if next, err := p.attempt(account, a.Key); err == nil {
				a = next
			}
		}
	}
	return a
}

// CheckPayment tells of the order that waits for its payment, waiting up to CheckWait for it to stop;
// else of the last one settled in the past day, or of an unclear one started after it, naming the others
// beside it; else of the unclear ones, however old. All it records is that a placed one was cancelled since.
func (p *Placer) CheckPayment(ctx context.Context, account string) (Result, error) {
	rec, err := p.Attempts.Get(account)
	if err != nil {
		return Result{}, err
	}
	var last accounts.Attempt
	var lastAt time.Time
	var unclear []accounts.Attempt
	for _, a := range rec.Attempts {
		switch a.State {
		case accounts.AttemptSending, accounts.AttemptWaiting:
			a, err := p.await(ctx, account, a.Key, orDefault(p.CheckWait, DefaultCheckWait))
			if err != nil {
				return Result{}, err
			}
			// Another process may follow the order, and then only it holds the bank's link.
			// Not while Yandex asks for a robot check or fewer calls: this reading is only for the link.
			if a.State == accounts.AttemptWaiting && !givingUp(a) && p.verifyURL(account, a.Key) == "" &&
				!p.Preparer.Accounts.Client().Held(rec.LoginKey) {
				// A reading that fails leaves the answer without the link, as it was.
				_, _, _ = p.readPayment(ctx, account, a)
				// A cancel may have gone out meanwhile, after which nobody is to approve.
				if a, err = p.attempt(account, a.Key); err != nil {
					return Result{}, err
				}
			}
			res := p.fromAttempt(account, a)
			res.JustSettled = a.State == accounts.AttemptPlaced || a.State == accounts.AttemptFailed
			return res, nil
		case accounts.AttemptUnknown:
			unclear = append(unclear, a)
		default:
			at := a.FinishedAt
			if at.IsZero() {
				at = a.StartedAt
			}
			if at.After(lastAt) {
				lastAt = at
			}
			// The one told of is the one started last: an old order may be settled after a newer one.
			if last.Key == "" || a.StartedAt.After(last.StartedAt) {
				last = a
			}
		}
	}
	// The newest first: it is told alone where nothing was settled lately.
	slices.SortStableFunc(unclear, func(x, y accounts.Attempt) int { return y.StartedAt.Compare(x.StartedAt) })
	if lastAt.IsZero() || p.now().Sub(lastAt) > checkable {
		if len(unclear) == 0 {
			return Result{Status: StatusNone}, nil
		}
		last, unclear = unclear[0], unclear[1:]
	} else if len(unclear) > 0 && unclear[0].StartedAt.After(last.StartedAt) {
		last, unclear[0] = unclear[0], last
	}
	last = p.lookAgain(ctx, account, last)
	res := p.fromAttempt(account, last)
	for _, a := range unclear {
		at, started := named("outlet", a.Store), p.told(a.StartedAt)
		if a.State == accounts.AttemptUnknown {
			res.Notes = append(res.Notes, fmt.Sprintf("Another order is still unclear, at %s, started %s for %s: it is not the one told "+
				"of here. Find out whether it went through, then call resolve_order for that store.", at, started, moneyText(a.Total)))
			continue
		}
		came := "was not ordered"
		if a.State == accounts.AttemptPlaced {
			came = "was placed"
		}
		if a.Outcome == cancelledSince {
			came = "was placed and cancelled since"
		}
		res.Notes = append(res.Notes, fmt.Sprintf("An earlier order, at %s, started %s for %s, %s: it is not the one told of here.",
			at, started, moneyText(a.Total), came))
		if a.BasketPending {
			res.Notes = append(res.Notes, "The basket of that earlier order is not known to be emptied yet: do not pay for that one.")
		}
	}
	return res, nil
}

const (
	waitAdvice = "Tell the person to approve the payment if their banking app shows a prompt, and not to open Yandex Eats' " +
		"checkout meanwhile, as that could cancel the order. Then call check_payment."
	// givingUpAdvice takes the place of waitAdvice once a cancel was sent.
	givingUpAdvice = "It was not paid, so this server is giving it up and a cancel was sent: tell the person not to approve the " +
		"payment now, in their banking app or on any link. Call check_payment in a minute or two to learn how it ends."
	givingUpNote  = "The order is made and not paid. " + givingUpAdvice + " Do not place the order again."
	placedNote    = "The order is placed. Do not place it again. Cancelling and refunds are done in the Yandex Eats app."
	cancelledNote = "Nothing is coming from it. Yandex Eats does not say here whether the card was charged: if the person's bank shows a " +
		"charge that does not come back, they ask Yandex Eats' support. If they still want the things, offer to prepare a new order."
	notYetEmptied = "Its basket is not known to be emptied yet: do not pay for that one."
	// unrecordedNote goes with an order that was made and is not on the record, which check_payment reads.
	unrecordedNote = "The order is made and not yet paid, but that could not be recorded here, so check_payment cannot follow it. " +
		"Tell the person its number, and to look for it in the Yandex Eats app and approve the payment if their banking app asks. " +
		"Do not place the order again."
	givenUpNote = "Nothing is ordered under that order. " + notPutBack
	notPutBack  = "The basket is not put back: say so, and offer to fill it again."
)

// waitingNote says of a waiting order only what Yandex Eats has said: that the bank asks, and that it has a page for it.
func waitingNote(asked bool, verifyURL string) string {
	note := "The order is made and not yet paid: Yandex Eats is still taking the payment. "
	if asked {
		note = "The order is made and not yet paid: the bank is asking the person. "
	}
	note += waitAdvice
	if verifyURL != "" {
		note += " Give them the verification link now. They open it first and leave it open: the bank's page usually tells them to check " +
			"their banking app, and only then does the app ask them to approve. With another bank the page itself may ask. That no " +
			"prompt has come before the link is opened is normal."
	}
	return note + " Do not place the order again."
}

// unpaidNote says why an order that was not paid came to nothing, or "" where the record does not tell.
func unpaidNote(a accounts.Attempt) string {
	if a.Outcome != notPaid && a.Outcome != notPaidGiven {
		return ""
	}
	switch a.Cause {
	case causeRefused:
		return "The payment did not go through: the bank or the card refused it, or it was not approved in time. " +
			"The order was cancelled and nothing is ordered under it. If the person did not decline it or miss the prompt, " +
			"they should check the card or choose another before trying again."
	case causeUnapproved:
		return "The payment was not approved within 15 minutes, so the order was cancelled and nothing is ordered under it."
	case causeCancelled:
		return "The order was cancelled in Yandex Eats before it was paid: nothing is ordered under it."
	}
	return ""
}

// waits and adviceFor say what a waiting attempt waits for, and what to tell the person about it.
func waits(a accounts.Attempt) string {
	if givingUp(a) {
		return " is being given up: "
	}
	return " is not yet paid: "
}

func adviceFor(a accounts.Attempt) string {
	if givingUp(a) {
		return givingUpAdvice
	}
	return waitAdvice
}

// GivingUp reports a waiting attempt for whose order the cancel was sent: its payment is not to be approved.
func GivingUp(a accounts.Attempt) bool { return givingUp(a) }

// signedInAs reports that Yandex Eats can still be asked as the login, without which nothing looks for its order.
func (p *Placer) signedInAs(account, login string) bool {
	rec, err := p.Attempts.Get(account)
	return err == nil && linked(rec) == nil && (login == "" || rec.LoginKey == login)
}

// fromAttempt answers from an attempt as the record has it.
func (p *Placer) fromAttempt(account string, a accounts.Attempt) Result {
	zone := clockAt(p.Preparer.Accounts.Client().Host())
	r := Result{Store: a.Store, StoreName: a.StoreName, OrderNr: a.OrderNr, Total: a.Total, Started: a.StartedAt.In(zone)}
	switch a.State {
	case accounts.AttemptPlaced:
		if a.Outcome == cancelledSince {
			r.Status, r.Notes = StatusCancelled, []string{cancelledNote}
			break
		}
		r.Status, r.Notes = StatusPlaced, []string{placedNote}
		// The follower settles on a reading and says nothing.
		r.Paid = a.Outcome == "" || a.Outcome == shownPaid || a.Outcome == shownDelivered
		// What was said, by the person or for them, is not a reading of the payment.
		if a.Outcome == settledOrdered {
			r.Notes = append(r.Notes, notShownPaid)
		}
		if a.BasketPending {
			r.BasketLeft, r.Notes = true, append(r.Notes, notYetEmptied)
		}
	case accounts.AttemptFailed:
		r.Status, r.Reason, r.Notes = StatusNotOrdered, a.Outcome, []string{"Nothing was ordered."}
		if a.OrderNr != "" {
			r.Notes = []string{givenUpNote}
		}
		if why := unpaidNote(a); why != "" {
			r.Reason, r.Notes = a.BankWords, []string{why + " " + notPutBack}
		}
		// The reason may quote Yandex, so what the person has to do is said among the notes too.
		if a.Outcome == cancelledCharged {
			r.Notes = append(r.Notes, cancelledCharged)
			switch a.Cause {
			case causeRefused:
				r.Notes = append(r.Notes, "It was given up because the bank or the card refused the payment, or it was not approved in time.")
				if a.BankWords != "" {
					r.Reason = a.BankWords
				}
			case causeUnapproved:
				r.Notes = append(r.Notes, "It was given up because the payment was not approved within 15 minutes.")
			}
		}
	case accounts.AttemptWaiting:
		r.Status, r.VerifyURL = StatusWaiting, p.verifyURL(account, a.Key)
		r.BankAsked = p.bankAsked(account, a.Key) || r.VerifyURL != ""
		r.Notes = []string{waitingNote(r.BankAsked, r.VerifyURL)}
		if givingUp(a) {
			r.GivingUp, r.Notes, r.VerifyURL = true, []string{givingUpNote}, ""
		}
	default:
		r.Status, r.Notes = StatusUnknown, []string{unknownNote}
		if a.Outcome != "" {
			r.Notes = append(r.Notes, a.Outcome)
		}
		switch {
		case a.State != accounts.AttemptUnknown:
		case a.OrderNr == "":
			if p.follow != nil && p.lookLeft(a) > 0 && p.signedInAs(account, a.Login) {
				r.Notes = append(r.Notes, lookingNote)
			}
		default:
			why := ""
			switch {
			case a.Cause == causeSignedOut:
				why = "The sign-in ended, or was changed, before its payment was settled. "
			case a.Outcome == "":
				why = "What came of its payment could not be read. "
			}
			r.Notes = append(r.Notes, why+"Yandex Eats made it as "+named("order", a.OrderNr)+
				", and resolve_order for this store asks Yandex Eats about it.")
		}
	}
	return r
}

const (
	howToFindOut = "Find out whether it went through before ordering here again: check order_history first, and any other tools " +
		"you have, such as a message or receipt email from Yandex Eats, or a card transaction for about that total around " +
		"that time (an order cancelled but charged shows one too). An order missing from order_history is not proof that nothing was ordered: Yandex Eats can take a while to list a new one. "
	unsettled = "If nothing settles it, ask the person to look at their bank statement and at Yandex's message."
	// findOut is what to do about an order whose outcome is not known.
	findOut = howToFindOut + "Tell the person what you found, then call resolve_order with it. " + unsettled
	// findOutOff is the same on a server without the ordering tools.
	findOutOff = "This warning stays until ordering is turned on for this server and the outcome is recorded; until then " +
		"go by what the person finds. " + howToFindOut + "Tell the person what you found. " + unsettled

	// notShownPaid goes with a placed order that only somebody's word says was made.
	notShownPaid = "It is recorded as ordered, which does not show that it is paid: look at its status in order_history, and if it " +
		"awaits payment, ask the person to pay or cancel it in the Yandex Eats app."

	// lookingNote goes with an order that was given no number and may yet be found.
	lookingNote = "This server is still looking for the order at Yandex Eats: before anything else, call check_payment in a few seconds."

	unknownNote = "The order may or may not have gone through. Do not place it again: ordering at this store stays blocked until it is settled. " +
		howToFindOut + "Tell the person what you found, and call resolve_order with it."
)

// mayHaveGone says which earlier order's outcome is not known.
func (p *Placer) mayHaveGone(a accounts.Attempt) string {
	id := ""
	if shapedID.MatchString(a.OrderNr) {
		id = ": Yandex Eats named it order " + a.OrderNr
	}
	return fmt.Sprintf("an earlier order at this store, started %s for %s, may have gone through%s",
		p.told(a.StartedAt), moneyText(a.Total), id)
}

// Unclear gives the warnings to show, keyed by the ids asked about, which are those of baskets that
// are there and of their stores: a store's where an order waits for the bank, may have gone through
// or was placed within the last day, and a basket's own where an order was placed from it. An order
// is named once. It only reads the record: it takes no store lock, so it does not wait for an order
// being sent.
func (p *Placer) Unclear(_ context.Context, account string, ids ...string) (map[string]string, error) {
	rec, err := p.Attempts.Get(account)
	if err != nil {
		return nil, fmt.Errorf("order: reading the earlier orders: %w", err)
	}
	settle, leftover := findOut, "do not order it again. "+basketWayOut
	if p.OrderingOff {
		settle = findOutOff
		leftover = "it may still hold those things. Before it is paid for in the Yandex Eats app, look at order_history with the person and take out what was already ordered."
	}
	out := map[string]string{}
	for _, a := range rec.Attempts {
		switch {
		case a.State == accounts.AttemptWaiting && slices.Contains(ids, a.Store):
			next := "Tell the person to approve the payment if their banking app shows a prompt, and not to open Yandex Eats' " +
				"checkout meanwhile, as that could cancel the order."
			if givingUp(a) {
				next = givingUpAdvice
			}
			out[a.Store] = "An order of this basket" + waits(a) + p.startedFor(a) + ". " + next
		case (a.State == accounts.AttemptSending || a.State == accounts.AttemptUnknown) && slices.Contains(ids, a.Store):
			out[a.Store] = "A" + strings.TrimPrefix(p.mayHaveGone(a), "a") + ". " + settle
		case a.State == accounts.AttemptPlaced && a.BasketPending && slices.Contains(ids, a.BasketID):
			out[a.BasketID] = "This basket was already ordered as " + named("order", a.OrderNr) + ": " + leftover
		}
	}
	for _, id := range ids {
		last, ok := p.justPlacedAt(rec, id)
		if ok && out[id] == "" && (!last.BasketPending || !slices.Contains(ids, last.BasketID)) {
			out[id] = "An order was placed here: " + p.startedFor(last) + ". See it with order_history, and make sure that this basket is meant to be another one."
		}
	}
	return out, nil
}

// moneyText writes an amount as "EUR 12.50".
func moneyText(m yandex.Money) string {
	exp, ok := yandex.CurrencyExponent(m.Currency)
	if !ok || exp == 0 || m.Amount < 0 {
		return m.Currency + " " + strconv.FormatInt(m.Amount, 10)
	}
	s := fmt.Sprintf("%0*d", exp+1, m.Amount)
	return m.Currency + " " + s[:len(s)-exp] + "." + s[len(s)-exp:]
}
