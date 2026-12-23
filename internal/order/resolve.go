package order

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// maxEvidence caps, in characters, what is kept of the evidence an outcome was settled on.
const maxEvidence = 200

// Resolve records whether the order of unclear outcome at the store went through, and never sends
// anything. Where Yandex Eats named the order, what Yandex says of it settles it: paid makes it
// placed, cancelled makes it not ordered, unpaid settles nothing; only when Yandex says neither does
// the caller's "ordered" stand. Without a number, nothing is settled while the order may still be on
// its way; after that "ordered" stands, and "not ordered" needs evidence, ctx marked with
// WithPersonChecked, and no order in Yandex Eats that may be it: the list of orders only ever speaks
// against it. A placed one's basket is emptied unless it was changed since. The store's unused codes
// are dropped.
func (p *Placer) Resolve(ctx context.Context, account, store string, ordered bool, evidence string) (Result, error) {
	defer shop.Lock(account, store)()
	rec, err := p.Attempts.Get(account)
	if err != nil {
		return Result{}, unreadable(VerbResolve, err)
	}
	var a accounts.Attempt
	for _, x := range rec.Attempts {
		switch {
		case x.Store != store:
		case x.State == accounts.AttemptWaiting:
			return Result{}, &Refusal{Verb: VerbResolve, Reason: "the order at this store waits for the bank, so its outcome is being followed",
				Advice: waitAdvice}
		case x.State == accounts.AttemptSending || x.State == accounts.AttemptUnknown:
			a = x
		}
	}
	if a.Key == "" {
		return Result{}, &Refusal{Verb: VerbResolve, Reason: "this server has no order of unclear outcome on record at this store, so there is nothing to record",
			Advice: "If an order may have gone through, check order_history and the Yandex Eats app before ordering here again: Yandex Eats can take a while to list a new order."}
	}
	// A process that started during another's send has already taken the attempt for an unknown one.
	if a.State == accounts.AttemptSending || a.OrderNr == "" {
		over := a.StartedAt.Add(orDefault(p.SendTimeout, DefaultSendTimeout) + sendGrace)
		if p.now().Before(over) {
			return Result{}, &Refusal{Verb: VerbResolve, Reason: "that order may still be on its way to Yandex Eats",
				Advice: "Call resolve_order again no earlier than " + over.UTC().Format("15:04:05 UTC") + "."}
		}
	}
	if a.State == accounts.AttemptSending {
		// Nobody is sending it any more.
		if _, err := p.Attempts.ChangeAttempt(account, a.Key, a.State, "", func(x *accounts.Attempt) {
			x.State, x.FinishedAt = accounts.AttemptUnknown, p.now()
		}); err != nil {
			return Result{}, unrecorded(VerbResolve)
		}
		if a, err = p.attempt(account, a.Key); err != nil {
			return Result{}, unreadable(VerbResolve, err)
		}
		if a.State != accounts.AttemptUnknown {
			return p.fromAttempt(account, a), nil
		}
	}
	ev := cleanEvidence(evidence)
	if !ordered && ev == "" {
		return Result{}, &Refusal{Verb: VerbResolve, Reason: "no evidence was given that nothing was ordered",
			Advice: "Say what shows it, such as what the person saw on their bank statement, and call resolve_order again."}
	}

	to, outcome := accounts.AttemptPlaced, "settled as ordered"
	switch {
	case a.OrderNr != "":
		to, outcome, err = p.byNumber(ctx, account, a, ordered)
	case !ordered && !PersonChecked(ctx):
		err = &Refusal{Verb: VerbResolve, Reason: "Yandex Eats gave no number for that order, so only the person can tell that it was not made",
			Advice: "Ask them to look at their bank statement and at Yandex's message, and call resolve_order with not_ordered " +
				"once they have (person_checked_app). An order missing from order_history proves nothing."}
	case !ordered:
		to, outcome, err = accounts.AttemptFailed, "settled as not ordered", p.nothingShows(ctx, account, a)
	}
	if err != nil {
		return Result{}, err
	}
	kept, applied, err := p.Settle(account, a, to, outcome, ev)
	switch {
	case err != nil && !applied:
		return Result{}, unrecorded(VerbResolve)
	case err != nil:
		// Written, and only not read back.
		kept = a
		kept.State, kept.BasketPending = to, to == accounts.AttemptPlaced && a.BasketID != ""
		kept.Outcome = outcome
	}
	if !applied {
		return p.fromAttempt(account, kept), nil
	}
	note := "Recorded that nothing was ordered. Ordering at this store is open again: prepare the order again to order."
	if to == accounts.AttemptPlaced {
		note = "Recorded that the order went through. Nothing new was sent."
		err := p.emptyOrdered(ctx, account, kept)
		switch {
		// Its basket is that login's, and blocks nothing under the one linked now.
		case errors.Is(err, errOtherLogin):
		case errors.Is(err, errBasketChanged):
			note += " The basket it was made from was, or may have been, changed since, so it was not emptied. " + basketWayOut
		case err != nil:
			note += " Its basket could not be emptied, and ordering at this store stays blocked until it is gone."
		}
		if now, err := p.attempt(account, a.Key); err == nil {
			kept = now
		}
	}
	res := p.fromAttempt(account, kept)
	res.Notes = append([]string{note}, res.Notes...)
	return res, nil
}

