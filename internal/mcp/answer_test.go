package mcp

import (
	"fmt"
	"strings"
	"testing"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

func TestAmountsKeepTheirCurrencysDecimals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   yandex.Money
		want string
	}{
		{yandex.Money{Amount: 125000, Currency: "KZT"}, "KZT 1250.00"},
		{yandex.Money{Amount: 5, Currency: "KZT"}, "KZT 0.05"},
		{yandex.Money{Amount: -5, Currency: "RUB"}, "RUB -0.05"},
	} {
		m, err := money(tc.in)
		if err != nil || m.String() != tc.want {
			t.Errorf("%+v gave %v, %v; want %s", tc.in, m, err, tc.want)
		}
	}
	if _, err := money(yandex.Money{Amount: 1, Currency: "XXX"}); err == nil {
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

func TestAStoreWithNoLinkOpensTheConfiguredSite(t *testing.T) {
	t.Parallel()
	if got := storeLink("yandex.example.com", yandex.Store{Slug: "corner-shop"}); got != "https://yandex.example.com/" {
		t.Errorf("link %q", got)
	}
}

func TestAnswersSayWhatToDoOnTheSite(t *testing.T) {
	t.Parallel()
	for err, want := range map[error]string{
		accounts.ErrNotLinked: "Link your Yandex account at",
		accounts.ErrExpired:   "sign-in has expired",
		yandex.ErrSignedOut:   "not linked, or its sign-in expired",
		shop.ErrNoAddress:     "No delivery address is saved",
		shop.ErrChooseAddress: "choose where deliveries go",
	} {
		if got := problemText(err, site); !strings.Contains(got, want) || !strings.Contains(got, site) {
			t.Errorf("%v: %q", err, got)
		}
	}
}

func TestLocalModeAnswersPointToCommandsAndNotToASite(t *testing.T) {
	t.Parallel()
	for err, command := range map[error]string{
		accounts.ErrNotLinked: "yandex-mcp link",
		accounts.ErrExpired:   "yandex-mcp link",
		yandex.ErrSignedOut:   "yandex-mcp link",
		shop.ErrNoAddress:     "yandex-mcp set address",
		shop.ErrChooseAddress: "yandex-mcp set address",
	} {
		if got := problemText(err, ""); !strings.Contains(got, command) || strings.Contains(got, " at ") {
			t.Errorf("%v: %q", err, got)
		}
	}
}

func TestARecordThatCannotBeReadSaysWhatToDo(t *testing.T) {
	t.Parallel()
	bad := fmt.Errorf("%w: record 1a2b3c: cipher: message authentication failed", accounts.ErrUnreadable)
	for where, want := range map[string]string{site: "Open " + site, "": "Restart the server"} {
		got := problemText(bad, where)
		if !strings.Contains(got, "cannot be read") || !strings.Contains(got, want) ||
			strings.Contains(got, "1a2b3c") || strings.Contains(got, "cipher") {
			t.Errorf("site %q: %q", where, got)
		}
	}
}

func TestALongStoreLinkIsGivenWholeOrNotAtAll(t *testing.T) {
	t.Parallel()
	long := "https://yandex.example.com/retail/corner?q=" + strings.Repeat("%D1%87", 100)
	for link, want := range map[string]string{
		long:                             long,
		long + strings.Repeat("a", 2000): "https://yandex.example.com/",
	} {
		if got := storeLink("yandex.example.com", yandex.Store{Link: link}); got != want {
			t.Errorf("%d bytes gave %q", len(link), got)
		}
	}
}
