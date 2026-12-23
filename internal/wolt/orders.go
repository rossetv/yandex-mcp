package wolt

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	defaultHistory = 10
	maxHistory     = 50
)

// Order is one past or current order. It never holds the delivery address, payment details,
// phone numbers or anything about the courier.
type Order struct {
	ID         string
	StoreID    string
	StoreSlug  string
	StoreName  string
	Placed     string // when it was placed, as Wolt writes it in the list (local time, no zone)
	PlacedAt   time.Time
	Status     string // Wolt's words, such as "In progress"
	StatusCode string // Wolt's code for it, such as "IN_PROGRESS"
	Active     bool   // still on its way: Wolt offers tracking for it
	Items      []OrderItem
	Total      string // as Wolt formats it
	TotalMinor int64
	Currency   string // empty when Wolt's total does not start with the code
}

// OrderItem is one line of an order. Amount is the whole line's price in minor units. A line sold by
// weight has Count 1 and its weight in Grams.
type OrderItem struct {
	ID     string
	Name   string
	Count  int
	Amount int64
	Grams  int // what was bought, for a line sold by weight; 0 otherwise
}

// Tracking is the live state of one order.
type Tracking struct {
	OrderID      string
	StoreID      string
	StoreName    string
	Status       string // Wolt's words when the order is in the list, else made from the code
	StatusCode   string // such as "received", "acknowledged", "delivered"
	Estimate     string // expected minutes until arrival, such as "30-40"; empty when Wolt gives none
	DeliveryCode string // what the courier asks for; empty when Wolt gives none
	PlacedAt     time.Time
	TotalMinor   int64
	Currency     string
	Items        []OrderItem
}

type wireOrder struct {
	ID     string `json:"purchase_id"`
	Time   string `json:"timestamp"`
	Total  string `json:"total"`
	Status struct {
		Value string `json:"value"`
	} `json:"status"`
	Telemetry struct {
		EndAmount int64  `json:"end_amount"`
		Type      string `json:"order_status_type"`
	} `json:"telemetry"`
	CTA *struct {
		Enabled bool   `json:"enabled"`
		Link    string `json:"link"`
	} `json:"call_to_action"`
	Items []struct {
		ID     string        `json:"id"`
		Name   string        `json:"name"`
		Count  int           `json:"count"`
		Amount int64         `json:"end_amount"`
		Weight *WeightedInfo `json:"weighted_item_info"`
	} `json:"items"`
	Venue struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
		Name string `json:"name"`
	} `json:"venue"`
}

// OrderHistory lists the person's latest orders, newest first, at most limit of them.
func (c *Client) OrderHistory(ctx context.Context, tok string, limit int) ([]Order, error) {
	orders, _, err := c.HistoryPage(ctx, tok, limit)
	return orders, err
}

// HistoryPage is OrderHistory, and whether there may be older orders than those it lists.
func (c *Client) HistoryPage(ctx context.Context, tok string, limit int) ([]Order, bool, error) {
	if limit < 1 {
		limit = defaultHistory
	}
	limit = min(limit, maxHistory)
	p, err := c.OrdersPage(ctx, tok, "")
	if err != nil {
		return nil, false, err
	}
	// A full page counts as cut off even when Wolt names no next one, and an answer without its list
	// says nothing about older orders.
	more := !p.Listed || len(p.Orders) >= limit || p.Older
	return p.Orders[:min(limit, len(p.Orders))], more, nil
}

// maxPageToken bounds the name of a page of orders, which Wolt writes and a caller hands back.
const maxPageToken = 1024

// ErrPageToken means a page of orders was asked for by a name that cannot be one of Wolt's.
var ErrPageToken = errors.New("wolt: not a page of orders")

// OrdersPage is one page of the person's orders as Wolt cuts them, newest first.
type OrdersPage struct {
	Orders []Order
	Listed bool   // false when the answer had no list, which says nothing about the orders
	Older  bool   // Wolt names a page of older orders
	Next   string // that page's name for OrdersPage; empty when there is none, or it cannot be passed on
}

// OrdersPage reads the page of orders that page names; "" names the latest ones.
func (c *Client) OrdersPage(ctx context.Context, tok, page string) (OrdersPage, error) {
	if page != "" && !pageToken(page) {
		return OrdersPage{}, ErrPageToken
	}
	var q url.Values
	if page != "" {
		q = url.Values{"page_token": {page}}
	}
	var out struct {
		Orders []wireOrder     `json:"orders"`
		Next   json.RawMessage `json:"next_page_token"`
	}
	err := c.Do(ctx, Request{Method: http.MethodGet, Host: HostConsumer, Path: "/order-xp/web/v1/pages/orders", Query: q, Token: tok, appLocale: true}, &out)
	if err != nil {
		return OrdersPage{}, err
	}
	next := string(out.Next)
	res := OrdersPage{Orders: make([]Order, 0, len(out.Orders)), Listed: out.Orders != nil,
		Older: next != "" && next != "null" && next != `""`}
	if s := ""; json.Unmarshal(out.Next, &s) == nil && pageToken(s) {
		res.Next = s
	}
	for _, w := range out.Orders {
		o := Order{ID: w.ID, StoreID: w.Venue.ID, StoreSlug: w.Venue.Slug, StoreName: w.Venue.Name,
			Placed: w.Time, Status: w.Status.Value, StatusCode: w.Telemetry.Type,
			Active: w.CTA != nil && w.CTA.Enabled && w.CTA.Link == "ORDER_TRACKING",
			Total:  w.Total, TotalMinor: w.Telemetry.EndAmount, Currency: currencyOf(w.Total)}
		for _, i := range w.Items {
			item := OrderItem{ID: i.ID, Name: i.Name, Count: i.Count, Amount: i.Amount}
			if i.Weight != nil {
				item.Grams = i.Weight.PurchasedGrams
			}
			o.Items = append(o.Items, item)
		}
		res.Orders = append(res.Orders, o)
	}
	return res, nil
}