// byNumber settles by what Yandex says of the order it named: its payment, or where that says neither,
// its tracking.
func (p *Placer) byNumber(ctx context.Context, account string, a accounts.Attempt, ordered bool) (accounts.AttemptState, string, error) {
	c := p.Preparer.Accounts.Client()
	var pay yandex.Payment
	var reading Reading
	status := ""
	err := p.ofLogin(ctx, account, a, func(ctx context.Context, token string) error {
		var perr error
		pay, _, perr = c.PaymentStatus(ctx, token, a.OrderNr)
		reading = ReadingOf(pay, perr)
		if reading != ReadingNeither || perr == nil && pay.State == yandex.PaymentCancelled {
			return nil
		}
		t, terr := c.Track(ctx, token, a.OrderNr)
		status = t.Status
		if errors.Is(terr, yandex.ErrUnauthorized) || errors.Is(terr, yandex.ErrSignedOut) {
			return terr
		}
		return nil
	})
	order := named("order", a.OrderNr)
	switch {
	case reading == ReadingPaid || status == "delivered":
		return accounts.AttemptPlaced, "Yandex Eats shows it paid", nil
	case pay.State == yandex.PaymentCancelled || status == "cancelled":
		return accounts.AttemptFailed, "Yandex Eats shows the order cancelled", nil
	case reading == ReadingUnpaid:
		return "", "", &Refusal{Verb: VerbResolve, Reason: order + " exists at Yandex Eats and is not paid",
			Advice: "Ask the person to pay or cancel it in the Yandex Eats app, then call resolve_order again."}
	// Recording that it was ordered never sends anything, so it needs no answer from Yandex.
	case ordered:
		return accounts.AttemptPlaced, "settled as ordered", nil
	case errors.Is(err, errOtherLogin):
		return "", "", otherLogin(a)
	case err != nil:
		return "", "", err
	}
	return "", "", &Refusal{Verb: VerbResolve, Reason: "Yandex Eats named " + order + " and does not show it cancelled, so it is not recorded as not ordered",
		Advice: "Try again shortly, or ask the person to look in the Yandex Eats app; call resolve_order with ordered if it is there or you cannot tell."}
}

func otherLogin(a accounts.Attempt) error {
	return &Refusal{Verb: VerbResolve, Reason: mayHaveGone(a) + ", and it was made with another Yandex login than the one linked now, whose orders prove nothing about it",
		Advice: "Do not order the same things here again. Ask the person to link the Yandex login that made that order, then call resolve_order again. " +
			"Once you know that the order went through, resolve_order with ordered works under any login."}
}

// nothingShows refuses while Yandex Eats shows an order that may be the attempt's: one that awaits
// payment, or one in the history. An answer that shows none proves nothing by itself.
func (p *Placer) nothingShows(ctx context.Context, account string, a accounts.Attempt) error {
	c := p.Preparer.Accounts.Client()
	var waiting *yandex.AwaitingOrder
	var found *yandex.Order
	var made string
	other, _ := ctx.Value(otherOrderKey{}).(string)
	// Sent once, the order can only have been made until the sending of it was over.
	from := a.StartedAt.Add(-clockSlack)
	to := a.StartedAt.Add(orDefault(p.SendTimeout, DefaultSendTimeout) + sendGrace + clockSlack)
	err := p.ofLogin(ctx, account, a, func(ctx context.Context, token string) (err error) {
		if waiting, err = c.AwaitingPayment(ctx, token, a.Total.Currency); err != nil {
			return err
		}
		history, _, err := c.History(ctx, token, "")
		if err != nil {
			return err
		}
		rec, err := p.Attempts.Get(account)
		if err != nil {
			return err
		}
		found, made, err = mayBeIt(ctx, c, token, a, rec.Attempts, history, span{from, to}, p.now(), other)
		return err
	})
	switch {
	case errors.Is(err, errOtherLogin):
		return otherLogin(a)
	case errors.Is(err, accounts.ErrExpired) || errors.Is(err, accounts.ErrNotLinked):
		return err
	case err != nil:
		return &Refusal{Verb: VerbResolve, Reason: "Yandex Eats could not be asked about that order",
			Advice: "Try again shortly, or call resolve_order with ordered: that never sends anything, and it is the safe choice when unsure."}
	}
	if waiting != nil && (waiting.CartID == "" || waiting.CartID == a.BasketID || waiting.StoreSlug == "" || waiting.StoreSlug == a.Store) {
		return &Refusal{Verb: VerbResolve, Reason: named("order", waiting.Number) + " awaits payment at Yandex Eats and may be that order",
			Advice: "Ask the person to pay or cancel it in the Yandex Eats app, then call resolve_order again."}
	}
	if found != nil {
		what := named("order", found.Number)
		if found.StoreName != "" {
			what += " from " + found.StoreName
		}
		if found.Total != nil {
			what += " for " + moneyText(*found.Total)
		}
		advice := "Ask the person to look at it, with order_history or track_order. If it is that order, or you cannot tell, " +
			"call resolve_order with ordered, which never sends anything."
		if yandex.CheckOrderNr(found.Number) == nil {
			advice += " Only if the person, having looked, says that it is a different order, call resolve_order again with not_ordered, " +
				"person_checked_app and other_order_number " + found.Number + "."
		}
		return &Refusal{Verb: VerbResolve, Reason: what + made + " is in Yandex Eats and may be that order", Advice: advice}
	}
	return nil
}

