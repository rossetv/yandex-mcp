//go:build unported

package mcp

import (
	"context"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/order"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

// Accounts is what the tools need of the account store. It never creates a record. *accounts.Sessions gives
// all of it but Settings and SetLimit, which main answers from the accounts.Store.
//
// Every method gives accounts.ErrNotLinked or accounts.ErrExpired when the person has no usable link.
type Accounts interface {
	// WithSession runs fn with a working Yandex access token, refreshing it when needed and once more if
	// Yandex Eats refuses it.
	WithSession(ctx context.Context, id string, fn func(ctx context.Context, token string) error) error
	// Settings gives the account's saved choices.
	Settings(ctx context.Context, id string) (accounts.Settings, error)
	// SetLimit saves the account's per-order spending limit.
	SetLimit(ctx context.Context, id string, limit wolt.Money) error
	Addresses(ctx context.Context, id string) (accounts.AddressChoices, error)
	ChooseAddress(ctx context.Context, id, addressID string) error
	Cards(ctx context.Context, id string) (accounts.CardChoices, error)
	ChooseCard(ctx context.Context, id, cardID string) error
}

// Shop changes and prices baskets; main wires shop.Update and shop.Quote over the shared Yandex Eats client.
type Shop interface {
	// Update applies the requested lines to the person's basket at the venue.
	Update(ctx context.Context, tok, account string, v shop.Venue, req []shop.Line) (wolt.Basket, []shop.Outcome, error)
	// Quote prices a basket for delivery to addr.
	Quote(ctx context.Context, tok string, b wolt.Basket, addr wolt.Address) (shop.Bill, error)
}

// Orders prepares and places orders, and settles one of unclear outcome. With ordering off only Unclear is used. It fetches its own tokens.
// Refusals come back as *order.Refusal, or order.ErrUnknown, ErrExpired, ErrMismatch or ErrChanged.
type Orders interface {
	Prepare(ctx context.Context, id string, v shop.Venue) (order.Quote, error)
	Place(ctx context.Context, id, code, storeID string, total wolt.Money) (order.Result, error)
	// Resolve records whether the order of unclear outcome at the store went through. It never orders.
	Resolve(ctx context.Context, id, storeID string, ordered bool, evidence string) (order.Result, error)
	// Unclear gives, from the record alone, a warning for each id asked: a store's where an order may have gone
	// through, a basket's where an order was already placed from it.
	Unclear(ctx context.Context, id string, storeIDs ...string) (map[string]string, error)
}

// AccountIDs derives an account id from an email, the way the account store does (vault.Vault does).
type AccountIDs interface{ AccountID(email string) string }
