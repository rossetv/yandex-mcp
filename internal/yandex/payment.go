package yandex

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// PaymentUnclear is a reading that says neither that the order is unpaid nor that it is paid.
const PaymentUnclear PaymentState = "unclear"

// The host of the bank's approval page for each site, the only one a link to it is passed on from.
var bankHosts = map[string]string{
	"eda.yandex.kz": "trust-rs.yandex.kz", "eda.yandex.ru": "trust-rs.yandex.ru", "eda.yandex.by": "trust-rs.yandex.by",
	"eda.yandex.kg": "trust-rs.yandex.kg", "eda.yandex.uz": "trust-rs.yandex.uz", "eats.yandex.com": "trust-rs.yandex.com",
}

// bankHost is the site's one, and Kazakhstan's for a host that is none of the sites.
func (c *Client) bankHost() string { return cmp.Or(bankHosts[c.Host()], bankHosts["eda.yandex.kz"]) }

// PaymentStatus reads where the payment of an order stands, and how long Yandex asks to wait before the
// next reading. PaymentRefused is a failed attempt: the order is still there, unpaid. PaymentDone is only
// given for an order that is not cancelled.
func (c *Client) PaymentStatus(ctx context.Context, token, orderNr string) (Payment, time.Duration, error) {
	if err := CheckOrderNr(orderNr); err != nil {
		return Payment{}, 0, err
	}
	var out struct {
		Order struct {
			Order struct {
				ID string `json:"order_id"`
			} `json:"order"`
			Payment struct {
				Status  string          `json:"status"`
				Error   json.RawMessage `json:"error_message"`
				Payload struct {
					URL string `json:"url"`
				} `json:"payload"`
			} `json:"payment"`
		} `json:"order"`
		Meta struct {
			CheckAfter float64 `json:"check_after"`
		} `json:"meta"`
		Transparent json.RawMessage `json:"transparentPayment"`
	}
	send := c.operation(ctx)
	err := send(request{Method: http.MethodPost, Path: "/eats/v1/eats-payments/v1/order/tracking", Token: token, Order: orderNr, Settles: true,
		Body: map[string]string{"order_id": orderNr}}, &out)
	if err != nil {
		return Payment{}, 0, err
	}
	if id := out.Order.Order.ID; id != "" && id != orderNr {
		return Payment{}, 0, &shapeError{}
	}
	failed := string(out.Order.Payment.Error)
	if failed == "null" || failed == `""` {
		failed = ""
	}
	p := Payment{State: PaymentUnclear}
	switch status := out.Order.Payment.Status; {
	case status == "done":
		if failed == "" && (len(out.Transparent) == 0 || string(out.Transparent) == "null") {
			p.State = PaymentDone
		}
	case status == "cancelled":
		p.State = PaymentCancelled
	case status == "error":
		p.State = PaymentRefused
	case status == "3ds_required", status == "sbp_token_required":
		p.State = PaymentBank
		if u, err := url.Parse(out.Order.Payment.Payload.URL); err == nil && u.Scheme == "https" && u.User == nil && u.Host == c.bankHost() {
			p.VerifyURL = u.String()
		}
	case status == "pending", status == "qr_pay_required", strings.HasPrefix(status, "sbp_"):
		p.State = PaymentWaiting
	}
	var words string
	if json.Unmarshal(out.Order.Payment.Error, &words) == nil {
		p.Words = cleanWords(words)
	}
	// Yandex calls the payment of a cancelled order done too, even of one that nobody paid.
	if p.State == PaymentDone {
		cancelled, err := orderCancelled(send, token, orderNr)
		if err != nil {
			return Payment{}, 0, err
		}
		if cancelled {
			p.State, p.MaybeCharged = PaymentCancelled, true
		}
	}
	return p, time.Duration(max(out.Meta.CheckAfter, 0) * float64(time.Second)), nil
}

// statusOf is a status of an order, or of its payment, as the order itself gives it.
type statusOf struct {
	ID    *int   `json:"id"`
	Title string `json:"title"`
}

func (s statusOf) known() bool { return s.ID != nil || s.Title != "" }

func (s statusOf) is(id int, title string) bool {
	return s.ID != nil && *s.ID == id || s.Title == title
}

func (s statusOf) cancelled() bool { return s.is(5, "order.status.cancelled") }
func (s statusOf) unpaid() bool    { return s.is(0, "order.payment.status.unpaid") }

// OrderCancelled reports whether Yandex shows the order cancelled, by whomever.
func (c *Client) OrderCancelled(ctx context.Context, token, orderNr string) (bool, error) {
	if err := CheckOrderNr(orderNr); err != nil {
		return false, err
	}
	return orderCancelled(c.operation(ctx), token, orderNr)
}

