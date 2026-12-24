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
			return Result{}, &Refusal{Verb: VerbResolve, Reason: "the order at this store" + waits(x) + "its outcome is being followed",
				Advice: adviceFor(x)}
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
				Advice: "Call resolve_order again no earlier than " + over.In(clockAt(p.Preparer.Accounts.Client().Host())).Format("15:04:05 UTC-07:00") + "."}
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

	to, outcome := accounts.AttemptPlaced, settledOrdered
	var others []string
	switch {
	case a.OrderNr != "":
		to, outcome, err = p.byNumber(ctx, account, a, ordered)
	case !ordered && !PersonChecked(ctx):
		err = &Refusal{Verb: VerbResolve, Reason: "Yandex Eats gave no number for that order, so only the person can tell that it was not made",
			Advice: "Ask them to look at their bank statement and at Yandex's message, and call resolve_order with not_ordered " +
				"once they have (person_checked_app). An order missing from order_history proves nothing."}
	case !ordered:
		to, outcome = accounts.AttemptFailed, "settled as not ordered"
		others, err = p.nothingShows(ctx, account, a)
	}
	if err != nil {
		return Result{}, err
	}
	// First, so that the cap cuts the words and not the numbers.
	if len(others) > 0 {
		ev = cleanEvidence("other orders, as the person says: " + strings.Join(others, ", ") + "; " + ev)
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
	// Recorded as ordered on the person's word, after a cancel that may yet have stopped it.
	if to == accounts.AttemptPlaced && cancelStood(a) && outcome == settledOrdered {
		res.Notes = append(res.Notes, a.Outcome)
	}
	return res, nil
}

const settledOrdered = "settled as ordered"

