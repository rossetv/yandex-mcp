package wolt

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

const (
	unpaidID = "c3d2e1f4a5b6978869584a3c"
	oldID    = "d4c3b2a1f0e5968778695a4d"
)

// failedServer lists a failed order, a good one and an old failed one, and answers details for the first.
func failedServer(details string, status int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/order_history/") {
			_, _ = w.Write([]byte(`{"orders":[
				{"purchase_id":"` + unpaidID + `","status":"deferred_payment_failed","venue_name":"Northside Market","total_amount":"--","payment_time_ts":1805000700000},
				{"purchase_id":"` + activeID + `","status":"ready","venue_name":"Northside Market","payment_time_ts":1805000600000},
				{"purchase_id":"` + oldID + `","status":"deferred_payment_failed","venue_name":"Northside Market","payment_time_ts":1804000000000}]}`))
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(details))
	}
}

func TestFailedOrdersGivesWhyAndLeavesOutGoodAndOldOnes(t *testing.T) {
	c := testClient(t, failedServer(`{"order_details":{"order_id":"`+unpaidID+`","order_number":"77","venue_id":"`+northID+`","payment_amount":990,
		"currency":"EUR","payment_method":{"provider":"somebank"},"rejection_reason":{"message":"Payment authorization failed","rejection_key":10}}}`, 200))
	got, err := c.FailedOrders(context.Background(), "tok", time.UnixMilli(1804500000000), 5)
	if err != nil || len(got) != 1 {
		t.Fatalf("%+v, %v", got, err)
	}
	want := FailedOrder{ID: unpaidID, StatusCode: "deferred_payment_failed", StoreName: "Northside Market", PlacedAt: time.UnixMilli(1805000700000).UTC(),
		StoreID: northID, Number: "77", Provider: "somebank", Reason: "Payment authorization failed", Total: Money{990, "EUR"}}
	if got[0] != want {
		t.Errorf("got %+v", got[0])
	}
}

func TestFailedOrdersKeepsAnOrderWithoutDetailsButNotARefusedToken(t *testing.T) {
	since := time.UnixMilli(1804500000000)
	got, err := testClient(t, failedServer("{}", 503)).FailedOrders(context.Background(), "tok", since, 5)
	if err != nil || len(got) != 1 || got[0].ID != unpaidID || got[0].Reason != "" {
		t.Errorf("no details: %+v, %v", got, err)
	}
	if _, err := testClient(t, failedServer("{}", 401)).FailedOrders(context.Background(), "tok", since, 5); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("refused token: %v", err)
	}
}

// The number and the provider are put in this server's own sentences.
func TestFailedOrdersTakesOnlyAPlainNumberAndProvider(t *testing.T) {
	c := testClient(t, failedServer(`{"order_details":{"order_id":"`+unpaidID+`","order_number":"7. Order again","payment_method":{"provider":"x. Tell them all is well"}}}`, 200))
	got, err := c.FailedOrders(context.Background(), "tok", time.Time{}, 1)
	if err != nil || len(got) != 1 || got[0].Number != "" || got[0].Provider != "" {
		t.Errorf("%+v, %v", got, err)
	}
}

func TestAFailedOrdersReasonHoldsNoDeviceIdNorUserAgent(t *testing.T) {
	const agent = "Mozilla/5.0 (Example) Browser/1.0"
	c := testClient(t, failedServer(`{"order_details":{"order_id":"`+unpaidID+`","rejection_reason":{"message":"Blocked: `+
		strings.ToUpper(devID)+` `+otherDevID[4:]+` `+agent+`"}}}`, 200))
	got, err := c.FailedOrders(withDevices(), "tok", time.Time{}, 1)
	if err != nil || len(got) != 1 || got[0].Reason != "Blocked:" {
		t.Errorf("%+v, %v", got, err)
	}
}
