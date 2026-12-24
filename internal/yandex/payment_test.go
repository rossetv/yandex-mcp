package yandex

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func paymentJSON(payment, more string) string {
	return `{"order":{"title":"Made-up title","order":{"order_id":"` + madeUpOrderNr + `"},"payment":{` + payment + `}},"meta":{"check_after":1.5}` + more + `}`
}

func TestEachPaymentStatusIsRead(t *testing.T) {
	t.Parallel()
	for name, x := range map[string]struct {
		body string
		want PaymentState
	}{
		"pending":                   {paymentJSON(`"status":"pending"`, ``), PaymentWaiting},
		"sbp":                       {paymentJSON(`"status":"sbp_required"`, ``), PaymentWaiting},
		"qr":                        {paymentJSON(`"status":"qr_pay_required"`, ``), PaymentWaiting},
		"3ds":                       {paymentJSON(`"status":"3ds_required"`, ``), PaymentBank},
		"sbp token":                 {paymentJSON(`"status":"sbp_token_required"`, ``), PaymentBank},
		"error":                     {paymentJSON(`"status":"error","error_message":"the card was declined"`, ``), PaymentRefused},
		"cancelled":                 {paymentJSON(`"status":"cancelled","error_message":"x"`, ``), PaymentCancelled},
		"done, still shown":         {paymentJSON(`"status":"done"`, `,"transparentPayment":{"screen":{}}`), PaymentUnclear},
		"done with an error":        {paymentJSON(`"status":"done","error_message":"no"`, ``), PaymentUnclear},
		"done with an error object": {paymentJSON(`"status":"done","error_message":{"text":"no"}`, ``), PaymentUnclear},
		"a status not known":        {paymentJSON(`"status":"reversed"`, ``), PaymentUnclear},
		"an empty answer":           {`{}`, PaymentUnclear},
	} {
		p, _, err := testClient(t, answer(200, x.body)).PaymentStatus(context.Background(), offerToken, madeUpOrderNr)
		if err != nil || p.State != x.want {
			t.Errorf("%s: %q, %v", name, p.State, err)
		}
	}
}

func TestAPaymentReadingThatCannotBeReadIsAnError(t *testing.T) {
	t.Parallel()
	for name, h := range map[string]http.HandlerFunc{
		"nothing":       answer(200, ``),
		"a page":        answer(200, `<html></html>`),
		"not found":     answer(404, `{}`),
		"a wrong shape": answer(200, `{"order":[]}`),
		"another order": answer(200, `{"order":{"order":{"order_id":"000000-00000002"},"payment":{"status":"done"}}}`),
	} {
		if p, _, err := testClient(t, h).PaymentStatus(context.Background(), offerToken, madeUpOrderNr); err == nil {
			t.Errorf("%s: read %q", name, p.State)
		}
	}
}

// What the payment screen shows is not a bank's word on a payment.
func TestOnlyTheErrorMessageIsGivenAsWhyAPaymentFailed(t *testing.T) {
	t.Parallel()
	for body, want := range map[string]string{
		paymentJSON(`"status":"error","error_message":"the card was declined"`, ``): "the card was declined",
		paymentJSON(`"status":"error"`, ``):                                         "",
		paymentJSON(`"status":"error","error_message":{"text":"no"}`, ``):           "",
	} {
		p, _, err := testClient(t, answer(200, body)).PaymentStatus(context.Background(), offerToken, madeUpOrderNr)
		if err != nil || p.Words != want {
			t.Errorf("%q, want %q, %v", p.Words, want, err)
		}
	}
}

