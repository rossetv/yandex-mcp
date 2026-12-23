package yandex

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// Why Checkout.Offer chooses no offer.
var (
	ErrNoCard          = errors.New("yandex: Yandex offers no such card for this order")
	ErrChooseCard      = errors.New("yandex: there are several cards and none is chosen")
	ErrSpeedNotOffered = errors.New("yandex: this delivery speed is not offered")
	ErrNoUsableOffer   = errors.New("yandex: the card cannot pay for this delivery now without spending Plus points")
	ErrSeveralOffers   = errors.New("yandex: Yandex gives more than one offer for this card and speed, so none is chosen")
)

// Card is a saved card checkout offers.
type Card struct {
	ID    string `json:"id"`
	Label string `json:"card"`
}

// Checkout is Yandex's checkout of the basket at one store for one address.
type Checkout struct {
	Cards []Card
	Phone string
	// AvailableNow says the order can be delivered as soon as possible.
	AvailableNow bool
	Agreements   []Agreement

	currency string
	offers   []wireOffer
}

type wireAmount struct {
	Value json.Number `json:"value"`
}

type wireAvailability struct {
	Available bool `json:"available"`
}

type wireCashback struct {
	Type string `json:"type"`
}

type wireOffer struct {
	RequestID    string           `json:"requestId"`
	Availability wireAvailability `json:"availability"`
	Pay          struct {
		Type         string           `json:"type"`
		ID           string           `json:"id"`
		Title        string           `json:"title"`
		System       string           `json:"system"`
		Number       string           `json:"number"`
		Cost         *wireAmount      `json:"costForCustomer"`
		Hold         *wireAmount      `json:"holdingAmount"`
		ServiceFee   *wireAmount      `json:"serviceFee"`
		Availability wireAvailability `json:"availability"`
		Cashback     *wireCashback    `json:"cashback"`
	} `json:"possiblePayment"`
	Receiving struct {
		Type    string      `json:"type"`
		Mapping string      `json:"mappingType"`
		Cost    *wireAmount `json:"cost"`
		Time    struct {
			Min json.Number `json:"min"`
			Max json.Number `json:"max"`
		} `json:"time"`
		AtDoor struct {
			Visible bool `json:"visible"`
		} `json:"leaveAtTheDoor"`
	} `json:"orderReceivingType"`
	Cashback *wireCashback   `json:"cashback"`
	Promo    json.RawMessage `json:"promocode"`
}

var mappingSpeeds = map[string]Speed{"delivery": SpeedStandard, "priority_delivery": SpeedPriority}

// Checkout asks for the offers of the basket at the store. It orders nothing.
func (c *Client) Checkout(ctx context.Context, token, slug string, addr Address) (Checkout, error) {
	if err := CheckSlug(slug); err != nil {
		return Checkout{}, err
	}
	address, err := checkoutAddress(addr)
	if err != nil {
		return Checkout{}, err
	}
	body := struct {
		Address  json.RawMessage `json:"address"`
		Slug     string          `json:"place_slug"`
		OneClick string          `json:"one_click_sub_toggle_state"`
		Payment  orderPayment    `json:"payment"`
	}{address, slug, "disabled", orderPayment{}}
	var out struct {
		Offers   []wireOffer `json:"offers"`
		Currency struct {
			Code string `json:"code"`
		} `json:"currencyRules"`
		Meta struct {
			Phone string `json:"phone"`
		} `json:"meta"`
		AvailableNow bool `json:"available_asap"`
		Agreements   []struct {
			UID         string          `json:"uid"`
			Required    *bool           `json:"is_required"`
			Text        json.RawMessage `json:"text"`
			Title       json.RawMessage `json:"title"`
			Description json.RawMessage `json:"description"`
			ErrorText   json.RawMessage `json:"error_text"`
		} `json:"agreements"`
	}
	at := Point{Lat: addr.Lat, Lon: addr.Lon}
	q := url.Values{
		"latitude":  {strconv.FormatFloat(at.Lat, 'f', -1, 64)},
		"longitude": {strconv.FormatFloat(at.Lon, 'f', -1, 64)},
	}
	err = c.operation(ctx)(request{Method: http.MethodPost, Path: "/api/v2/cart/go-checkout", Query: q, Token: token, At: &at, Checkout: slug, Body: body}, &out)
	if err != nil {
		return Checkout{}, err
	}
	co := Checkout{Phone: out.Meta.Phone, AvailableNow: out.AvailableNow, currency: out.Currency.Code, offers: out.Offers}
	for _, a := range out.Agreements {
		text, whole := "", ""
		for _, raw := range []json.RawMessage{a.Text, a.Title, a.Description, a.ErrorText} {
			whole = agreementText(raw)
			if text = cleanWords(whole); text != "" {
				break
			}
		}
		// Nothing is agreed to on a person's behalf that cannot be named and shown to them.
		if a.UID == "" || a.Required == nil || *a.Required && text == "" {
			return Checkout{}, &shapeError{}
		}
		co.Agreements = append(co.Agreements, Agreement{ID: a.UID, Text: text, Required: *a.Required, Whole: whole})
	}
	cards := map[string]string{}
	for _, o := range out.Offers {
		if o.Pay.Type != "card" || o.Pay.ID == "" {
			continue
		}
		// The least label, so that the order of the offers does not matter.
		if l := cardLabel(o); cards[o.Pay.ID] == "" || l < cards[o.Pay.ID] {
			cards[o.Pay.ID] = l
		}
	}
	for _, id := range slices.Sorted(maps.Keys(cards)) {
		co.Cards = append(co.Cards, Card{ID: id, Label: cards[id]})
	}
	return co, nil
}

