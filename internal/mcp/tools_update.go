package mcp

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// maxUpdateLines bounds one request, so one call cannot become a flood of work at Yandex Eats.
const maxUpdateLines = 50

// UpdateLine is one change to a basket: a new line by ItemID, or a line the basket has by Line.
type UpdateLine struct {
	ItemID   string       `json:"item_id,omitempty" jsonschema:"the item id from a search of this store; give this or line, not both"`
	Line     string       `json:"line,omitempty" jsonschema:"the line id from view_baskets or update_basket, to change that line"`
	Quantity *int         `json:"quantity,omitempty" jsonschema:"how many the line is to hold; 0 removes it. Sold by weight: a count of steps of grams_per_step"`
	Options  yandex.Picks `json:"options,omitempty" jsonschema:"all of the line's choices, replacing any it has; an empty list takes none; leave out to keep them"`
}

// UpdateIn is the input of update_basket.
type UpdateIn struct {
	Store string       `json:"store" jsonschema:"the store's slug, exactly as find_stores gave it in its store field"`
	Lines []UpdateLine `json:"lines" jsonschema:"the changes; lines not named stay as they are"`
}

type lineResultText struct {
	Name   string `json:"name,omitempty"`
	Reason string `json:"reason,omitempty"` // may quote the store's names
	Words  string `json:"yandex_says,omitempty"`
}

type lineResult struct {
	ItemID string      `json:"item_id,omitempty"`
	Line   string      `json:"line,omitempty"`
	Result shop.Result `json:"result"`
	// Quantity is what the line holds; null when that is not known.
	Quantity *int `json:"quantity"`
	// QuantityBefore is what a line that was changed or removed held, or may have been.
	QuantityBefore *int           `json:"quantity_before,omitempty"`
	Options        []choiceOut    `json:"options,omitempty"`
	OptionsBefore  []choiceOut    `json:"options_before,omitempty"` // of a line whose choices were changed
	Groups         []groupOut     `json:"option_groups,omitempty"`  // the item's choices, when the line is refused over them
	Untrusted      lineResultText `json:"untrusted"`
	stepGrams      int            // of goods sold by weight
	repicked       bool           // the line's choices were changed
}

type updateOut struct {
	Store   string       `json:"store"`
	Results []lineResult `json:"results"`
	Basket  *basketView  `json:"basket"` // null when it could not be read
	Problem string       `json:"problem,omitempty"`
}

func registerUpdate(r *registry) {
	writeTool(r, "update_basket",
		"Set lines in the person's basket at one store; lines not named stay. Add with item_id, change or remove with line (or item_id when one "+
			"line holds it); quantity 0 removes; a new line with no quantity gets 1. A dish with choices needs options: [{group, option, count}] "+
			"from item_options. Ask the person about them first, never guess, never add a paid extra unasked. options replaces all of a line's "+
			"choices, so send the ones to keep too. The same dish with other choices is a separate line. Each line answers added, changed, removed, "+
			"unchanged, refused (with why) or unclear; unclear may or may not be made: never say it is done, look with view_baskets before sending again. "+
			"It only changes the basket; nothing is ordered or paid.",
		true, updateBasket)
}

