//go:build unported

package mcp

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/order"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

func TestAmountsKeepTheirCurrencysDecimals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   wolt.Money
		want string
	}{
		{wolt.Money{Amount: 1250, Currency: "EUR"}, "EUR 12.50"},
		{wolt.Money{Amount: 5, Currency: "EUR"}, "EUR 0.05"},
		{wolt.Money{Amount: -5, Currency: "SEK"}, "SEK -0.05"},
		{wolt.Money{Amount: 1250, Currency: "ISK"}, "ISK 1250"},
	} {
		m, err := money(tc.in)
		if err != nil || m.String() != tc.want {
			t.Errorf("%+v gave %v, %v; want %s", tc.in, m, err, tc.want)
		}
	}
	if _, err := money(wolt.Money{Amount: 1, Currency: "XXX"}); err == nil {
		t.Error("an unknown currency was formatted")
	}
}

func TestStoreTextIsCutAndLosesControlCharacters(t *testing.T) {
	t.Parallel()
	got := shortened("a\nb\x00" + strings.Repeat("é", 400))
	if strings.ContainsAny(got, "\n\x00") || len([]rune(got)) > maxText+1 {
		t.Errorf("not cleaned: %d runes, %q", len([]rune(got)), got[:10])
	}
}

func TestAStoreWithOddPartsStillGetsALinkThatStaysOnWolt(t *testing.T) {
	t.Parallel()
	ok := wolt.Store{Slug: "corner-shop", Country: "IRL", City: "dublin"}
	if got := storeLink("en", ok); !strings.HasPrefix(got, "https://wolt.com/en/") || !strings.HasSuffix(got, "/venue/corner-shop") {
		t.Errorf("link %q", got)
	}
	bad := wolt.Store{Slug: "x/../evil?", Country: "IRL", City: "dublin"}
	if got := storeLink("en", bad); got != "https://wolt.com/en/discovery" {
		t.Errorf("odd store gave %q", got)
	}
}

func TestSignedOutAnswersSayWhetherTheLinkIsMissingOrExpired(t *testing.T) {
	t.Parallel()
	const site = "https://yandex.example.test"
	for err, want := range map[error]string{
		accounts.ErrNotLinked: "Link your Yandex account at",
		accounts.ErrExpired:   "sign-in has expired",
		wolt.ErrSignedOut:     "not linked, or its sign-in expired",
	} {
		if got := problemText(err, site); !strings.Contains(got, want) || !strings.Contains(got, site) {
			t.Errorf("%v: %q", err, got)
		}
	}
}

func TestLocalModeAnswersPointToCommandsAndNotToASite(t *testing.T) {
	t.Parallel()
	for _, err := range []error{accounts.ErrNotLinked, accounts.ErrExpired, wolt.ErrSignedOut} {
		if got := problemText(err, ""); !strings.Contains(got, "yandex-mcp link") || strings.Contains(got, " at ") {
			t.Errorf("%v: %q", err, got)
		}
	}
	ref := orderRefusal(&order.Refusal{Reason: "ordering is turned off for this person", Setting: order.SettingOrdering}, "")
	if got := problemText(ref, ""); !strings.Contains(got, "YANDEX_MCP_ORDERING=on") || strings.Contains(got, "site") {
		t.Errorf("ordering off: %q", got)
	}
	for _, tc := range []struct{ setting, site, want string }{
		{order.SettingAddress, "", "yandex-mcp set address"},
		{order.SettingCard, "", "yandex-mcp set card"},
		{order.SettingAddress, "https://yandex.example.test", "account page at https://yandex.example.test"},
	} {
		got := problemText(orderRefusal(&order.Refusal{Reason: "none is chosen", Setting: tc.setting}, tc.site), tc.site)
		if !strings.Contains(got, tc.want) {
			t.Errorf("%s, site %q: %q", tc.setting, tc.site, got)
		}
	}
	d := newDeps(t, &limitAccounts{limit: &wolt.Money{Amount: 1, Currency: "EUR"}})
	d.Site = ""
	if _, said, err := setOrderLimit(t.Context(), &Call{ID: "a", d: d}, limitIn{Amount: "25"}); err != nil ||
		!strings.Contains(said, "YANDEX_MCP_ORDERING=on") || strings.Contains(said, "site") {
		t.Errorf("limit: %q, %v", said, err)
	}
}

// Every step that reads the saved account can meet a damaged record, so none may answer with its own failure.
func TestARecordThatCannotBeReadSaysWhatToDo(t *testing.T) {
	t.Parallel()
	bad := fmt.Errorf("%w: record 1a2b3c: cipher: message authentication failed", accounts.ErrUnreadable)
	for _, err := range []error{bad, atStep("the delivery addresses", bad), &order.StepError{Step: "the delivery addresses", Err: bad}} {
		for where, want := range map[string]string{site: "Open " + site, "": "Restart the server"} {
			got := problemText(err, where)
			if !strings.Contains(got, "cannot be read") || !strings.Contains(got, want) ||
				strings.Contains(got, "1a2b3c") || strings.Contains(got, "cipher") {
				t.Errorf("site %q: %q", where, got)
			}
		}
	}
}

func TestAnAnswerOfAnUnexpectedShapeNamesTheStep(t *testing.T) {
	t.Parallel()
	err := &order.StepError{Step: "the bill", Err: errors.New("json: cannot unmarshal")}
	got := problemText(err, "https://yandex.example.test")
	if !strings.Contains(got, "the bill") || !claimsOnlyThisCall(got) || strings.Contains(got, "json") || strings.Contains(got, "Yandex Eats app") {
		t.Errorf("said %q", got)
	}
}

func TestABasketStepOfAnUnexpectedShapeSaysNothingOfOrders(t *testing.T) {
	t.Parallel()
	got := problemText(atStep("the bill", errors.New("json: cannot unmarshal")), site)
	if !strings.Contains(got, "the bill") || !strings.Contains(got, "Try again in a minute.") ||
		strings.Contains(got, "order") || strings.Contains(got, "json") {
		t.Errorf("said %q", got)
	}
}

func TestLocalModeSaysWhichCommandChoosesAnAddress(t *testing.T) {
	t.Parallel()
	d := newDeps(t, &basketAccounts{})
	d.Site = ""
	_, err := address(t.Context(), &Call{ID: "a", d: d})
	if err == nil || !strings.Contains(err.Error(), "yandex-mcp set address") {
		t.Errorf("err = %v", err)
	}
}