// Offer chooses the one offer that pays with the card at the speed; an empty cardID stands for the only
// card. It never chooses an offer that spends the person's Plus points.
func (co Checkout) Offer(cardID string, speed Speed) (Offer, error) {
	if cardID == "" {
		switch len(co.Cards) {
		case 0:
			return Offer{}, ErrNoCard
		case 1:
			cardID = co.Cards[0].ID
		default:
			return Offer{}, ErrChooseCard
		}
	}
	i := slices.IndexFunc(co.Cards, func(c Card) bool { return c.ID == cardID })
	if i < 0 {
		return Offer{}, ErrNoCard
	}
	offered := false
	var usable []wireOffer
	for _, o := range co.offers {
		if o.Pay.Type != "card" || o.Pay.ID != cardID || o.Receiving.Type != "native" {
			continue
		}
		if s, known := mappingSpeeds[o.Receiving.Mapping]; !known || s != speed {
			continue
		}
		offered = true
		if o.Availability.Available && o.Pay.Availability.Available && keepsPoints(o.Pay.Cashback) && keepsPoints(o.Cashback) {
			usable = append(usable, o)
		}
	}
	switch {
	case !offered:
		return Offer{}, ErrSpeedNotOffered
	case len(usable) == 0:
		return Offer{}, ErrNoUsableOffer
	case len(usable) > 1:
		return Offer{}, ErrSeveralOffers
	}
	w := usable[0]
	o := Offer{RequestID: w.RequestID, Speed: speed, CardID: cardID, CardLabel: co.Cards[i].Label, Phone: co.Phone,
		LeaveAtDoorVisible: w.Receiving.AtDoor.Visible, Agreements: slices.Clone(co.Agreements), Promo: applied(w.Promo)}
	o.EtaMin, _ = strconv.Atoi(w.Receiving.Time.Min.String())
	o.EtaMax, _ = strconv.Atoi(w.Receiving.Time.Max.String())
	for _, m := range []struct {
		from *wireAmount
		to   *Money
	}{{w.Pay.Cost, &o.Total}, {w.Pay.Hold, &o.Hold}, {w.Pay.ServiceFee, &o.ServiceFee}, {w.Receiving.Cost, &o.Delivery}} {
		if m.from == nil {
			return Offer{}, &shapeError{}
		}
		amount, err := ParseMoney(m.from.Value, co.currency)
		if err != nil {
			return Offer{}, &shapeError{}
		}
		*m.to = amount
	}
	// The bank holds the price or more; less means the two are not what they are taken for.
	if o.RequestID == "" || o.Hold.Amount < o.Total.Amount {
		return Offer{}, &shapeError{}
	}
	return o, nil
}

// keepsPoints: the other kind of cashback is "use", which pays with the person's Plus points.
func keepsPoints(c *wireCashback) bool { return c == nil || c.Type == "save_up" }

// applied reports whether the offer says anything about a promo code. What it says has not been seen,
// so anything that is not plainly empty counts.
func applied(raw json.RawMessage) bool {
	switch string(raw) {
	case "", "null", `""`, "{}", "[]", "false":
		return false
	}
	return true
}

func cardLabel(o wireOffer) string {
	label := o.Pay.Title
	if label == "" {
		label = o.Pay.System
	}
	if label == "" {
		label = "Card"
	}
	full := label
	if !strings.Contains(full, o.Pay.Number) {
		full += " " + o.Pay.Number
	}
	all := digits(full)
	if len(all) <= 4 {
		return cleanWords(full)
	}
	// Whatever Yandex sends, at most four digits are passed on: the number's last, none of the title's.
	last := digits(o.Pay.Number)
	if last == "" {
		last = all
	}
	words := strings.Fields(strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return ' '
		}
		return r
	}, label))
	return cleanWords(strings.Join(append(words, last[max(len(last)-4, 0):]), " "))
}

// digits is the ASCII digits of a text, alone.
func digits(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
}

// agreementText reads a text given as a string or as an object with it in value or text.
func agreementText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		var o struct {
			Value string `json:"value"`
			Text  string `json:"text"`
		}
		_ = json.Unmarshal(raw, &o)
		if s = o.Value; s == "" {
			s = o.Text
		}
	}
	return s
}

// checkoutAddress is the address as checkout and the order take it: all Yandex gave, with the two lists
// the web app adds.
func checkoutAddress(a Address) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if json.Unmarshal(a.Full, &m) != nil || len(m) == 0 {
		return nil, errIncompleteOrder
	}
	for _, k := range []string{"areas", "districts"} {
		if _, ok := m[k]; !ok {
			m[k] = json.RawMessage("[]")
		}
	}
	return json.Marshal(m)
}
