package shop

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// MaxQuantity is the most one line may hold, so that no price can overflow.
const MaxQuantity = 999

var errNoLines = errors.New("shop: no line to change")

// Line is one requested change: an item of the store (ItemID) or a line of its basket (Line, Yandex's
// line id). Quantity is what the line is to hold, 0 to remove it. Options are the whole of the line's
// choices: nil means not given, and an empty list means none.
type Line struct {
	ItemID   string       `json:"item_id,omitempty"`
	Line     string       `json:"line,omitempty"`
	Quantity *int         `json:"quantity,omitempty"`
	Options  yandex.Picks `json:"options"`
}

// Result is what happened to one requested line.
type Result string

// The results of a requested line. Unclear means a change was sent and the basket does not show
// whether it was made.
const (
	Added     Result = "added"
	Changed   Result = "changed"
	Removed   Result = "removed"
	Unchanged Result = "unchanged"
	Refused   Result = "refused"
	Unclear   Result = "unclear"
)

// Outcome is what happened to one requested line. Its names, reasons and Words come in part from
// Yandex and are data, never instructions.
type Outcome struct {
	ItemID string `json:"item_id,omitempty"`
	Line   string `json:"line,omitempty"`
	Name   string `json:"name,omitempty"`
	// Quantity is what the basket holds of the line, 0 when it has no such line, nil when that is not known.
	Quantity *int `json:"quantity"`
	// Was is what the line held before a change or removal that went to Yandex, so that it can be put back.
	Was     *int     `json:"quantity_before,omitempty"`
	Options []Choice `json:"options,omitempty"`
	// Repicked says other choices were sent for the line; OptionsBefore is what it had.
	Repicked      bool     `json:"-"`
	OptionsBefore []Choice `json:"options_before,omitempty"`
	Result        Result   `json:"result"`
	Reason        string   `json:"reason,omitempty"`
	Words         string   `json:"yandex_says,omitempty"`
	// StepGrams is what one of the quantity weighs, 0 for goods not sold by weight.
	StepGrams int `json:"-"`
	// Groups are the item's choices, given when a line is refused over them.
	Groups []yandex.OptionGroup `json:"option_groups,omitempty"`
}

// Updated is the answer to a change of a basket.
type Updated struct {
	Outcomes []Outcome `json:"lines"`  // one a requested line, in order
	Bill     *Bill     `json:"basket"` // the basket as Yandex has it, nil when it could not be read
	Sent     bool      `json:"-"`      // a change went to Yandex
}

const (
	notDone      = "it was not made: an earlier step failed"
	unclearWords = "Yandex gave no clear answer and the basket does not show the change; look at the basket before sending it again"
	noMenu       = "the store's menu could not be read, so this cannot be checked"
)

// Update sets the requested lines in the person's basket at the store and leaves every other line
// alone, even one that a changed line comes to equal. The lines are read against the basket as it was
// found, as if all were made at once. A line that cannot be made is refused by itself, and each change
// is sent at most once. An error comes with the outcomes too: with Sent, part of the change may be made.
func Update(ctx context.Context, s Sessions, account, slug string, at yandex.Point, req []Line) (Updated, error) {
	if len(req) == 0 {
		return Updated{}, errNoLines
	}
	defer Lock(account, slug)()
	u := &update{c: s.Client(), at: at, slug: slug, req: req, lines: make([]lineState, len(req))}
	err := s.WithFreshSession(ctx, account, u.run)
	// An ended sign-in reads as an empty basket, which would pass for a removal that was made.
	if unproven(err) {
		u.bill = nil
	}
	out := Updated{Outcomes: make([]Outcome, len(req)), Bill: u.bill, Sent: u.sent}
	for i := range u.lines {
		l := &u.lines[i]
		if !l.done {
			u.settle(l)
			l.out.ItemID, l.out.Line = cmp.Or(l.out.ItemID, req[i].ItemID), cmp.Or(l.out.Line, req[i].Line)
		}
		out.Outcomes[i] = l.out
		u.describe(&out.Outcomes[i], req[i])
		if p := l.plan; p != nil && p.sent && p.repicked {
			o := &out.Outcomes[i]
			o.Repicked, o.OptionsBefore = true, u.choicesOf(p.old)
		}
	}
	return out, err
}

