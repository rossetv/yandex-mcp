//go:build unported

package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/rossetv/yandex-mcp/internal/wolt"
)

const (
	defaultOrders = 5
	maxOrders     = 20
	maxLive       = 10 // orders on their way whose live state is read in one answer
	maxFailed     = 3  // failed payments told in one answer

	failedFor = 7 * 24 * time.Hour // how far back failed payments are told
)

func registerHistory(r *registry) {
	readTool(r, "order_history",
		"List the person's Yandex Eats orders, newest first: store, date, status, items with quantities (grams for items sold by weight) and total. "+
			"It starts at the newest; when older orders remain it gives next_cursor, and passing that as cursor gives the next ones, as far back as the orders go. "+
			"For an order on its way it adds the live status, expected arrival and a tracking link. "+
			"The item ids can go to update_basket to order the same things again: pass grams, not quantity, for a line that shows grams. "+
			"An order's store field is what search_items and update_basket take as store. "+
			"placed is in local time with no zone named. placed_utc, which matches the UTC times in order messages, "+
			"is given for orders on their way; track_order with its id gives it for other orders Yandex Eats still follows. "+
			"payment_failed lists orders of the last week that Yandex Eats made but could not take the payment for: nothing comes of those. "+
			"A problem field says what is missing from an order.", orderHistory)
	readTool(r, "track_order",
		"Check an order's live status in Yandex Eats' words, its expected arrival, the delivery code the courier asks for, "+
			"the store, the total and a link that opens it in the Yandex Eats app. Give an order id, or leave it out "+
			"for every order still on its way. A problem field says what is missing from an order.", trackOrder)
}

type historyIn struct {
	Limit  int    `json:"limit,omitempty" jsonschema:"how many orders, newest first; default 5, at most 20"`
	Cursor string `json:"cursor,omitempty" jsonschema:"next_cursor of an earlier answer, for the orders older than it listed; leave out to start at the newest"`
}

type orderItemView struct {
	ID        string    `json:"item_id"`
	Quantity  int       `json:"quantity,omitempty"` // absent for a line sold by weight
	Grams     int       `json:"grams,omitempty"`    // what was bought of a line sold by weight
	Untrusted Untrusted `json:"untrusted"`          // the item's name
}

type orderView struct {
	OrderID      string          `json:"order_id"`
	StoreID      string          `json:"store_id"`
	Store        string          `json:"store,omitempty"`      // what search_items and update_basket take as store
	Placed       *Untrusted      `json:"placed,omitempty"`     // date and time, local, from Yandex Eats' list
	PlacedUTC    string          `json:"placed_utc,omitempty"` // only Yandex Eats' order details give an exact time
	Status       Untrusted       `json:"status"`               // in Yandex Eats' words
	OnItsWay     bool            `json:"on_its_way"`
	ArrivesInMin *Untrusted      `json:"expected_arrival_minutes,omitempty"`
	DeliveryCode *Untrusted      `json:"delivery_code,omitempty"`
	Total        *Money          `json:"total,omitempty"`
	Items        []orderItemView `json:"items,omitempty"`
	Link         string          `json:"tracking_link,omitempty"`
	Untrusted    Untrusted       `json:"untrusted"`         // the store's name
	Problem      string          `json:"problem,omitempty"` // what is missing from this order
}

func isOnItsWay(t *wolt.Tracking) bool {
	return t.StatusCode != "delivered" && !wolt.NotOrdered(t.StatusCode)
}

// live adds what Yandex Eats knows about an order on its way.
func (v *orderView) live(lang string, t *wolt.Tracking, withCode bool) {
	v.Status = Untrusted{Text: shortened(t.Status)}
	v.OnItsWay = isOnItsWay(t)
	if t.Estimate != "" && v.OnItsWay {
		v.ArrivesInMin = &Untrusted{Text: shortened(t.Estimate)}
	}
	if withCode && v.OnItsWay && t.DeliveryCode != "" {
		v.DeliveryCode = &Untrusted{Text: shortened(t.DeliveryCode)}
	}
	v.Link = wolt.OrderLink(lang, t.OrderID)
	if !t.PlacedAt.IsZero() {
		v.PlacedUTC = t.PlacedAt.UTC().Format("2006-01-02 15:04 UTC")
	}
}

// note records something missing from the order.
func (v *orderView) note(problem string) {
	v.Problem = strings.TrimSpace(v.Problem + " " + problem)
}

func (v *orderView) setTotal(minor int64, currency string) {
	if currency == "" {
		return
	}
	m, err := money(wolt.Money{Amount: minor, Currency: currency})
	if err != nil {
		v.note("The total is not shown: its currency cannot be shown safely here, so see the Yandex Eats app for it.")
		return
	}
	v.Total = &m
}