// pageToken reports whether s can name a page of orders: bounded text without control characters.
func pageToken(s string) bool {
	if s == "" || len(s) > maxPageToken || !utf8.ValidString(s) {
		return false
	}
	return !strings.ContainsFunc(s, unicode.IsControl)
}

// currencyOf reads the currency code a formatted total starts with, such as "EUR" in "EUR12.50".
func currencyOf(total string) string {
	if len(total) < 3 {
		return ""
	}
	for _, r := range total[:3] {
		if r > unicode.MaxASCII || !unicode.IsUpper(r) {
			return ""
		}
	}
	return total[:3]
}

type wireDetails struct {
	ID       string `json:"order_id"`
	Status   string `json:"status"`
	Currency string `json:"currency"`
	VenueID  string `json:"venue_id"`
	Venue    string `json:"venue_name"`
	Amount   int64  `json:"payment_amount"`
	Estimate string `json:"client_pre_estimate"`
	Code     string `json:"delivery_handshake_code"`
	Paid     struct {
		Date int64 `json:"$date"`
	} `json:"payment_time"`
	Items []struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Count  int    `json:"count"`
		Amount int64  `json:"end_amount"`
	} `json:"items"`
}

func (c *Client) details(ctx context.Context, tok, id string) (*Tracking, error) {
	var out struct {
		Details []wireDetails `json:"order_details"`
	}
	err := c.Do(ctx, Request{Method: http.MethodGet, Host: HostRestaurant, Path: "/v2/order_details/by_ids",
		Query: url.Values{"purchases": {id}}, Token: tok}, &out)
	if err != nil {
		return nil, err
	}
	// Without a list, or with an entry that does not say which order it is, Wolt has not said that it
	// does not know this one.
	unclear := out.Details == nil
	for _, d := range out.Details {
		if d.ID != id {
			unclear = unclear || d.ID == ""
			continue
		}
		t := &Tracking{OrderID: d.ID, StoreID: d.VenueID, StoreName: d.Venue, StatusCode: d.Status,
			Status: humanise(d.Status), Estimate: d.Estimate, DeliveryCode: d.Code,
			TotalMinor: d.Amount, Currency: d.Currency}
		if d.Paid.Date > 0 {
			t.PlacedAt = time.UnixMilli(d.Paid.Date).UTC()
		}
		for _, i := range d.Items {
			t.Items = append(t.Items, OrderItem{ID: i.ID, Name: i.Name, Count: i.Count, Amount: i.Amount})
		}
		return t, nil
	}
	if unclear {
		return nil, &shapeError{"the answer has an unexpected shape"}
	}
	return nil, &StatusError{Status: http.StatusNotFound}
}

// humanise turns a status code such as "on_the_way" into words.
func humanise(code string) string {
	s := strings.ReplaceAll(code, "_", " ")
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// statusWords are the app's words for the codes of an order's details, as its tracking page shows
// them. Wolt's answers carry no such text, only the code, and the order list only says "In progress"
// while an order is on its way, so a known code wins over it.
var statusWords = map[string]string{
	"received":     "Order received",
	"acknowledged": "Being prepared",
	"production":   "Being prepared",
	"delivering":   "On the way",
	"picked_up":    "On the way",
	"on_the_way":   "On the way",
	"ready":        "Being delivered",
	"delivered":    "Order delivered",
	"rejected":     "Rejected by the store",
	"cancelled":    "Cancelled",

	"deferred_payment_failed":        "Payment failed",
	"process_payment_failed":         "Payment failed",
	"payment_method_not_valid_error": "Payment failed",
}

// TrackOrder reads the live state of one order. The status is in the app's words for a code Wolt is
// known to use, else in Wolt's words from the person's latest orders, else made from the code.
// known is the order list the caller already has; nil makes TrackOrder read it when it needs it.
func (c *Client) TrackOrder(ctx context.Context, tok, id string, known []Order) (*Tracking, error) {
	if err := CheckID(id); err != nil {
		return nil, err
	}
	t, err := c.details(ctx, tok, id)
	if err != nil {
		return nil, err
	}
	if w, ok := statusWords[t.StatusCode]; ok {
		t.Status = w
		return t, nil
	}
	if known == nil {
		if known, err = c.OrderHistory(ctx, tok, maxHistory); err != nil {
			return t, nil
		}
	}
	for _, o := range known {
		if o.ID == id && o.Status != "" {
			t.Status = o.Status
		}
	}
	return t, nil
}

// OrderByID reads one order by its id, from its details alone. An id Wolt does not know is a
// *StatusError with status 404.
func (c *Client) OrderByID(ctx context.Context, tok, id string) (*Tracking, error) {
	if err := CheckID(id); err != nil {
		return nil, err
	}
	return c.details(ctx, tok, id)
}

// OrderLink is the page that follows an order in Wolt, or "" when lang or id is not shaped like Wolt's.
func OrderLink(lang, id string) string {
	if !langRE.MatchString(lang) || CheckID(id) != nil {
		return ""
	}
	return "https://wolt.com/" + lang + "/me/order-tracking/" + id
}