// byNumber settles by what Yandex says of the order it named: its payment, or where that says neither,
// its tracking. After a cancel that may have stopped the order, its being paid does not say that it goes
// ahead: the tracking does, or the person, who is asked to look before either outcome is recorded.
func (p *Placer) byNumber(ctx context.Context, account string, a accounts.Attempt, ordered bool) (accounts.AttemptState, string, error) {
	c := p.Preparer.Accounts.Client()
	var pay yandex.Payment
	var reading Reading
	status := ""
	err := p.ofLogin(ctx, account, a, func(ctx context.Context, token string) error {
		var perr error
		pay, _, perr = c.PaymentStatus(ctx, token, a.OrderNr)
		reading = ReadingOf(pay, perr)
		if reading == ReadingUnpaid || reading == ReadingPaid && !cancelStood(a) || perr == nil && pay.State == yandex.PaymentCancelled {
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
	cancelSent, checked := cancelStood(a), PersonChecked(ctx)
	charged := cancelSent && reading == ReadingPaid
	// mayBeCharged refuses until the person has looked, with what Yandex says of the payment.
	mayBeCharged := func(says string) (accounts.AttemptState, string, error) {
		return "", "", &Refusal{Verb: VerbResolve, Reason: "a cancel was sent for " + order + " and Yandex Eats " + says +
			", so it may have been cancelled and charged all the same",
			Advice: "Ask the person to look at their bank statement and at Yandex Eats, and to ask its support, then call " +
				"resolve_order with person_checked_app: ordered if the order goes ahead, not_ordered if it does not."}
	}
	switch {
	case pay.MaybeCharged:
		return accounts.AttemptFailed, cancelledCharged, nil
	case charged && status == "delivered":
		return accounts.AttemptPlaced, shownDelivered, nil
	case cancelSent && status == "cancelled", charged && !ordered && checked:
		return accounts.AttemptFailed, cancelledCharged, nil
	case charged && !checked:
		return mayBeCharged("shows it paid")
	case charged:
		return accounts.AttemptPlaced, settledOrdered, nil
	case reading == ReadingPaid || status == "delivered":
		return accounts.AttemptPlaced, shownPaid, nil
	case pay.State == yandex.PaymentCancelled || status == "cancelled":
		return accounts.AttemptFailed, "Yandex Eats shows the order cancelled", nil
	case reading == ReadingUnpaid:
		return "", "", &Refusal{Verb: VerbResolve, Reason: order + " exists at Yandex Eats and is not paid",
			Advice: "Ask the person to pay or cancel it in the Yandex Eats app, then call resolve_order again."}
	// Recording that it was ordered never sends anything, so it needs no answer from Yandex.
	// Asked, and told neither: after a cancel only the person can say, whichever the outcome.
	case cancelSent && (ordered || err == nil && ctx.Err() == nil) && !checked:
		return mayBeCharged("does not say what came of it")
	case cancelSent && !ordered && err == nil && ctx.Err() == nil:
		return accounts.AttemptFailed, cancelledCharged, nil
	case ordered:
		return accounts.AttemptPlaced, settledOrdered, nil
	case errors.Is(err, errOtherLogin):
		return "", "", p.otherLogin(a)
	case err != nil:
		return "", "", err
	}
	return "", "", &Refusal{Verb: VerbResolve, Reason: "Yandex Eats named " + order + " and does not show it cancelled, so it is not recorded as not ordered",
		Advice: "Try again shortly, or ask the person to look in the Yandex Eats app; call resolve_order with ordered if it is there or you cannot tell."}
}

func (p *Placer) otherLogin(a accounts.Attempt) error {
	return &Refusal{Verb: VerbResolve, Reason: p.mayHaveGone(a) + ", and it was made with another Yandex login than the one linked now, whose orders prove nothing about it",
		Advice: "Do not order the same things here again. Ask the person to link the Yandex login that made that order, then call resolve_order again. " +
			"Once you know that the order went through, resolve_order with ordered works under any login."}
}

// nothingShows refuses while Yandex Eats shows an order that may be the attempt's: one that awaits
// payment, or one in the history. An answer that shows none proves nothing by itself. others are the
// orders of the history passed over on the person's word.
func (p *Placer) nothingShows(ctx context.Context, account string, a accounts.Attempt) (others []string, err error) {
	c := p.Preparer.Accounts.Client()
	var last *yandex.LastOrder
	var found []candidate
	var whole bool
	saidOther, _ := ctx.Value(otherOrderKey{}).([]string)
	// Sent once, the order can only have been made until the sending of it was over.
	from := a.StartedAt.Add(-clockSlack)
	to := a.StartedAt.Add(orDefault(p.SendTimeout, DefaultSendTimeout) + sendGrace + clockSlack)
	err = p.ofLogin(ctx, account, a, func(ctx context.Context, token string) (err error) {
		if last, err = c.LastOrder(ctx, token, a.Total.Currency); err != nil {
			return err
		}
		var history []yandex.Order
		history, whole, err = historyBack(ctx, c, token, a.StartedAt, from, p.now())
		if err != nil {
			return err
		}
		// The history can be late: the last order may be this one, paid, and not listed yet.
		if last != nil && !last.Awaits && !slices.ContainsFunc(history, func(o yandex.Order) bool { return o.Number == last.Number }) {
			o := yandex.Order{Number: last.Number, StoreName: last.StoreName, Total: last.Total}
			// Its basket or store tells more than a name, which can be worded otherwise.
			if last.StoreSlug == a.Store || last.CartID != "" && last.CartID == a.BasketID {
				o.StoreName = a.StoreName
			}
			history = append(history, o)
		}
		rec, err := p.Attempts.Get(account)
		if err != nil {
			return err
		}
		found, others, err = mayBeIt(ctx, c, token, a, rec.Attempts, history, span{from, to}, saidOther)
		return err
	})
	var unasked *unaskedError
	switch {
	case errors.Is(err, errOtherLogin):
		return nil, p.otherLogin(a)
	case errors.Is(err, accounts.ErrExpired) || errors.Is(err, accounts.ErrNotLinked):
		return nil, err
	// A robot check or too many calls is about the login, not about that order.
	case errors.As(err, &unasked) && !yandex.HeldBack(err):
		said := slices.DeleteFunc(slices.Clone(saidOther), func(nr string) bool { return yandex.CheckOrderNr(nr) != nil })
		return nil, &Refusal{Verb: VerbResolve, Reason: "Yandex Eats lists order " + unasked.nr + ", which may be that order, and could not be asked about it",
			Advice: "Try again shortly. If it keeps failing, ask the person to look at it in the Yandex Eats app. If it is that order, or you cannot tell, " +
				"call resolve_order with ordered, which never sends anything. Only if the person, having looked, says that it is a different order, " +
				"call resolve_order again with not_ordered, person_checked_app and other_order_numbers " + strings.Join(append(said, unasked.nr), ", ") + "."}
	case err != nil:
		return nil, &Refusal{Verb: VerbResolve, Reason: "Yandex Eats could not be asked about that order",
			Advice: "Try again shortly, or call resolve_order with ordered: that never sends anything, and it is the safe choice when unsure."}
	}
	if last != nil && last.Awaits && (last.CartID == "" || last.CartID == a.BasketID || last.StoreSlug == "" || last.StoreSlug == a.Store) {
		return nil, &Refusal{Verb: VerbResolve, Reason: named("order", last.Number) + " awaits payment at Yandex Eats and may be that order",
			Advice: "Ask the person to pay or cancel it in the Yandex Eats app, then call resolve_order again."}
	}
	if len(found) == 0 {
		if !whole {
			return nil, &Refusal{Verb: VerbResolve, Reason: "Yandex Eats lists more orders since then than this server reads, so it cannot be told whether that order was made",
				Advice: "It stays unclear. If the person finds that order, or cannot tell, call resolve_order with ordered, which never sends anything."}
		}
		return others, nil
	}
	whats := make([]string, len(found))
	numbers, rulable := slices.Clone(others), true
	var stores []string
	for i, f := range found {
		whats[i] = named("order", f.order.Number)
		if f.order.StoreName != "" {
			stores = append(stores, whats[i]+" from "+f.order.StoreName)
		}
		if f.order.Total != nil {
			whats[i] += " for " + moneyText(*f.order.Total)
		}
		whats[i] += f.made
		numbers = append(numbers, f.order.Number)
		rulable = rulable && yandex.CheckOrderNr(f.order.Number) == nil
	}
	reason := whats[0] + " is in Yandex Eats and may be that order"
	it, different := "it", "it is a different order"
	if len(found) > 1 {
		reason = strings.Join(whats, "; and ") + " are in Yandex Eats, and any of them may be that order"
		it, different = "each of them", "each of them is a different order"
	}
	advice := "Ask the person to look at " + it + ", with order_history or track_order. If one is that order, or you cannot tell, " +
		"call resolve_order with ordered, which never sends anything."
	if rulable {
		advice += " Only if the person, having looked, says that " + different + ", call resolve_order again with not_ordered, " +
			"person_checked_app and other_order_numbers " + strings.Join(numbers, ", ") + "."
	}
	return nil, &Refusal{Verb: VerbResolve, Reason: reason, Quoted: strings.Join(stores, "; "), Advice: advice}
}

// clockSlack is how far Yandex's clock may be from this server's.
const clockSlack = 5 * time.Minute

// farOff is how far from the sending an order's date must be to rule out by itself one of the same
// store or total: the date may be read wrongly, or be that of the delivery.
const farOff = 24 * time.Hour

// span is a stretch of time.
type span struct{ from, to time.Time }

// madeAt reads when Yandex Eats says an order was made, as a stretch: a minute's rounding either side of
// a time, or the whole of a day given without one. A date that names no year is of the year that puts it
// nearest to sent, and is not read without a zone.
func madeAt(words string, sent time.Time, zone *time.Location) (when span, layout string, ok bool) {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05-0700"} {
		if t, err := time.Parse(layout, words); err == nil {
			return span{t.Add(-time.Minute), t.Add(time.Minute)}, layout, true
		}
	}
	if zone == nil {
		return span{}, "", false
	}
	for layout, length := range map[string]time.Duration{"2 January 15:04": time.Minute, "2 January": 24 * time.Hour} {
		t, err := time.Parse(layout, words)
		if err != nil {
			continue
		}
		var nearest time.Time
		// Far enough either way to find a 29 February.
		for year := sent.Year() - 8; year <= sent.Year()+8; year++ {
			at := time.Date(year, t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, zone)
			if at.Day() == t.Day() && (nearest.IsZero() || at.Sub(sent).Abs() < nearest.Sub(sent).Abs()) {
				nearest = at
			}
		}
		return span{nearest.Add(-time.Minute), nearest.Add(length)}, layout, true
	}
	return span{}, "", false
}

const (
	// historyPages bounds the pages of the history read for one unclear order.
	historyPages = 20
	// yearClear is how old an attempt can be for a date that names no year still to place an order before it.
	yearClear = 180 * 24 * time.Hour
)

// historyBack reads the history, newest first, to its end or to a page that ends farOff before from. whole
// is false where historyPages were read and neither was reached.
func historyBack(ctx context.Context, c *yandex.Client, token string, sent, from, now time.Time) (orders []yandex.Order, whole bool, err error) {
	cursor := ""
	for range historyPages {
		page, next, err := c.History(ctx, token, cursor)
		if err != nil {
			return nil, false, err
		}
		orders = append(orders, page...)
		if next == "" {
			return orders, true, nil
		}
		// The last of a page, so that an old order listed out of turn does not end the reading.
		if len(page) > 0 {
			when, layout, timed := madeAt(page[len(page)-1].Date, sent, yandex.StoreZone(c.Host()))
			if timed && when.to.Before(from.Add(-farOff)) && (strings.HasPrefix(layout, "2006") || now.Sub(sent) < yearClear) {
				return orders, true, nil
			}
		}
		cursor = next
	}
	return orders, false, nil
}

// noSuchOrder is Yandex saying that it has nothing to tell of an order, unlike a failure to ask.
func noSuchOrder(err error) bool {
	var status *yandex.StatusError
	return errors.Is(err, yandex.ErrNotTracked) || errors.As(err, &status) && status.Status == http.StatusNotFound
}

// candidate is an order of the history that may be the attempt's, with words for when it was made.
type candidate struct {
	order yandex.Order
	made  string
}

// unaskedError is a failure to ask about one order of the history.
type unaskedError struct {
	nr  string
	err error
}

func (e *unaskedError) Error() string { return "order: asking about a listed order: " + e.err.Error() }

func (e *unaskedError) Unwrap() error { return e.err }

// mayBeIt gives each order of a history that no attempt holds and that may be a's: one made while a's
// may have been; one made within farOff of that, from its store or for its total; or one of which too
// little is told to rule it out. An order whose number is in said, which the person says is not a's, is
// passed over and given in others.
func mayBeIt(ctx context.Context, c *yandex.Client, token string, a accounts.Attempt, held []accounts.Attempt,
	history []yandex.Order, sent span, said []string) (found []candidate, others []string, err error) {
	zone := yandex.StoreZone(c.Host())
	for _, o := range history {
		if o.Number != "" && slices.ContainsFunc(held, func(x accounts.Attempt) bool { return x.OrderNr == o.Number }) {
			continue
		}
		if o.Number != "" && slices.Contains(said, o.Number) {
			others = append(others, o.Number)
			continue
		}
		asks := yandex.CheckOrderNr(o.Number) == nil
		when, layout, timed := madeAt(o.Date, a.StartedAt, zone)
		if !timed && asks {
			details, err := c.OrderDetails(ctx, token, o.Number)
			if err != nil && !noSuchOrder(err) {
				return nil, nil, &unaskedError{o.Number, err}
			}
			when, layout, timed = madeAt(details.Date, a.StartedAt, zone)
		}
		if timed && (when.to.Before(sent.from.Add(-farOff)) || when.from.After(sent.to.Add(farOff))) {
			continue
		}
		whileSent := timed && !when.to.Before(sent.from) && !when.from.After(sent.to)
		made := ""
		switch {
		case !timed:
		case layout == "2 January":
			made = ", made on " + when.to.Add(-time.Hour).In(zone).Format("2006-01-02")
		default:
			made = ", made " + when.from.Add(time.Minute).In(clockAt(c.Host())).Format(ToldLayout)
		}
		if !asks {
			found = append(found, candidate{o, made})
			continue
		}
		t, err := c.Track(ctx, token, o.Number)
		if err != nil && !noSuchOrder(err) {
			return nil, nil, &unaskedError{o.Number, err}
		}
		sameTotal := o.Total != nil && *o.Total == a.Total
		switch {
		case t.StoreSlug != "":
			if t.StoreSlug != a.Store && !sameTotal {
				continue
			}
		case o.StoreName == "" || a.StoreName == "" || strings.EqualFold(o.StoreName, a.StoreName):
		case !sameTotal && o.Total != nil && !whileSent:
			continue
		}
		found = append(found, candidate{o, made})
	}
	return found, others, nil
}

// cleanEvidence is evidence on one line, without control characters, at most maxEvidence characters.
func cleanEvidence(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if r := []rune(s); len(r) > maxEvidence {
		s = string(r[:maxEvidence])
	}
	return s
}