// stopsOrders reports a failed live status that must fail the whole call, so that the session can
// refresh its token and try again. Any other failure costs only that order its live status.
func stopsOrders(err error) bool {
	return errors.Is(err, wolt.ErrUnauthorized) || errors.Is(err, wolt.ErrSignedOut)
}

const (
	noLiveStatus = "The live status could not be read; try track_order again later."
	pastLive     = "The live status was not read: too many orders are on their way for one answer. Give track_order this order id."
)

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

// placedText writes the list's day-first "14/03/2027, 19:05" as "14 Mar 2027, 19:05", which no
// reader takes for month-first; text in another shape is passed on as it is.
func placedText(s string) string {
	t, err := time.Parse("02/01/2006, 15:04", s)
	if err != nil {
		return s
	}
	return t.Format("2 Jan 2006, 15:04") + " local time, no zone given"
}

func historyView(lang string, o wolt.Order) orderView {
	v := orderView{OrderID: o.ID, StoreID: o.StoreID, Status: Untrusted{Text: shortened(o.Status)},
		OnItsWay: o.Active, Untrusted: Untrusted{Name: shortened(o.StoreName)}}
	if wolt.CheckSlug(o.StoreSlug) == nil {
		v.Store = o.StoreSlug
	}
	if o.Placed != "" {
		v.Placed = &Untrusted{Text: shortened(placedText(o.Placed))}
	}
	v.setTotal(o.TotalMinor, o.Currency)
	for _, i := range o.Items {
		iv := orderItemView{ID: i.ID, Quantity: i.Count, Grams: i.Grams, Untrusted: Untrusted{Name: shortened(i.Name)}}
		if i.Grams > 0 {
			iv.Quantity = 0
		}
		v.Items = append(v.Items, iv)
	}
	if o.Active {
		v.Link = wolt.OrderLink(lang, o.ID)
	}
	return v
}

func isNotFound(err error) bool {
	var st *wolt.StatusError
	return errors.As(err, &st) && st.Status == http.StatusNotFound
}

// noList is for an answer with no orders that does not show there are none.
const noList = "Yandex Eats gave no list of orders, so nothing can be told from this: look in the Yandex Eats app."