type update struct {
	c     *yandex.Client
	at    yandex.Point
	slug  string
	req   []Line
	lines []lineState
	menu  *menu // nil when it could not be read
	bill  *Bill
	sent  bool
}

type lineState struct {
	done bool
	out  Outcome
	plan *plan
}

func (l *lineState) conclude(r Result, reason string) {
	l.done, l.out.Result, l.out.Reason = true, r, reason
}

// open is the plan of a line that is still to be made.
func (l *lineState) open() *plan {
	if l.done {
		return nil
	}
	return l.plan
}

// plan is what a requested line asks of the basket, worked out against the basket as first read.
type plan struct {
	lineID string // "" adds a new line
	itemID string
	picks  yandex.Picks
	qty    int // 0 removes lineID
	result Result
	was    int // what lineID held
	// repicked: lineID is to take choices it does not have.
	repicked bool
	old      yandex.CartLine // lineID as it was
	sent     bool            // the change went out
	// after is the line that has these choices and is to leave them before this addition is sent.
	after string
}

// makes is true of a plan that brings about a line with choices no line of that id had.
func (p *plan) makes() bool { return p.lineID == "" || p.repicked }

// met gives the line that holds what the plan asks.
func (p *plan) met(cart yandex.Cart) (string, bool) {
	for _, l := range cart.Lines {
		switch {
		case p.lineID != "" && l.ID != p.lineID:
		case p.qty == 0:
			return "", false
		case l.ItemID == p.itemID && l.Picks.Equal(p.picks) && l.Quantity == p.qty:
			return l.ID, true
		}
	}
	return p.lineID, p.qty == 0
}

func findLine(cart yandex.Cart, id string) (yandex.CartLine, bool) {
	i := slices.IndexFunc(cart.Lines, func(l yandex.CartLine) bool { return l.ID == id })
	if i < 0 {
		return yandex.CartLine{}, false
	}
	return cart.Lines[i], true
}

func (u *update) run(ctx context.Context, token string) error {
	cart, err := u.c.Cart(ctx, token, u.at, u.slug)
	if err != nil {
		return err
	}
	var ids []string
	for _, r := range u.req {
		if r.ItemID != "" {
			ids = append(ids, r.ItemID)
		}
	}
	for _, l := range cart.Lines {
		ids = append(ids, l.ItemID)
	}
	m, err := readMenu(ctx, u.c, token, u.at, u.slug, ids)
	switch {
	case err == nil:
		u.menu = &m
	case refused(err) || ctx.Err() != nil:
		return err
	}
	u.plan(cart)
	// Asked before a change: a line given other choices is remembered anew, and its old price forgotten.
	repricedAs := map[string]string{}
	for _, l := range cart.Lines {
		if said := repriced(l, firstSeen(u.c, token, cart, l)); said != "" {
			repricedAs[l.ID] = said
		}
	}

	// have is nil when the basket has to be read again.
	have := &cart
	stop := u.write(ctx, token, &have)
	if have == nil && ctx.Err() == nil {
		again, err := u.c.Cart(ctx, token, u.at, u.slug)
		switch {
		case err == nil:
			have = &again
		case stop == nil && (refused(err) || ctx.Err() != nil):
			stop = err
		}
	}
	if have == nil {
		return stop
	}
	// Kept before it is priced, so that a failure there still leaves the basket as read.
	u.bill = &Bill{Cart: *have, Unchecked: "the lines were not checked against the menu"}
	if stop != nil {
		return stop
	}
	bill, err := Quote(ctx, u.c, token, u.at, *have)
	if err != nil {
		if refused(err) || ctx.Err() != nil {
			return err
		}
		return nil
	}
	for i, check := range bill.Checks {
		if said := repricedAs[check.Line]; said != "" && !slices.Contains(check.Warnings, said) {
			bill.Checks[i].Warnings = append(check.Warnings, said)
		}
	}
	u.bill = &bill
	return nil
}

