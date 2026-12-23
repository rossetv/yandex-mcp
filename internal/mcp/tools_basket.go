package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

func registerBasket(r *registry) {
	readTool(r, "view_baskets",
		"Show the person's open Yandex Eats baskets, or one store's: each line with its choices and warnings, and Yandex Eats' own bill for "+
			"delivery to the chosen address (items, charges such as a bag, delivery, service fee, discount, total), what would lower a fee where "+
			"Yandex says, and a link that opens that store's checkout in Yandex Eats. By default the person reviews and pays there.", viewBaskets)
	writeTool(r, "clear_baskets",
		"Empty the person's Yandex Eats basket at one or more stores, or all of them. Ask the person before using it.", true, clearBaskets)
}

type viewIn struct {
	Store string `json:"store,omitempty" jsonschema:"the store field from find_stores; leave out for every open basket"`
}

// choiceOut is one choice a basket line holds, named by the ids update_basket takes.
type choiceOut struct {
	Group     string     `json:"group"`
	Option    string     `json:"option"`
	Count     int        `json:"count"`
	Adds      *Money     `json:"price_added,omitempty"` // to one of the item, all its counts together
	Untrusted choiceText `json:"untrusted"`
}

type choiceText struct {
	Group string `json:"group,omitempty"`
	Name  string `json:"name,omitempty"`
}

type lineText struct {
	Name     string   `json:"name"`
	Warnings []string `json:"warnings,omitempty"`
}

type lineView struct {
	ID          string      `json:"line"`
	ItemID      string      `json:"item_id"`
	Quantity    int         `json:"quantity"`
	Grams       int         `json:"grams,omitempty"` // by-weight lines: what is bought, all steps together
	UnitPrice   Money       `json:"unit_price"`
	Total       Money       `json:"total"`
	Options     []choiceOut `json:"options,omitempty"`
	Available   bool        `json:"available"`
	HasWarnings bool        `json:"has_warnings,omitempty"`
	Restricted  bool        `json:"age_restricted,omitempty"`
	NeedsDocs   bool        `json:"courier_checks_document,omitempty"`
	Untrusted   lineText    `json:"untrusted"`
}

type chargeView struct {
	Kind      yandex.ChargeKind `json:"kind"`
	Amount    Money             `json:"amount"`
	Untrusted Untrusted         `json:"untrusted"` // Yandex Eats' label
}

type savingView struct {
	Spend        Money `json:"add_goods_worth"`
	DeliveryCost Money `json:"delivery_then_costs"`
}

type basketText struct {
	Name       string   `json:"name"`
	Violations []string `json:"yandex_notes,omitempty"`
	ServiceFee []string `json:"service_fee_terms,omitempty"`
}

// basketView is one basket as Claude sees it. Every amount is Yandex Eats' own.
type basketView struct {
	Slug        string       `json:"store"`
	Kind        yandex.Kind  `json:"kind,omitempty"`
	Link        string       `json:"open_in_yandex,omitempty"`
	Lines       []lineView   `json:"lines"`
	Subtotal    *Money       `json:"items_subtotal,omitempty"`
	Charges     []chargeView `json:"charges,omitempty"`
	Discount    *Money       `json:"discount,omitempty"`
	Total       *Money       `json:"total,omitempty"`
	MinOrder    *Money       `json:"minimum_order,omitempty"`
	CheaperWith *savingView  `json:"cheaper_delivery,omitempty"`
	// BelowMinimum says, in our own words, how much more goods the store asks for.
	BelowMinimum string `json:"below_minimum,omitempty"`
	Unchecked    string `json:"not_checked,omitempty"`
	// NotListed says what the basket holds beside its lines.
	NotListed string `json:"not_listed,omitempty"`
	// PricesNote is Yandex's word, of no one line, that prices in the basket were updated.
	PricesNote string     `json:"prices_note,omitempty"`
	Untrusted  basketText `json:"untrusted"`
	Warning    string     `json:"warning,omitempty"` // an earlier order stands in the way of paying
	cartID     string
}

// checkoutLink opens a store's checkout on the Yandex Eats site.
func checkoutLink(host, slug string) string {
	return "https://" + host + "/checkout?" + url.Values{"placeSlug": {slug}}.Encode()
}

func renderChoices(choices []shop.Choice) ([]choiceOut, error) {
	var out []choiceOut
	for _, ch := range choices {
		adds, err := moneyOf(ch.Adds)
		if err != nil {
			return nil, err
		}
		out = append(out, choiceOut{Group: ch.Group, Option: ch.Option, Count: ch.Count, Adds: adds,
			Untrusted: choiceText{Group: shortened(ch.GroupName), Name: shortened(ch.Name)}})
	}
	return out, nil
}

