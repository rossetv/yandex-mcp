package shop

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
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
	ItemID   string   `json:"item_id,omitempty"`
	Line     string   `json:"line,omitempty"`
	Name     string   `json:"name,omitempty"`
	Quantity int      `json:"quantity"` // what the basket holds of the line, 0 when it has no such line
	Options  []Choice `json:"options,omitempty"`
	Result   Result   `json:"result"`
	Reason   string   `json:"reason,omitempty"`
	Words    string   `json:"yandex_says,omitempty"`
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
)

// Update sets the requested lines in the person's basket at the store, one by one, and leaves every
// other line alone. A line that cannot be made is refused by itself. Each change is sent at most once,
// also when the session runs the call again. An error comes with the outcomes too: with Sent, part of
// the change may be made.
func Update(ctx context.Context, s Sessions, account, slug string, at yandex.Point, req []Line) (Updated, error) {
	if len(req) == 0 {
		return Updated{}, errNoLines
	}
	defer Lock(account, slug)()
	u := &update{c: s.Client(), at: at, slug: slug, req: req, lines: make([]lineState, len(req))}
	err := s.WithFreshSession(ctx, account, u.run)
	out := Updated{Outcomes: make([]Outcome, len(req)), Bill: u.bill, Sent: u.sent}
	for i := range u.lines {
		l := &u.lines[i]
		if !l.done {
			switch {
			case l.plan != nil && l.plan.sent():
				l.conclude(Unclear, unclearWords)
			default:
				l.conclude(Refused, notDone)
			}
			l.out.ItemID, l.out.Line = cmp.Or(l.out.ItemID, req[i].ItemID), cmp.Or(l.out.Line, req[i].Line)
		}
		out.Outcomes[i] = l.out
		u.describe(&out.Outcomes[i])
	}
	return out, err
}

