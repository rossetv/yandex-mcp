//go:build unported

package mcp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/order"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

func registerBasket(r *registry) {
	readTool(r, "view_baskets",
		"Show the person's open Yandex Eats baskets, or one store's: each line, Yandex Eats' exact bill for delivery to the chosen address, "+
			"Yandex Eats' notes, how much more would spare the small order fee, and a link that opens the store in the Yandex Eats app. "+
			"A basket under that amount can still be ordered: Yandex Eats adds the fee to the bill. "+
			"The person pays in the app.", viewBaskets)
	writeTool(r, "clear_baskets",
		"Empty and remove the person's Yandex Eats basket at one or more stores, or all of them. "+
			"Ask the person before using it.", true, clearBaskets)
}

// maxPriced bounds how many baskets one view_baskets call asks Yandex Eats to price, so the call fits its time.
var maxPriced = 5

// quoteTime bounds each basket's pricing, so that maxPriced slow ones still end inside the call.
var quoteTime = 5 * time.Second

const noFees = "Yandex Eats did not give the fees for this basket; they are shown in the Yandex Eats app."

type viewIn struct {
	Store string `json:"store,omitempty" jsonschema:"the store field from find_stores; leave out for every open basket"`
}

type lineView struct {
	ID        string    `json:"id"`
	Quantity  int       `json:"quantity"`
	Grams     int       `json:"grams,omitempty"` // by-weight lines: what is bought, all pieces together
	Price     Money     `json:"price,omitzero"`
	Available bool      `json:"available"`
	Untrusted Untrusted `json:"untrusted"` // the item's name
}

type rowView struct {
	Amount    Money     `json:"amount"`
	Original  *Money    `json:"original_amount,omitempty"`
	Untrusted Untrusted `json:"untrusted"` // Yandex Eats' label
}

// basketView is one basket as Claude sees it; the bill parts are empty when Yandex Eats gave no bill.
type basketView struct {
	StoreID  string      `json:"store_id"`
	Slug     string      `json:"slug"`
	Link     string      `json:"open_in_yandex"`
	Lines    []lineView  `json:"lines"`
	Subtotal Money       `json:"items_subtotal,omitzero"`
	Priced   bool        `json:"priced"`
	Bill     []rowView   `json:"bill,omitempty"`
	Total    *Money      `json:"total,omitempty"`
	Notes    []Untrusted `json:"notes,omitempty"` // Yandex Eats' notes, such as a small order fee
	// Yandex Eats adds a small order fee to a basket under SmallOrderBelow; Short is what would spare it, zero when none is added.
	SmallOrderBelow *Money    `json:"small_order_fee_below,omitempty"`
	Short           *Money    `json:"add_to_avoid_small_order_fee,omitempty"`
	Message         string    `json:"message,omitempty"`
	Untrusted       Untrusted `json:"untrusted"`         // the store's name
	Warning         string    `json:"warning,omitempty"` // an earlier order stands in the way of paying
	basketID        string    // Yandex Eats' id of the basket
}

