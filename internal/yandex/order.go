package yandex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

const (
	pathOrders = "/api/v1/orders"
	// The web app pays with a saved card under this number; 1 is another way to pay.
	paymentMethodCard = 5
)

var errIncompleteOrder = errors.New("yandex: the order is incomplete, so nothing was sent")

type orderPayment struct {
	RecentlyLinkCards bool `json:"recently_link_cards"`
}

type paymentInformation struct {
	Type     string `json:"type"`
	ID       string `json:"id"`
	Cost     string `json:"costForCustomer"`
	Currency string `json:"currency"`
}

type extendedOption struct {
	Type         string   `json:"type"`
	LeaveAtDoor  *bool    `json:"leave_at_the_door,omitempty"`
	AgreementIDs []string `json:"agreement_ids,omitempty"`
}

type orderBody struct {
	PaymentMethodID  int                `json:"payment_method_id"`
	Phone            string             `json:"phone"`
	ChangeOn         int                `json:"change_on"`
	PersonsQuantity  int                `json:"persons_quantity"`
	Payment          paymentInformation `json:"payment_information"`
	ExtendedOptions  []extendedOption   `json:"extended_options"`
	Cards            orderPayment       `json:"payment"`
	Slug             string             `json:"place_slug"`
	Address          json.RawMessage    `json:"address"`
	PlusSubscription bool               `json:"plus_subscription_toggle_state"`
	RequestID        string             `json:"request_id"`
}

// PlaceOrder orders the basket at the store on the terms of the offer, which spends the person's money.
// It sends the request once and never again, and gives the order's number; the order is not yet paid.
// SortOrderError says what an error means.
func (c *Client) PlaceOrder(ctx context.Context, token, slug string, addr Address, o Offer) (string, error) {
	address, err := checkoutAddress(addr)
	exp, known := CurrencyExponent(o.Hold.Currency)
	if err != nil || CheckSlug(slug) != nil || o.RequestID == "" || o.CardID == "" || o.Phone == "" || o.Promo || !known || o.Hold.Amount <= 0 {
		return "", errIncompleteOrder
	}
	unit := int64(1)
	for range exp {
		unit *= 10
	}
	body := orderBody{
		PaymentMethodID: paymentMethodCard,
		Phone:           o.Phone,
		// The web app names the amount the bank is to hold, not the offer's price.
		Payment: paymentInformation{Type: "card", ID: o.CardID, Currency: o.Hold.Currency,
			Cost: fmt.Sprintf("%d.%0*d", o.Hold.Amount/unit, exp, o.Hold.Amount%unit)},
		ExtendedOptions: []extendedOption{},
		Slug:            slug,
		Address:         address,
		RequestID:       o.RequestID,
	}
	if o.LeaveAtDoorVisible {
		body.ExtendedOptions = append(body.ExtendedOptions, extendedOption{Type: "delivery_options", LeaveAtDoor: new(bool)})
	}
	var agreed []string
	for _, a := range o.Agreements {
		if a.Required {
			agreed = append(agreed, a.ID)
		}
	}
	if len(agreed) > 0 {
		body.ExtendedOptions = append(body.ExtendedOptions, extendedOption{Type: "agreement_confirmations", AgreementIDs: agreed})
	}
	var out struct {
		Number string `json:"order_nr"`
	}
	at := Point{Lat: addr.Lat, Lon: addr.Lon}
	r := request{Method: http.MethodPost, Path: pathOrders, Token: token, At: &at, Checkout: slug, Body: body}
	if err := c.operation(ctx)(r, &out); err != nil {
		return "", err
	}
	if CheckOrderNr(out.Number) != nil {
		return "", &shapeError{}
	}
	c.rememberOrder(out.Number, slug)
	return out.Number, nil
}

// OrderFailure says what an error of PlaceOrder means for the person's money.
type OrderFailure int

const (
	// OrderUnknown: an order may have been made.
	OrderUnknown OrderFailure = iota
	// OrderRefused: nothing was ordered.
	OrderRefused
	// OrderSignedOut: nothing was ordered, because the sign-in was not accepted or the call is forbidden.
	OrderSignedOut
)

// SortOrderError sorts an error of PlaceOrder. Only what clearly ordered nothing is said to have.
func SortOrderError(err error) OrderFailure {
	var status *StatusError
	switch {
	case errors.Is(err, ErrUnauthorized), errors.Is(err, ErrSignedOut):
		return OrderSignedOut
	case errors.As(err, &status):
		switch {
		case status.Status == http.StatusForbidden:
			return OrderSignedOut
		case status.Explained && status.Status >= 400 && status.Status < 500:
			return OrderRefused
		}
	case errors.Is(err, ErrNotSent), errors.Is(err, errIncompleteOrder):
		return OrderRefused
	}
	return OrderUnknown
}
