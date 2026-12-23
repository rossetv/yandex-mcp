package wolt

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// LocalName is one language of an item's name.
type LocalName struct {
	Value string `json:"value"`
	Lang  string `json:"lang"`
}

// PurchaseItem is one basket line as the purchase call sends it. Amounts are minor units.
// Restrictions (such as "delivery_handshake" and "alcohol") are the acknowledgements Wolt wants for
// the line: sending them as the item carries them is how the web app ticks them.
type PurchaseItem struct {
	ID                      string            `json:"id"`
	ConfigIndex             int               `json:"configIndex"`
	Count                   int               `json:"count"`
	Name                    []LocalName       `json:"name"`
	ExcludeFromCredits      bool              `json:"exclude_from_credits"`
	ExcludeFromDiscountsMin bool              `json:"exclude_from_discounts_min_basket"`
	FromRecommendation      bool              `json:"from_recommendation"`
	AlcoholPercentage       int               `json:"alcohol_percentage"`
	ProductHierarchyTags    []string          `json:"product_hierarchy_tags"`
	VATCategoryCode         string            `json:"vat_category_code"`
	VATPercentage           int               `json:"vat_percentage"`
	VATPercentageDecimal    string            `json:"vat_percentage_decimal"`
	BasePrice               int64             `json:"baseprice"`
	EndAmount               int64             `json:"end_amount"`
	Restrictions            []json.RawMessage `json:"restrictions"`
	Options                 []json.RawMessage `json:"options"`
	Checksum                string            `json:"checksum"`
	OriginalPrice           int64             `json:"original_price,omitempty"`
	Weighted                *WeighedLine      `json:"weighted_item_info,omitempty"`

	// Only the consent check sends these two.
	Category             string `json:"-"`
	ExcludeFromDiscounts bool   `json:"-"`
}

// BrowserInfo is what the web app tells Wolt about the browser it pays from.
type BrowserInfo struct {
	ColorDepth     int    `json:"color_depth"` //nolint:misspell // wire text
	JavaEnabled    bool   `json:"java_enabled"`
	Language       string `json:"language"`
	ScreenHeight   int    `json:"screen_height"`
	ScreenWidth    int    `json:"screen_width"`
	TimeZoneOffset int    `json:"time_zone_offset"`
	UserAgent      string `json:"user_agent"`
}

// PurchaseRequest is what the person was shown and agreed to. Total, DeliveryPrice and BagFee come from the
// checkout preview, so what is charged is what was shown.
type PurchaseRequest struct {
	VenueID        string
	Country        string
	Currency       string
	Language       string // empty: the client's
	ReturnURL      string // the checkout page the card step would come back to
	Items          []PurchaseItem
	CardID         string
	DeliveryInfoID string
	Total          int64
	DeliveryPrice  int64
	BagFee         *int64 // nil when the bill has none
	CheckoutID     string
	PreEstimate    string // the delivery estimate the checkout showed, such as "30-40"

	// Stop, once closed, keeps an order that has not left yet from being sent. One that has left goes on.
	Stop <-chan struct{}

	// DeviceID tells Wolt's fraud check which device pays: the same one for every order of a login. A fresh one
	// is made when empty.
	DeviceID string

	// Fresh ones are made when empty; a test sets them to get the same body twice.
	Nonce string
	At    time.Time
}

type dateField struct {
	Date int64 `json:"$date"`
}

type oidField struct {
	OID string `json:"$oid"`
}

type shadow struct {
	EndAmount     int64    `json:"end_amount"`
	DeliveryPrice int64    `json:"delivery_price"`
	Credits       *int64   `json:"credits_amount"`
	UseToken      *bool    `json:"use_token"`
	BagFee        *int64   `json:"bag_fee"`
	Rounding      *int64   `json:"end_amount_rounding"`
	Loyalty       *int64   `json:"wolt_loyalty_currency_amount_converted"`
	Discounts     []string `json:"discounts"`
	Surcharges    []string `json:"surcharges"`
	Priority      *int64   `json:"priority_delivery_fee"`
	TimeSlot      *int64   `json:"time_slot_order_discount"`
	Offers        []string `json:"offers"`
}

