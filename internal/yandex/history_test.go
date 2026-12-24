package yandex

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"testing"
)

func TestHistoryIsReadPageByPage(t *testing.T) {
	t.Parallel()
	var sent []string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sent = append(sent, string(b))
		if len(sent) > 1 {
			_, _ = io.WriteString(w, `{"orders":[],"pagination_settings":{"cursor":"end","has_more":false}}`)
			return
		}
		_, _ = io.WriteString(w, `{"orders":[{"order_nr":"`+madeUpOrderNr+`","widgets":{"general":{"name":"Made-up Shop","date":"1 January 12:00",
			"cost_value":"4000","currency":"KZT","status":{"text":"Paid"}},"goods":{"items":[{"title":"Milk"},{"title":"Bag"}],"total_items_number":3},
			"tracking":{"title":"Created"}}},
			{"order_nr":"000000-00000002","widgets":{"general":{"name":"Other","status":{"text":"Delivered"}}}}],
			"pagination_settings":{"cursor":"next","has_more":true}}`)
	})
	orders, next, err := c.History(context.Background(), offerToken, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []Order{
		{Number: madeUpOrderNr, StoreName: "Made-up Shop", Date: "1 January 12:00", Status: "Paid",
			Total: &Money{Amount: 400000, Currency: "KZT"}, Items: []string{"Milk", "Bag"}, ItemCount: 3, OnItsWay: true},
		{Number: "000000-00000002", StoreName: "Other", Status: "Delivered", Items: []string{}},
	}
	if !reflect.DeepEqual(orders, want) {
		t.Errorf("orders = %+v", orders)
	}
	orders, last, err := c.History(context.Background(), offerToken, next)
	if err != nil || len(orders) != 0 || last != "" {
		t.Errorf("second page: %v, %q, %v", orders, last, err)
	}
	wantSent := []string{`{"goods_items_limit":6}`, `{"goods_items_limit":6,"pagination_settings":{"cursor":"next","has_more":true}}`}
	if !reflect.DeepEqual(sent, wantSent) {
		t.Errorf("sent %v", sent)
	}
	for _, made := range []string{"nonsense", "null", `"next"`} {
		if _, _, err := c.History(context.Background(), offerToken, made); !errors.Is(err, ErrBadCursor) || len(sent) != 2 {
			t.Errorf("a made-up cursor %s: %v", made, err)
		}
	}
}

func TestAHistoryAnswerWithNoListIsAnError(t *testing.T) {
	t.Parallel()
	if _, _, err := testClient(t, answer(200, `{}`)).History(context.Background(), offerToken, ""); err == nil {
		t.Error("read as no orders")
	}
}

func TestAnOrdersDetailsAreReadFromTheHistory(t *testing.T) {
	t.Parallel()
	body := `{"order":{"order_nr":"` + madeUpOrderNr + `","currency":{"code":"KZT"},"header":{"created_at":"1 January"},"sections":[
		{"type":"products","payload":{"blocks":[{"payload":{"rows":[{"payload":{"product":{"name":"Milk","actual_measurement":{"value":"1 l"},
			"price":{"actual_price":{"price_value":500}}},"replacement_products":[{"product":{"name":"Other milk"}}]}}]}}]}},
		{"type":"rows","payload":{"rows":[{"type":"two_side_row","payload":{"left_part":{"value":"Delivery"},"right_part":{"text":{"price_value":"500"}}}},
			{"type":"one_side_row","payload":{"text":{"value":"Paid by card"}}}]}}]}}`
	d, err := testClient(t, answer(200, body)).OrderDetails(context.Background(), offerToken, madeUpOrderNr)
	want := OrderDetail{Number: madeUpOrderNr, Date: "1 January",
		Items: []OrderedItem{{Name: "Milk", Amount: "1 l", Price: "500 KZT"}, {Name: "Other milk", Replacement: true}},
		Lines: []string{"Delivery: 500 KZT"}}
	if err != nil || !reflect.DeepEqual(d, want) {
		t.Errorf("%+v, %v", d, err)
	}
}

