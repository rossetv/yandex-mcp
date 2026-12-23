package shop

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/rossetv/yandex-mcp/internal/wolt"
)

// Bill is a basket with what Yandex Eats says it costs to deliver to an address.
type Bill struct {
	Basket wolt.Basket
	// Priced is false when Yandex Eats would not give the bill: the fees are then shown in the app, and
	// Checkout is empty.
	Priced bool
	// Unlisted is true when the store no longer sells a line, so there is no bill to ask for.
	Unlisted bool
	// UnlistedLines are those lines.
	UnlistedLines []wolt.BasketItem
	// Err is why Yandex Eats gave no bill, when a failed request is why; it is for the caller to report.
	Err      error         `json:"-"`
	Checkout wolt.Checkout // Yandex Eats' rows, notes and total, as Yandex Eats labels them
	// Items is what the store says of the basket's lines, as read to price it.
	Items []wolt.Item `json:"-"`
	// Subtotal is the sum of the basket's line prices.
	Subtotal wolt.Money
	// SmallOrderKnown is true when the amount under which Yandex Eats adds a small order fee was read. Short
	// is how far Subtotal is below it, zero when there is no such fee. Yandex Eats takes an order under it.
	SmallOrderKnown bool
	SmallOrderBelow wolt.Money
	Short           wolt.Money
}

// setPrices puts the lines in the basket and works out again what follows from their prices.
func (b *Bill) setPrices(lines []wolt.BasketItem) {
	b.Basket.Items, b.Subtotal.Amount = lines, 0
	for _, l := range lines {
		b.Subtotal.Amount += l.Price
	}
	if b.SmallOrderKnown {
		b.Short.Amount = max(0, b.SmallOrderBelow.Amount-b.Subtotal.Amount)
	}
}

type storePageKey struct{}

// WithStorePage has Quote price with a store page the caller has just read for the same address, and
// not ask for it again when it is the basket's store.
func WithStorePage(ctx context.Context, info wolt.VenueInfo) context.Context {
	return context.WithValue(ctx, storePageKey{}, info)
}

// Quote prices the basket for delivery to addr, with no payment method. A basket with no currency
// takes the store's, and a line sold by weight takes the store's current price; the returned Bill
// carries both. A failure of Yandex Eats to give the bill or the small-order threshold leaves those parts unset and
// is not an error; a refused token or a cancelled context is returned, so the caller can refresh and
// try again.
func Quote(ctx context.Context, c *wolt.Client, tok string, b wolt.Basket, addr wolt.Address) (Bill, error) {
	bill := Bill{Basket: b, Subtotal: wolt.Money{Currency: b.Currency}}
	bill.setPrices(b.Items)
	if b.Slug == "" {
		return bill, nil
	}

	info, read := ctx.Value(storePageKey{}).(wolt.VenueInfo)
	var err error
	if !read || info.ID != b.VenueID {
		info, err = c.VenueDynamic(ctx, tok, b.Slug, addr.Lat, addr.Lon)
		if err != nil && fatal(ctx, err) {
			return bill, err
		}
	}
	// Yandex Eats' baskets page carries no currency; the store page does.
	if b.Currency == "" {
		if info.Currency == "" {
			bill.Err = err
			return bill, nil
		}
		b.Currency = info.Currency
		if b.Country == "" {
			b.Country = info.Country
		}
		bill.Basket, bill.Subtotal.Currency = b, b.Currency
	}
	if err == nil && info.SmallOrderBelow.Currency == b.Currency {
		bill.SmallOrderKnown, bill.SmallOrderBelow = true, info.SmallOrderBelow
		bill.Short.Currency = b.Currency
		bill.setPrices(b.Items)
	}

	if len(b.Items) == 0 {
		return bill, nil
	}
	ids := make([]string, 0, len(b.Items))
	for _, l := range b.Items {
		ids = append(ids, l.ID)
	}
	items, err := c.ItemsByID(ctx, tok, b.Slug, b.Currency, ids)
	if err != nil {
		if fatal(ctx, err) {
			return bill, err
		}
		bill.Err = err
		return bill, nil
	}
	bill.Items = items
	byID := make(map[string]wolt.Item, len(items))
	for _, it := range items {
		byID[it.ID] = it
	}
	// A basket keeps the price a line was added at, and Yandex Eats bills whatever price it is sent.
	b.Items = slices.Clone(b.Items)
	for i, l := range b.Items {
		if w := byID[l.ID].Weigh(l.Weighted); w != nil {
			b.Items[i].Price = wolt.WeightedPrice(w.PricePerKg, w.PurchasedGrams)
		}
	}
	bill.setPrices(b.Items)
	req := wolt.CheckoutRequest{
		Venue:          wolt.CheckoutVenue{ID: b.VenueID, Country: b.Country, Currency: b.Currency},
		Lat:            addr.Lat,
		Lon:            addr.Lon,
		DeliveryInfoID: addr.ID,
	}
	for _, l := range b.Items {
		it, ok := byID[l.ID]
		if !ok {
			bill.Unlisted = true
			bill.UnlistedLines = append(bill.UnlistedLines, l)
			continue
		}
		req.Items = append(req.Items, checkoutItem(l, it))
	}
	if bill.Unlisted {
		return bill, nil
	}
	co, err := c.CheckoutPreview(ctx, tok, req)
	if err != nil {
		if fatal(ctx, err) {
			return bill, err
		}
		bill.Err = err
		return bill, nil
	}
	// An answer with no total is no bill: it would read as an order that costs nothing.
	if co.Total.Amount <= 0 {
		return bill, nil
	}
	bill.Priced, bill.Checkout = true, co
	return bill, nil
}

func checkoutItem(l wolt.BasketItem, it wolt.Item) wolt.CheckoutItem {
	ci := wolt.CheckoutItem{
		ID: l.ID, Count: l.Count,
		BasePrice: it.Price.Amount, EndAmount: l.Price,
		CategoryIDs: it.CategoryIDs, AlcoholPermille: it.AlcoholPermille,
	}
	if ci.CategoryIDs == nil {
		ci.CategoryIDs = []string{}
	}
	if len(ci.CategoryIDs) > 0 {
		ci.CategoryID = ci.CategoryIDs[0]
	}
	if it.OriginalPrice != nil {
		ci.OriginalPrice = it.OriginalPrice.Amount
	}
	if len(it.Restrictions) > 0 {
		var rs []json.RawMessage
		if json.Unmarshal(it.Restrictions, &rs) == nil {
			ci.Restrictions = rs
		}
	}
	if len(l.Options) > 0 {
		var os []json.RawMessage
		if json.Unmarshal(l.Options, &os) == nil {
			ci.Options = os
		}
	}
	if w := it.Weigh(l.Weighted); w != nil {
		ci.Weighted, ci.BasePrice = w, w.PricePerKg
	}
	return ci
}

// fatal reports an error the caller must see: a refused token or a stopped context.
func fatal(ctx context.Context, err error) bool {
	return errors.Is(err, wolt.ErrUnauthorized) || errors.Is(err, wolt.ErrSignedOut) || ctx.Err() != nil
}
