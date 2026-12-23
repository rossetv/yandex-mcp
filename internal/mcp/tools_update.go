//go:build unported

package mcp

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

// maxUpdateLines bounds one request, so one call cannot become a flood of work at Yandex Eats.
const maxUpdateLines = 50

// UpdateLine is one change: set Quantity, or for an item sold by weight, Grams; one sold by weight but by the piece
// takes either. Quantity 0 removes the line.
type UpdateLine struct {
	ItemID   string `json:"item_id" jsonschema:"the item id from a search of this store"`
	Quantity *int   `json:"quantity,omitempty" jsonschema:"how many to have in the basket; 0 removes the line"`
	Grams    int    `json:"grams,omitempty" jsonschema:"for items sold by weight: the weight to have in the basket, in grams, a multiple of the item's grams_per_step"`
}

// UpdateIn is the input of update_basket.
type UpdateIn struct {
	Store string       `json:"store" jsonschema:"the store's slug, exactly as find_stores gave it in its store field"`
	Lines []UpdateLine `json:"lines" jsonschema:"the changes; lines not named stay as they are"`
}

type lineResult struct {
	ItemID string `json:"item_id"`
	Result string `json:"result"`
}

type updateOut struct {
	Store   string       `json:"store"`
	Results []lineResult `json:"results"`
	Basket  basketView   `json:"basket"`
}

var resultWords = map[shop.Result]string{
	shop.Added:        "added",
	shop.Updated:      "updated",
	shop.Removed:      "removed",
	shop.Unavailable:  "unavailable",
	shop.Capped:       "capped at the maximum",
	shop.NotFound:     "not found",
	shop.NeedsOptions: "needs options (add it in the Yandex Eats app)",
	shop.NeedsGrams:   "this item is sold by weight; give grams",
	shop.Invalid:      "invalid amount",
	shop.HasOptions: "not changed, it has chosen options: change it in the Yandex Eats app, " +
		"or set it to 0, which also drops the options, then set the amount for a plain one",
}

func registerUpdate(r *registry) {
	writeTool(r, "update_basket",
		"Set lines in the person's basket at one store: give each item's quantity (0 removes every line of it) or, for items sold by weight, grams. An item with sold_by_piece takes a quantity of pieces. "+
			"Lines not named stay. An amount above 0 does not change an item that has chosen options (picked in the Yandex Eats app). Prices come only from Yandex Eats. The answer says what happened to each line and shows the basket with Yandex Eats' bill. "+
			"It changes the basket only; the person reviews and pays in the Yandex Eats app.",
		true, updateBasket)
}