type purchaseBody struct {
	ClientNonce     string         `json:"client_nonce"`
	RavelinDeviceID string         `json:"ravelin_device_id"`
	SignatureTime   dateField      `json:"signature_datetime"`
	Language        string         `json:"language"`
	Currency        string         `json:"currency"`
	PreEstimate     string         `json:"client_pre_estimate"`
	ConsumerComment string         `json:"consumer_comment"`
	CorporateOrder  string         `json:"corporate_order_comment"`
	DeliveryMethod  string         `json:"delivery_method"`
	Items           []PurchaseItem `json:"items"`
	Type            string         `json:"type"`
	Signature       string         `json:"signature"`
	PricingModel    int            `json:"pricing_model_version"`
	PaymentType     string         `json:"payment_method_type"`
	PaymentID       string         `json:"payment_method_id"`
	EndAmount       int64          `json:"end_amount"`
	TipAmount       *int64         `json:"tip_amount"`
	NoCredits       bool           `json:"no_credits_or_tokens"`
	DeviceChannel   string         `json:"device_channel"`
	ToType          string         `json:"to_type"`
	VenueID         string         `json:"venue_id"`
	Browser         BrowserInfo    `json:"browser_info"`
	PaymentLinks    struct {
		ReturnURL string `json:"return_url"`
	} `json:"payment_links"`
	DeliveryInfo struct {
		ID         oidField `json:"id"`
		AddrPicker bool     `json:"use_last_100m_address_picker"`
	} `json:"delivery_info"`
	DeliveryPrice int64  `json:"delivery_price"`
	BagFee        *int64 `json:"bag_fee,omitempty"`
	Additional    struct {
		NoContact bool `json:"no_contact_delivery"`
	} `json:"additional_checkout_options"`
	Discounts      []string `json:"discounts"`
	Offers         []string `json:"offers"`
	Surcharges     []string `json:"surcharges"`
	UseToken       bool     `json:"use_token"`
	PriceShadowing shadow   `json:"price_shadowing"`
	MenuSource     string   `json:"menu_items_source"`
	CheckoutID     string   `json:"checkout_id"`
	SelfCancel     bool     `json:"use_self_service_cancellation"`
}

// NewDeviceID makes an id for PurchaseRequest.DeviceID. Wolt's web app makes one for a browser and keeps it.
func NewDeviceID() string { return "rjs-" + newUUID() }

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

var errStopping = errors.New("the server is stopping, so nothing was ordered")

var errPurchaseRequest = errors.New("wolt: the purchase request is incomplete")

func (c *Client) purchaseBody(r PurchaseRequest, browser BrowserInfo) (purchaseBody, error) {
	if CheckID(r.VenueID) != nil || CheckID(r.DeliveryInfoID) != nil || CheckCardID(r.CardID) != nil ||
		r.Currency == "" || r.Total <= 0 || len(r.Items) == 0 || r.CheckoutID == "" {
		return purchaseBody{}, errPurchaseRequest
	}
	items := make([]PurchaseItem, len(r.Items))
	for i, it := range r.Items {
		if CheckID(it.ID) != nil || it.Count <= 0 {
			return purchaseBody{}, errPurchaseRequest
		}
		if it.Options == nil {
			it.Options = []json.RawMessage{}
		}
		if it.Restrictions == nil {
			it.Restrictions = []json.RawMessage{}
		}
		items[i] = it
	}
	if r.Nonce == "" {
		r.Nonce = newUUID()
	}
	if r.DeviceID == "" {
		r.DeviceID = NewDeviceID()
	}
	if r.At.IsZero() {
		r.At = c.now()
	}
	if r.Language == "" {
		r.Language = c.lang
	}
	b := purchaseBody{
		ClientNonce: r.Nonce, RavelinDeviceID: r.DeviceID, SignatureTime: dateField{r.At.UnixMilli()},
		Language: r.Language, Currency: r.Currency, PreEstimate: r.PreEstimate,
		DeliveryMethod: "homedelivery", Items: items, Type: "purchase", Signature: "N/A", PricingModel: 2023,
		PaymentType: "card", PaymentID: r.CardID, EndAmount: r.Total, DeviceChannel: "browser", ToType: "venue",
		VenueID: r.VenueID, Browser: browser, DeliveryPrice: r.DeliveryPrice, BagFee: r.BagFee,
		Discounts: []string{}, Offers: []string{}, Surcharges: []string{},
		MenuSource: "consumer-assortment", CheckoutID: r.CheckoutID, SelfCancel: true,
	}
	b.PaymentLinks.ReturnURL = r.ReturnURL
	b.DeliveryInfo.ID = oidField{r.DeliveryInfoID}
	b.DeliveryInfo.AddrPicker = true
	b.PriceShadowing = shadow{EndAmount: r.Total, DeliveryPrice: r.DeliveryPrice, BagFee: r.BagFee,
		Discounts: []string{}, Surcharges: []string{}, Offers: []string{}}
	return b, nil
}

