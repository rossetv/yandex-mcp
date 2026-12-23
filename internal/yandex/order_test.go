package yandex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"
)

const madeUpOrderNr = "000000-00000001"

func madeUpOffer() Offer {
	return Offer{RequestID: "cart.a", Speed: SpeedStandard, CardID: "card-1", Phone: "+70000000000",
		Total: Money{Amount: 400000, Currency: "KZT"}, Hold: Money{Amount: 500005, Currency: "KZT"},
		LeaveAtDoorVisible: true, Agreements: []Agreement{{ID: "terms", Text: "t", Required: true}, {ID: "news", Text: "n"}}}
}

func placeOrder(c *Client, o Offer) (string, error) {
	return c.PlaceOrder(context.Background(), offerToken, "made_up_shop", madeUpAddress, o)
}

func TestTheOrderBodyIsExactlyWhatTheSiteSends(t *testing.T) {
	t.Parallel()
	var sent []byte
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		sent, _ = io.ReadAll(r.Body)
		_, _ = io.WriteString(w, `{"order_nr":"`+madeUpOrderNr+`"}`)
	}, WithOrdering())
	nr, err := placeOrder(c, madeUpOffer())
	if err != nil || nr != madeUpOrderNr {
		t.Fatalf("%q, %v", nr, err)
	}
	want := `{"payment_method_id":5,"phone":"+70000000000","change_on":0,"persons_quantity":0,
		"payment_information":{"type":"card","id":"card-1","costForCustomer":"5000.05","currency":"KZT"},
		"extended_options":[{"type":"delivery_options","leave_at_the_door":false},{"type":"agreement_confirmations","agreement_ids":["terms"]}],
		"payment":{"recently_link_cards":false},"place_slug":"made_up_shop",
		"address":{"areas":[],"city":"Testville","districts":[],"floor":"2","house":"1","id":"101","location":{"latitude":51.1283,"longitude":71.4305},"street":"Made-up Street","version":3},
		"plus_subscription_toggle_state":false,"request_id":"cart.a"}`
	var g, w any
	if json.Unmarshal(sent, &g) != nil || json.Unmarshal([]byte(want), &w) != nil || !reflect.DeepEqual(g, w) {
		t.Errorf("sent %s", sent)
	}
}

func TestAnOrderIsSentOnceAndItsErrorSorted(t *testing.T) {
	t.Parallel()
	for name, x := range map[string]struct {
		status int
		body   string
		want   OrderFailure
	}{
		"refused":                 {400, `{"code":59,"err":"the price changed"}`, OrderRefused},
		"refused as a list":       {400, `[{"code":"400","title":"cart not exists"}]`, OrderRefused},
		"not found, explained":    {404, `{"code":"x"}`, OrderRefused},
		"a bare 400":              {400, ``, OrderUnknown},
		"a 404 page":              {404, `<html>no</html>`, OrderUnknown},
		"not signed in":           {401, `{}`, OrderSignedOut},
		"forbidden":               {403, ``, OrderSignedOut},
		"forbidden with words":    {403, `{"err":"no"}`, OrderSignedOut},
		"a time-out from Yandex":  {408, `{"err":"slow"}`, OrderUnknown},
		"a conflict":              {409, `{"err":"busy"}`, OrderUnknown},
		"locked":                  {423, `{"err":"busy"}`, OrderUnknown},
		"too many":                {429, `{"err":"slow down"}`, OrderUnknown},
		"a server error":          {500, `{"err":"broken"}`, OrderUnknown},
		"a bad gateway":           {502, ``, OrderUnknown},
		"a redirect":              {302, ``, OrderUnknown},
		"a captcha":               {200, `{"type":"captcha"}`, OrderUnknown},
		"no number":               {200, `{}`, OrderUnknown},
		"nothing":                 {200, ``, OrderUnknown},
		"no content":              {204, ``, OrderUnknown},
		"a page":                  {200, `<html></html>`, OrderUnknown},
		"cut short":               {200, `{"order_nr":"0000`, OrderUnknown},
		"a number of other shape": {200, `{"order_nr":5}`, OrderUnknown},
	} {
		var sent atomic.Int32
		c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			sent.Add(1)
			answer(x.status, x.body)(w, r)
		}, WithOrdering())
		nr, err := placeOrder(c, madeUpOffer())
		if err == nil || nr != "" || SortOrderError(err) != x.want || sent.Load() != 1 {
			t.Errorf("%s: %q, %v, sorted %d, sent %d", name, nr, err, SortOrderError(err), sent.Load())
		}
	}
}

func TestAnOrderWhoseConnectionIsCutOrRunsOutOfTimeIsNotKnown(t *testing.T) {
	t.Parallel()
	var sent atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		sent.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}, WithOrdering())
	if _, err := placeOrder(c, madeUpOffer()); err == nil || SortOrderError(err) != OrderUnknown || sent.Load() != 1 {
		t.Errorf("cut: %v, sent %d", err, sent.Load())
	}
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	slow := testClient(t, func(http.ResponseWriter, *http.Request) {
		cancel()
		<-release
	}, WithOrdering())
	defer close(release)
	_, err := slow.PlaceOrder(ctx, offerToken, "made_up_shop", madeUpAddress, madeUpOffer())
	if !errors.Is(err, context.Canceled) || SortOrderError(err) != OrderUnknown {
		t.Errorf("ended: %v", err)
	}
}

func TestAnOrderThatCannotBeMadeWholeIsNotSent(t *testing.T) {
	t.Parallel()
	var sent atomic.Int32
	count := func(http.ResponseWriter, *http.Request) { sent.Add(1) }
	c := testClient(t, count, WithOrdering())
	for name, spoil := range map[string]func(*Offer){
		"no request id": func(o *Offer) { o.RequestID = "" },
		"no card":       func(o *Offer) { o.CardID = "" },
		"no phone":      func(o *Offer) { o.Phone = "" },
		"no amount":     func(o *Offer) { o.Hold = Money{} },
		"a promo price": func(o *Offer) { o.Promo = true },
	} {
		o := madeUpOffer()
		spoil(&o)
		if _, err := placeOrder(c, o); err == nil || SortOrderError(err) != OrderRefused {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := placeOrder(testClient(t, count), madeUpOffer()); err == nil || SortOrderError(err) != OrderRefused {
		t.Errorf("ordering off: %v", err)
	}
	if sent.Load() != 0 {
		t.Errorf("sent %d", sent.Load())
	}
}

func TestAnOrderThatNeverLeftOrderedNothing(t *testing.T) {
	t.Parallel()
	c := testClient(t, answer(200, `{}`), WithOrdering())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.PlaceOrder(ctx, offerToken, "made_up_shop", madeUpAddress, madeUpOffer())
	if !errors.Is(err, context.Canceled) || SortOrderError(err) != OrderRefused {
		t.Errorf("sorted %d: %v", SortOrderError(err), err)
	}
}
