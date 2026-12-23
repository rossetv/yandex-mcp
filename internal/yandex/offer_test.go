package yandex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

var madeUpAddress = Address{Lat: 51.1283, Lon: 71.4305,
	Full: json.RawMessage(`{"id":"101","city":"Testville","street":"Made-up Street","house":"1","floor":"2","location":{"latitude":51.1283,"longitude":71.4305},"version":3}`)}

const offerToken = "Session_id=made-up-value"

// offerJSON is one offer of a checkout answer; a test replaces parts of it.
func offerJSON(id, card, speed, cost, cashback string) string {
	if cashback != "" {
		cashback = `,"cashback":{"type":"` + cashback + `"}`
	}
	return `{"requestId":"cart.` + id + `","availability":{"available":true},` +
		`"possiblePayment":{"type":"card","id":"` + card + `","title":"Visa","number":"•• 0000",` +
		`"costForCustomer":{"value":"` + cost + `"},"holdingAmount":{"value":"5000.50"},"serviceFee":{"value":"100"},` +
		`"availability":{"available":true}` + cashback + `},` +
		`"orderReceivingType":{"type":"native","mappingType":"` + speed + `","cost":{"value":"500.00"},` +
		`"time":{"min":35,"max":45,"unit":"min"},"leaveAtTheDoor":{"visible":true}}}`
}

func checkoutJSON(offers ...string) string {
	return `{"offers":[` + strings.Join(offers, ",") + `],"currencyRules":{"code":"KZT"},"meta":{"phone":"+70000000000"},` +
		`"available_asap":true,"agreements":[{"uid":"terms","is_required":true,"text":"Accept the made-up terms"},` +
		`{"uid":"news","is_required":false,"title":{"value":"Send me news"}}]}`
}

func checkoutOf(t *testing.T, body string) Checkout {
	t.Helper()
	co, err := testClient(t, answer(200, body)).Checkout(context.Background(), offerToken, "made_up_shop", madeUpAddress)
	if err != nil {
		t.Fatal(err)
	}
	return co
}

func TestCheckoutAsksForTheStoreAndAddressAndReadsTheAnswer(t *testing.T) {
	t.Parallel()
	var sent, query string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sent, query = string(b), r.URL.Path+"?"+r.URL.RawQuery
		_, _ = io.WriteString(w, checkoutJSON(offerJSON("a", "card-1", "delivery", "4000.00", "")))
	})
	co, err := c.Checkout(context.Background(), offerToken, "made_up_shop", madeUpAddress)
	if err != nil {
		t.Fatal(err)
	}
	wantSent := `{"address":{"areas":[],"city":"Testville","districts":[],"floor":"2","house":"1","id":"101","location":{"latitude":51.1283,"longitude":71.4305},"street":"Made-up Street","version":3},"place_slug":"made_up_shop","one_click_sub_toggle_state":"disabled","payment":{"recently_link_cards":false}}`
	if sent != wantSent || query != "/api/v2/cart/go-checkout?latitude=51.1283&longitude=71.4305" {
		t.Errorf("%s sent %s", query, sent)
	}
	if !co.AvailableNow || co.Phone != "+70000000000" || !slices.Equal(co.Cards, []Card{{ID: "card-1", Label: "Visa •• 0000"}}) {
		t.Errorf("checkout = %+v", co)
	}
	o, err := co.Offer("", SpeedStandard)
	if err != nil {
		t.Fatal(err)
	}
	kzt := func(n int64) Money { return Money{Amount: n, Currency: "KZT"} }
	if o.Total != kzt(400000) || o.Hold != kzt(500050) || o.ServiceFee != kzt(10000) || o.Delivery != kzt(50000) ||
		o.EtaMin != 35 || o.EtaMax != 45 || !o.LeaveAtDoorVisible || o.Promo || o.RequestID != "cart.a" || o.Phone != co.Phone {
		t.Errorf("offer = %+v", o)
	}
	want := []Agreement{{ID: "terms", Text: "Accept the made-up terms", Required: true, Whole: "Accept the made-up terms"},
		{ID: "news", Text: "Send me news", Whole: "Send me news"}}
	if !slices.Equal(o.Agreements, want) {
		t.Errorf("agreements = %+v", o.Agreements)
	}
}