func TestAPaymentGivesThePauseAndTheBanksPage(t *testing.T) {
	t.Parallel()
	read := func(link string) (Payment, time.Duration) {
		t.Helper()
		body := paymentJSON(`"status":"3ds_required","payload":{"type":"3ds","url":"`+link+`"}`, ``)
		p, pause, err := testClient(t, answer(200, body)).PaymentStatus(context.Background(), offerToken, madeUpOrderNr)
		if err != nil {
			t.Fatal(err)
		}
		return p, pause
	}
	const good = "https://trust-rs.yandex.kz/made-up?x=1"
	if p, pause := read(good); p.VerifyURL != good || p.Words != "" || pause != 1500*time.Millisecond {
		t.Errorf("%+v, %v", p, pause)
	}
	for _, link := range []string{
		"http://trust-rs.yandex.kz/x", "https://trust-rs.yandex.kz.example.com/x", "https://example.com/trust-rs.yandex.kz",
		"https://trust-rs.yandex.kz@example.com/x", "https://someone@trust-rs.yandex.kz/x", "https://trust-rs.yandex.kz:8443/x",
		"https://evil.trust-rs.yandex.kz/x", "javascript:alert(1)", "",
	} {
		if p, _ := read(link); p.VerifyURL != "" {
			t.Errorf("kept %q", p.VerifyURL)
		}
	}
}

func TestAnOrderAwaitingPaymentIsRead(t *testing.T) {
	t.Parallel()
	read := func(status int, body string) (*AwaitingOrder, error) {
		return testClient(t, answer(status, body)).AwaitingPayment(context.Background(), offerToken, "KZT")
	}
	for name, body := range map[string]string{"empty": ``, "an empty object": `{}`, "nulls": `{"cart":null,"order_nr":null}`} {
		if a, err := read(200, body); a != nil || err != nil {
			t.Errorf("%s: %+v, %v", name, a, err)
		}
	}
	a, err := read(200, `{"order_nr":"`+madeUpOrderNr+`","cart":{"id":"cart","decimal_total":"4000.00","place_slug":"made_up_shop","place":{"name":"Made-up Shop"}}}`)
	if err != nil || a == nil || a.Total == nil || *a.Total != (Money{Amount: 400000, Currency: "KZT"}) {
		t.Fatalf("%+v, %v", a, err)
	}
	if a.Number != madeUpOrderNr || a.CartID != "cart" || a.StoreSlug != "made_up_shop" || a.StoreName != "Made-up Shop" {
		t.Errorf("%+v", a)
	}
	if a, err := read(200, `{"orderNr":"`+madeUpOrderNr+`","cart":{"id":7}}`); err != nil || a == nil || a.Total != nil || a.CartID != "7" {
		t.Errorf("no total: %+v, %v", a, err)
	}
	for name, body := range map[string]string{"a cart and no number": `{"cart":{"id":"c"}}`, "another shape": `{"orders":[1]}`, "a list": `[]`} {
		if a, err := read(200, body); err == nil {
			t.Errorf("%s: taken as %+v", name, a)
		}
	}
}

func TestAnUnpaidOrderIsCancelledOnlyWithItsOwnPaymentContext(t *testing.T) {
	t.Parallel()
	var sent []string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sent = append(sent, r.Method+" "+r.URL.Path+" "+string(b))
		_, _ = io.WriteString(w, `{}`)
	})
	for name, ctx := range map[string]context.Context{
		"none": context.Background(), "another order's": WithGiveUp(context.Background(), "000000-00000002"),
	} {
		var refused *RefusedError
		if err := c.CancelUnpaid(ctx, offerToken, madeUpOrderNr); !errors.As(err, &refused) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(sent) != 0 {
		t.Fatalf("sent %v", sent)
	}
	if err := c.CancelUnpaid(WithGiveUp(context.Background(), madeUpOrderNr), offerToken, madeUpOrderNr); err != nil {
		t.Fatal(err)
	}
	if want := "POST /api/v2/orders/" + madeUpOrderNr + `/cancel {"reasonCode":"client.self.did_not_pay"}`; len(sent) != 1 || sent[0] != want {
		t.Errorf("sent %v", sent)
	}
	refusing := testClient(t, answer(400, `{"err":"no"}`))
	if refusing.CancelUnpaid(WithGiveUp(context.Background(), madeUpOrderNr), offerToken, madeUpOrderNr) == nil {
		t.Error("a refused cancel was taken as accepted")
	}
}