// OutcomeKind says what became of a purchase attempt.
type OutcomeKind int

const (
	// OutcomeRefused: Wolt (or this client) refused; no order was made.
	OutcomeRefused OutcomeKind = iota + 1
	// OutcomeNeedsApp: Wolt asked for something this client cannot do, such as a card confirmation.
	OutcomeNeedsApp
	// OutcomeSuccess: Wolt confirmed the order.
	OutcomeSuccess
	// OutcomeUnknown: the request may have reached Wolt and what happened is not known (a timeout, a
	// cut connection, a 5xx, an answer that could not be read). An order may exist.
	OutcomeUnknown
)

// Outcome is the result of Purchase. Reason is in Wolt's words when Wolt gave any.
type Outcome struct {
	Kind    OutcomeKind
	OrderID string // set on success, and when Wolt answered with an order that is not confirmed
	Charged Money
	ETA     string
	Reason  string
}

// Purchase places the order, once. It never retries, whatever the answer. It sends nothing unless
// the client was built with WithOrdering, nor once r.Stop is closed.
func (c *Client) Purchase(ctx context.Context, tok string, r PurchaseRequest) Outcome {
	refused := func(why string) Outcome { return Outcome{Kind: OutcomeRefused, Reason: why} }
	if !c.ordering {
		return refused("ordering is switched off")
	}
	if c.err != nil {
		return refused("the Wolt address is not usable")
	}
	// The body names the same browser as the headers.
	browser := c.identity(ctx).Browser
	browser.Language = OrderLanguage(browser.Language, c.lang)
	b, err := c.purchaseBody(r, browser)
	if err != nil {
		return refused(err.Error())
	}
	// A stop ends the consent check, but never the order itself: that may have been taken.
	asking, done := context.WithCancel(ctx)
	defer done()
	go func() {
		select {
		case <-r.Stop:
			done()
		case <-asking.Done():
		}
	}()
	consents, err := c.requiredConsents(asking, tok, r)
	if err != nil {
		return refused("Wolt's consent check could not be made, so nothing was ordered")
	}
	if len(consents) > 0 {
		return Outcome{Kind: OutcomeNeedsApp, Reason: "Wolt asks for a consent this client cannot give: " + cleanWords(strings.Join(consents, "; "))}
	}
	stopped := func() error {
		select {
		case <-r.Stop:
			return errStopping
		default:
			return nil
		}
	}
	var raw json.RawMessage
	err = c.Do(ctx, Request{Method: http.MethodPost, Host: HostRestaurant, Path: "/v2/purchases", Body: b, Token: tok,
		checkoutSDK: true, device: b.RavelinDeviceID, last: stopped}, &raw)
	if errors.Is(err, errStopping) {
		return refused(err.Error())
	}
	return parsePurchase(raw, err, r)
}

type configItem struct {
	PurchaseItem
	Category             string `json:"category"`
	ExcludeFromDiscounts bool   `json:"exclude_from_discounts"`
}

// requiredConsents asks what the web app asks just before it buys: the consents Wolt still wants.
func (c *Client) requiredConsents(ctx context.Context, tok string, r PurchaseRequest) ([]string, error) {
	basket := make([]configItem, len(r.Items))
	for i, it := range r.Items {
		if it.Options == nil {
			it.Options = []json.RawMessage{}
		}
		if it.Restrictions == nil {
			it.Restrictions = []json.RawMessage{}
		}
		basket[i] = configItem{it, it.Category, it.ExcludeFromDiscounts}
	}
	body := struct {
		VenueID string       `json:"venue_id"`
		Country string       `json:"country"`
		Basket  []configItem `json:"basket"`
	}{r.VenueID, r.Country, basket}
	var out struct {
		Required []json.RawMessage `json:"required_consents"`
	}
	if err := c.Do(ctx, Request{Method: http.MethodPost, Host: HostRestaurant, Path: "/v1/post-checkout-config", Body: body, Token: tok}, &out); err != nil {
		return nil, err
	}
	// The first few say enough about why nothing was ordered.
	words := make([]string, 0, maxConsents)
	for _, raw := range out.Required[:min(len(out.Required), maxConsents)] {
		w := wordsOf(raw)
		if w == "" {
			w = "a consent Wolt did not describe"
		}
		words = append(words, w)
	}
	return words, nil
}