// clockSlack is how far Yandex's clock may be from this server's.
const clockSlack = 5 * time.Minute

// storeZone is the time zone of the stores, in which Yandex Eats words the dates of its order list.
var storeZone = time.FixedZone("Asia/Almaty", 5*60*60)

// span is a stretch of time.
type span struct{ from, to time.Time }

// madeAt reads when Yandex Eats says an order was made, as a stretch: a minute's rounding either side of
// a time, or the whole of a day given without one. A date that names no year is the latest such one that
// is not after now.
func madeAt(words string, now time.Time) (when span, layout string, ok bool) {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05-0700"} {
		if t, err := time.Parse(layout, words); err == nil {
			return span{t.Add(-time.Minute), t.Add(time.Minute)}, layout, true
		}
	}
	for layout, length := range map[string]time.Duration{"2 January 15:04": time.Minute, "2 January": 24 * time.Hour} {
		t, err := time.Parse(layout, words)
		if err != nil {
			continue
		}
		// Far enough back to find a 29 February.
		for year := now.In(storeZone).Year(); year > now.Year()-9; year-- {
			at := time.Date(year, t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, storeZone)
			if at.Day() == t.Day() && !at.After(now.Add(clockSlack)) {
				return span{at.Add(-time.Minute), at.Add(length)}, layout, true
			}
		}
	}
	return span{}, "", false
}

// noSuchOrder is Yandex saying that it has nothing to tell of an order, unlike a failure to ask.
func noSuchOrder(err error) bool {
	var status *yandex.StatusError
	return errors.Is(err, yandex.ErrNotTracked) || errors.As(err, &status) && status.Status == http.StatusNotFound
}

// mayBeIt gives the first order of a history, newest first, that no attempt holds and that may be a's,
// with words for when it was made: one made while a's may have been, from its store or for its total,
// or of which too little is told to rule it out. other is the number of an order the person says is
// not a's.
func mayBeIt(ctx context.Context, c *yandex.Client, token string, a accounts.Attempt, held []accounts.Attempt,
	history []yandex.Order, sent span, now time.Time, other string) (*yandex.Order, string, error) {
	for _, o := range history {
		if o.Number != "" && slices.ContainsFunc(held, func(x accounts.Attempt) bool { return x.OrderNr == o.Number }) {
			continue
		}
		asks := yandex.CheckOrderNr(o.Number) == nil
		when, layout, timed := madeAt(o.Date, now)
		if !timed && asks {
			details, err := c.OrderDetails(ctx, token, o.Number)
			if err != nil && !noSuchOrder(err) {
				return nil, "", err
			}
			when, layout, timed = madeAt(details.Date, now)
		}
		if timed && when.to.Before(sent.from) {
			break // and all that follow are older still
		}
		if timed && when.from.After(sent.to) || other != "" && o.Number == other {
			continue
		}
		made := ""
		switch {
		case !timed:
		case layout == "2 January":
			made = ", made on " + when.to.Add(-time.Hour).In(storeZone).Format("2006-01-02")
		default:
			made = ", made " + when.from.Add(time.Minute).UTC().Format("2006-01-02 15:04 UTC")
		}
		if !asks {
			return &o, made, nil
		}
		t, err := c.Track(ctx, token, o.Number)
		if err != nil && !noSuchOrder(err) {
			return nil, "", err
		}
		sameTotal := o.Total != nil && *o.Total == a.Total
		switch {
		case t.StoreSlug != "":
			if t.StoreSlug != a.Store && !sameTotal {
				continue
			}
		case o.StoreName == "" || a.StoreName == "" || strings.EqualFold(o.StoreName, a.StoreName):
		case !sameTotal && o.Total != nil && !timed:
			continue
		}
		return &o, made, nil
	}
	return nil, "", nil
}

// cleanEvidence is evidence on one line, without control characters, at most maxEvidence characters.
func cleanEvidence(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if r := []rune(s); len(r) > maxEvidence {
		s = string(r[:maxEvidence])
	}
	return s
}