// renderBill shows a priced basket the way view_baskets does; lang is Yandex Eats' language for the link.
func renderBill(lang string, b shop.Bill) (basketView, error) {
	bk := b.Basket
	v := basketView{basketID: bk.ID, StoreID: bk.VenueID, Slug: bk.Slug, Priced: b.Priced, Lines: []lineView{},
		Link:      storeLink(lang, wolt.Store{Country: bk.Country, City: bk.CitySlug, Slug: bk.Slug}),
		Untrusted: Untrusted{Name: shortened(bk.Name)}}
	var err error
	// An amount in a currency of unknown decimals is left out, not guessed.
	_, known := wolt.CurrencyExponent(bk.Currency)
	for _, l := range bk.Items {
		if wolt.CheckID(l.ID) != nil {
			continue
		}
		gone := slices.ContainsFunc(b.UnlistedLines, func(u wolt.BasketItem) bool { return u.ID == l.ID })
		lv := lineView{ID: l.ID, Quantity: l.Count, Available: l.Available && !gone, Untrusted: Untrusted{Name: shortened(l.Name)}}
		if l.Weighted != nil {
			lv.Grams = l.Weighted.PurchasedGrams
			if l.Count == 1 && l.Weighted.Count > 1 {
				lv.Quantity = l.Weighted.Count
			}
		}
		if known {
			if lv.Price, err = money(wolt.Money{Amount: l.Price, Currency: bk.Currency}); err != nil {
				return basketView{}, err
			}
		}
		v.Lines = append(v.Lines, lv)
	}
	if !known {
		v.Priced = false
		v.Message = "Amounts are not shown: the currency of this basket is unknown here. The Yandex Eats app shows them."
		if b.Err != nil {
			v.unpriced(b)
		}
		return v, nil
	}
	if v.Subtotal, err = money(b.Subtotal); err != nil {
		return basketView{}, err
	}
	if b.SmallOrderKnown {
		min, err := money(b.SmallOrderBelow)
		if err != nil {
			return basketView{}, err
		}
		short, err := money(b.Short)
		if err != nil {
			return basketView{}, err
		}
		v.SmallOrderBelow, v.Short = &min, &short
	}
	if !b.Priced {
		switch {
		case len(bk.Items) == 0:
			v.Message = "The basket is empty now, so there are no fees."
		case b.Unlisted:
			what := "an item"
			var ids, names []string
			for _, l := range b.UnlistedLines {
				if wolt.CheckID(l.ID) == nil {
					ids, names = append(ids, "item "+l.ID), append(names, l.Name)
				}
			}
			if len(ids) > 0 {
				what = strings.Join(ids, " and ")
				v.Untrusted.Text = shortened(strings.Join(names, "; "))
			}
			v.Message = "The store no longer sells " + what + " in this basket, so there are no fees to show; remove that line to see them."
			if v.Untrusted.Text != "" {
				v.Message += " The name is in the untrusted part."
			}
		case b.Err != nil:
			v.unpriced(b)
		default:
			v.Message = noFees
		}
		return v, nil
	}
	for _, r := range b.Checkout.Rows {
		rv := rowView{Untrusted: Untrusted{Text: shortened(r.Label)}}
		if rv.Amount, err = money(r.Amount); err != nil {
			return basketView{}, err
		}
		if r.Original != nil {
			o, err := money(*r.Original)
			if err != nil {
				return basketView{}, err
			}
			rv.Original = &o
		}
		v.Bill = append(v.Bill, rv)
	}
	total, err := money(b.Checkout.Total)
	if err != nil {
		return basketView{}, err
	}
	v.Total = &total
	for _, t := range b.Checkout.Toasts {
		v.Notes = append(v.Notes, Untrusted{Text: shortened(t.Text)})
	}
	return v, nil
}

// basketStep marks a failed request of a basket tool, whose answer says nothing of orders.
type basketStep struct{ error }

func (e basketStep) Unwrap() error { return e.error }

// atStep names what Yandex Eats was asked for when a request failed, for the person and the log. Only a
// definite refusal is called one.
func atStep(step string, err error) error {
	at := basketStep{&order.StepError{Step: step, Err: err}}
	var st *wolt.StatusError
	if !errors.As(err, &st) {
		return at
	}
	said := fmt.Sprintf("Yandex Eats refused the request for %s (status %d).", step, st.Status)
	if woltReason(at) != "" {
		said += " Yandex Eats' own reason is in the untrusted part."
	}
	return errors.Join(refuse("%s", said), at)
}

// billFailure is b.Err with the request that failed: only the store page leaves a basket with no currency.
func billFailure(b shop.Bill) *order.StepError {
	if b.Basket.Currency == "" {
		return &order.StepError{Step: "the store page", Err: b.Err}
	}
	return &order.StepError{Step: "the bill", Err: b.Err}
}

// unpriced says which request left the basket without a bill, with Yandex Eats' own words kept apart from ours.
func (v *basketView) unpriced(b shop.Bill) {
	at := billFailure(b)
	lacks := "fees"
	if b.Basket.Currency == "" {
		lacks = "prices"
	}
	said := "Yandex Eats did not answer properly when asked for " + at.Step
	var st *wolt.StatusError
	if errors.As(at, &st) {
		said = fmt.Sprintf("Yandex Eats refused the request for %s (status %d)", at.Step, st.Status)
	}
	v.Message = said + ", so the " + lacks + " of this basket could not be read; the Yandex Eats app shows them."
	if why := woltReason(at); why != "" {
		v.Untrusted.Text = why
		v.Message += " Yandex Eats' own reason is in the untrusted part."
	}
}

// logUnpriced records a failed bill, which the call itself answers as a success.
func logUnpriced(d *Deps, b shop.Bill) {
	if b.Err != nil {
		d.Log.Warn("mcp basket unpriced", "cause", causeClass(billFailure(b)))
	}
}

