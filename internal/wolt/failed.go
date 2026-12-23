package wolt

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

// paymentFailed are the codes of an order that Wolt made and could not take the payment for.
var paymentFailed = map[string]bool{
	"deferred_payment_failed": true, "process_payment_failed": true, "payment_method_not_valid_error": true,
}

// NotOrdered reports whether a code of an order's details means that nothing comes of the order.
func NotOrdered(code string) bool {
	return code == "rejected" || code == "cancelled" || paymentFailed[code]
}

// FailedOrder is an order whose payment failed. All but ID, StatusCode and PlacedAt are empty when
// its details could not be read.
type FailedOrder struct {
	ID         string
	StatusCode string
	StoreName  string
	PlacedAt   time.Time
	StoreID    string
	Number     string // what Wolt's support knows the order by; digits only
	Provider   string // who was to take the payment, such as "adyen"; a plain word
	Reason     string // in Wolt's words
	Total      Money
}

var (
	numberRE   = regexp.MustCompile(`^[0-9]{1,12}$`)
	providerRE = regexp.MustCompile(`^[a-z0-9_-]{1,30}$`)
)

// failedListed is how many of the latest orders are searched for failed ones.
const failedListed = 10

// FailedOrders are the person's latest orders whose payment failed since then, newest first, at most
// limit. HistoryPage leaves these out.
func (c *Client) FailedOrders(ctx context.Context, tok string, since time.Time, limit int) ([]FailedOrder, error) {
	var out struct {
		Orders []struct {
			ID     string `json:"purchase_id"`
			Status string `json:"status"`
			Venue  string `json:"venue_name"`
			Placed int64  `json:"payment_time_ts"`
		} `json:"orders"`
	}
	err := c.Do(ctx, Request{Method: http.MethodGet, Host: HostConsumer, Path: "/order-tracking-api/v1/order_history/",
		Query: url.Values{"limit": {strconv.Itoa(failedListed)}}, Token: tok}, &out)
	if err != nil {
		return nil, err
	}
	var failed []FailedOrder
	for _, o := range out.Orders {
		at := time.UnixMilli(o.Placed).UTC()
		if len(failed) == limit || !paymentFailed[o.Status] || CheckID(o.ID) != nil || at.Before(since) {
			continue
		}
		f := FailedOrder{ID: o.ID, StatusCode: o.Status, StoreName: cleanWords(o.Venue), PlacedAt: at}
		if err := c.whyFailed(ctx, tok, &f); err != nil && (errors.Is(err, ErrUnauthorized) || ctx.Err() != nil) {
			return nil, err
		}
		failed = append(failed, f)
	}
	return failed, nil
}

// whyFailed adds what the order's details say.
func (c *Client) whyFailed(ctx context.Context, tok string, f *FailedOrder) error {
	var out struct {
		Details struct {
			ID       string          `json:"order_id"`
			Number   string          `json:"order_number"`
			VenueID  string          `json:"venue_id"`
			Amount   int64           `json:"payment_amount"`
			Currency string          `json:"currency"`
			Reason   json.RawMessage `json:"rejection_reason"`
			Method   struct {
				Provider string `json:"provider"`
			} `json:"payment_method"`
		} `json:"order_details"`
	}
	err := c.Do(ctx, Request{Method: http.MethodGet, Host: HostRestaurant, Path: "/v2/order_details/purchase_tracking/" + f.ID, Token: tok}, &out)
	if err != nil {
		return err
	}
	d := out.Details
	if d.ID != f.ID {
		return &shapeError{"the answer has an unexpected shape"}
	}
	f.StoreID, f.Total, f.Reason = d.VenueID, Money{d.Amount, d.Currency}, wordsOf(d.Reason)
	// These two go into this server's own sentences, so nothing but a number and a plain word gets through.
	if numberRE.MatchString(d.Number) {
		f.Number = d.Number
	}
	if providerRE.MatchString(d.Method.Provider) {
		f.Provider = d.Method.Provider
	}
	return nil
}