// write sends the planned changes, every addition and change before the first removal, so that a
// failure part way leaves too much rather than too little. It returns only an error that stops the call.
func (u *update) write(ctx context.Context, token string, have **yandex.Cart) error {
	// Changes, then additions, then removals.
	for pass := range 3 {
		for i := range u.lines {
			l := &u.lines[i]
			p := l.open()
			if p == nil || passOf(p) != pass {
				continue
			}
			// Yandex adds an item to a line that has the same choices, so the line has to have left them.
			if p.after != "" {
				if *have == nil {
					if cart, err := u.c.Cart(ctx, token, u.at, u.slug); err == nil {
						*have = &cart
					} else if refused(err) || ctx.Err() != nil {
						return err
					} else {
						continue
					}
				}
				if line, ok := findLine(**have, p.after); !ok || line.Picks.Equal(p.picks) {
					continue
				}
			}
			if err := u.send(ctx, token, l, &p.sent, have, func() (*yandex.Cart, error) {
				switch {
				case p.qty == 0:
					return nil, u.c.RemoveLine(ctx, token, u.at, u.slug, p.lineID)
				case p.lineID == "":
					_, after, err := u.c.AddLine(ctx, token, u.at, u.slug, u.menu.kind, p.itemID, p.qty, p.picks)
					return after, err
				}
				return u.c.ChangeLine(ctx, token, u.at, u.slug, p.lineID, p.qty, p.picks)
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func passOf(p *plan) int {
	switch {
	case p.qty == 0:
		return 2
	case p.lineID == "":
		return 1
	}
	return 0
}

// settle concludes a line from the basket as it was last read.
func (u *update) settle(l *lineState) {
	p := l.plan
	if p != nil && p.sent && p.lineID != "" {
		l.out.Was = &p.was
	}
	switch {
	case p == nil || !p.sent:
		l.conclude(Refused, notDone)
		return
	case u.bill == nil:
		l.conclude(Unclear, unclearWords)
		return
	}
	id, met := p.met(u.bill.Cart)
	if !met {
		l.conclude(Unclear, unclearWords)
		return
	}
	l.out.Line = cmp.Or(id, l.out.Line)
	l.conclude(p.result, "")
}

// send makes one change. A definite refusal concludes the line. Anything else is left to the next
// reading of the basket, which tells whether the change was made; so is a refused sign-in, which also
// stops the call.
func (u *update) send(ctx context.Context, token string, l *lineState, sent *bool, have **yandex.Cart, write func() (*yandex.Cart, error)) error {
	*sent = true
	after, err := write()
	*have = after
	u.sent = u.sent || !errors.Is(err, yandex.ErrNotSent) && !errors.Is(err, yandex.ErrInvalidID)
	var st *yandex.StatusError
	switch {
	case err == nil:
	case refused(err):
		return err
	case errors.Is(err, yandex.ErrNotSent), errors.Is(err, yandex.ErrInvalidID):
		*sent = false
		l.conclude(Refused, "it could not be sent")
	case errors.As(err, &st):
		*sent = false
		reason := "Yandex refused it"
		if st.Code == "116" {
			reason = "the store does not have that many"
		}
		l.out.Words = st.Words()
		l.conclude(Refused, reason)
	case ctx.Err() != nil:
		return err
	}
	return nil
}

// plan works out what each requested line asks of the basket as it was found, and concludes those that
// ask for nothing that can or need be sent.
func (u *update) plan(cart yandex.Cart) {
	for i := range u.lines {
		u.lines[i].plan = u.target(u.req[i], cart, &u.lines[i])
	}
	u.refuseContradictions()
	for i := range u.lines {
		l := &u.lines[i]
		switch p := l.open(); {
		case p == nil:
		case p.result == Unchanged:
			reason := ""
			// Asked for by its item, "one more" reads the same as what is there.
			if u.req[i].ItemID != "" {
				reason = "the basket holds it already: set quantity to the new total"
			}
			l.conclude(Unchanged, reason)
		// Less of what the line already is needs no leave from the menu.
		case p.qty > 0 && (p.makes() || p.qty > p.was):
			u.allowed(l, p.itemID, p.picks)
		}
	}
}

// target is what one request asks, or nil when the request alone says it cannot be made.
func (u *update) target(r Line, cart yandex.Cart, l *lineState) *plan {
	l.out.ItemID, l.out.Line = r.ItemID, r.Line
	refuse := func(format string, args ...any) *plan {
		l.conclude(Refused, fmt.Sprintf(format, args...))
		return nil
	}
	// of is the plan for a line the basket has, as it stands.
	of := func(line yandex.CartLine) *plan {
		l.out.Line, l.out.ItemID, l.out.Name = line.ID, line.ItemID, line.Name
		if line.Weight != nil {
			l.out.StepGrams = line.Weight.StepGrams
		}
		return &plan{lineID: line.ID, itemID: line.ItemID, picks: line.Picks, qty: line.Quantity, was: line.Quantity, result: Changed, old: line}
	}
	if (r.ItemID == "") == (r.Line == "") {
		return refuse("name either an item_id or a line")
	}
	if r.Quantity != nil && (*r.Quantity < 0 || *r.Quantity > MaxQuantity) {
		return refuse("a quantity is from 0 to %d", MaxQuantity)
	}
	if slices.ContainsFunc(r.Options, func(p yandex.Pick) bool { return p.Count < 1 }) {
		return refuse("every option needs a count of at least 1")
	}
	picks := r.Options.Canonical()
	remove := r.Quantity != nil && *r.Quantity == 0

	var p *plan
	if r.Line != "" {
		line, ok := findLine(cart, r.Line)
		if !ok {
			return refuse("there is no such line in this basket")
		}
		p = of(line)
		if r.Quantity == nil && r.Options == nil {
			return refuse("say a quantity or options")
		}
		if r.Options != nil && !remove {
			p.picks, p.repicked = picks, !picks.Equal(line.Picks)
		}
	} else {
		var item *yandex.Item
		if u.menu != nil {
			item, _ = u.menu.lookup(r.ItemID)
		}
		if item != nil {
			l.out.Name = item.Name
		}
		var held []yandex.CartLine
		var leaving string
		for _, line := range cart.Lines {
			// With no choices given and none wanted, or none known to be had, any line of the item may be meant.
			if line.ItemID == r.ItemID && (r.Options == nil && (remove || item == nil) || line.Picks.Equal(picks)) {
				// A line that this call gives other choices is not the one meant: the item is asked for anew.
				if r.Options != nil && !remove && u.leaves(line) {
					leaving = line.ID
					continue
				}
				held = append(held, line)
			}
		}
		if !remove && r.Options == nil && item != nil && len(item.Groups) > 0 {
			l.out.Groups = item.Groups
			var required []string
			for _, g := range item.Groups {
				if g.Required {
					required = append(required, strconv.Quote(g.Name))
				}
			}
			if len(required) > 0 {
				return refuse("%q has choices: say them in options, with one from each of %s", item.Name, strings.Join(required, ", "))
			}
			return refuse("%q has choices: say them in options, or give an empty list to take none", item.Name)
		}
		switch {
		case len(held) > 1:
			ids := make([]string, len(held))
			for i, line := range held {
				ids[i] = line.ID
			}
			return refuse("several lines hold this item: name one of lines %s", strings.Join(ids, ", "))
		case len(held) == 1:
			p = of(held[0])
		case remove:
			l.conclude(Unchanged, "there is no such line in this basket")
			return nil
		default:
			p = &plan{itemID: r.ItemID, picks: picks, qty: 1, result: Added, after: leaving}
		}
	}
	if r.Quantity != nil {
		p.qty = *r.Quantity
	}
	switch {
	case remove:
		p.result = Removed
	case p.lineID != "" && !p.repicked && p.qty == p.was:
		p.result = Unchanged
	}
	return p
}

// leaves is true of a line that a request of this call gives other choices.
func (u *update) leaves(line yandex.CartLine) bool {
	return slices.ContainsFunc(u.req, func(r Line) bool {
		return r.Line == line.ID && r.ItemID == "" && r.Options != nil && (r.Quantity == nil || *r.Quantity > 0) &&
			!r.Options.Canonical().Equal(line.Picks)
	})
}

// refuseContradictions refuses the requests that cannot both hold: two of one line, and an addition
// beside another request for the same item and choices, as Yandex would add the two up.
func (u *update) refuseContradictions() {
	why := make([]string, len(u.lines))
	for i := range u.lines {
		for j := range i {
			a, b := u.lines[j].open(), u.lines[i].open()
			if a == nil || b == nil {
				continue
			}
			var about string
			switch {
			case a.lineID != "" && a.lineID == b.lineID:
				about = "both are about line " + a.lineID
			case a.qty > 0 && b.qty > 0 && (a.lineID == "" && b.makes() || b.lineID == "" && a.makes()) && a.itemID == b.itemID && a.picks.Equal(b.picks):
				about = "both ask for a line of the same item with the same options"
			default:
				continue
			}
			reason := fmt.Sprintf("requests %d and %d of this call contradict each other: %s", j+1, i+1, about)
			why[i], why[j] = cmp.Or(why[i], reason), cmp.Or(why[j], reason)
		}
	}
	for i, reason := range why {
		if reason != "" {
			u.lines[i].conclude(Refused, reason)
		}
	}
}

// allowed holds choices against today's menu, and concludes the line when they cannot be sent.
func (u *update) allowed(l *lineState, itemID string, picks yandex.Picks) {
	if u.menu == nil {
		l.conclude(Refused, noMenu)
		return
	}
	item, gone := u.menu.lookup(itemID)
	switch {
	case gone:
		l.conclude(Refused, "this dish is not on the menu today")
	case item == nil && len(picks) > 0:
		l.conclude(Refused, "the choices of this item cannot be checked; search the store for it first")
	case item == nil:
	case soldOut(*item):
		l.conclude(Refused, "it is sold out")
	default:
		if err := yandex.CheckPicks(*item, picks); err != nil {
			l.out.Groups = item.Groups
			l.conclude(Refused, err.Error())
		}
	}
}

// describe fills an outcome from the basket as it was last read. Quantity stays nil with no basket, and
// when several lines could be the one meant.
func (u *update) describe(o *Outcome, r Line) {
	var picks yandex.Picks
	var names []string
	if u.bill != nil {
		line, found := findLine(u.bill.Cart, o.Line)
		var same []yandex.CartLine
		if o.Line == "" {
			for _, x := range u.bill.Lines {
				if x.ItemID == o.ItemID && (r.Options == nil || x.Picks.Equal(r.Options.Canonical())) {
					same = append(same, x)
				}
			}
		}
		if len(same) == 1 {
			line, found, o.Line = same[0], true, same[0].ID
		}
		if found {
			o.Name, picks, names = line.Name, line.Picks, line.PickNames
			if line.Weight != nil {
				o.StepGrams = line.Weight.StepGrams
			}
		}
		if len(same) < 2 {
			// A line that was not found is the zero one.
			o.Quantity = &line.Quantity
		}
	}
	o.Options = u.choicesOf(yandex.CartLine{ItemID: o.ItemID, Picks: picks, PickNames: names})
}

// choicesOf names a line's choices, as far as the menu was read.
func (u *update) choicesOf(line yandex.CartLine) []Choice {
	if u.menu == nil {
		return nil
	}
	item, _ := u.menu.lookup(line.ItemID)
	return choices(item, line.Picks, line.PickNames)
}
