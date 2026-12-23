//go:build unported

package order

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

const (
	// DefaultSendTimeout bounds the order request and the work around it, whatever the caller does.
	DefaultSendTimeout = 60 * time.Second
	// attemptsKeptFor is how long finished attempts stay on the record.
	attemptsKeptFor = 7 * 24 * time.Hour
	// clockSkew allows for this server's clock running ahead of Yandex Eats' when the history is read for
	// an order made after an attempt started.
	clockSkew = 10 * time.Minute
	// ownClockSkew is the same allowance when an order Yandex Eats named is dated against the attempt: the
	// attempt's own order is sent after its start is recorded, and a wide margin would take an
	// earlier order for it.
	ownClockSkew = time.Minute
	// sendGrace is allowed past the send timeout before the sending of an order counts as over.
	sendGrace = 30 * time.Second
	// maxEvidence caps, in characters, what is kept of the evidence an outcome was settled on.
	maxEvidence = 200
	// notOrderedAfter is how long after an attempt started that it may be recorded as not ordered:
	// Yandex Eats can take a while to list a new order, so an earlier look at the history proves nothing.
	notOrderedAfter = 10 * time.Minute
	// historyChecked is how many of the latest orders are read for one made after an attempt started.
	historyChecked = 50
	// proofLookups is how many orders are looked up for a date that shows how old those below them in
	// the history are: the oldest of a cut-off one, and those above one that cannot be dated itself.
	proofLookups = 5
	// justPlaced is how long after it started a placed order is named to who prepares another at its store.
	justPlaced = 24 * time.Hour
)

// Placement statuses.
const (
	StatusPlaced   = "placed"    // Yandex Eats confirmed the order
	StatusNeedsApp = "needs_app" // nothing was ordered, or not by this server: finish it in the Yandex Eats app
	StatusUnknown  = "unknown"   // the order may exist: ordering at the store is blocked until it is settled
)

// liveStatuses are the codes of an order's details that mean the order exists and goes ahead.
var liveStatuses = map[string]bool{
	"received": true, "acknowledged": true, "production": true, "ready": true,
	"delivering": true, "picked_up": true, "on_the_way": true, "delivered": true,
}

// Result is what happened to an order. It is kept so the same code later gets the same answer.
type Result struct {
	Status string
	// OrderID is empty unless it is shaped like a Yandex Eats id.
	OrderID string
	Charged wolt.Money
	// Agreed is the total the person agreed to, set instead of Charged when what Yandex Eats charged is not known.
	Agreed wolt.Money
	ETA    string
	// Tracking is the Yandex Eats page that follows the order.
	Tracking string
	// Reason is in Yandex Eats' words when Yandex Eats gave any.
	Reason string
	// Notes are what the person should be told besides.
	Notes []string
	// Reused is set when the code was used before: this is the first answer again, and nothing new was sent.
	Reused bool
	// BasketLeft is set on a placed order whose basket could not be removed.
	BasketLeft bool
	// Earlier says that this call settled an earlier order at the store as placed or, when nothing was
	// ordered, names one placed there within the last day; it is not recorded.
	Earlier string
}

type personCheckedKey struct{}

// WithPersonChecked marks a Resolve call as made after the person looked in the Yandex Eats app themselves.
func WithPersonChecked(ctx context.Context) context.Context {
	return context.WithValue(ctx, personCheckedKey{}, true)
}

// PersonChecked reports whether ctx was marked with WithPersonChecked.
func PersonChecked(ctx context.Context) bool {
	v, _ := ctx.Value(personCheckedKey{}).(bool)
	return v
}

// Purchaser is what Placer needs of Yandex Eats; *wolt.Client gives all of it.
type Purchaser interface {
	Purchase(ctx context.Context, tok string, r wolt.PurchaseRequest) wolt.Outcome
	OrderByID(ctx context.Context, tok, id string) (*wolt.Tracking, error)
	HistoryPage(ctx context.Context, tok string, limit int) ([]wolt.Order, bool, error)
	FailedOrders(ctx context.Context, tok string, since time.Time, limit int) ([]wolt.FailedOrder, error)
	DeleteBaskets(ctx context.Context, tok string, ids []string) error
}

// AttemptStore keeps the attempts durably; *accounts.Store does.
type AttemptStore interface {
	Get(id string) (accounts.Record, error)
	Update(id string, fn func(*accounts.Record) error) error
}

// Placer prepares and places orders, each code once, and never sends a second order at a store
// while an earlier one there may have gone through.
type Placer struct {
	Preparer *Preparer
	Wolt     Purchaser
	Attempts AttemptStore
	// Lang is the language of the tracking link; "en" when empty.
	Lang string
	// SendTimeout defaults to DefaultSendTimeout.
	SendTimeout time.Duration
	// Now is the clock; time.Now when nil.
	Now func() time.Time
	// Stop is closed when the server begins to stop: no order is begun after that, and one begun that
	// has not left for Yandex Eats is not sent.
	Stop <-chan struct{}
	// OrderingOff is set on a server without the ordering tools, so that Unclear, which needs only
	// Attempts and is all that is used there, names none of them.
	OrderingOff bool
}

func (p *Placer) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Placer) sendTimeout() time.Duration {
	if p.SendTimeout > 0 {
		return p.SendTimeout
	}
	return DefaultSendTimeout
}

