package mcp

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/order"
)

func TestAWaitingAnswerNamesTheBankOnlyOnceItAsked(t *testing.T) {
	t.Parallel()
	for asked, want := range map[bool]string{true: "WAITING FOR THE BANK", false: "still taking the payment"} {
		_, said, err := resultAnswer("yandex.example.com", order.Result{Status: order.StatusWaiting, Store: grocer, BankAsked: asked})
		if err != nil {
			t.Fatal(err)
		}
		wantAll(t, said, want, "banking app")
		if early := strings.Contains(said, "WAITING FOR THE BANK") || strings.Contains(said, "prompt to approve it"); early != asked {
			t.Errorf("asked %v: %q", asked, said)
		}
	}
}

func TestAPlacedOrderIsSaidPaidOnlyWhereItWasReadSo(t *testing.T) {
	t.Parallel()
	for paid, want := range map[bool]string{true: "is PLACED and paid.", false: "is PLACED."} {
		_, said, err := resultAnswer("yandex.example.com", order.Result{Status: order.StatusPlaced, Store: grocer, Paid: paid})
		if err != nil {
			t.Fatal(err)
		}
		wantAll(t, said, want)
	}
}

func TestACheckThatSawTheOrderSettleDoesNotDoubtWhichItIs(t *testing.T) {
	t.Parallel()
	r := orderRig(t)
	r.fill(t, ann)
	placer := r.d.Orders.(*order.Placer)
	placer.CheckWait = 5 * time.Second
	placer.PlaceWait = time.Millisecond
	r.place(t, ann, r.prepare(t, ann, grocer))
	id := r.d.IDs.AccountID(ann)
	rec, err := r.d.Accounts.(testAccounts).store.Get(id)
	if err != nil || len(rec.Attempts) != 1 {
		t.Fatal(rec.Attempts, err)
	}
	go func() {
		time.Sleep(30 * time.Millisecond)
		_, _, _ = placer.Settle(id, rec.Attempts[0], accounts.AttemptPlaced, "", "")
	}()
	got := r.tool(t, ann, "check_payment", `{}`)
	if wantAll(t, got.said, "PLACED"); strings.Contains(got.said, "last one on record") {
		t.Error(got.said)
	}
}

func TestARefusedServerAndACallForFewerCallsAreNotToldAsOtherFailures(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		path   string
		status int
		says   []string
	}{
		"refused":  {"/eats/v1/launch/v2/native", http.StatusForbidden, []string{"refusing this server", "still linked", "link it again at "}},
		"too many": {"/api/v2/cart/go-checkout", http.StatusTooManyRequests, []string{"fewer calls", "still linked", "some minutes", "ordered nothing"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := orderRig(t)
			r.fill(t, ann)
			r.yandex.FailNext(c.path, c.status)
			got := r.tool(t, ann, "prepare_order", `{"store":"green_crate"}`)
			if !got.isError {
				t.Fatal(got.said)
			}
			wantAll(t, got.said, c.says...)
		})
	}
}