func TestARunningOrderInTheHistoryIsTracked(t *testing.T) {
	t.Parallel()
	var query string
	body := `{"tracked_order":{"order_nr":"` + madeUpOrderNr + `","title":"Will arrive at 12:00","subtitle":"The courier is on the way"},
		"analytics":{"place_name":"Made-up Shop","place_slug":"made_up_shop","order_status":"kitchen_confirmed"}}`
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		_, _ = io.WriteString(w, body)
	})
	got, err := c.Track(context.Background(), offerToken, madeUpOrderNr)
	want := Tracking{Number: madeUpOrderNr, StoreName: "Made-up Shop", StoreSlug: "made_up_shop", Status: "kitchen_confirmed",
		Arrival: "Will arrive at 12:00", Words: "The courier is on the way"}
	if err != nil || got != want || query != "order_nr="+madeUpOrderNr {
		t.Errorf("%+v, %v, %s", got, err, query)
	}
	if _, err := testClient(t, answer(200, `{}`)).Track(context.Background(), offerToken, madeUpOrderNr); !errors.Is(err, ErrNotTracked) {
		t.Errorf("an order not followed: %v", err)
	}
}

func TestAnOrderWithItsCurrencyAsAnObjectAndItsStatusInTheProgressIsListed(t *testing.T) {
	t.Parallel()
	body := `{"orders":[{"order_nr":"` + madeUpOrderNr + `","widgets":{"general":{"name":"Made-up Shop","cost_value":"3000",
		"currency":{"code":"KZT","sign":"₸","template":"$VALUE$","text":"tenge"},"status":{"text":""}},
		"progress_bar_tracking":{"title":"Order canceled","progress_bar":{}}}}],"pagination_settings":{"cursor":"","has_more":false}}`
	orders, _, err := testClient(t, answer(200, body)).History(context.Background(), offerToken, "")
	want := []Order{{Number: madeUpOrderNr, StoreName: "Made-up Shop", Status: "Order canceled",
		Total: &Money{Amount: 300000, Currency: "KZT"}, Items: []string{}, OnItsWay: true}}
	if err != nil || !reflect.DeepEqual(orders, want) {
		t.Errorf("%+v, %v", orders, err)
	}
}

func TestDetailsNestedInPartsAreReadWithoutTheDeliveryAddress(t *testing.T) {
	t.Parallel()
	body := `{"order":{"order_nr":"` + madeUpOrderNr + `","currency":{"code":"KZT"},"header":{"created_at":"1 January"},"sections":[
		{"type":"rows","payload":{"title":"Address","rows":[
			{"type":"one_side_row","payload":{"text":{"type":"title","payload":{"title":{"value":"Example Street 1"},"subtitle":{"value":"Entrance 2"}}}}},
			{"type":"two_side_row","payload":{"left_part":{"type":"title_with_headtitle","payload":{"title":{"value":"Made-up Shop"},"headtitle":{"value":"From"}}},
				"right_part":{"text":{"type":"text_button","payload":{"text":{"value":"Open"}}}}}}]}},
		{"type":"products","payload":{"blocks":[{"type":"products_rows","payload":{"rows":[{"type":"product","payload":{"product":{"name":{"value":"Milk"},
			"actual_measurement":{"value":"2 pcs"},"price":{"actual_price":{"price_value":"1000"}}},"replacement_products":[]}}]}}]}},
		{"type":"rows","payload":{"rows":[{"type":"two_side_row","payload":{"left_part":{"type":"title","payload":{"value":"Service fee"}},
			"right_part":{"text":{"type":"price","payload":{"actual_price":{"price_value":"200"},"original_price":{"price_value":"300"}}}}}}]}}]}}`
	d, err := testClient(t, answer(200, body)).OrderDetails(context.Background(), offerToken, madeUpOrderNr)
	want := OrderDetail{Number: madeUpOrderNr, Date: "1 January", Items: []OrderedItem{{Name: "Milk", Amount: "2 pcs", Price: "1000 KZT"}},
		Lines: []string{"Service fee: 200 KZT"}}
	if err != nil || !reflect.DeepEqual(d, want) {
		t.Errorf("%+v, %v", d, err)
	}
}

func TestAWrongShapeNamesItsFieldForTheLogAndNoValue(t *testing.T) {
	t.Parallel()
	_, _, err := testClient(t, answer(200, `{"orders":[{"order_nr":["private"]}]}`)).History(context.Background(), offerToken, "")
	var shape *shapeError
	if !errors.As(err, &shape) || shape.Cause() != "yandex's answer has the wrong shape at orders.0.order_nr" {
		t.Errorf("%v, %+v", err, shape)
	}
	for _, field := range []string{"", "a b", "x\ny", "имя"} {
		if got := (&shapeError{field: field}).Cause(); got != "yandex's answer has the wrong shape" {
			t.Errorf("%q gives %q", field, got)
		}
	}
}