func refusePlace(advice, format string, a ...any) error {
	return &Refusal{Reason: fmt.Sprintf(format, a...), Verb: VerbPlace, Advice: advice}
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

const prepareAgain = "Prepare the order again."

// onlyIfAnother goes with a code that was made without knowing of an order that went through.
const onlyIfAnother = "Tell the person. Only if they truly want another order, call prepare_order for a new code."

// basketOrdered refuses an order from a basket that an order was already placed from.
func basketOrdered(verb string) *Refusal {
	return &Refusal{Verb: verb, final: true, Reason: "an order was already placed from this basket",
		Advice: "That order is placed; clear that basket in the Yandex Eats app."}
}

// preview is the quote as the basket stands now, refused when an order was placed from that basket.
func (p *Placer) preview(ctx context.Context, account string, v shop.Venue, verb string) (Quote, error) {
	q, err := p.Preparer.Preview(ctx, account, v, p.lang())
	if err != nil {
		return Quote{}, err
	}
	rec, err := p.Attempts.Get(account)
	if err != nil {
		return Quote{}, unreadable(verb, err)
	}
	if accounts.BasketOrdered(&rec, q.Bill.Basket.ID) {
		return Quote{}, basketOrdered(verb)
	}
	return q, nil
}

const (
	// findOut is what to do about an order whose outcome is not known.
	findOut = howToFindOut + "Tell the person what you found, then call resolve_order with it. " + unsettled
	// findOutOff is the same on a server without the ordering tools.
	findOutOff = "This warning stays until ordering is turned on for this server and the outcome is recorded; once the person has looked " +
		"in the Yandex Eats app, go by what they found there. " + howToFindOut + "Tell the person what you found. " + unsettled

	// LowerTotal goes wherever an order is to be recognised by its total.
	LowerTotal = "If items were sold by weight, the total found can be lower than the one agreed, which included what Yandex Eats held for them. "
	// FinalCharge goes with what a placed order was charged.
	FinalCharge = "If items are sold by weight, this total includes what Yandex Eats holds in case they weigh more, and the final charge follows the weight " +
		"delivered. Substitutions can change it too. "

	howToFindOut = "Find out whether it went through before ordering here again: check order_history first, and any other tools " +
		"you have, such as an order confirmation or receipt email from Yandex Eats, or a card transaction for about that total around " +
		"that time. " + LowerTotal + "An order missing from order_history is not proof that nothing was ordered: Yandex Eats can take a while to list a new one. "
	unsettled = "If nothing settles it, ask the person to look in the Yandex Eats app."
	// whoseHistory goes with an attempt that knows its login, where Yandex Eats is not asked which one is linked.
	whoseHistory = " order_history shows only the orders of the Yandex login linked now: if the person has linked another one since, " +
		"the one that made that order has to be linked for it."
)

// Prepare prices the person's basket at the store and, when the order can be placed safely, keeps
// a quote under a new single-use code. It refuses while an earlier order at the store is not
// settled. A refusal is a *Refusal, except that a record that is damaged or not there is given as its
// accounts error, here and in Place and Resolve. When the call first recorded an earlier order there as placed, or
// a placed one's basket as gone, the quote's Earlier says so, and a failure is a *SettledError. Both
// also name an order placed there within the last day.
func (p *Placer) Prepare(ctx context.Context, account string, v shop.Venue) (q Quote, err error) {
	defer shop.Lock(account, v.ID)()
	settled, err := p.gate(ctx, account, v.ID, VerbPrepare)
	defer func() {
		switch {
		case err != nil:
			err = p.withPlaced(account, v.ID, settled, err)
		case settled != nil:
			q.Earlier = earlierPlaced(*settled)
		}
	}()
	if err != nil {
		return Quote{}, err
	}
	rec, err := p.Attempts.Get(account)
	if err != nil {
		return Quote{}, unreadable(VerbPrepare, err)
	}
	q, err = p.preview(ctx, account, v, VerbPrepare)
	if err != nil {
		return Quote{}, err
	}
	for _, a := range rec.Attempts {
		if a.Store == v.ID && a.State == accounts.AttemptPlaced {
			q.placed = append(q.placed, a.Key)
		}
	}
	q, err = p.Preparer.Quotes.Add(q)
	if last, ok := p.justPlacedAt(rec, v.ID); ok && err == nil {
		q.Earlier = placedHere(last) + "make sure that this is meant to be another one."
	}
	return q, err
}

// justPlacedAt gives the latest order placed at the store, if that was within justPlaced.
func (p *Placer) justPlacedAt(rec accounts.Record, storeID string) (accounts.Attempt, bool) {
	var last accounts.Attempt
	for _, a := range rec.Attempts {
		if a.Store == storeID && a.State == accounts.AttemptPlaced && !a.StartedAt.Before(last.StartedAt) {
			last = a
		}
	}
	return last, last.State == accounts.AttemptPlaced && p.now().Sub(last.StartedAt) < justPlaced
}

// placedHere names an order placed at the store, up to what to do about it.
func placedHere(a accounts.Attempt) string {
	return "An order was placed here: " + startedFor(a) + ". See it with order_history, and "
}

// notAgain ends placedHere where nothing was ordered: the basket may hold what was just bought.
const notAgain = "do not order the same things again, here or in the Yandex Eats app, unless the person wants a second order."

// lastPlaced is justPlacedAt on the record as it is now.
func (p *Placer) lastPlaced(account, storeID string) (accounts.Attempt, bool) {
	rec, err := p.Attempts.Get(account)
	if err != nil {
		return accounts.Attempt{}, false
	}
	return p.justPlacedAt(rec, storeID)
}

// withPlaced adds to the failure of a call the order that stands at the store: the one the call settled,
// else one placed there within the last day. A refusal then no longer sends the person to the app to pay.
func (p *Placer) withPlaced(account, storeID string, settled *settledAttempt, err error) error {
	last, ok := p.lastPlaced(account, storeID)
	if !ok && settled == nil {
		return err
	}
	if ref, ok := IsRefusal(err); ok {
		told := *ref // the first may be kept with its code
		told.OrApp = false
		switch {
		case told.Reason == noBasket:
			told.Advice = "Add items with update_basket only if the person wants to order something more."
		case told.Advice == "":
			told.Advice = "This call ordered nothing."
		}
		err = &told
	}
	if settled != nil {
		return &SettledError{Note: earlierPlaced(*settled), Err: err}
	}
	// Some refusals are about that order and name it themselves.
	id := checked(last.OrderID)
	if strings.Contains(err.Error(), startedFor(last)) || (id != "" && strings.Contains(err.Error(), id)) {
		return err
	}
	return &SettledError{Note: placedHere(last) + notAgain, Err: err}
}

// startedFor names the order of an attempt, with when it was started and its total.
func startedFor(a accounts.Attempt) string {
	return fmt.Sprintf("%s, started %s for %s", named("order", checked(a.OrderID)), a.StartedAt.UTC().Format("2006-01-02 15:04 UTC"), moneyText(a.Total))
}

// Unclear gives the warnings to show, keyed by the ids asked about, which are those of baskets that
// are there and of their stores: a store's where an order may have gone through or was placed within
// the last day, and a basket's own where an order was placed from it. An order is named once. It only
// reads the record: it takes no store lock, so it does not wait for an order being sent.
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
		if (a.State == accounts.AttemptSending || a.State == accounts.AttemptUnknown) && slices.Contains(ids, a.Store) {
			out[a.Store] = "A" + strings.TrimPrefix(mayHaveGone(a), "a") + ". " + settle
			if a.Login != "" {
				out[a.Store] += whoseHistory
			}
		}
		if a.State == accounts.AttemptPlaced && a.BasketPending && slices.Contains(ids, a.BasketID) {
			as := ""
			if checked(a.OrderID) != "" {
				as = " as order " + a.OrderID
			}
			out[a.BasketID] = "This basket was already ordered" + as + ": " + leftover
		}
	}
	for _, id := range ids {
		last, ok := p.justPlacedAt(rec, id)
		if ok && out[id] == "" && (!last.BasketPending || !slices.Contains(ids, last.BasketID)) {
			out[id] = placedHere(last) + "make sure that this basket is meant to be another one."
		}
	}
	return out, nil
}

// mayHaveGone says which earlier order's outcome is not known.
func mayHaveGone(a accounts.Attempt) string {
	id := ""
	if checked(a.OrderID) != "" {
		id = ": Yandex Eats named it order " + a.OrderID
	}
	return fmt.Sprintf("an earlier order at this store, started %s for %s, may have gone through%s",
		a.StartedAt.UTC().Format("2006-01-02 15:04 UTC"), moneyText(a.Total), id)
}

// Place orders what the code was prepared for, if the store and total are the ones shown and the
// order is still exactly as shown. The request to Yandex Eats is sent at most once per code, never retried,
// and finishes even if ctx is cancelled. A code already used is answered from its attempt on the
// record, even after a restart. A refusal is a *Refusal or one of the Err values of Quotes. When the
// call first recorded an earlier code's order at the store as placed, or its basket as gone, it sends
// nothing: a used code's result says so in Earlier, and a failure is a *SettledError. Both also name an
// order placed there within the last day when this call ordered nothing. Nor does it send
// anything when the record shows an order placed at the store that it did not show when the code was made.
func (p *Placer) Place(ctx context.Context, account, code, storeID string, total wolt.Money) (res Result, err error) {
	defer shop.Lock(account, storeID)()
	// The gate may settle this code's own attempt, so it runs before the attempt is read; its
	// refusal counts only for a code that has none.
	settled, gateErr := p.gate(ctx, account, storeID, VerbPlace)
	// This code's own order is what the answer is about, not an earlier one.
	var own *settledAttempt
	if settled != nil && settled.Key == accounts.AttemptKey(code) {
		own, settled = settled, nil
	}
	defer func() {
		switch {
		case err != nil:
			err = p.withPlaced(account, storeID, settled, err)
			return
		case settled != nil:
			res.Earlier = earlierPlaced(*settled)
		case res.Status == StatusNeedsApp:
			if last, ok := p.lastPlaced(account, storeID); ok {
				res.Earlier = placedHere(last) + notAgain
			}
		}
		if res.Status == StatusNeedsApp && res.Earlier != "" {
			res.Notes = []string{"Nothing was ordered with this code."}
		}
	}()
	rec, err := p.Attempts.Get(account)
	if err != nil {
		return Result{}, unreadable(VerbPlace, err)
	}
	if a := accounts.FindAttempt(&rec, accounts.AttemptKey(code)); a != nil {
		if a.Store != storeID {
			return Result{}, ErrMismatch
		}
		res := p.fromAttempt(*a)
		if own != nil {
			res.BasketLeft = false // gone now, even where the record could not be brought up to date
			if own.another {
				res.Notes = append(res.Notes, anotherBasket)
			}
		}
		return res, nil
	}
	qs := p.Preparer.Quotes
	prior, used, err := qs.Prior(account, code, storeID)
	if err != nil {
		return Result{}, err
	}
	if used {
		return usedAnswer(prior)
	}
	if gateErr != nil {
		return Result{}, gateErr
	}
	// The person agreed to this code without knowing that the earlier order went through.
	if settled != nil {
		return Result{}, refusePlace(onlyIfAnother,
			"nothing was sent by this call, as that earlier order went through")
	}

	fresh, err := p.preview(ctx, account, shop.Venue{ID: storeID}, VerbPlace)
	if err != nil {
		var ref *Refusal
		if errors.As(err, &ref) {
			ref.Verb = VerbPlace
			// A code was prepared for a basket, so one that is gone may have been ordered.
			if ref.Reason == noBasket {
				ref.Reason = "the basket at this store is no longer there, and it may already have been ordered"
				ref.Advice = "Look at order_history before anything else, and tell the person."
			}
		}
		return Result{}, err
	}
	taken, err := qs.Take(account, code, storeID, total, fresh.Fingerprint)
	if err != nil {
		return Result{}, err
	}
	// Another call took the code between the check above and here: it answers, and nothing is sent.
	if taken.Used {
		return usedAnswer(taken.Prior)
	}
	fresh.placed = taken.Quote.placed
	sent, ref := p.send(ctx, account, code, fresh, rec)
	if ref != nil {
		if ref.final {
			taken.Record(ref)
		} else {
			taken.Record(ref.Reason)
		}
		return Result{}, ref
	}
	taken.Record(sent)
	// Yandex Eats can give the ordered basket a new id, which the store's other codes would still match.
	if sent.Status == StatusPlaced {
		qs.DropStore(account, storeID)
	}
	return sent, nil
}