func updateBasket(ctx context.Context, c *Call, in UpdateIn) (any, string, error) {
	if len(in.Lines) == 0 {
		return nil, "", refuse("Say which items to change.")
	}
	if len(in.Lines) > maxUpdateLines {
		return nil, "", refuse("That is too many lines at once; send at most %d.", maxUpdateLines)
	}
	d := c.Deps()
	addr, ok, err := deliveryAddress(ctx, c)
	if err != nil {
		return nil, "", atStep("the delivery addresses", err)
	}
	if !ok {
		return nil, "", refuse("There is no delivery address on the Yandex account yet. Add one in the Yandex Eats app.")
	}

	// A line that cannot be sent as it is stays out of the request and is reported as an invalid amount.
	var req []shop.Line
	asked := make([]shop.Outcome, len(in.Lines))
	sent := make([]int, 0, len(in.Lines))
	for i, l := range in.Lines {
		asked[i] = shop.Outcome{ItemID: l.ItemID, Result: shop.Invalid}
		if l.Quantity == nil && l.Grams == 0 || l.Quantity != nil && l.Grams != 0 {
			continue
		}
		q := 0
		if l.Quantity != nil {
			q = *l.Quantity
		}
		req = append(req, shop.Line{ItemID: l.ItemID, Quantity: q, Grams: l.Grams})
		sent = append(sent, i)
	}

	var bill shop.Bill
	var outcomes []shop.Outcome
	wrote, unread := false, false
	err = c.Session(ctx, func(ctx context.Context, tok string) error {
		info, err := d.Wolt.VenueDynamic(ctx, tok, in.Store, addr.Lat, addr.Lon)
		if err != nil {
			return noSuchStore(atStep("the store page", err))
		}
		// A basket cannot be written without one.
		if info.Currency == "" {
			said := "The currency of this store is not known, so the basket was not changed. Change it in the Yandex Eats app."
			// A retry can get here after the first attempt wrote.
			if wrote {
				said = "The currency of this store is not known. Change the basket in the Yandex Eats app."
			}
			return errors.Join(refuse("%s", said), noCurrency{})
		}
		v := shop.Venue{ID: info.ID, Slug: in.Store, Currency: info.Currency}
		basket, outs, err := d.Shop.Update(ctx, tok, c.ID, v, req)
		// A retry meets the lines the first attempt already wrote, so it would call an added line updated.
		for i := range outs {
			if i < len(outcomes) && outcomes[i].Result.Changed() {
				outs[i] = outcomes[i]
			}
		}
		// An attempt that stopped before writing gives no outcomes and must not lose the earlier ones.
		if outs != nil {
			outcomes = outs
		}
		wrote = wrote || slices.ContainsFunc(outs, func(o shop.Outcome) bool { return o.Result.Changed() })
		if unread = errors.Is(err, shop.ErrNotReadBack); unread {
			bill = shop.Bill{Basket: basket, Subtotal: wolt.Money{Currency: basket.Currency}}
			return nil
		}
		if err != nil {
			return atStep("the basket change", err)
		}
		if basket.Currency == "" {
			basket.Currency = info.Currency
		}
		// Quote fails only for a refused token or a stopped call; the session refreshes and sets the same lines again.
		if bill, err = d.Shop.Quote(shop.WithStorePage(ctx, info), tok, basket, addr); err != nil {
			return atStep("the bill", err)
		}
		return nil
	})
	if err != nil {
		if wrote {
			err = maybeSaved(err, d.Site)
		}
		return nil, "", err
	}
	for i, o := range outcomes {
		if i < len(sent) {
			asked[sent[i]] = o
		}
	}
	logUnpriced(d, bill)
	return updateAnswer(ctx, c, in.Store, asked, bill, unread)
}

// noCurrency gives the log its cause for a store whose currency Yandex Eats does not say.
type noCurrency struct{}

func (noCurrency) Error() string { return "mcp: the store gave no currency" }

func (noCurrency) Cause() string { return "the store gave no currency" }

// maybeSaved adds to a failure after the write that the change may already be in the basket.
func maybeSaved(err error, site string) error {
	return maybeDone(err, site, "The change may already be saved; look with view_baskets before changing anything again.")
}

// maybeDone adds to a failure that what was sent may have taken effect all the same.
func maybeDone(err error, site, may string) error {
	if errors.Is(err, context.DeadlineExceeded) {
		err = errTimeout
	}
	return errors.Join(refuse("%s %s", problemText(err, site), may), err)
}

func updateAnswer(ctx context.Context, c *Call, store string, asked []shop.Outcome, b shop.Bill, unread bool) (any, string, error) {
	view, err := renderBill(c.Deps().Language, b)
	if err != nil {
		return nil, "", err
	}
	if unread {
		// No lines and no amounts would read as an empty basket, which invites sending the change again.
		view.Subtotal = Money{}
		view.Message = "The change was sent, but the basket could not be read back. Look with view_baskets before changing it again."
	}
	marked := []basketView{view}
	warning := markUnclear(ctx, c, marked)
	warning += markHeld(ctx, c, marked)
	view = marked[0]
	out := updateOut{Store: store, Results: make([]lineResult, len(asked)), Basket: view}
	said := "Basket at " + store + "."
	for i, o := range asked {
		w := resultWords[o.Result]
		if o.Result == shop.BetweenSteps {
			w = fmt.Sprintf("not changed: it is sold in steps of %d g; give a multiple of that in grams", o.GramsPerStep)
		}
		out.Results[i] = lineResult{ItemID: o.ItemID, Result: w}
		said += " " + shortened(o.ItemID) + ": " + w + "."
	}
	if view.Total != nil {
		said += " Total " + view.Total.String() + "."
	} else {
		said += " " + view.Message
	}
	return out, said + warning, nil
}
