package wolt

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestPaymentMethodsReturnsOnlyCardsWithoutFullNumbers(t *testing.T) {
	var body string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 1000)
		n, _ := r.Body.Read(b)
		body = string(b[:n])
		_, _ = w.Write([]byte(fixture(t, "payment_methods.json")))
	})
	cards, err := c.PaymentMethods(context.Background(), "tok", "8103c4446a50ecfeeda48265", "FIN")
	if err != nil {
		t.Fatal(err)
	}
	if len(cards) != 1 {
		t.Fatalf("cards %+v", cards)
	}
	k := cards[0]
	if k.ID != "b540271217ffaf7e498eea3899c144bc" || k.Scheme != "visa" || k.Last4 != "1234" ||
		k.Month != 12 || k.Year != 2030 || !k.Enabled || !k.Default {
		t.Fatalf("card %+v", k)
	}
	if k.Label() != "Visa ·· 1234" {
		t.Fatalf("label %q", k.Label())
	}
	if !strings.Contains(body, `"venue_id":"8103c4446a50ecfeeda48265"`) || !strings.Contains(body, `"country":"FIN"`) {
		t.Fatalf("body %s", body)
	}
}

func TestPaymentMethodsRefusesABadVenueID(t *testing.T) {
	c := testClient(t, func(http.ResponseWriter, *http.Request) { t.Error("called") })
	if _, err := c.PaymentMethods(context.Background(), "tok", "../x", "FIN"); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("err %v", err)
	}
}