// usedAnswer is what a code that was used already gives, from what its first use recorded.
func usedAnswer(prior any) (Result, error) {
	switch r := prior.(type) {
	case Result:
		r.Reused = true
		return r, nil
	case *Refusal:
		again := *r
		return Result{}, &again
	case string:
		return Result{}, refusePlace(prepareAgain, "%s", r)
	}
	return Result{}, refusePlace("Check order_history.", "this code was used and what happened to it is not known")
}

// Resolve records whether the order of unclear outcome at the store went through, as the caller
// found out, and never sends anything. Ordered, the attempt is placed and its basket removed unless
// it may have been changed since; not
// ordered, it is failed and ordering at the store opens again. That is refused while the order may
// still be being sent; for ten minutes from the start of the attempt, unless ctx is marked with
// WithPersonChecked, which skips that wait only, and not when Yandex Eats does not know the order it named; while the order Yandex Eats named for the attempt stands,
// and is not dated well before it, or cannot be looked up; and unless the history reaches back to the attempt and shows no order
// there made since. Not ordered needs evidence. The store's unused codes are dropped. evidence is kept,
// shortened, on the attempt.
func (p *Placer) Resolve(ctx context.Context, account, storeID string, ordered bool, evidence string) (Result, error) {
	defer shop.Lock(account, storeID)()
	rec, err := p.Attempts.Get(account)
	if err != nil {
		return Result{}, unreadable(VerbResolve, err)
	}
	var open *accounts.Attempt
	for i := range rec.Attempts {
		if a := rec.Attempts[i]; a.Store == storeID && (a.State == accounts.AttemptSending || a.State == accounts.AttemptUnknown) {
			open = &a
			break
		}
	}
	if open == nil {
		return Result{}, &Refusal{Verb: VerbResolve, Reason: "this server has no order of unclear outcome on record at this store, so there is nothing to record",
			Advice: "If an order may have gone through, check order_history and the Yandex Eats app before ordering here again: Yandex Eats can take a while to list a new order."}
	}
	ev := cleanEvidence(evidence)

	if !ordered {
		if ev == "" {
			return Result{}, &Refusal{Verb: VerbResolve, Reason: "no evidence was given that nothing was ordered",
				Advice: "Say what shows it, such as what the person saw in the Yandex Eats app, and call resolve_order again."}
		}
		sent := open.StartedAt.Add(p.sendTimeout() + sendGrace)
		if wait := sent.Sub(p.now()); wait > 0 {
			return Result{}, stillSending(ctx, *open, sent, wait)
		}
		if until := open.StartedAt.Add(notOrderedAfter); !PersonChecked(ctx) && p.now().Before(until) {
			return Result{}, &Refusal{Verb: VerbResolve, Reason: "that order was started less than 10 minutes ago, and Yandex Eats may not list a new order yet, " +
				"so an order missing from order_history proves nothing",
				Advice: "Look again, and call resolve_order with not_ordered no earlier than " + until.UTC().Format("15:04 UTC") +
					", or now if the person has looked in the Yandex Eats app themselves (person_checked_app). Call it with ordered at any time, once you know the order went through."}
		}
		if err := p.namedOrderGone(ctx, account, *open); err != nil {
			return Result{}, err
		}
		if err := p.noLaterOrder(ctx, account, *open); err != nil {
			return Result{}, err
		}
		if _, err := p.settle(account, open.Key, false, "settled as not ordered", ev); err != nil {
			return Result{}, unrecorded(VerbResolve)
		}
		p.Preparer.Quotes.DropStore(account, storeID)
		return Result{Status: StatusNeedsApp, Notes: []string{
			"Recorded that nothing was ordered. Ordering at this store is open again: prepare the order again to order."}}, nil
	}

	a, err := p.settle(account, open.Key, true, "settled as ordered", ev)
	if err != nil {
		return Result{}, unrecorded(VerbResolve)
	}
	p.Preparer.Quotes.DropStore(account, storeID)
	id := checked(a.OrderID)
	res := Result{Status: StatusPlaced, OrderID: id, Agreed: a.Total, Tracking: wolt.OrderLink(p.lang(), id),
		Notes: []string{"Recorded that the order went through. Nothing new was sent.", agreedTotalNote(a.Total)}}
	end, err := p.removeBasket(ctx, account, a, unchangedSince(a))
	switch {
	case errors.Is(err, errBasketChanged):
		res.BasketLeft = true
		res.Notes = append(res.Notes, basketKept)
	case errors.Is(err, errOtherLogin):
		res.BasketLeft = true
		res.Notes = append(res.Notes, "It was made with another Yandex login than the one linked now, so its basket was not looked at and may still be there: "+
			"do not pay for that one. Once that login is linked again, ordering at this store stays blocked for it until that basket is gone.")
	case err != nil:
		res.BasketLeft = true
		res.Notes = append(res.Notes, "The basket at this store could not be cleared; it can be cleared in the Yandex Eats app. Ordering at this store stays blocked until it is gone.")
	}
	if end.removed {
		res.Notes = append(res.Notes, "The basket it was made from was removed.")
	}
	if end.another {
		res.Notes = append(res.Notes, anotherBasket)
	}
	return res, nil
}

// gate settles what it can of the earlier attempts at the store and refuses while any may still
// stand for an order: one whose outcome is not known, or a placed one whose basket is still there,
// unless that basket is another Yandex login's.
// It never sends an order. It gives the placed attempt that it settled, if it did: one it recorded as
// placed or whose basket was pending, and whose basket is now gone. The store's unused codes are then
// dropped. The caller holds shop.Lock for the store.
func (p *Placer) gate(ctx context.Context, account, storeID, verb string) (settled *settledAttempt, err error) {
	rec, err := p.Attempts.Get(account)
	if err != nil {
		return nil, unreadable(verb, err)
	}
	defer func() {
		// A code made before the order can still match its basket, back under a new id.
		if settled != nil {
			p.Preparer.Quotes.DropStore(account, storeID)
		}
	}()
	for _, a := range rec.Attempts {
		if a.Store != storeID {
			continue
		}
		switch {
		case a.State == accounts.AttemptSending || a.State == accounts.AttemptUnknown:
			placed, err := p.settleOpen(ctx, account, a, verb)
			if err != nil {
				return settled, err
			}
			if placed != nil {
				settled = placed
			}
		case a.State == accounts.AttemptPlaced && a.BasketPending:
			end, err := p.removeBasket(ctx, account, a, unchangedSince(a))
			if errors.Is(err, errOtherLogin) {
				continue // it stays pending for its own login, and is not among the baskets this one can order
			}
			if err != nil {
				return settled, basketLeft(verb, a, err)
			}
			settled = &settledAttempt{a, end.another}
		}
	}
	return settled, nil
}

