package accounts

import (
	"errors"

	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// Settings are one person's saved choices; they survive an unlink.
type Settings struct {
	AddressID   string        `json:"address_id,omitempty"`
	AddressName string        `json:"address_name,omitempty"`
	CardID      string        `json:"card_id,omitempty"`
	CardLabel   string        `json:"card_label,omitempty"`
	Ordering    bool          `json:"ordering,omitempty"`
	Limit       *yandex.Money `json:"limit,omitempty"`
}

// ValidateLimit checks a spending limit: a currency and an amount above zero.
func ValidateLimit(m yandex.Money) error {
	if m.Currency == "" {
		return errors.New("limit needs a currency")
	}
	if m.Amount <= 0 {
		return errors.New("limit must be more than zero")
	}
	return nil
}
