package shop

import (
	"context"
	"errors"

	"github.com/rossetv/yandex-mcp/internal/wolt"
)

// Venue names a store: its id, slug and currency, as the search gives them.
type Venue struct {
	ID       string
	Slug     string
	Currency string
}

var errNoVenue = errors.New("shop: the store needs an id, a slug and a currency")

// ErrNotReadBack means lines were written but Yandex Eats' next read did not list the basket.
var ErrNotReadBack = errors.New("shop: the basket could not be read back")

// FindBasket returns the basket at the venue, if there is one.
func FindBasket(baskets []wolt.Basket, venueID string) (wolt.Basket, bool) {
	for _, b := range baskets {
		if b.VenueID == venueID {
			return b, true
		}
	}
	return wolt.Basket{}, false
}

// Update sets the requested lines in the person's basket at the venue and returns the basket as
// Yandex Eats then holds it, with one outcome per request. It reads, merges, writes and re-reads under
// the lock of (account, venue), so two changes at once keep each other's lines. When nothing
// changed, nothing is written. Without a basket yet, the returned one is empty but for its venue.
// An error that comes with outcomes means those changes are, or may be, already saved.
func Update(ctx context.Context, c *wolt.Client, tok, account string, v Venue, req []Line) (wolt.Basket, []Outcome, error) {
	if v.ID == "" || v.Slug == "" || v.Currency == "" {
		return wolt.Basket{}, nil, errNoVenue
	}
	unlock := Lock(account, v.ID)
	defer unlock()

	baskets, err := c.Baskets(ctx, tok)
	if err != nil {
		return wolt.Basket{}, nil, err
	}
	cur, _ := FindBasket(baskets, v.ID)

	var ids []string
	seen := map[string]bool{}
	for _, r := range req {
		if r.Quantity > 0 || r.Grams > 0 {
			if !seen[r.ItemID] && wolt.CheckID(r.ItemID) == nil {
				seen[r.ItemID] = true
				ids = append(ids, r.ItemID)
			}
		}
	}
	items := map[string]wolt.Item{}
	found, err := c.ItemsByID(ctx, tok, v.Slug, v.Currency, ids)
	if err != nil {
		return wolt.Basket{}, nil, err
	}
	for _, it := range found {
		items[it.ID] = it
	}

	lines, outcomes := Merge(cur.Items, items, req)
	changed := false
	for _, o := range outcomes {
		changed = changed || o.Result.Changed()
	}
	if !changed {
		return orEmpty(cur, v), outcomes, nil
	}
	if err := c.WriteBasket(ctx, tok, v.ID, v.Currency, lines); err != nil {
		var unclear *wolt.TransientError
		if errors.As(err, &unclear) || ctx.Err() != nil {
			return wolt.Basket{}, outcomes, err
		}
		return wolt.Basket{}, nil, err
	}
	baskets, err = c.Baskets(ctx, tok)
	if err != nil {
		return wolt.Basket{}, outcomes, err
	}
	after, ok := FindBasket(baskets, v.ID)
	if !ok {
		// Yandex Eats drops an emptied basket; the store's name and link are known from before.
		cur.ID, cur.Total, cur.Items = "", "", nil
		after = cur
		if len(lines) > 0 {
			return orEmpty(after, v), outcomes, ErrNotReadBack
		}
	}
	return orEmpty(after, v), outcomes, nil
}

func orEmpty(b wolt.Basket, v Venue) wolt.Basket {
	if b.VenueID == "" {
		return wolt.Basket{VenueID: v.ID, Slug: v.Slug, Currency: v.Currency}
	}
	return b
}