// settledAttempt is a placed attempt whose basket is gone. another is set when another basket stands
// at its store.
type settledAttempt struct {
	accounts.Attempt
	another bool
}

// earlierPlaced tells of an earlier order that the call itself settled as placed.
func earlierPlaced(a settledAttempt) string {
	said := fmt.Sprintf("This call first confirmed an earlier order at this store, started %s for %s: %s is placed, and its basket is gone. "+
		"See it with order_history, and do not order the same things again unless the person wants a second order.",
		a.StartedAt.UTC().Format("2006-01-02 15:04 UTC"), moneyText(a.Total), named("order", checked(a.OrderID)))
	if a.another {
		said += " " + anotherBasket
	}
	return said
}

// anotherBasket goes with an order whose basket is gone while another is at its store: Yandex Eats may have
// given the same basket a new id.
const anotherBasket = "Another basket is at this store now and may still hold the same things: take out what was already ordered before ordering or paying for it."

// basketWayOut opens a store again whose ordered basket was changed since. A basket filled again
// under the old id can only be told from the ordered one when a call saw the store without one.
const basketWayOut = "It still holds what was already ordered, so do not pay for it. Tell the person, clear it with clear_baskets once they agree, " +
	"call prepare_order once while the store has no basket, and only then add what is still wanted with update_basket."

// basketKept goes with a placed order whose basket was not removed as it may hold more than was ordered.
const basketKept = "The basket it was made from is still there and was, or may have been, changed since, so it was not removed. " +
	"Ordering at this store stays blocked until it is gone. " + basketWayOut

// basketLeft refuses while the basket of a placed order is still there; err is why it was not removed.
func basketLeft(verb string, a accounts.Attempt, err error) error {
	if errors.Is(err, errLoginUntold) {
		return &Refusal{Verb: verb, Reason: named("order", a.OrderID) + " is placed, and it cannot be told whether the Yandex login linked now is the one " +
			"that made it, so whether its basket at this store is gone is not known",
			Advice: "Ask the person to make sure that the Yandex login that made that order is linked and has a delivery address saved, then try again."}
	}
	reason := named("order", a.OrderID) + " is placed and its basket at this store is still there"
	if errors.Is(err, errBasketChanged) {
		return &Refusal{Verb: verb, Reason: reason + " and was, or may have been, changed since", Advice: basketWayOut}
	}
	var at *StepError
	var st *wolt.StatusError
	if errors.As(err, &at) && errors.As(err, &st) {
		reason += fmt.Sprintf(", as Yandex Eats refused the request for %s (status %d)", at.Step, st.Status)
	}
	return &Refusal{Verb: verb, Reason: reason,
		Advice: "Ask the person to clear that basket in the Yandex Eats app, then try again."}
}

// settleOpen settles an attempt whose outcome is not known, by the order Yandex Eats named for it and
// nothing else, unless another attempt holds that id or the order's details do not date it to this attempt. That order going ahead makes the attempt placed; rejected or cancelled makes it
// failed. Anything else refuses. It gives the attempt when it made it placed and removed its basket.
func (p *Placer) settleOpen(ctx context.Context, account string, a accounts.Attempt, verb string) (*settledAttempt, error) {
	blocked := &Refusal{Verb: verb, Advice: findOut, Reason: mayHaveGone(a)}
	rec, err := p.Attempts.Get(account)
	if err != nil {
		return nil, unreadable(verb, err)
	}
	tells := a.OrderID != ""
	for _, o := range rec.Attempts {
		if o.Key != a.Key && o.OrderID == a.OrderID {
			tells = false
		}
	}
	if !tells && a.Login == "" {
		return nil, blocked
	}
	var t *wolt.Tracking
	err = p.sessionOf(ctx, account, a, func(ctx context.Context, tok string) error {
		if !tells {
			return nil
		}
		var err error
		t, err = p.Wolt.OrderByID(ctx, tok, a.OrderID)
		return err
	})
	if ref := wrongLogin(verb, mayHaveGone(a), err); ref != nil {
		return nil, ref
	}
	if err != nil || t == nil || t.OrderID != a.OrderID || t.StoreID != a.Store {
		return nil, blocked
	}
	// The id in an unclear answer may be an earlier order's.
	if !datedToAttempt(t, a) {
		return nil, blocked
	}
	switch {
	case liveStatuses[t.StatusCode]:
		placed, err := p.settle(account, a.Key, true, "confirmed by the order's details", "")
		if err != nil {
			return nil, unrecorded(verb)
		}
		end, err := p.removeBasket(ctx, account, placed, func(b wolt.Basket) bool {
			return unchangedSince(placed)(b) || holdsDetails(b, t.Items)
		})
		if err != nil {
			return nil, basketLeft(verb, placed, err)
		}
		return &settledAttempt{placed, end.another}, nil
	case wolt.NotOrdered(t.StatusCode):
		if _, err := p.settle(account, a.Key, false, "the order's details show it rejected, cancelled or not paid", ""); err != nil {
			return nil, unrecorded(verb)
		}
		return nil, nil
	}
	return nil, blocked
}

// datedToAttempt reports whether an order's details show it placed no earlier than the attempt started.
func datedToAttempt(t *wolt.Tracking, a accounts.Attempt) bool {
	return !t.PlacedAt.IsZero() && !t.PlacedAt.Before(a.StartedAt.Add(-ownClockSkew))
}

// madeWellBefore reports whether an order's details show it placed before the attempt started, by more
// than the clocks can differ.
func madeWellBefore(t *wolt.Tracking, a accounts.Attempt) bool {
	return !t.PlacedAt.IsZero() && t.PlacedAt.Before(a.StartedAt.Add(-clockSkew))
}

// settle ends an attempt whose outcome is not known, as placed or failed, and returns it as kept.
// A placed one keeps its basket pending until the basket is known to be gone.
func (p *Placer) settle(account, key string, ordered bool, outcome, evidence string) (accounts.Attempt, error) {
	now := p.now()
	var out accounts.Attempt
	err := p.Attempts.Update(account, func(r *accounts.Record) error {
		a := accounts.FindAttempt(r, key)
		if a == nil || (a.State != accounts.AttemptSending && a.State != accounts.AttemptUnknown) {
			return errors.New("order: the attempt is no longer open")
		}
		a.State, a.FinishedAt, a.Outcome, a.Evidence = accounts.AttemptFailed, now, outcome, evidence
		if ordered {
			a.State, a.BasketPending = accounts.AttemptPlaced, a.BasketID != ""
		}
		out = *a
		return nil
	})
	if err != nil {
		slog.Error("order: could not record what became of an attempt", "account", accounts.ShortID(account), "error", accounts.Pathless(err))
	}
	return out, err
}

// stillSending refuses to record as not ordered an order that may still be on its way out.
func stillSending(ctx context.Context, a accounts.Attempt, sent time.Time, wait time.Duration) error {
	const clock = "15:04:05 UTC"
	advice := fmt.Sprintf("Look again, then wait %s (until %s) and call resolve_order again.",
		(wait + time.Second - 1).Truncate(time.Second), sent.UTC().Format(clock))
	// Leading with the earlier time would invite setting person_checked_app when nobody looked.
	if !PersonChecked(ctx) {
		advice = fmt.Sprintf("Look again, then call resolve_order again no earlier than %s. Earlier, from %s, only if the person has looked in "+
			"the Yandex Eats app themselves (person_checked_app).", a.StartedAt.Add(notOrderedAfter).UTC().Format(clock), sent.UTC().Format(clock))
	}
	return &Refusal{Verb: VerbResolve, Reason: "that order may still be on its way to Yandex Eats", Advice: advice}
}