// wordsOf finds the text Wolt gave in an answer, or "".
func wordsOf(raw json.RawMessage) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return cleanWords(s)
		}
		return ""
	}
	for _, k := range []string{"message", "title", "description", "reason", "text", "name", "error"} {
		var s string
		if json.Unmarshal(m[k], &s) == nil {
			if s = cleanWords(s); s != "" {
				return s
			}
		}
	}
	return ""
}

// parsePurchase reads Wolt's answer to the order. Only an answer that clearly ordered nothing is
// NeedsApp; a 2xx that is not a confirmed order may still have made one, so it is Unknown.
func parsePurchase(raw json.RawMessage, err error, r PurchaseRequest) Outcome {
	if err != nil {
		var se *StatusError
		var re *RefusedError
		var ue *unauthorizedError
		var te *TransientError
		switch {
		case errors.As(err, &ue):
			return unclear(ue.answer)
		case errors.Is(err, ErrUnauthorized):
			return Outcome{Kind: OutcomeRefused, Reason: "Wolt did not accept the sign-in, so nothing was ordered"}
		case errors.As(err, &se):
			// A refusal that names an order, or is too long to tell, may not have stopped it.
			if se.answer.results {
				return unclear(se.answer)
			}
			// Nothing is retried, whatever Wolt asks for (a card, a 3-D Secure step).
			why := se.Words()
			if why == "" {
				why = fmt.Sprintf("Wolt did not accept the order (status %d)", se.Status)
			}
			return Outcome{Kind: OutcomeNeedsApp, Reason: why}
		case errors.As(err, &re):
			return Outcome{Kind: OutcomeRefused, Reason: "the order call is not allowed"}
		}
		// A timeout, a cut connection, a 5xx, a cancelled call: the request may have been taken.
		o := Outcome{Kind: OutcomeUnknown, Reason: "the outcome of the order is not known"}
		if errors.As(err, &te) {
			o.OrderID = te.orderID
		}
		return o
	}
	var a struct {
		Results *struct {
			ID struct {
				OID string `json:"$oid"`
			} `json:"id"`
			Status      string `json:"status"`
			Amount      int64  `json:"amount"`
			Currency    string `json:"currency"`
			PreEstimate string `json:"client_pre_estimate"`
		} `json:"results"`
	}
	if json.Unmarshal(raw, &a) != nil {
		return Outcome{Kind: OutcomeUnknown, OrderID: namedOrder(raw), Reason: "Wolt's answer could not be read"}
	}
	res := a.Results
	if res == nil || CheckID(res.ID.OID) != nil {
		return Outcome{Kind: OutcomeUnknown, Reason: unexpected(raw)}
	}
	if res.Status != "received" {
		return Outcome{Kind: OutcomeUnknown, OrderID: res.ID.OID, Reason: unexpected(raw)}
	}
	// The charge is known only from an amount in the currency of the request; otherwise it stays empty.
	var charged Money
	if res.Currency == r.Currency && res.Amount > 0 {
		charged = Money{Amount: res.Amount, Currency: r.Currency}
	}
	return Outcome{Kind: OutcomeSuccess, OrderID: res.ID.OID, Charged: charged, ETA: cleanWords(res.PreEstimate)}
}

// unclear is the outcome of a refused answer that may stand for an order.
func unclear(a refusedAnswer) Outcome {
	why := "the outcome of the order is not known"
	if a.words != "" {
		why += "; Wolt said: " + a.words
	}
	return Outcome{Kind: OutcomeUnknown, OrderID: a.orderID, Reason: why}
}

// namedOrder is the id of the order an answer names, or "".
func namedOrder(raw []byte) string {
	var a struct {
		Results struct {
			ID struct {
				OID string `json:"$oid"`
			} `json:"id"`
		} `json:"results"`
	}
	// A field of the wrong type elsewhere does not stop the id from being read.
	_ = json.Unmarshal(raw, &a)
	if CheckID(a.Results.ID.OID) != nil {
		return ""
	}
	return a.Results.ID.OID
}

func unexpected(raw json.RawMessage) string {
	if w := wordsOf(bytes.TrimSpace(raw)); w != "" {
		return w
	}
	return "Wolt answered, but not with a confirmed order"
}