type update struct {
	c     *yandex.Client
	at    yandex.Point
	slug  string
	req   []Line
	lines []lineState
	menu  *menu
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

// plan is the basket a requested line asks for, fixed when it is first worked out, so that a second run
// applies only what is still missing.
type plan struct {
	lineID string // "" adds a new line
	itemID string
	picks  yandex.Picks
	qty    int    // 0 removes lineID
	drop   string // a line to remove once lineID holds qty
	result Result
	// mainSent and dropSent: the change went out and was not refused for the cookie.
	mainSent, dropSent bool
}

func (p *plan) sent() bool { return p.mainSent || p.dropSent }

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

// matching are the lines of an item with these choices.
func matching(cart yandex.Cart, itemID string, picks yandex.Picks) []yandex.CartLine {
	var out []yandex.CartLine
	for _, l := range cart.Lines {
		if l.ItemID == itemID && l.Picks.Equal(picks) {
			out = append(out, l)
		}
	}
	return out
}

func (u *update) run(ctx context.Context, token string) error {
	cart, err := u.c.Cart(ctx, token, u.at, u.slug)
	if err != nil {
		return err
	}
	if u.menu == nil {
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
		if err != nil {
			return err
		}
		u.menu = &m
	}
	// have is nil when the basket has to be read again.
	have := &cart
	for i := range u.lines {
		if u.lines[i].done {
			continue
		}
		if err := u.apply(ctx, token, i, &have); err != nil {
			return err
		}
	}
	if have == nil {
		again, err := u.c.Cart(ctx, token, u.at, u.slug)
		if err != nil {
			return u.readFailed(ctx, err)
		}
		have = &again
	}
	// Kept before it is priced, so that a failure there still leaves the basket as read.
	u.bill = &Bill{Cart: *have, Unchecked: "the lines were not checked against the menu"}
	bill, err := Quote(ctx, u.c, token, u.at, *have)
	if err != nil {
		return u.readFailed(ctx, err)
	}
	u.bill = &bill
	return nil
}

// readFailed keeps the outcomes when only the reading afterwards failed.
func (u *update) readFailed(ctx context.Context, err error) error {
	if refused(err) || ctx.Err() != nil {
		return err
	}
	return nil
}

// apply makes one requested line so. It returns only an error that stops the whole call.
func (u *update) apply(ctx context.Context, token string, i int, have **yandex.Cart) error {
	l := &u.lines[i]
	read := func() (bool, error) {
		if *have != nil {
			return true, nil
		}
		cart, err := u.c.Cart(ctx, token, u.at, u.slug)
		if err != nil {
			if refused(err) || ctx.Err() != nil {
				return false, err
			}
			if l.plan != nil && l.plan.sent() {
				l.conclude(Unclear, unclearWords)
			} else {
				l.conclude(Refused, "nothing was sent: the basket could not be read")
			}
			return false, nil
		}
		*have = &cart
		return true, nil
	}
	for {
		if ok, err := read(); !ok {
			return err
		}
		cart := **have
		if l.plan == nil {
			l.plan = u.plan(u.req[i], cart, l)
			if l.done {
				return nil
			}
		}
		p := l.plan
		id, met := p.met(cart)
		switch {
		case !met && p.mainSent:
			l.conclude(Unclear, unclearWords)
			return nil
		case !met:
			if p.lineID == "" {
				// The line may have appeared since: it is changed, never added to.
				if same := matching(cart, p.itemID, p.picks); len(same) > 0 {
					p.lineID = same[0].ID
				}
			} else if _, ok := findLine(cart, p.lineID); !ok {
				l.conclude(Refused, "the line is no longer in the basket")
				return nil
			}
			if err := u.send(ctx, token, l, &p.mainSent, have, func() (*yandex.Cart, error) {
				switch {
				case p.qty == 0:
					return nil, u.c.RemoveLine(ctx, token, u.at, u.slug, p.lineID)
				case p.lineID == "":
					_, after, err := u.c.AddLine(ctx, token, u.at, u.slug, u.menu.kind, p.itemID, p.qty, p.picks)
					return after, err
				}
				return u.c.ChangeLine(ctx, token, u.at, u.slug, p.lineID, p.qty, p.picks)
			}); err != nil || l.done {
				return err
			}
			continue
		}
		l.out.Line = cmp.Or(id, l.out.Line)
		if _, there := findLine(cart, p.drop); there {
			if p.dropSent {
				l.conclude(Unclear, fmt.Sprintf("line %s now holds both quantities, but line %s may still be there; look at the basket", id, p.drop))
				return nil
			}
			err := u.send(ctx, token, l, &p.dropSent, have, func() (*yandex.Cart, error) {
				return nil, u.c.RemoveLine(ctx, token, u.at, u.slug, p.drop)
			})
			if l.done {
				l.out.Reason = fmt.Sprintf("line %s now holds both quantities, but line %s could not be removed, so those are counted twice", id, p.drop)
			}
			if err != nil || l.done {
				return err
			}
			continue
		}
		reason := ""
		if p.drop != "" {
			reason = fmt.Sprintf("it equalled line %s, which now holds both quantities", id)
		}
		l.conclude(p.result, reason)
		return nil
	}
}

// send makes one change. A definite refusal concludes the line; an unclear answer leaves it to the next
// reading of the basket, which tells whether the change was made.
func (u *update) send(ctx context.Context, token string, l *lineState, sent *bool, have **yandex.Cart, write func() (*yandex.Cart, error)) error {
	*sent, u.sent = true, true
	after, err := write()
	*have = after
	var st *yandex.StatusError
	switch {
	case err == nil:
	case refused(err):
		*sent = false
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

// plan works out what a requested line asks of the basket. A line that asks for nothing that can or
// need be sent is concluded at once.
func (u *update) plan(r Line, cart yandex.Cart, l *lineState) *plan {
	l.out.ItemID, l.out.Line = r.ItemID, r.Line
	refuse := func(format string, args ...any) *plan {
		l.conclude(Refused, fmt.Sprintf(format, args...))
		return nil
	}
	unchanged := func(line yandex.CartLine) *plan {
		l.out.Line, l.out.ItemID = line.ID, line.ItemID
		l.conclude(Unchanged, "")
		return nil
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

	if r.Line != "" {
		line, ok := findLine(cart, r.Line)
		if !ok {
			return refuse("there is no such line in this basket")
		}
		l.out.ItemID, l.out.Name = line.ItemID, line.Name
		if r.Quantity != nil && *r.Quantity == 0 {
			return &plan{lineID: line.ID, itemID: line.ItemID, picks: line.Picks, result: Removed}
		}
		if r.Quantity == nil && r.Options == nil {
			return refuse("say a quantity or options")
		}
		p := &plan{lineID: line.ID, itemID: line.ItemID, picks: line.Picks, qty: line.Quantity, result: Changed}
		if r.Quantity != nil {
			p.qty = *r.Quantity
		}
		if r.Options != nil {
			p.picks = picks
		}
		repicked := !p.picks.Equal(line.Picks)
		if !repicked && p.qty == line.Quantity {
			return unchanged(line)
		}
		if !u.allowed(l, line.ItemID, p.picks) {
			return nil
		}
		if repicked {
			for _, other := range matching(cart, line.ItemID, p.picks) {
				if other.ID == line.ID {
					continue
				}
				// Yandex keeps the two apart, so the other line takes both and this one then goes.
				p.lineID, p.drop, p.qty = other.ID, line.ID, p.qty+other.Quantity
				if p.qty > MaxQuantity {
					return refuse("together with line %s that is more than %d", other.ID, MaxQuantity)
				}
				break
			}
		}
		return p
	}

	item, _ := u.menu.lookup(r.ItemID)
	if item != nil {
		l.out.Name = item.Name
	}
	var held []yandex.CartLine
	for _, line := range cart.Lines {
		if line.ItemID == r.ItemID && (r.Options == nil && r.Quantity != nil && *r.Quantity == 0 || line.Picks.Equal(picks)) {
			held = append(held, line)
		}
	}
	remove := r.Quantity != nil && *r.Quantity == 0
	if !remove && r.Options == nil && item != nil && len(item.Groups) > 0 {
		l.out.Groups = item.Groups
		return refuse("%q has choices: say them in options, or give an empty list to take none", item.Name)
	}
	if len(held) > 1 {
		ids := make([]string, len(held))
		for i, line := range held {
			ids[i] = line.ID
		}
		return refuse("several lines hold this item: name one of lines %s", strings.Join(ids, ", "))
	}
	if remove {
		if len(held) == 0 {
			l.conclude(Unchanged, "there is no such line in this basket")
			return nil
		}
		l.out.Name = held[0].Name
		return &plan{lineID: held[0].ID, itemID: r.ItemID, picks: held[0].Picks, result: Removed}
	}
	p := &plan{itemID: r.ItemID, picks: picks, qty: 1, result: Added}
	if len(held) == 1 {
		line := held[0]
		l.out.Name = line.Name
		if r.Quantity == nil || *r.Quantity == line.Quantity {
			return unchanged(line)
		}
		p.lineID, p.result = line.ID, Changed
	}
	if r.Quantity != nil {
		p.qty = *r.Quantity
	}
	if !u.allowed(l, r.ItemID, picks) {
		return nil
	}
	return p
}

// allowed holds choices against today's menu, and concludes the line when they cannot be sent.
func (u *update) allowed(l *lineState, itemID string, picks yandex.Picks) bool {
	item, gone := u.menu.lookup(itemID)
	switch {
	case gone:
		l.conclude(Refused, "this dish is not on the menu today")
	case item == nil && len(picks) > 0:
		l.conclude(Refused, "the choices of this item cannot be checked; search the store for it first")
	case item == nil:
		return true
	case soldOut(*item):
		l.conclude(Refused, "it is sold out")
	default:
		err := yandex.CheckPicks(*item, picks)
		if err == nil {
			return true
		}
		l.out.Groups = item.Groups
		l.conclude(Refused, err.Error())
	}
	return false
}

// describe fills an outcome from the basket as it was last read.
func (u *update) describe(o *Outcome) {
	var picks yandex.Picks
	var names []string
	if u.bill != nil {
		if line, ok := findLine(u.bill.Cart, o.Line); ok {
			o.Name, o.Quantity, picks, names = line.Name, line.Quantity, line.Picks, line.PickNames
		}
	}
	if u.menu != nil {
		item, _ := u.menu.lookup(o.ItemID)
		o.Options = choices(item, picks, names)
	}
}