type historyOut struct {
	Orders []orderView  `json:"orders"`
	Failed []failedView `json:"payment_failed,omitempty"`
	Next   string       `json:"next_cursor,omitempty"` // for the orders older than these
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

const badCursor = "That is not a cursor order_history gave. Leave cursor out to start at the newest orders."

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

// staleCursor reports whether Yandex Eats gave a definite no to a page it named itself.
func staleCursor(err error) bool {
	var st *wolt.StatusError
	return errors.As(err, &st) && st.Status >= 400 && st.Status < 500
}

// failedView is an order that Yandex Eats made and could not take the payment for.
type failedView struct {
	OrderID   string    `json:"order_id"`
	Number    string    `json:"order_number,omitempty"` // what Yandex Eats' support knows it by
	StoreID   string    `json:"store_id,omitempty"`
	PlacedUTC string    `json:"placed_utc"`
	Total     *Money    `json:"total,omitempty"`
	Provider  string    `json:"payment_provider,omitempty"`
	Untrusted Untrusted `json:"untrusted"` // the store's name, and why in Yandex Eats' words
}

func failedOrders(ctx context.Context, d *Deps, tok string) ([]failedView, error) {
	all, err := d.Wolt.FailedOrders(ctx, tok, time.Now().Add(-failedFor), maxFailed)
	views := make([]failedView, 0, len(all))
	for _, f := range all {
		v := failedView{OrderID: f.ID, Number: f.Number, StoreID: f.StoreID, Provider: f.Provider,
			PlacedUTC: f.PlacedAt.Format("2006-01-02 15:04 UTC"), Untrusted: Untrusted{Name: shortened(f.StoreName), Text: shortened(f.Reason)}}
		if m, err := money(f.Total); err == nil && f.Total.Amount > 0 {
			v.Total = &m
		}
		views = append(views, v)
	}
	return views, err
}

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
	d := c.Deps()
	out := historyOut{Orders: []orderView{}}
	listed, lost, failedNote := true, false, ""
	err = c.Session(ctx, func(ctx context.Context, tok string) error {
		out.Orders, out.Next = out.Orders[:0], ""
		page, err := d.Wolt.OrdersPage(ctx, tok, at.Page)
		switch {
		case errors.Is(err, wolt.ErrPageToken), at.Page != "" && staleCursor(err):
			return refuse("Yandex Eats does not take this cursor, or no longer does. Leave cursor out to start at the newest orders.")
		case err != nil:
			return err
		}
		listed = page.Listed
		all := page.Orders
		rest := all[min(at.Given, len(all)):]
		switch {
		case len(rest) > limit:
			rest = rest[:limit]
			out.Next = historyCursor{Page: at.Page, Given: at.Given + limit}.String()
		case page.Next != "":
			out.Next = historyCursor{Page: page.Next}.String()
		default:
			lost = page.Older
		}
		live := 0
		for _, o := range rest {
			v := historyView(d.Language, o)
			switch {
			case !o.Active:
			case live == maxLive:
				v.note(pastLive)
			default:
				live++
				t, err := d.Wolt.TrackOrder(ctx, tok, o.ID, all)
				switch {
				case stopsOrders(err):
					return err
				case isNotFound(err): // an old order Yandex Eats no longer follows lacks nothing
				case err != nil:
					v.note(noLiveStatus)
				default:
					v.live(d.Language, t, false)
				}
			}
			out.Orders = append(out.Orders, v)
		}
		if in.Cursor != "" { // failed payments are of the last week, so they are told with the newest orders
			return nil
		}
		out.Failed, err = failedOrders(ctx, d, tok)
		switch {
		case stopsOrders(err):
			return err
		case err != nil:
			failedNote = " Whether the payment of an order failed lately could not be read."
		case len(out.Failed) > 0:
			failedNote = fmt.Sprintf(" The payment of %d order(s) failed lately, so nothing comes of them: see payment_failed.", len(out.Failed))
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	older := ""
	switch {
	case out.Next != "":
		older = " There may be older orders: pass next_cursor as cursor for them."
	case lost:
		older = " There are older orders, but Yandex Eats named them in a way that cannot be followed here: see the Yandex Eats app for them."
	case in.Cursor != "" && listed:
		older = " These are the oldest: there are no orders before them."
	}
	if len(out.Orders) == 0 {
		switch {
		case !listed:
			return out, noList + failedNote, nil
		case out.Next != "" || lost:
			return out, "No orders are listed here." + older + failedNote, nil
		case in.Cursor != "":
			return out, "There are no older orders.", nil
		}
		return out, "There are no orders yet." + failedNote, nil
	}
	return out, fmt.Sprintf("%d order(s), newest first. To order the same again, pass the item ids and quantities (grams for items sold by weight) to update_basket. "+
		"The placed times are local, with no zone named; order messages use UTC. placed_utc gives that "+
		"for orders on their way; for other orders Yandex Eats still follows, track_order with its id gives it.", len(out.Orders)) + older + failedNote + countNote(out.Orders), nil
}

type trackIn struct {
	OrderID string `json:"order_id,omitempty" jsonschema:"an order id from order_history; leave out for every order still on its way"`
}

type trackOut struct {
	Orders []orderView `json:"orders"`
}

func trackView(lang string, t *wolt.Tracking) orderView {
	v := orderView{OrderID: t.OrderID, StoreID: t.StoreID, Untrusted: Untrusted{Name: shortened(t.StoreName)}}
	v.live(lang, t, true)
	v.setTotal(t.TotalMinor, t.Currency)
	return v
}

func trackOrder(ctx context.Context, c *Call, in trackIn) (any, string, error) {
	d := c.Deps()
	out := trackOut{Orders: []orderView{}}
	more, listed := false, 0
	err := c.Session(ctx, func(ctx context.Context, tok string) error {
		out.Orders = out.Orders[:0]
		if in.OrderID != "" {
			t, err := d.Wolt.TrackOrder(ctx, tok, in.OrderID, nil)
			switch {
			case errors.Is(err, wolt.ErrInvalidID):
				return refuse("That is not an order id; order_history lists them.")
			case isNotFound(err):
				return refuse("Yandex Eats has no order with that id.")
			case err != nil:
				return err
			}
			out.Orders = append(out.Orders, trackView(d.Language, t))
			return nil
		}
		all, older, err := d.Wolt.HistoryPage(ctx, tok, 50)
		if err != nil {
			return err
		}
		more, listed = older, len(all)
		live := 0
		for _, o := range all {
			if !o.Active {
				continue
			}
			// What the list says of the order, so that it is not lost without its live status.
			v := historyView(d.Language, o)
			v.Items = nil
			if live == maxLive {
				v.note(pastLive)
			} else {
				live++
				t, err := d.Wolt.TrackOrder(ctx, tok, o.ID, all)
				switch {
				case stopsOrders(err):
					return err
				case isNotFound(err):
				case err != nil:
					v.note(noLiveStatus)
				default:
					store := v.Store // only the list names it
					v = trackView(d.Language, t)
					v.Store = store
				}
			}
			out.Orders = append(out.Orders, v)
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	if len(out.Orders) == 0 {
		// Older orders past a full page are delivered ones; only a missing list leaves this unknown.
		if more && listed == 0 {
			return out, noList, nil
		}
		return out, "No orders are on their way.", nil
	}
	return out, fmt.Sprintf("%d order(s). The status is in Yandex Eats' words; give the delivery code to the courier if one is shown.", len(out.Orders)) + countNote(out.Orders), nil
}
