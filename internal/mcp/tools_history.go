package mcp

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/rossetv/yandex-mcp/internal/yandex"
)

const (
	defaultOrders = 5
	maxOrders     = 20
	maxLive       = 10 // orders on their way whose live state is read in one answer
	maxPages      = 5  // pages of Yandex Eats' list read for one answer
	lookedPages   = 2  // the newest pages looked through for orders on their way, or for one order
)

func registerHistory(r *registry) {
	readTool(r, "order_history",
		"List the person's recent Yandex Eats orders, newest first: store, date, status in Yandex Eats' words, total and the names of what was in it "+
			"(no quantities; different_items counts the kinds of thing, not how many of each). Before ordering the same again, read the order "+
			"with track_order and its order_number, which gives its lines. When older orders remain it gives next_cursor; pass that as cursor for them. For an order on its way it adds the live "+
			"status, expected arrival and a link to follow it. The list can be thin or late: an order missing from it is NOT proof that nothing was ordered.",
		orderHistory)
	readTool(r, "track_order",
		"Check orders' live status in Yandex Eats' words, expected arrival, store, total and a link that opens each in Yandex Eats. "+
			"Give an order_number from order_history, or leave it out for every order on its way. With a number it also gives that order's lines, "+
			"for a past order too.",
		trackOrder)
}

type historyIn struct {
	Limit  int    `json:"limit,omitempty" jsonschema:"how many orders, newest first; default 5, at most 20"`
	Cursor string `json:"cursor,omitempty" jsonschema:"next_cursor of an earlier answer, for the orders older than it listed; leave out to start at the newest"`
}

// orderText is what Yandex Eats wrote about an order.
type orderText struct {
	Store   string      `json:"store_name,omitempty"`
	Status  string      `json:"status,omitempty"`
	Placed  string      `json:"placed,omitempty"`
	Arrival string      `json:"expected_arrival,omitempty"`
	Words   string      `json:"arrival_note,omitempty"`
	Items   []string    `json:"items,omitempty"`
	Lines   []orderLine `json:"lines,omitempty"`   // of one order's details
	Rows    []string    `json:"details,omitempty"` // the sums and the like, of one order's details
}

// orderLine is one line of an order, in Yandex Eats' words; what it does not give is left out.
type orderLine struct {
	Name        string `json:"name"`
	Amount      string `json:"amount,omitempty"`
	Price       string `json:"price,omitempty"`
	Replacement bool   `json:"replacement,omitempty"`
}

type orderView struct {
	Number         string    `json:"order_number"`
	Store          string    `json:"store,omitempty"` // what search_items and update_basket take as store
	OnItsWay       bool      `json:"on_its_way"`
	Total          *Money    `json:"total,omitempty"`
	DifferentItems int       `json:"different_items,omitempty"`
	Link           string    `json:"open_in_yandex,omitempty"`
	Problem        string    `json:"problem,omitempty"` // what is missing from this order
	Untrusted      orderText `json:"untrusted"`
	over           bool      // its live state says that it was delivered or cancelled
}

type historyOut struct {
	Orders []orderView `json:"orders"`
	Next   string      `json:"next_cursor,omitempty"` // for the orders older than these
}

type trackIn struct {
	OrderNumber string `json:"order_number,omitempty" jsonschema:"an order number from order_history; leave out for every order on its way"`
}

type trackOut struct {
	Orders []orderView `json:"orders"`
}

func orderLink(host, number string) string {
	if yandex.CheckOrderNr(number) != nil {
		return ""
	}
	return "https://" + host + "/orders?" + url.Values{"orderNr": {number}}.Encode()
}

// historyView takes an order that is followed for one on its way, until addLive or live has read its live state.
func historyView(host string, o yandex.Order) orderView {
	v := orderView{Number: shortened(o.Number), OnItsWay: o.Followed, DifferentItems: o.ItemCount,
		Untrusted: orderText{Store: shortened(o.StoreName), Status: shortened(o.Status), Placed: shortened(o.Date)}}
	for _, name := range o.Items {
		v.Untrusted.Items = append(v.Untrusted.Items, shortened(name))
	}
	if o.Followed {
		v.Link = orderLink(host, o.Number)
	}
	if o.Total == nil {
		v.note("The total is not shown: see Yandex Eats for it.")
	} else if m, err := money(*o.Total); err != nil {
		v.note("The total is not shown: its currency cannot be shown safely here, so see Yandex Eats for it.")
	} else {
		v.Total = &m
	}
	return v
}

// note records something missing from the order.
func (v *orderView) note(problem string) {
	v.Problem = strings.TrimSpace(v.Problem + " " + problem)
}