func orderCancelled(send sender, token, orderNr string) (bool, error) {
	var out struct {
		Number string   `json:"order_nr"`
		Status statusOf `json:"status"`
	}
	// The payment status here is not read: it says unpaid of an order that was paid and refunded.
	err := send(request{Method: http.MethodGet, Path: orderPrefix + orderNr, Token: token, Order: orderNr, Settles: true}, &out)
	if err != nil {
		return false, err
	}
	if out.Number != orderNr || !out.Status.known() {
		return false, &shapeError{}
	}
	return out.Status.cancelled(), nil
}

// LastOrder is the last order Yandex tells of where it is asked what awaits payment. What its answer does
// not give is empty.
type LastOrder struct {
	// Awaits says it may still be waiting for its payment; else it is paid or cancelled.
	Awaits    bool
	Number    string
	CartID    string
	Total     *Money
	StoreSlug string
	StoreName string
}

// AwaitingPayment gives the order that awaits payment, or nil when there is none. The currency is the
// one the total is in.
func (c *Client) AwaitingPayment(ctx context.Context, token, currency string) (*LastOrder, error) {
	last, err := c.LastOrder(ctx, token, currency)
	if err != nil || last == nil || !last.Awaits {
		return nil, err
	}
	return last, nil
}

// LastOrder gives the last order, whatever became of it, or nil where Yandex tells of none: that one is
// there shows that it was made, also where it no longer awaits its payment.
func (c *Client) LastOrder(ctx context.Context, token, currency string) (*LastOrder, error) {
	var out map[string]json.RawMessage
	err := c.operation(ctx)(request{Method: http.MethodGet, Path: "/api/v1/orders/awaiting-payment", Token: token, Settles: true, EmptyOK: true}, &out)
	if err != nil {
		return nil, err
	}
	none := true
	for _, v := range out {
		switch string(v) {
		case "null", `""`, "{}":
		default:
			none = false
		}
	}
	if none {
		return nil, nil
	}
	// The web app renames the keys as it reads them, so either spelling may be on the wire.
	nr := scalar(out["order_nr"])
	if nr == "" {
		nr = scalar(out["orderNr"])
	}
	if CheckOrderNr(nr) != nil {
		return nil, &shapeError{}
	}
	a := &LastOrder{Number: nr, Awaits: !awaitsNothing(out)}
	var cart map[string]json.RawMessage
	var place struct {
		Slug string `json:"slug"`
		Name string `json:"name"`
	}
	_ = json.Unmarshal(out["cart"], &cart)
	_ = json.Unmarshal(cart["place"], &place)
	a.CartID = scalar(cart["id"])
	a.StoreSlug, a.StoreName = scalar(cart["place_slug"]), cleanWords(place.Name)
	if a.StoreSlug == "" {
		a.StoreSlug = place.Slug
	}
	c.rememberOrder(nr, a.StoreSlug)
	for _, k := range []string{"decimal_total", "total_rational", "total"} {
		if total, err := ParseMoney(scalar(cart[k]), currency); err == nil {
			a.Total = &total
			break
		}
	}
	return a, nil
}

// awaitsNothing is true of an order that awaiting-payment gives though it awaits no payment: Yandex gives
// the last order there, also once it is paid or cancelled. One that it calls unpaid still counts as
// awaiting, whatever else it says, since opening the checkout could cancel it. That every other payment
// status is past paying is assumed: only unpaid and refunded have been seen.
func awaitsNothing(order map[string]json.RawMessage) bool {
	var status, payment statusOf
	_ = json.Unmarshal(order["status"], &status)
	_ = json.Unmarshal(order["payment_status"], &payment)
	return status.cancelled() || string(order["awaiting_payment"]) == "false" && payment.known() && !payment.unpaid()
}

// scalar is a text or a number as text, and "" for anything else.
func scalar(raw json.RawMessage) string {
	var n json.Number
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

// CancelUnpaid gives up an order nobody paid; nil means Yandex accepted it. It works only with a
// context from WithGiveUp for the same order.
func (c *Client) CancelUnpaid(ctx context.Context, token, orderNr string) error {
	if err := CheckOrderNr(orderNr); err != nil {
		return err
	}
	// The client gives the body, which is always the same.
	return c.operation(ctx)(request{Method: http.MethodPost, Path: cancelPrefix + orderNr + cancelSuffix, Token: token,
		Order: orderNr, Settles: true}, nil)
}