// namedOrderGone refuses while the order Yandex Eats named for the attempt stands at its store, or when
// that cannot be told: a new order can be missing from the history, and for a while from its details.
// One that its details date well before the attempt is another order, and does not count.
func (p *Placer) namedOrderGone(ctx context.Context, account string, a accounts.Attempt) error {
	if a.OrderID == "" {
		return nil
	}
	var t *wolt.Tracking
	err := p.sessionOf(ctx, account, a, func(ctx context.Context, tok string) error {
		var err error
		t, err = p.Wolt.OrderByID(ctx, tok, a.OrderID)
		return err
	})
	if ref := wrongLogin(VerbResolve, mayHaveGone(a), err); ref != nil {
		return ref
	}
	var status *wolt.StatusError
	switch {
	case errors.As(err, &status) && status.Status == http.StatusNotFound:
		until := a.StartedAt.Add(notOrderedAfter)
		if !p.now().Before(until) {
			return nil
		}
		return &Refusal{Verb: VerbResolve, Reason: "Yandex Eats does not show " + named("order", a.OrderID) + ", which it named for the unclear order, " +
			"and a brand new order may not be readable yet",
			Advice: "Call resolve_order with not_ordered again no earlier than " + until.UTC().Format("15:04:05 UTC") +
				", or with ordered once you know the order went through."}
	case err != nil || t == nil || t.OrderID != a.OrderID:
		return &Refusal{Verb: VerbResolve, Reason: named("order", a.OrderID) + ", which Yandex Eats named for the unclear order, could not be looked up",
			Advice: "Try again shortly, or call resolve_order with ordered: that never sends anything, and it is the safe choice when unsure."}
	case madeWellBefore(t, a):
		// Sent after its start was recorded, the unclear order cannot be this one: Yandex Eats named an earlier one.
		return nil
	case (t.StoreID == a.Store || t.StoreID == "") && !wolt.NotOrdered(t.StatusCode):
		reason := "Yandex Eats has " + named("order", a.OrderID) + ", which it named for the unclear order"
		if datedToAttempt(t, a) {
			return &Refusal{Verb: VerbResolve, Reason: reason,
				Advice: "Check it with track_order, and call resolve_order with ordered: that never sends anything."}
		}
		if t.PlacedAt.IsZero() {
			reason += ", without the time it was placed, so it cannot be told whether it is that order"
		} else {
			reason += ", but it was made shortly before the unclear order was started, so it may be another order"
		}
		return &Refusal{Verb: VerbResolve, Reason: reason,
			Advice: "Check it with track_order, and ask the person to look in the Yandex Eats app. If it is the unclear order, or you cannot tell, " +
				"call resolve_order with ordered: that never sends anything. If it is certainly another order and they find no other, " +
				"do not record this one as ordered: it cannot be recorded as not ordered while Yandex Eats shows that order as neither rejected " +
				"nor cancelled, so this server keeps ordering at this store blocked, and the person can order in the Yandex Eats app."}
	}
	return nil
}