// live adds what Yandex Eats tracks of an order, which listed says its list has too.
func (v *orderView) live(host string, listed bool, t yandex.Tracking) {
	// The status words are guesses, so a list that follows no tracking of the order is believed over them.
	v.over = t.Status == "delivered" || t.Status == "cancelled"
	v.OnItsWay = (!listed || v.OnItsWay) && !v.over
	v.Link = orderLink(host, t.Number)
	v.Untrusted.Arrival, v.Untrusted.Words = shortened(t.Arrival), shortened(t.Words)
	if v.Untrusted.Status == "" {
		v.Untrusted.Status = shortened(t.Status)
	}
	if v.Untrusted.Store == "" {
		v.Untrusted.Store = shortened(t.StoreName)
	}
	if yandex.CheckSlug(t.StoreSlug) == nil {
		v.Store = t.StoreSlug
	}
}

const (
	noLiveStatus = "The live status could not be read; try track_order again later."
	pastLive     = "The live status was not read: too many orders are on their way for one answer. Give track_order this order number."
)

// untracked reports that Yandex Eats follows no such order.
func untracked(err error) bool {
	var st *yandex.StatusError
	return errors.Is(err, yandex.ErrNotTracked) || errors.As(err, &st) && st.Status == http.StatusNotFound
}

// addLive reads the live state of each order on its way. A refused sign-in fails the whole call, for the
// session to look into; anything else costs only that order its live state.
func addLive(ctx context.Context, c *Call, token string, orders []orderView) error {
	read := 0
	for i := range orders {
		v := &orders[i]
		if !v.OnItsWay {
			continue
		}
		if read == maxLive {
			v.OnItsWay = false
			v.note(pastLive)
			continue
		}
		read++
		t, err := c.d.Accounts.Client().Track(ctx, token, v.Number)
		switch {
		case errors.Is(err, yandex.ErrUnauthorized), errors.Is(err, yandex.ErrSignedOut):
			return err
		case untracked(err):
			v.OnItsWay = false
		case err != nil:
			v.OnItsWay = false
			v.note(noLiveStatus)
		default:
			v.live(c.d.Host, true, t)
		}
	}
	return nil
}