func TestAnOfferThatSpendsPointsIsNeverChosen(t *testing.T) {
	t.Parallel()
	full := offerJSON("full", "card-1", "delivery", "4000.00", "save_up")
	points := offerJSON("points", "card-1", "delivery", "1.00", "use")
	onTheOffer := strings.Replace(offerJSON("outer", "card-1", "delivery", "1.00", ""), `"availability"`, `"cashback":{"type":"use"},"availability"`, 1)
	for name, offers := range map[string][]string{
		"first": {points, full}, "last": {full, points}, "named beside the payment": {onTheOffer, full},
	} {
		if o, err := checkoutOf(t, checkoutJSON(offers...)).Offer("", SpeedStandard); err != nil || o.RequestID != "cart.full" {
			t.Errorf("%s: chose %q, %v", name, o.RequestID, err)
		}
	}
	for name, only := range map[string]string{
		"only": points, "of a kind not said": strings.Replace(points, `"type":"use"`, `"sum":"1"`, 1),
		"of a new kind": strings.Replace(points, `"type":"use"`, `"type":"spend"`, 1),
	} {
		if o, err := checkoutOf(t, checkoutJSON(only)).Offer("", SpeedStandard); !errors.Is(err, ErrNoUsableOffer) {
			t.Errorf("%s: chose %q, %v", name, o.RequestID, err)
		}
	}
}

func TestExactlyOneOfferMustBeLeft(t *testing.T) {
	t.Parallel()
	one := offerJSON("a", "card-1", "delivery", "4000.00", "")
	other := offerJSON("b", "card-2", "delivery", "4000.00", "")
	fast := offerJSON("fast", "card-1", "priority_delivery", "4500.00", "")
	change := func(from, to string) string { return strings.Replace(one, from, to, 1) }
	for name, x := range map[string]struct {
		offers []string
		card   string
		speed  Speed
		want   string
		err    error
	}{
		"the speed asked":       {offers: []string{one, fast}, speed: SpeedPriority, want: "cart.fast"},
		"the card chosen":       {offers: []string{one, other}, card: "card-2", speed: SpeedStandard, want: "cart.b"},
		"two left":              {offers: []string{one, offerJSON("c", "card-1", "delivery", "1.00", "")}, speed: SpeedStandard, err: ErrSeveralOffers},
		"no card":               {offers: nil, speed: SpeedStandard, err: ErrNoCard},
		"a card not offered":    {offers: []string{one}, card: "card-9", speed: SpeedStandard, err: ErrNoCard},
		"none chosen":           {offers: []string{one, other}, speed: SpeedStandard, err: ErrChooseCard},
		"a speed not offered":   {offers: []string{one}, speed: SpeedPriority, err: ErrSpeedNotOffered},
		"pickup":                {offers: []string{change(`"native"`, `"pickup"`)}, speed: SpeedStandard, err: ErrSpeedNotOffered},
		"offer unavailable":     {offers: []string{change(`"available":true`, `"available":false`)}, speed: SpeedStandard, err: ErrNoUsableOffer},
		"card unavailable":      {offers: []string{change(`"available":true}}`, `"available":false}}`)}, speed: SpeedStandard, err: ErrNoUsableOffer},
		"availability not said": {offers: []string{change(`"availability":{"available":true},`, ``)}, speed: SpeedStandard, err: ErrNoUsableOffer},
	} {
		o, err := checkoutOf(t, checkoutJSON(x.offers...)).Offer(x.card, x.speed)
		if !errors.Is(err, x.err) || o.RequestID != x.want {
			t.Errorf("%s: chose %q, %v", name, o.RequestID, err)
		}
	}
}

func TestAnOfferNobodyNamedIsNeverChosen(t *testing.T) {
	t.Parallel()
	co := checkoutOf(t, checkoutJSON(offerJSON("a", "card-1", "scheduled", "1", ""), offerJSON("b", "card-1", "delivery", "1", "")))
	for _, speed := range []Speed{"", "scheduled"} {
		if o, err := co.Offer("", speed); !errors.Is(err, ErrSpeedNotOffered) {
			t.Errorf("speed %q: chose %q, %v", speed, o.RequestID, err)
		}
	}
}