// noLaterOrder refuses when the history shows an order at the attempt's store made after the
// attempt started that is not known to be rejected or cancelled, or when that cannot be told: an
// order that neither the history nor its details place at a store may be at this one, and one without
// details or a date may be new unless it is listed below one that its details date before the attempt. The
// history is newest first, so it is read from the newest order at the store back to the first one
// made before the attempt started. Only one page is read: one that was cut off must reach back that far,
// as shown by the date of one of its oldest orders.
func (p *Placer) noLaterOrder(ctx context.Context, account string, a accounts.Attempt) error {
	rec, err := p.Attempts.Get(account)
	if err != nil {
		return unreadable(VerbResolve, err)
	}
	// An order that a placed attempt at this store has on record is that attempt's, not this one's.
	// An id on an attempt elsewhere, or one not placed, is only what Yandex Eats named, which proves nothing.
	others := map[string]bool{}
	for _, o := range rec.Attempts {
		if o.Key != a.Key && o.Store == a.Store && o.State == accounts.AttemptPlaced && o.OrderID != "" {
			others[o.OrderID] = true
		}
	}
	later, short := "", false
	// untold is an order at the store that cannot be placed in time, and lacking says what Yandex Eats keeps back.
	untold, lacking := "", ""
	// where says of the order named what the history and its details tell of its store.
	where := ""
	before := a.StartedAt.Add(-clockSkew)
	// dated is when the orders looked up were placed, as listed, and passed the first one without details
	// or a date that was taken as old, by its place in the list.
	var dated []time.Time
	var passed struct{ id, lacking, where string }
	err = p.sessionOf(ctx, account, a, func(ctx context.Context, tok string) error {
		hist, more, err := p.Wolt.HistoryPage(ctx, tok, historyChecked)
		if err != nil {
			return err
		}
		dated, passed.id = make([]time.Time, len(hist)), ""
		look := func(i int) (*wolt.Tracking, error) {
			t, err := p.Wolt.OrderByID(ctx, tok, hist[i].ID)
			if err == nil {
				dated[i] = t.PlacedAt
			}
			return t, err
		}
		proven := false
		// old reports whether the order at i is listed below one placed before the attempt: the nearest
		// one with a date, as none above that can be older.
		old := func(i int) (bool, error) {
			if proven || !newestFirst(hist) {
				return proven, nil
			}
			for j := i - 1; j >= max(0, i-proofLookups); j-- {
				if _, err := look(j); err != nil && !notFound(err) {
					return false, err
				}
				if !dated[j].IsZero() {
					proven = dated[j].Before(before)
					break
				}
			}
			return proven, nil
		}
		// cannotTell takes the order at i, which cannot be dated, as old when that is proven.
		cannotTell := func(i int, what string) (bool, error) {
			ok, err := old(i)
			switch {
			case err != nil:
				return false, err
			case !ok:
				untold, lacking = hist[i].ID, what
			case passed.id == "":
				passed.id, passed.lacking, passed.where = hist[i].ID, what, where
			}
			return ok, nil
		}
		for i, o := range hist {
			if (o.StoreID != a.Store && o.StoreID != "") || others[o.ID] {
				continue
			}
			where = " at this store"
			if o.StoreID == "" {
				where = " (its store is not given)"
			}
			t, err := look(i)
			if notFound(err) {
				if ok, err := cannotTell(i, "details"); !ok {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			if !t.PlacedAt.IsZero() && t.PlacedAt.Before(before) {
				// Only an order the history itself puts at this store ends the search.
				if o.StoreID == "" {
					continue
				}
				return nil
			}
			if o.StoreID == "" && t.StoreID != "" {
				if t.StoreID != a.Store {
					continue
				}
				where = " at this store"
			}
			if !wolt.NotOrdered(t.StatusCode) {
				if t.PlacedAt.IsZero() {
					if ok, err := cannotTell(i, "a date"); !ok {
						return err
					}
					continue
				}
				later = o.ID
				return nil
			}
		}
		if !more {
			return nil
		}
		// No order at the store was old enough to stop at. The orders there are judged above, so here
		// any order on the page only has to show how far back it reaches.
		short = true
		for i := len(hist) - 1; i >= 0 && i >= len(hist)-proofLookups; i-- {
			t, err := look(i)
			switch {
			case notFound(err):
			case err != nil:
				return err
			case !t.PlacedAt.IsZero():
				// The list is newest first: none above a dated order that is too new can be older.
				short = !t.PlacedAt.Before(before)
				return nil
			}
		}
		return nil
	})
	if ref := wrongLogin(VerbResolve, mayHaveGone(a), err); ref != nil {
		return ref
	}
	if err != nil {
		return &Refusal{Verb: VerbResolve, Reason: "the order history could not be checked for that order",
			Advice: "Try again shortly, or call resolve_order with ordered: that never sends anything, and it is the safe choice when unsure."}
	}
	if later == "" && passed.id != "" && !slices.IsSortedFunc(slices.DeleteFunc(dated, time.Time.IsZero), newerFirst) {
		untold, lacking, where = passed.id, passed.lacking, passed.where
	}
	if untold != "" {
		return &Refusal{Verb: VerbResolve, Reason: fmt.Sprintf(
			"the order history lists %s%s without %s, so it cannot be told whether it was made since the unclear order was started",
			named("order", untold), where, lacking),
			Advice: "Ask the person to look in the Yandex Eats app. If the unclear order is there, or you cannot tell, call resolve_order with ordered: " +
				"that never sends anything, and ordering here opens again once the basket at this store is gone. If they find no such order, " +
				"do not record it as ordered: it cannot be recorded as not ordered here while that order is listed without " + lacking +
				" and nothing shows that it is older, so this server keeps ordering at this store blocked, and the person can order in the Yandex Eats app."}
	}
	if later != "" {
		return &Refusal{Verb: VerbResolve, Reason: fmt.Sprintf(
			"the order history shows %s%s placed after, or shortly before, the unclear order was started, so it may be that order", named("order", later), where),
			Advice: "Check it with track_order. It may be a different order: ask the person, or look for an order email from Yandex Eats or a " +
				"card transaction for about that total. " + LowerTotal + "If it is the unclear order, or you cannot tell, call resolve_order with ordered: " +
				"recording ordered never sends anything, and it is the safe choice when unsure. If it is certainly another order and they find " +
				"no other, do not record this one as ordered: it still cannot be recorded as not ordered while that order is listed, so this " +
				"server keeps ordering at this store blocked, and the person can order in the Yandex Eats app."}
	}
	if short {
		return &Refusal{Verb: VerbResolve, Reason: "the order history Yandex Eats gave does not go back to when the unclear order was started, so it proves nothing",
			Advice: "Ask the person to look in the Yandex Eats app. If the order is there, or you cannot tell, call resolve_order with ordered: " +
				"that never sends anything, and ordering here opens again once the basket at this store is gone. If they find no order, " +
				"do not record it as ordered: it cannot be recorded as not ordered while the history does not reach back, so this server " +
				"keeps ordering at this store blocked, and the person can order in the Yandex Eats app."}
	}
	return nil
}

// newerFirst puts the later of two times first.
func newerFirst(a, b time.Time) int { return b.Compare(a) }

// listedDate is how the order list writes when an order was placed.
const listedDate = "02/01/2006, 15:04"

// newestFirst reports whether the list's own dates bear out that it runs from new to old. They are
// local times, so two orders in different places can look the wrong way round: that only proves less.
func newestFirst(hist []wolt.Order) bool {
	dates := make([]time.Time, len(hist))
	for i, o := range hist {
		at, err := time.Parse(listedDate, o.Placed)
		if err != nil {
			return false
		}
		dates[i] = at
	}
	return slices.IsSortedFunc(dates, newerFirst)
}

func notFound(err error) bool {
	var status *wolt.StatusError
	return errors.As(err, &status) && status.Status == http.StatusNotFound
}

// send records the attempt, sends the order once and records what came of it. The attempt is
// recorded through accounts.BeginAttempt, which refuses a second unsettled order at the store. The
// request runs on a context of its own so a caller who gives up cannot cut it short. seen is the
// record as read before the order was priced.
func (p *Placer) send(ctx context.Context, account, code string, q Quote, seen accounts.Record) (Result, *Refusal) {
	started := p.now()
	key := accounts.AttemptKey(code)
	device := ""
	err := p.Attempts.Update(account, func(r *accounts.Record) error {
		accounts.PruneAttempts(r, started, attemptsKeptFor)
		// The person can switch ordering off or lower the limit while the order is priced.
		if err := mayOrder(r.Settings); err != nil {
			return err
		}
		if err := withinLimit(q.Total, *r.Settings.Limit); err != nil {
			return err
		}
		// Another process may have ordered this basket, and removed it, since it was priced.
		if !overWhenSeen(r, &seen, q.StoreID, q.login) {
			return accounts.ErrStoreUnsettled
		}
		// Another process keeps its own codes, so an order placed there does not drop this one.
		for _, a := range r.Attempts {
			if a.Store == q.StoreID && a.State == accounts.AttemptPlaced && !slices.Contains(q.placed, a.Key) {
				return &Refusal{final: true, Advice: onlyIfAnother, Reason: "nothing was sent by this call, as its code was made " +
					"before it was known that an earlier order at this store went through: " + startedFor(a)}
			}
		}
		select {
		case <-p.Stop:
			return &Refusal{Reason: "the server is stopping, so nothing was ordered", Advice: "Try again shortly: " + prepareAgain}
		default:
		}
		device = accounts.DeviceID(r, q.login)
		return accounts.BeginAttempt(r, accounts.Attempt{
			Key: key, Store: q.StoreID, Total: q.Total, StoreName: q.StoreName, BasketID: q.Bill.Basket.ID, StartedAt: started, Login: q.login})
	})
	if ref, ok := IsRefusal(err); ok {
		ref.Verb = VerbPlace
		return Result{}, ref
	}
	switch {
	case errors.Is(err, accounts.ErrBasketOrdered):
		return Result{}, basketOrdered(VerbPlace)
	case errors.Is(err, accounts.ErrStoreUnsettled), errors.Is(err, accounts.ErrCodeUsed):
		return Result{}, &Refusal{Verb: VerbPlace, final: true,
			Reason: "another order at this store was made or settled while this one was being priced, so nothing was sent by this call",
			Advice: "Look at order_history and tell the person before preparing anything again: a new order could buy the same things twice."}
	case err != nil:
		slog.Error("order: could not record an attempt, so nothing was sent", "account", accounts.ShortID(account), "error", accounts.Pathless(err))
		return Result{Status: StatusNeedsApp, Reason: "the order could not be recorded, so nothing was ordered"}, nil
	}

	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.sendTimeout())
	defer cancel()
	var out wolt.Outcome
	sent := false
	req := p.purchaseRequest(q)
	req.DeviceID = device
	err = p.session(dctx, account, func(ctx context.Context, tok string) error {
		// The person can link another login after the order was priced and recorded as this one's.
		if err := p.sameLogin(ctx, account, tok, q.login); err != nil {
			return err
		}
		sent = true
		out = p.Wolt.Purchase(ctx, tok, req)
		return nil
	})
	if errors.Is(err, errOtherLogin) {
		p.finish(account, key, accounts.AttemptFailed, "", "another login, nothing sent")
		return Result{Status: StatusNeedsApp, Reason: "another Yandex login was linked while this order was being placed, so nothing was ordered"}, nil
	}
	if !sent {
		p.finish(account, key, accounts.AttemptFailed, "", "no session, nothing sent")
		return Result{Status: StatusNeedsApp, Reason: "Yandex Eats could not be reached with the sign-in, so nothing was ordered"}, nil
	}
	if err != nil && out.Kind == 0 {
		out = wolt.Outcome{Kind: wolt.OutcomeUnknown}
	}

	id := checked(out.OrderID)
	switch out.Kind {
	case wolt.OutcomeSuccess:
		p.finish(account, key, accounts.AttemptPlaced, id, "")
		return p.placed(dctx, account, q, accounts.Attempt{Key: key, Store: q.StoreID, BasketID: q.Bill.Basket.ID, OrderID: id, Login: q.login}, out), nil
	case wolt.OutcomeUnknown:
		slog.Warn("order: an order was sent and its outcome is not known", "account", accounts.ShortID(account))
		if a := p.finish(account, key, accounts.AttemptUnknown, id, out.Reason); a.State == accounts.AttemptPlaced {
			return p.settledAsPlaced(a), nil
		}
		return Result{Status: StatusUnknown, OrderID: id, Reason: out.Reason, Notes: []string{unknownNote}}, nil
	default:
		p.finish(account, key, accounts.AttemptFailed, "", out.Reason)
		if f := p.failedPayment(dctx, account, q, started); f != nil {
			return paymentFailed(out.Reason, *f), nil
		}
		return Result{Status: StatusNeedsApp, Reason: out.Reason, Notes: []string{
			"Nothing was ordered. Finish this order in the Yandex Eats app."}}, nil
	}
}

// failedPayment is the order that Yandex Eats made of a refused one and could not take the payment for; nil when
// there is none, or it cannot be told.
func (p *Placer) failedPayment(ctx context.Context, account string, q Quote, started time.Time) *wolt.FailedOrder {
	var found []wolt.FailedOrder
	err := p.session(ctx, account, func(ctx context.Context, tok string) (err error) {
		found, err = p.Wolt.FailedOrders(ctx, tok, started.Add(-ownClockSkew), 1)
		return err
	})
	if err != nil {
		slog.Warn("order: could not look up why an order failed", "account", accounts.ShortID(account), "error", err)
		return nil
	}
	if len(found) == 0 || found[0].StoreID != q.StoreID || found[0].Total != q.Total {
		return nil
	}
	return &found[0]
}

// paymentFailed is the answer for an order that Yandex Eats made and could not take the payment for.
func paymentFailed(why string, f wolt.FailedOrder) Result {
	switch {
	case why == "":
		why = f.Reason
	case f.Reason != "" && f.Reason != why:
		why += ": " + f.Reason
	}
	note := "Yandex Eats made this order"
	if f.Number != "" {
		note = "Yandex Eats made this order, number " + f.Number + ","
	}
	note += " but the payment failed"
	if f.Provider != "" {
		note += " at the payment provider " + f.Provider
	}
	return Result{Status: StatusNeedsApp, Reason: why, Notes: []string{note + ". Nothing was ordered.",
		"Tell the person this, and do not simply try again: every try is another payment attempt with the same card. " +
			"They can finish the order in the Yandex Eats app, and if it fails there too, ask Yandex Eats' support about that order."}}
}

// settledAsPlaced answers a send that ended unclear for an order already recorded as placed.
func (p *Placer) settledAsPlaced(a accounts.Attempt) Result {
	id := checked(a.OrderID)
	return Result{Status: StatusPlaced, OrderID: id, Agreed: a.Total, Tracking: wolt.OrderLink(p.lang(), id), Notes: []string{
		"This order was recorded as placed while it was being sent. Do not place it again. Cancelling and refunds are done in the Yandex Eats app.",
		"Yandex Eats' answer to this call was unclear: ask the person to look in the Yandex Eats app that the order is there and needs nothing more, such as a card confirmation.",
		agreedTotalNote(a.Total)}, BasketLeft: a.BasketPending}
}

// overWhenSeen reports whether every attempt on r at the store was already over, and its basket
// gone or another login's, on seen, and has not changed state since.
func overWhenSeen(r, seen *accounts.Record, storeID, login string) bool {
	for _, a := range r.Attempts {
		if a.Store != storeID {
			continue
		}
		old := accounts.FindAttempt(seen, a.Key)
		if old == nil || old.State != a.State || (old.State != accounts.AttemptFailed && old.State != accounts.AttemptPlaced) {
			return false
		}
		elsewhere := old.Login != "" && login != "" && old.Login != login
		if old.BasketPending && !elsewhere {
			return false
		}
	}
	return true
}

// agreedTotalNote goes with an answer for which what Yandex Eats charged is not known; the record does not keep it.
func agreedTotalNote(total wolt.Money) string {
	return "The agreed total was " + moneyText(total) + ". Yandex Eats may have charged another amount: the Yandex Eats app or the card statement shows the charge."
}

const unknownNote = "The order may or may not have gone through. Do not place it again: ordering at this store stays blocked until it is settled. " +
	"Find out whether it went through (order_history, and any other tools you have, such as an order email from Yandex Eats or a card " +
	"transaction for about this total), tell the person what you found, and call resolve_order with it. " + LowerTotal + "An order missing from " +
	"order_history is not proof that nothing was ordered: Yandex Eats can take a while to list a new one. " +
	"Also ask the person to check the Yandex Eats app: it may be waiting for something, such as a card confirmation, and the person finishes it there."

func (p *Placer) session(ctx context.Context, account string, fn func(context.Context, string) error) error {
	return p.Preparer.Accounts.WithSession(ctx, account, fn)
}

var (
	errOtherLogin  = errors.New("order: the Yandex login linked now is not the one that made the order")
	errLoginUntold = errors.New("order: it cannot be told which Yandex login is linked now")
)

// sameLogin fails unless tok is for the Yandex login with this key. An empty key, as records from before
// logins were kept have, passes.
func (p *Placer) sameLogin(ctx context.Context, account, tok, login string) error {
	if login == "" {
		return nil
	}
	now, err := p.Preparer.loginOf(ctx, account, tok)
	switch {
	case err != nil:
		return err
	case now == "":
		return errLoginUntold
	case now != login:
		return errOtherLogin
	}
	return nil
}

// sessionOf is session for asking Yandex Eats about an attempt: under another login than the one that made
// it, Yandex Eats' answers prove nothing, so fn does not run. The check is on the very token fn gets, as
// another login can be linked at any time.
func (p *Placer) sessionOf(ctx context.Context, account string, a accounts.Attempt, fn func(context.Context, string) error) error {
	return p.session(ctx, account, func(ctx context.Context, tok string) error {
		if err := p.sameLogin(ctx, account, tok, a.Login); err != nil {
			return err
		}
		return fn(ctx, tok)
	})
}

// wrongLogin refuses to settle an attempt of unclear outcome when err is that sessionOf did not find
// the login that made it linked; else it is nil. reason says which order it is.
func wrongLogin(verb, reason string, err error) error {
	const settled = "check order_history and call resolve_order. Once you know that the order went through, resolve_order with ordered works under any login."
	switch {
	case errors.Is(err, errOtherLogin):
		return &Refusal{Verb: verb, Reason: reason + ", and it was made with another Yandex login than the one linked now, whose orders prove nothing about it",
			Advice: "Do not order the same things here again. Ask the person to link the Yandex login that made that order, then " + settled +
				" If that login cannot be linked again and nobody can tell, this server keeps ordering at this store blocked, and the person can order in the Yandex Eats app."}
	case errors.Is(err, errLoginUntold):
		return &Refusal{Verb: verb, Reason: reason + ", and it cannot be told whether the Yandex login linked now is the one that made it",
			Advice: "Do not order the same things here again. Ask the person to make sure that the Yandex login that made that order is linked " +
				"and has a delivery address saved, then " + settled}
	}
	return nil
}

// purchaseRequest is the order for a quote, in the one currency, to the one card and address shown.
func (p *Placer) purchaseRequest(q Quote) wolt.PurchaseRequest {
	b := q.Bill.Basket
	ret := wolt.AppLink(p.lang(), b.Country, b.CitySlug, b.Slug)
	if ret == "" {
		ret = "https://wolt.com/" + p.lang()
	}
	return wolt.PurchaseRequest{
		VenueID: b.VenueID, Country: b.Country, Currency: q.Total.Currency,
		ReturnURL: ret + "/checkout", PreEstimate: q.PreEstimate,
		Items: q.Items, CardID: q.Card.ID, DeliveryInfoID: q.Address.ID,
		Total: q.Total.Amount, DeliveryPrice: q.DeliveryPrice, BagFee: q.BagFee, CheckoutID: q.Bill.Checkout.ID, Stop: p.Stop,
	}
}

// placed builds the answer for a confirmed order and removes the basket. A basket that cannot be
// removed is reported, not fatal: the order exists, and the store stays blocked until it is gone.
func (p *Placer) placed(ctx context.Context, account string, q Quote, a accounts.Attempt, out wolt.Outcome) Result {
	res := Result{Status: StatusPlaced, OrderID: a.OrderID, Charged: out.Charged, ETA: out.ETA,
		Tracking: wolt.OrderLink(p.lang(), a.OrderID)}
	if res.Charged.Amount == 0 {
		res.Agreed = q.Total
	}
	if res.ETA == "" {
		res.ETA = q.Expected
	}
	res.Notes = []string{FinalCharge + "Cancelling and refunds are done in the Yandex Eats app."}
	if c := out.Charged; c.Currency == q.Total.Currency && c.Amount > q.Total.Amount {
		res.Notes = append([]string{fmt.Sprintf("Yandex Eats charged %s, which is more than the agreed total of %s. Tell the person.",
			moneyText(c), moneyText(q.Total))}, res.Notes...)
	}
	if res.Agreed.Amount != 0 {
		res.Notes = append(res.Notes, agreedTotalNote(res.Agreed))
	}
	end, err := p.removeBasket(ctx, account, a, func(b wolt.Basket) bool {
		return holdsLines(b, q.Bill.Basket.Items)
	})
	switch {
	case errors.Is(err, errBasketChanged):
		res.BasketLeft = true
		res.Notes = append(res.Notes, basketKept)
	case err != nil:
		res.BasketLeft = true
		res.Notes = append(res.Notes, "The order is placed, but the basket could not be removed; it can be cleared in the Yandex Eats app. "+
			"Ordering at this store stays blocked until it is gone.")
	}
	if end.another {
		res.Notes = append(res.Notes, anotherBasket)
	}
	return res
}

// errBasketChanged is why a basket was not removed: it is not known to hold only what was ordered.
var errBasketChanged = errors.New("order: the basket was, or may have been, changed since it was ordered")

// basketEnd is how removeBasket found the store: removed is set when it removed the ordered basket
// itself, another when a basket with another id is there.
type basketEnd struct{ removed, another bool }

// unchangedSince vouches for a basket that Yandex Eats says was last changed well before the attempt. What the
// person added while the order was priced, or while this server's clock ran ahead of Yandex Eats', can bear a
// time shortly before its start.
func unchangedSince(a accounts.Attempt) func(wolt.Basket) bool {
	return func(b wolt.Basket) bool {
		return b.Updated > 0 && b.Updated < a.StartedAt.Add(-clockSkew).Unix()
	}
}

type itemCount struct {
	id           string
	count, grams int
	options      string
}

// lineCounts is how many lines there are of each item, amount and options, in whatever order they come.
// Options are told apart as Yandex Eats wrote them: the same ones written another way only keep a basket.
func lineCounts(items []wolt.BasketItem) map[itemCount]int {
	n := map[itemCount]int{}
	for _, l := range items {
		c := itemCount{id: l.ID, count: l.Count}
		if l.Weighted != nil {
			c.grams = l.Weighted.PurchasedGrams
		}
		if string(l.Options) != "[]" {
			c.options = string(l.Options)
		}
		n[c]++
	}
	return n
}

// holdsLines reports whether b holds just these lines.
func holdsLines(b wolt.Basket, lines []wolt.BasketItem) bool {
	return maps.Equal(lineCounts(b.Items), lineCounts(lines))
}

// holdsDetails reports whether b holds just the lines of an order's details, which give neither a
// line's weight nor its options, so a basket with such a line is not vouched for.
func holdsDetails(b wolt.Basket, items []wolt.OrderItem) bool {
	for _, l := range b.Items {
		if l.Weighted != nil || (len(l.Options) > 0 && string(l.Options) != "[]") {
			return false
		}
	}
	lines := make([]wolt.BasketItem, len(items))
	for i, l := range items {
		lines[i] = wolt.BasketItem{ID: l.ID, Count: l.Count}
	}
	return holdsLines(b, lines)
}

// removeBasket removes the basket a placed attempt was made from, if Yandex Eats still lists it, and then
// records that it is gone. One that onlyOrdered does not vouch for, as holding nothing but what was
// ordered, stays, as errBasketChanged. Another login's baskets do not show that it is gone.
func (p *Placer) removeBasket(ctx context.Context, account string, a accounts.Attempt, onlyOrdered func(wolt.Basket) bool) (basketEnd, error) {
	var end basketEnd
	if a.BasketID == "" {
		return end, nil
	}
	err := p.sessionOf(ctx, account, a, func(ctx context.Context, tok string) error {
		bs, err := p.Preparer.Wolt.Baskets(ctx, tok)
		if err != nil {
			return &StepError{"the baskets", err}
		}
		end = basketEnd{}
		for _, b := range bs {
			if b.ID != a.BasketID {
				end.another = end.another || (b.VenueID == a.Store && len(b.Items) > 0)
				continue
			}
			if !onlyOrdered(b) {
				return errBasketChanged
			}
			if err := p.Wolt.DeleteBaskets(ctx, tok, []string{a.BasketID}); err != nil {
				return &StepError{"the removal of the basket", err}
			}
			end.removed = true
		}
		return nil
	})
	if err != nil {
		return basketEnd{}, err
	}
	err = p.Attempts.Update(account, func(r *accounts.Record) error {
		if x := accounts.FindAttempt(r, a.Key); x != nil {
			x.BasketPending = false
		}
		return nil
	})
	if err != nil {
		slog.Error("order: could not record that a basket is gone", "account", accounts.ShortID(account), "error", accounts.Pathless(err))
	}
	return end, nil
}

// fromAttempt answers a code that was used, from its attempt on the record.
func (p *Placer) fromAttempt(a accounts.Attempt) Result {
	id := checked(a.OrderID)
	switch a.State {
	case accounts.AttemptPlaced:
		return Result{Status: StatusPlaced, OrderID: id, Agreed: a.Total, Tracking: wolt.OrderLink(p.lang(), id), Notes: []string{
			"This code was used already: the order was placed then, and nothing new was sent. Cancelling and refunds are done in the Yandex Eats app.",
			agreedTotalNote(a.Total)}, BasketLeft: a.BasketPending, Reused: true}
	case accounts.AttemptFailed:
		return Result{Status: StatusNeedsApp, Reason: a.Outcome, Notes: []string{
			"This code was used already, and nothing was ordered with it. Prepare the order again, or finish it in the Yandex Eats app."}, Reused: true}
	}
	return Result{Status: StatusUnknown, OrderID: id, Notes: []string{unknownNote}, Reused: true}
}

func (p *Placer) lang() string {
	if p.Lang != "" {
		return p.Lang
	}
	return "en"
}

// finish records how an attempt ended and returns it as recorded, or nothing when it could not be. A failure to write is logged only: the attempt stays
// "sending", which a restart turns into unknown, which blocks the store until it is settled.
func (p *Placer) finish(account, key string, state accounts.AttemptState, orderID, outcome string) accounts.Attempt {
	now := p.now()
	var kept accounts.Attempt
	err := p.Attempts.Update(account, func(r *accounts.Record) error {
		// An order already settled as placed stays placed when the send cannot tell.
		a := accounts.FindAttempt(r, key)
		if a == nil {
			return nil
		}
		if state != accounts.AttemptUnknown || a.State != accounts.AttemptPlaced {
			a.State, a.FinishedAt, a.OrderID, a.Outcome = state, now, orderID, outcome
			a.BasketPending = state == accounts.AttemptPlaced && a.BasketID != ""
		} else if a.OrderID == "" {
			a.OrderID = orderID
		}
		kept = *a
		return nil
	})
	if err != nil {
		slog.Error("order: could not record the end of an attempt", "account", accounts.ShortID(account), "error", accounts.Pathless(err))
		return accounts.Attempt{}
	}
	return kept
}

// checked is id when it is shaped like a Yandex Eats id, else "".
func checked(id string) string {
	if wolt.CheckID(id) != nil {
		return ""
	}
	return id
}

// moneyText writes an amount as "EUR 12.50".
func moneyText(m wolt.Money) string {
	exp, ok := wolt.CurrencyExponent(m.Currency)
	if !ok || exp == 0 || m.Amount < 0 {
		return m.Currency + " " + strconv.FormatInt(m.Amount, 10)
	}
	s := fmt.Sprintf("%0*d", exp+1, m.Amount)
	return m.Currency + " " + s[:len(s)-exp] + "." + s[len(s)-exp:]
}

// cleanEvidence is evidence on one line, without control characters, at most maxEvidence characters.
func cleanEvidence(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if r := []rune(s); len(r) > maxEvidence {
		s = string(r[:maxEvidence])
	}
	return s
}