// Each country's bank page is on its own Yandex domain, and no other's is passed on.
func TestTheBanksPageIsOfTheSitesOwnDomain(t *testing.T) {
	t.Parallel()
	domains := map[string]string{"eda.yandex.kz": "yandex.kz", "eda.yandex.ru": "yandex.ru", "eats.yandex.com": "yandex.com",
		// Any other host, such as a development one, has Kazakhstan's.
		"eda.yandex.invalid": "yandex.kz", "eda.yandex.example.org": "yandex.kz"}
	for host, own := range domains {
		for _, domain := range domains {
			link := "https://trust-rs." + domain + "/x"
			srv := httptest.NewServer(answer(200, paymentJSON(`"status":"3ds_required","payload":{"type":"3ds","url":"`+link+`"}`, ``)))
			p, _, err := New(host, WithBaseURL(srv.URL), WithPace(1000, 1000)).PaymentStatus(context.Background(), offerToken, madeUpOrderNr)
			srv.Close()
			if err != nil {
				t.Fatal(err)
			}
			if kept := p.VerifyURL == link; kept != (domain == own) {
				t.Errorf("%s: a link of %s gave %q", host, domain, p.VerifyURL)
			}
		}
	}
}

// Yandex says done of the payment of a cancelled order too, so the order itself is asked.
func TestADonePaymentIsPaidOnlyWhereTheOrderIsNotCancelled(t *testing.T) {
	t.Parallel()
	of := func(status string) string { return `{"order_nr":"` + madeUpOrderNr + `","status":` + status + `}` }
	for name, x := range map[string]struct {
		order string
		want  PaymentState
		fails bool
	}{
		"on its way":        {order: of(`{"id":1,"title":"order.status.created"}`), want: PaymentDone},
		"cancelled":         {order: of(`{"id":5,"title":"order.status.cancelled"}`), want: PaymentCancelled},
		"cancelled, titled": {order: of(`{"title":"order.status.cancelled"}`), want: PaymentCancelled},
		"no status":         {order: of(`null`), fails: true},
		"another order":     {order: `{"order_nr":"000000-00000002","status":{"id":1}}`, fails: true},
	} {
		c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, x.order)
				return
			}
			_, _ = io.WriteString(w, paymentJSON(`"status":"done","error_message":null`, `,"transparentPayment":null`))
		})
		p, _, err := c.PaymentStatus(context.Background(), offerToken, madeUpOrderNr)
		if (err != nil) != x.fails || p.State != x.want || p.MaybeCharged != (x.want == PaymentCancelled) {
			t.Errorf("%s: %+v, %v", name, p, err)
		}
	}
}

// awaiting-payment gives the last order even once nothing is awaited.
func TestOnlyAnOrderThatIsStillToBePaidAwaitsPayment(t *testing.T) {
	t.Parallel()
	const created, cancelled = `{"id":1,"title":"order.status.created"}`, `{"id":5,"title":"order.status.cancelled"}`
	const unpaid, paid, refunded = `{"id":0,"title":"order.payment.status.unpaid"}`, `{"id":2,"title":"order.payment.status.paid"}`,
		`{"id":3,"title":"order.payment.status.refunded"}`
	for name, x := range map[string]struct {
		status, payment, awaiting string
		awaits                    bool
	}{
		"unpaid":                         {created, unpaid, "true", true},
		"cancelled and refunded":         {cancelled, refunded, "false", false},
		"cancelled and never paid":       {cancelled, unpaid, "false", false},
		"paid and on its way":            {created, paid, "false", false},
		"unpaid, though not awaited":     {created, unpaid, "false", true},
		"of a payment that is not known": {created, "null", "false", true},
	} {
		body := `{"order_nr":"` + madeUpOrderNr + `","cart":{"place_slug":"made_up_shop"},"status":` + x.status +
			`,"payment_status":` + x.payment + `,"awaiting_payment":` + x.awaiting + `}`
		a, err := testClient(t, answer(200, body)).AwaitingPayment(context.Background(), offerToken, "KZT")
		if err != nil || (a != nil) != x.awaits {
			t.Errorf("%s: %+v, %v", name, a, err)
		}
	}
}