// renderBill shows a priced basket the way view_baskets does.
func renderBill(host string, b shop.Bill) (basketView, error) {
	v := basketView{Slug: b.Slug, cartID: b.ID, Kind: b.Kind, Link: checkoutLink(host, b.Slug), Lines: []lineView{}, Unchecked: b.Unchecked,
		Untrusted: basketText{Name: shortened(b.StoreName)}}
	if b.PricesUpdated {
		v.PricesNote = pricesUpdated
	}
	if b.Combos {
		v.NotListed = comboHeld
	}
	if len(b.Lines) == 0 && !b.Combos {
		return v, nil
	}
	var errs []error
	amount := func(m yandex.Money) Money {
		out, err := money(m)
		errs = append(errs, err)
		return out
	}
	for _, l := range b.Lines {
		lv := lineView{ID: l.ID, ItemID: l.ItemID, Quantity: l.Quantity, UnitPrice: amount(l.UnitPrice), Total: amount(l.Total),
			Available: l.Available, Restricted: l.Adult, NeedsDocs: l.NeedsDocs, Untrusted: lineText{Name: shortened(l.Name)}}
		if l.Weight != nil {
			lv.Grams = l.Quantity * l.Weight.StepGrams
		}
		picked := make([]shop.Choice, len(l.Picks))
		for i, p := range l.Picks {
			picked[i] = shop.Choice{Group: p.GroupID, Option: p.OptionID, Count: p.Count}
			if i < len(l.PickNames) {
				picked[i].Name = l.PickNames[i]
			}
		}
		if i := slices.IndexFunc(b.Checks, func(c shop.Check) bool { return c.Line == l.ID }); i >= 0 {
			check := b.Checks[i]
			picked = check.Choices
			lv.Available = lv.Available && !check.Unavailable
			lv.HasWarnings = len(check.Warnings) > 0
			for _, w := range check.Warnings {
				lv.Untrusted.Warnings = append(lv.Untrusted.Warnings, shortened(w))
			}
		}
		options, err := renderChoices(picked)
		errs = append(errs, err)
		lv.Options = options
		v.Lines = append(v.Lines, lv)
	}
	for _, x := range b.Charges {
		v.Charges = append(v.Charges, chargeView{Kind: x.Kind, Amount: amount(x.Amount), Untrusted: Untrusted{Text: shortened(x.Title)}})
	}
	subtotal, total := amount(b.Subtotal), amount(b.Total)
	v.Subtotal, v.Total = &subtotal, &total
	if b.Discount.Amount != 0 {
		d := amount(b.Discount)
		v.Discount = &d
	}
	if b.MinOrder.Amount != 0 {
		m := amount(b.MinOrder)
		v.MinOrder = &m
	}
	v.BelowMinimum = b.BelowMinimum()
	if s := b.CheaperWith; s != nil {
		v.CheaperWith = &savingView{Spend: amount(s.Spend), DeliveryCost: amount(s.DeliveryCost)}
	}
	for _, t := range b.Violations {
		v.Untrusted.Violations = append(v.Untrusted.Violations, shortened(t))
	}
	for _, t := range []string{b.ServiceFee, b.ServiceFeeNote} {
		if t != "" {
			v.Untrusted.ServiceFee = append(v.Untrusted.ServiceFee, shortened(t))
		}
	}
	return v, errors.Join(errs...)
}