// plainBasket reports whether Yandex Eats' store id and slug for a basket are of the shape other tools take.
func plainBasket(b wolt.Basket) bool {
	return wolt.CheckID(b.VenueID) == nil && wolt.CheckSlug(b.Slug) == nil
}

// matchesStore reports whether the basket is at the store a person named by id or slug.
func matchesStore(b wolt.Basket, store string) bool {
	return store != "" && (b.VenueID == store || strings.EqualFold(b.Slug, store))
}

// deliveryAddress is the chosen address, or the first saved one when none is chosen; ok is false with none.
func deliveryAddress(ctx context.Context, c *Call) (addr wolt.Address, ok bool, err error) {
	ch, err := c.Deps().Accounts.Addresses(ctx, c.ID)
	if err != nil {
		return wolt.Address{}, false, err
	}
	for _, a := range ch.Addresses {
		if a.ID == ch.ChosenID {
			return a, true, nil
		}
	}
	if len(ch.Addresses) > 0 {
		return ch.Addresses[0], true, nil
	}
	return wolt.Address{}, false, nil
}

type viewOut struct {
	Baskets []basketView `json:"baskets"`
}

func viewBaskets(ctx context.Context, c *Call, in viewIn) (any, string, error) {
	addr, haveAddr, err := deliveryAddress(ctx, c)
	if err != nil {
		return nil, "", atStep("the delivery addresses", err)
	}
	d := c.Deps()
	out := viewOut{Baskets: []basketView{}}
	priced, skipped, late := 0, 0, 0
	err = c.Session(ctx, func(ctx context.Context, tok string) error {
		out.Baskets = out.Baskets[:0]
		priced, skipped, late = 0, 0, 0
		all, err := d.Wolt.Baskets(ctx, tok)
		if err != nil {
			return atStep("the baskets", err)
		}
		for _, b := range all {
			if in.Store != "" && !matchesStore(b, in.Store) || !plainBasket(b) {
				continue
			}
			var bill shop.Bill
			_, known := wolt.CurrencyExponent(b.Currency)
			// An empty currency is not an unknown one: the quote takes the store's.
			priceable := known || b.Currency == ""
			capped := priceable && haveAddr && priced >= maxPriced
			slow := false
			// A basket started too late would end the call, and the whole answer with it.
			deadline, bounded := ctx.Deadline()
			short := priceable && haveAddr && !capped && bounded && time.Until(deadline) < quoteTime+quoteTime/5
			if priceable && haveAddr && !capped && !short {
				priced++
				qctx, cancel := context.WithTimeout(ctx, quoteTime)
				bill, err = d.Shop.Quote(qctx, tok, b, addr)
				// Read before cancel; an answer that stalls partway fails without naming the deadline.
				timedOut := qctx.Err() != nil
				cancel()
				// Only this basket's time ran out: the call's own end and a refused token still stop all.
				slow = err != nil && timedOut && ctx.Err() == nil &&
					!errors.Is(err, wolt.ErrUnauthorized) && !errors.Is(err, wolt.ErrSignedOut)
				if err != nil && !slow {
					return err
				}
			} else {
				bill = shop.Bill{Basket: b, Subtotal: wolt.Money{Currency: b.Currency}}
				for _, l := range b.Items {
					bill.Subtotal.Amount += l.Price
				}
			}
			logUnpriced(d, bill)
			v, err := renderBill(d.Language, bill)
			if err != nil {
				return err
			}
			switch {
			case slow && bill.Basket.Currency == "":
				v.Message = "Yandex Eats did not answer in time, so the prices of this basket could not be read; the Yandex Eats app shows them."
			case slow:
				v.Message = noFees
			case short:
				late++
				v.Message = "Not priced here: this call was running out of time; ask for this store alone to see its bill."
			case capped:
				skipped++
				v.Message = "Not priced here, to keep the answer short; ask for this store alone to see its bill."
			case priceable && !haveAddr && len(b.Items) > 0:
				v.Message = "There is no saved delivery address, so the fees are not worked out; add one in the Yandex Eats app."
			}
			out.Baskets = append(out.Baskets, v)
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	if len(out.Baskets) == 0 && in.Store != "" && haveAddr && unknownStore(ctx, c, in.Store, addr) {
		return nil, "", refuse(noStoreNamed)
	}
	switch n := len(out.Baskets); {
	case n == 0 && in.Store != "":
		return out, "There is no open basket at that store.", nil
	case n == 0:
		return out, "There are no open baskets.", nil
	default:
		said := fmt.Sprintf("%d open basket(s). Yandex Eats' own bill rows and notes are under each; the person pays in the Yandex Eats app.", n)
		// Next to the words about paying, so the two are read together.
		said += markUnclear(ctx, c, out.Baskets)
		said += markHeld(ctx, c, out.Baskets)
		if skipped > 0 {
			said += fmt.Sprintf(" Only %d were priced to keep the call short; ask for a store by itself to price another.", priced)
		}
		if late > 0 {
			said += fmt.Sprintf(" %d basket(s) were not priced because the call was running out of time; ask for a store by itself to price it.", late)
		}
		return out, said, nil
	}
}

// markUnclear warns on each basket already ordered, or at a store where an order may have gone through,
// so it is not paid for twice, and gives the same words for the answer's text.
func markUnclear(ctx context.Context, c *Call, baskets []basketView) string {
	d := c.Deps()
	if d.Orders == nil || len(baskets) == 0 {
		return ""
	}
	ids := make([]string, 0, 2*len(baskets))
	for _, b := range baskets {
		ids = append(ids, b.StoreID, b.basketID)
	}
	warnings, err := d.Orders.Unclear(ctx, c.ID, ids...)
	if err != nil {
		d.Log.Warn("mcp earlier orders unread", "cause", causeClass(err))
		const unchecked = "Whether this basket was already ordered, or an earlier order at this store is unclear, could not be checked: look in the Yandex Eats order history before " +
			"paying for this basket in the Yandex Eats app or ordering it again."
		for i := range baskets {
			baskets[i].Warning = unchecked
		}
		return " " + unchecked
	}
	said := ""
	for i, b := range baskets {
		var warns []string
		// The basket's own warning is whole as it is.
		if w := warnings[b.basketID]; w != "" {
			warns = append(warns, w)
		}
		if w := warnings[b.StoreID]; w != "" {
			warns = append(warns, w+" Do this before paying for this basket in the Yandex Eats app or ordering it again.")
		}
		if len(warns) > 0 {
			baskets[i].Warning = strings.Join(warns, " ")
			said += " WARNING for the basket at " + shortened(b.Slug) + ": " + baskets[i].Warning
		}
	}
	return said
}

// markHeld adds, where ordering is off for the person and held, that an earlier order may have gone through.
func markHeld(ctx context.Context, c *Call, baskets []basketView) string {
	d := c.Deps()
	if d.Ordering {
		if set, err := c.Settings(ctx); err != nil || set.Ordering {
			return ""
		}
	}
	held := heldWords(c)
	if held == "" {
		return ""
	}
	for i := range baskets {
		baskets[i].Warning = strings.TrimSpace(baskets[i].Warning + " " + held)
	}
	return " " + held
}

// heldWords says why ordering is held for the caller, or "". Finding out reads every record, so it is only
// for an answer where ordering is off for the person.
func heldWords(c *Call) string {
	d := c.Deps()
	var held *accounts.HeldError
	if d.OrderingHeld == nil || !errors.As(d.OrderingHeld(c.ID), &held) {
		return ""
	}
	words := "An earlier record on this server could not be read, so an order made here before may have gone through: " +
		"check the Yandex Eats order history before paying or ordering again."
	if !d.Ordering {
		return words
	}
	when := "once its file can be checked"
	if !held.Until.IsZero() {
		when = "from " + held.UntilText()
	}
	return words + " Ordering can be turned on " + when + "."
}

type clearIn struct {
	Stores []string `json:"stores,omitempty" jsonschema:"the store field from find_stores of each store whose basket to remove; not with all"`
	All    bool     `json:"all,omitempty" jsonschema:"remove every open basket"`
}

type clearedView struct {
	StoreID   string    `json:"store_id"`
	Untrusted Untrusted `json:"untrusted"` // the store's name
}

type clearOut struct {
	Cleared  []clearedView `json:"cleared"`
	NoBasket []string      `json:"no_basket_at,omitempty"`   // named stores that had no open basket
	Unknown  []string      `json:"unknown_stores,omitempty"` // named stores that Yandex Eats does not know
	Left     []Untrusted   `json:"left,omitempty"`           // names of stores whose basket appeared while clearing and was not cleared
}

func clearBaskets(ctx context.Context, c *Call, in clearIn) (any, string, error) {
	if !in.All && len(in.Stores) == 0 {
		return nil, "", refuse("Say which stores to clear, or set all to clear every basket.")
	}
	if in.All && len(in.Stores) > 0 {
		return nil, "", refuse("Give either stores or all, not both.")
	}
	out := clearOut{Cleared: []clearedView{}}
	err := c.Session(ctx, func(ctx context.Context, tok string) error {
		out = clearOut{Cleared: []clearedView{}}
		// The baskets are read twice: first to know which stores to lock, then under the locks,
		// so one made in between is not missed.
		all, err := c.Deps().Wolt.Baskets(ctx, tok)
		if err != nil {
			return atStep("the baskets", err)
		}
		var venues []string
		for _, b := range all {
			if in.All || slicesAny(in.Stores, b) {
				venues = append(venues, b.VenueID)
			}
		}
		// In a fixed order, so two clears of the same stores cannot wait on each other.
		slices.Sort(venues)
		venues = slices.Compact(venues)
		for _, v := range venues {
			defer shop.Lock(c.ID, v)()
		}
		if all, err = c.Deps().Wolt.Baskets(ctx, tok); err != nil {
			return atStep("the baskets", err)
		}
		var ids []string
		for _, b := range all {
			if in.All || slicesAny(in.Stores, b) {
				if !slices.Contains(venues, b.VenueID) {
					// Made after the stores were locked: not cleared without its lock.
					out.Left = append(out.Left, Untrusted{Name: shortened(b.Name)})
					continue
				}
				ids = append(ids, b.ID)
				out.Cleared = append(out.Cleared, clearedView{StoreID: b.VenueID, Untrusted: Untrusted{Name: shortened(b.Name)}})
			}
		}
		if !in.All {
			for _, s := range in.Stores {
				if !anyBasketAt(all, s) {
					out.NoBasket = append(out.NoBasket, shortened(s))
				}
			}
		}
		if err := c.Deps().Wolt.DeleteBaskets(ctx, tok, ids); err != nil {
			var st *wolt.StatusError
			definite := errors.As(err, &st) || errors.Is(err, wolt.ErrUnauthorized)
			err = atStep("the basket removal", err)
			if !definite {
				err = maybeDone(err, c.Deps().Site, "The baskets may already be removed; look with view_baskets before clearing again.")
			}
			return err
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	note := ""
	if n := len(out.Left); n > 0 {
		note = fmt.Sprintf(" %d basket(s) appeared while clearing and were left; ask again to clear them.", n)
	}
	// Looked up after the session, whose retry would otherwise forget what was cleared.
	if len(out.NoBasket) > 0 {
		if addr, ok, err := deliveryAddress(ctx, c); err == nil && ok {
			for _, s := range out.NoBasket[:min(len(out.NoBasket), maxPriced)] {
				if unknownStore(ctx, c, s, addr) {
					out.Unknown = append(out.Unknown, s)
				}
			}
		}
	}
	if len(out.Unknown) > 0 {
		note += " Yandex Eats knows no store by a name in unknown_stores. " + noStoreNamed
	}
	if len(out.Cleared) == 0 && len(out.Unknown) > 0 && len(out.Unknown) == len(out.NoBasket) {
		return out, "Nothing was cleared." + note, nil
	}
	if len(out.Cleared) == 0 {
		return out, "Nothing was cleared: there was no open basket there." + note, nil
	}
	return out, fmt.Sprintf("Cleared %d basket(s); the names are in the answer.", len(out.Cleared)) + note, nil
}

// unknownStore reports whether Yandex Eats knows no store by this name. An id, or a lookup that fails
// some other way, says nothing.
func unknownStore(ctx context.Context, c *Call, store string, addr wolt.Address) bool {
	if wolt.CheckID(store) == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, quoteTime)
	defer cancel()
	err := c.Session(ctx, func(ctx context.Context, tok string) error {
		_, err := c.Deps().Wolt.VenueDynamic(ctx, tok, strings.ToLower(store), addr.Lat, addr.Lon)
		return err
	})
	return isNotFound(err) || errors.Is(err, wolt.ErrInvalidID)
}

func slicesAny(stores []string, b wolt.Basket) bool {
	for _, s := range stores {
		if matchesStore(b, s) {
			return true
		}
	}
	return false
}

func anyBasketAt(all []wolt.Basket, store string) bool {
	for _, b := range all {
		if matchesStore(b, store) {
			return true
		}
	}
	return false
}