// countNote tells how many of the orders are not whole.
func countNote(orders []orderView) string {
	n := 0
	for _, v := range orders {
		if v.Problem != "" {
			n++
		}
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(" This answer is partial: %d order(s) lack something, see their problem field.", n)
}

// historyCursor is where an answer stopped: a page of Yandex Eats', and how many of its orders were given.
type historyCursor struct {
	Page  string `json:"p,omitempty"`
	Given int    `json:"n,omitempty"`
}

// String hides the page's name, which Yandex Eats wrote, from whoever reads the answer.
func (c historyCursor) String() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

const badCursor = "That is not a cursor order_history gave, or Yandex Eats no longer takes it. Leave cursor out to start at the newest orders."

func readCursor(s string) (c historyCursor, err error) {
	if s == "" {
		return c, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || json.Unmarshal(b, &c) != nil || c.Given < 0 || (c == historyCursor{}) {
		return c, refuse(badCursor)
	}
	return c, nil
}

const thinList = "That does not show there are none: Yandex Eats' list can be thin or late."

func orderHistory(ctx context.Context, c *Call, in historyIn) (any, string, error) {
	limit := in.Limit
	if limit < 1 {
		limit = defaultOrders
	}
	limit = min(limit, maxOrders)
	at, err := readCursor(in.Cursor)
	if err != nil {
		return nil, "", err
	}
	out := historyOut{}
	err = c.d.Accounts.WithFreshSession(ctx, c.ID, func(ctx context.Context, tok string) error {
		out = historyOut{Orders: []orderView{}}
		page, skip := at.Page, at.Given
		for range maxPages {
			orders, next, err := c.d.Accounts.Client().History(ctx, tok, page)
			var st *yandex.StatusError
			switch {
			case errors.Is(err, yandex.ErrBadCursor), page != "" && errors.As(err, &st) && st.Status >= 400 && st.Status < 500:
				return refuse(badCursor)
			case err != nil:
				return err
			}
			rest := orders[min(skip, len(orders)):]
			n := min(limit-len(out.Orders), len(rest))
			for _, o := range rest[:n] {
				out.Orders = append(out.Orders, historyView(c.d.Host, o))
			}
			if n < len(rest) {
				out.Next = historyCursor{Page: page, Given: skip + n}.String()
				break
			}
			out.Next = ""
			if next == "" {
				break
			}
			page, skip = next, 0
			out.Next = historyCursor{Page: page}.String()
			if len(out.Orders) == limit {
				break
			}
		}
		return addLive(ctx, c, tok, out.Orders)
	})
	if err != nil {
		return nil, "", err
	}
	older := ""
	if out.Next != "" {
		older = " There may be older orders: pass next_cursor as cursor for them."
	}
	if len(out.Orders) == 0 {
		none := "No older orders are listed. "
		if in.Cursor == "" {
			none = "Yandex Eats lists no orders for this account. "
		}
		return out, none + thinList + older, nil
	}
	return out, fmt.Sprintf("%d order(s), newest first. The list names what was in an order but gives no quantities: track_order with a number gives its lines.", len(out.Orders)) +
		older + countNote(out.Orders), nil
}

// newestOrders gives the first pages of the list.
func newestOrders(ctx context.Context, c *Call, token string) (all []yandex.Order, _ error) {
	cursor := ""
	for range lookedPages {
		orders, next, err := c.d.Accounts.Client().History(ctx, token, cursor)
		if err != nil {
			return nil, err
		}
		all = append(all, orders...)
		if cursor = next; cursor == "" {
			break
		}
	}
	return all, nil
}

func trackOrder(ctx context.Context, c *Call, in trackIn) (any, string, error) {
	if in.OrderNumber != "" && yandex.CheckOrderNr(in.OrderNumber) != nil {
		return nil, "", refuse("That is not an order number; order_history lists them.")
	}
	out, ended := trackOut{}, 0
	err := c.d.Accounts.WithFreshSession(ctx, c.ID, func(ctx context.Context, tok string) error {
		out = trackOut{Orders: []orderView{}}
		all, err := newestOrders(ctx, c, tok)
		if err != nil {
			return err
		}
		if in.OrderNumber == "" {
			for _, o := range all {
				if o.Followed {
					v := historyView(c.d.Host, o)
					v.Untrusted.Items = nil
					out.Orders = append(out.Orders, v)
				}
			}
			listed := len(out.Orders)
			if err := addLive(ctx, c, tok, out.Orders); err != nil {
				return err
			}
			out.Orders = slices.DeleteFunc(out.Orders, func(v orderView) bool { return v.over })
			ended = listed - len(out.Orders)
			return nil
		}
		v, err := oneOrder(ctx, c, tok, in.OrderNumber, all)
		out.Orders = append(out.Orders, v)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	over := ""
	if ended > 0 {
		over = fmt.Sprintf(" %d order(s) just ended, delivered or cancelled: order_history tells which.", ended)
	}
	if len(out.Orders) == 0 {
		return out, "No order shows as on its way in Yandex Eats' list. " + thinList + over, nil
	}
	said := fmt.Sprintf("%d order(s). The status is in Yandex Eats' words.", len(out.Orders)) + over
	if o := out.Orders[0].Untrusted; len(o.Lines)+len(o.Rows) > 0 {
		said += linesSaid
	}
	return out, said + countNote(out.Orders), nil
}

const (
	linesSaid = " Its lines are under untrusted (lines, or details), with amount and price where Yandex Eats gives them: " +
		"where a line does not say how many, ask the person. The details do not give the choices made inside a dish, so before " +
		"ordering the same again ask which choices they had, and do not guess."
	noLines = "Its lines could not be read; try track_order again later."
)

// oneOrder gives what Yandex Eats tells of one order: from its list, its tracking and its details.
func oneOrder(ctx context.Context, c *Call, token, number string, newest []yandex.Order) (orderView, error) {
	v := orderView{Number: number, Link: orderLink(c.d.Host, number)}
	i := slices.IndexFunc(newest, func(o yandex.Order) bool { return o.Number == number })
	if i >= 0 {
		v = historyView(c.d.Host, newest[i])
		v.Link = orderLink(c.d.Host, number)
	}
	client := c.d.Accounts.Client()
	t, err := client.Track(ctx, token, number)
	switch {
	case err == nil:
		v.live(c.d.Host, i >= 0, t)
	case signInRefused(err) || ctx.Err() != nil || i < 0 && !untracked(err):
		return v, err
	case i >= 0:
		// The list's facts stand without the live state.
		v.OnItsWay = false
		if !untracked(err) {
			v.note(noLiveStatus)
		}
	}
	// An order the list or the tracking has told of stands without its details.
	known := err == nil || i >= 0
	d, err := client.OrderDetails(ctx, token, number)
	switch {
	case err == nil:
	case signInRefused(err):
		return v, err
	case known:
		v.note(noLines)
		return v, nil
	case untracked(err):
		return v, refuse("Yandex Eats shows no order with that number for this account.")
	default:
		return v, err
	}
	v.Untrusted.Placed = cmp.Or(v.Untrusted.Placed, shortened(d.Date))
	for _, it := range d.Items {
		v.Untrusted.Lines = append(v.Untrusted.Lines, orderLine{Name: shortened(it.Name), Amount: shortened(it.Amount),
			Price: shortened(it.Price), Replacement: it.Replacement})
	}
	// The lines say all the list's names do, and more.
	if len(d.Items) > 0 {
		v.Untrusted.Items = nil
	}
	for _, row := range d.Lines {
		v.Untrusted.Rows = append(v.Untrusted.Rows, shortened(row))
	}
	if i < 0 && known {
		v.note("The total is not shown: the order is not in the newest orders of Yandex Eats' list.")
	}
	if !known {
		v.note("Yandex Eats is not tracking it, so it is not on its way; its status is not in the newest orders.")
	}
	return v, nil
}