// warned says how many lines of the baskets carry a warning, for the answer's text.
func warned(baskets ...basketView) string {
	n := 0
	for _, b := range baskets {
		for _, l := range b.Lines {
			if l.HasWarnings || !l.Available {
				n++
			}
		}
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(" %d line(s) have a problem or a warning, such as sold out or a changed price: tell the person before they pay.", n)
}

const comboHeld = "The basket holds a combo that is not listed line by line."

const pricesUpdated = "Yandex reports updated prices in this basket."

// basketNotes says what holds of a whole basket and of no one line.
func basketNotes(baskets ...basketView) (said string) {
	for _, b := range baskets {
		if b.PricesNote != "" {
			said += " At " + shortened(b.Slug) + ": " + b.PricesNote + " Tell the person."
		}
		if b.NotListed != "" {
			said += " At " + shortened(b.Slug) + ": " + b.NotListed + " Tell the person."
		}
	}
	return said
}

// underMinimum says of each basket under its store's minimum what is missing.
func underMinimum(baskets ...basketView) (said string) {
	for _, b := range baskets {
		if b.BelowMinimum != "" {
			said += " At " + shortened(b.Slug) + " " + b.BelowMinimum + "."
		}
	}
	return said
}

type viewOut struct {
	Baskets []basketView `json:"baskets"`
	// NotShown names the stores whose basket Yandex Eats refused to show.
	NotShown []string `json:"not_shown,omitempty"`
}

func viewBaskets(ctx context.Context, c *Call, in viewIn) (any, string, error) {
	_, at, err := deliveryPoint(ctx, c)
	if err != nil {
		return nil, "", err
	}
	bills, refused, err := shop.View(ctx, c.d.Accounts, c.ID, at, in.Store)
	if err != nil {
		return nil, "", noSuchStore(err)
	}
	if len(bills) == 0 && in.Store != "" && unknownStore(ctx, c, in.Store, at) {
		return nil, "", refuse(noStoreNamed)
	}
	out := viewOut{Baskets: []basketView{}}
	for _, b := range bills {
		v, err := renderBill(c.d.Host, b)
		if err != nil {
			return nil, "", err
		}
		out.Baskets = append(out.Baskets, v)
	}
	orders := markOrders(ctx, c, out.Baskets)
	for _, slug := range refused {
		out.NotShown = append(out.NotShown, shortened(slug))
	}
	missing := ""
	if len(out.NotShown) > 0 {
		missing = " Yandex Eats refused to show the basket at " + strings.Join(out.NotShown, ", ") + "."
	}
	switch n := len(out.Baskets); {
	case n == 0 && in.Store != "":
		return out, "There is no open basket at that store.", nil
	case n == 0 && missing != "":
		return out, strings.TrimSpace(missing), nil
	case n == 0:
		return out, "There are no open baskets.", nil
	default:
		return out, fmt.Sprintf("%d open basket(s), each with Yandex Eats' own bill.", n) + basketNotes(out.Baskets...) + underMinimum(out.Baskets...) + warned(out.Baskets...) + orders + missing, nil
	}
}

// unknownStore reports whether Yandex Eats knows no store by this name. A check that fails some other
// way says nothing.
func unknownStore(ctx context.Context, c *Call, slug string, at yandex.Point) bool {
	err := c.Session(ctx, func(ctx context.Context, tok string) error {
		_, err := c.d.Accounts.Client().StoreKind(ctx, tok, slug, at)
		return err
	})
	return storeUnknown(err)
}

type clearIn struct {
	Stores []string `json:"stores,omitempty" jsonschema:"the store field from find_stores of each store whose basket to empty; not with all"`
	All    bool     `json:"all,omitempty" jsonschema:"empty every open basket"`
}

type clearedView struct {
	Store     string    `json:"store"`
	Emptied   bool      `json:"emptied"`
	Reason    string    `json:"reason,omitempty"` // why it was not, or why that is not known
	Untrusted Untrusted `json:"untrusted"`        // the store's name
}

type clearOut struct {
	Stores  []clearedView `json:"stores"`
	Problem string        `json:"problem,omitempty"` // what stopped the call partway
}

func clearBaskets(ctx context.Context, c *Call, in clearIn) (any, string, error) {
	if !in.All && len(in.Stores) == 0 {
		return nil, "", refuse("Say which stores to clear, or set all to clear every basket.")
	}
	if in.All && len(in.Stores) > 0 {
		return nil, "", refuse("Give either stores or all, not both.")
	}
	_, at, err := deliveryPoint(ctx, c)
	if err != nil {
		return nil, "", err
	}
	emptied, err := shop.Empty(ctx, c.d.Accounts, c.ID, at, in.Stores, in.All)
	if err != nil && len(emptied) == 0 {
		return nil, "", err
	}
	out := clearOut{Stores: []clearedView{}}
	var done, not []string
	for _, e := range emptied {
		slug := shortened(e.Store)
		if e.NoneSeen && !in.All && unknownStore(ctx, c, e.Store, at) {
			e.Reason = noStoreNamed
		}
		out.Stores = append(out.Stores, clearedView{Store: slug, Emptied: e.Emptied, Reason: e.Reason, Untrusted: Untrusted{Name: shortened(e.Name)}})
		if e.Emptied {
			done = append(done, slug)
		} else {
			not = append(not, slug)
		}
	}
	said := "There was no open basket, so nothing was cleared."
	if len(emptied) > 0 {
		said = "Emptied: " + listed(done) + "."
		if len(not) > 0 {
			said += " NOT known to be emptied: " + listed(not) + "; each says why under reason."
		}
	}
	if slices.ContainsFunc(out.Stores, func(s clearedView) bool { return s.Untrusted.Name != "" }) {
		said += " The store names are under untrusted in stores."
	}
	if err != nil {
		c.d.Log.Warn("mcp clearing stopped", "cause", causeClass(err))
		out.Problem = problemText(err, c.d.Site)
		said += " The call then stopped: " + out.Problem
	}
	return out, said, nil
}

func listed(stores []string) string {
	if len(stores) == 0 {
		return "no basket"
	}
	return strings.Join(stores, ", ")
}