func updateBasket(ctx context.Context, c *Call, in UpdateIn) (any, string, error) {
	if len(in.Lines) == 0 {
		return nil, "", refuse("Say which items to change.")
	}
	if len(in.Lines) > maxUpdateLines {
		return nil, "", refuse("That is too many lines at once; send at most %d.", maxUpdateLines)
	}
	_, at, err := deliveryPoint(ctx, c)
	if err != nil {
		return nil, "", err
	}
	req := make([]shop.Line, len(in.Lines))
	for i, l := range in.Lines {
		req[i] = shop.Line(l)
	}
	got, err := shop.Update(ctx, c.d.Accounts, c.ID, in.Store, at, req)
	if err != nil && !got.Sent {
		return nil, "", noSuchStore(err)
	}
	// A store that is not there reads as an empty basket, and its lines as refused over the menu.
	if !got.Sent && unknownStore(ctx, c, in.Store, at) {
		return nil, "", refuse(noStoreNamed)
	}

	out := updateOut{Store: shortened(in.Store), Results: make([]lineResult, len(got.Outcomes))}
	if err != nil {
		c.d.Log.Warn("mcp basket change stopped", "cause", causeClass(err))
		out.Problem = problemText(err, c.d.Site)
	}
	orders := ""
	// What was done is told even when an amount of the basket cannot be shown.
	if got.Bill != nil {
		view, err := renderBill(c.d.Host, *got.Bill)
		if err != nil {
			c.d.Log.Warn("mcp basket unshown", "cause", causeClass(err))
		} else {
			views := []basketView{view}
			orders = markOrders(ctx, c, views)
			out.Basket = &views[0]
		}
	}
	said := "Basket at " + out.Store + "."
	unclear := false
	for i, o := range got.Outcomes {
		res := lineResult{ItemID: shortened(o.ItemID), Line: shortened(o.Line), Result: o.Result, Quantity: o.Quantity,
			QuantityBefore: o.Was, stepGrams: o.StepGrams, repicked: o.Repicked,
			Untrusted: lineResultText{Name: shortened(o.Name), Reason: shortened(o.Reason), Words: shortened(o.Words)}}
		if res.Options, err = renderChoices(o.Options); err != nil {
			c.d.Log.Warn("mcp choices unshown", "cause", causeClass(err))
		}
		if res.OptionsBefore, err = renderChoices(o.OptionsBefore); err != nil {
			c.d.Log.Warn("mcp choices unshown", "cause", causeClass(err))
		}
		if res.Groups, err = groupViews(o.Groups); err != nil {
			c.d.Log.Warn("mcp choices unshown", "cause", causeClass(err))
		}
		out.Results[i] = res
		unclear = unclear || o.Result == shop.Unclear
		said += " " + outcomeSaid(i, res)
		if o.Result == shop.Added || o.Result == shop.Changed {
			said += linePrice(out.Basket, o.Line)
		}
	}
	if unclear {
		said += " An unclear change may or may not be made: do not say it is done, and look with view_baskets before sending it again."
	}
	switch b := out.Basket; {
	case b == nil:
		said += " The basket could not be read or shown, so look with view_baskets before changing anything again."
	case b.Total != nil:
		said += " Yandex Eats' whole basket comes to " + b.Total.String() + ", with delivery and fees." + basketNotes(*b) + underMinimum(*b) + warned(*b)
	default:
		said += " The basket is empty."
	}
	said += orders
	if out.Problem != "" {
		said += " The call stopped partway: " + out.Problem
	}
	return out, said, nil
}

// linePrice says what one line of the basket costs, so that the whole total is not taken for it. The line is
// named by its place in the basket, since its name is the store's words.
func linePrice(b *basketView, line string) string {
	if b == nil {
		return ""
	}
	i := slices.IndexFunc(b.Lines, func(l lineView) bool { return l.ID == line })
	if i < 0 {
		return ""
	}
	return fmt.Sprintf(" Line %d of basket.lines, with its choices, comes to %s.", i+1, b.Lines[i].Total)
}

// outcomeSaid words one line's result with no text of the store's.
func outcomeSaid(i int, r lineResult) string {
	said := fmt.Sprintf("Request %d: %s", i+1, strings.ToUpper(string(r.Result)))
	switch {
	case r.Result == shop.Refused:
		said += ", its reason is under untrusted"
		if len(r.Groups) > 0 {
			said += "; ask the person about the choices in option_groups"
		}
	case r.Untrusted.Reason != "":
		said += ", its reason is under untrusted"
		fallthrough
	default:
		if r.repicked && r.Result == shop.Changed {
			said += choicesChanged(r)
		}
		said += holds(r)
	}
	if r.QuantityBefore != nil {
		said += ", before it held " + r.counted(*r.QuantityBefore)
	}
	return said + "."
}

// choicesChanged points to the names, which are the store's words.
func choicesChanged(r lineResult) string {
	now, before := "are now those in options", "before were those in options_before"
	if len(r.Options) == 0 {
		now = "are now none"
	}
	if len(r.OptionsBefore) == 0 {
		before = "before were none"
	}
	return ", the line's choices " + now + ", and " + before
}

func holds(r lineResult) string {
	if r.Quantity == nil {
		return ", how many the line holds is unknown"
	}
	return ", the line holds " + r.counted(*r.Quantity)
}

// counted words a quantity, which for goods sold by weight counts steps and not pieces.
func (r lineResult) counted(n int) string {
	if r.stepGrams == 0 || n == 0 {
		return strconv.Itoa(n)
	}
	return fmt.Sprintf("%d g (%d steps of %d g)", n*r.stepGrams, n, r.stepGrams)
}