func TestAnOfferWithAMissingAmountIsAnErrorAndNotZero(t *testing.T) {
	t.Parallel()
	good := offerJSON("a", "card-1", "delivery", "4000.00", "")
	for name, body := range map[string]string{
		"no cost":                checkoutJSON(strings.Replace(good, `"costForCustomer":{"value":"4000.00"},`, ``, 1)),
		"null hold":              checkoutJSON(strings.Replace(good, `{"value":"5000.50"}`, `null`, 1)),
		"empty fee":              checkoutJSON(strings.Replace(good, `{"value":"100"}`, `{}`, 1)),
		"null delivery":          checkoutJSON(strings.Replace(good, `"500.00"`, `null`, 1)),
		"no currency":            strings.Replace(checkoutJSON(good), `{"code":"KZT"}`, `{}`, 1),
		"no request id":          checkoutJSON(strings.Replace(good, `"requestId":"cart.a",`, ``, 1)),
		"a negative value":       checkoutJSON(strings.Replace(good, `"500.00"`, `"-1"`, 1)),
		"a hold below the price": checkoutJSON(strings.Replace(good, `"5000.50"`, `"3999.99"`, 1)),
	} {
		if o, err := checkoutOf(t, body).Offer("", SpeedStandard); err == nil {
			t.Errorf("%s: gave %+v", name, o)
		}
	}
}

func TestAnOfferSaysWhenAPromoCodeIsApplied(t *testing.T) {
	t.Parallel()
	for promo, want := range map[string]bool{`null`: false, `{}`: false, `{"code":"MADEUP"}`: true, `"MADEUP"`: true} {
		offer := strings.Replace(offerJSON("a", "card-1", "delivery", "1", ""), `"requestId"`, `"promocode":`+promo+`,"requestId"`, 1)
		if o, err := checkoutOf(t, checkoutJSON(offer)).Offer("", SpeedStandard); err != nil || o.Promo != want {
			t.Errorf("%s: promo %v, %v", promo, o.Promo, err)
		}
	}
}

func TestACheckoutWithAnAgreementThatCannotBeShownIsAnError(t *testing.T) {
	t.Parallel()
	body := strings.Replace(checkoutJSON(), `,"text":"Accept the made-up terms"`, ``, 1)
	if co, err := testClient(t, answer(200, body)).Checkout(context.Background(), offerToken, "made_up_shop", madeUpAddress); err == nil {
		t.Errorf("gave %+v", co.Agreements)
	}
}

func TestALongAgreementIsKeptWholeBesideTheCutText(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("made up ", 60) + "the end"
	body := strings.Replace(checkoutJSON(offerJSON("a", "card-1", "delivery", "4000.00", "")), "Accept the made-up terms", long, 1)
	got := checkoutOf(t, body).Agreements[0]
	if got.Whole != long || got.Text != cleanWords(long) || got.Text == long {
		t.Errorf("text %q, whole %q", got.Text, got.Whole)
	}
	if b, err := json.Marshal(got); err != nil || strings.Contains(string(b), "the end") {
		t.Errorf("the uncut text is written out: %s %v", b, err)
	}
}

func TestACardsLabelHoldsAtMostItsLastFourDigits(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ title, number, want string }{
		{"Visa", "•• 0000", "Visa •• 0000"},
		{"Visa •• 0000", "•• 0000", "Visa •• 0000"},
		{"Visa", "1111222233334444", "Visa 4444"},
		{"Visa 1111 22** **** 4444", "111122******4444", "Visa ** **** 4444"},
		{"Card 1111222233334444", "", "Card 4444"},
		{"", "", "Card"},
	} {
		var o wireOffer
		o.Pay.Title, o.Pay.Number = c.title, c.number
		if got := cardLabel(o); got != c.want {
			t.Errorf("%q %q: %q, want %q", c.title, c.number, got, c.want)
		}
	}
}
