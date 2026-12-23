package mcp

import (
	"context"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/order"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// Accounts is what the tools need of the person's sign-in and record; package wire joins *accounts.Sessions and
// *accounts.Store into it.
//
// The methods of the session give accounts.ErrNotLinked or accounts.ErrExpired when the person has no usable link.
type Accounts interface {
	shop.Sessions
	Settings(ctx context.Context, id string) (accounts.Settings, error)
	SetLimit(ctx context.Context, id string, limit yandex.Money) error
	// Attempts gives the orders on the person's record.
	Attempts(ctx context.Context, id string) ([]accounts.Attempt, error)
}

// Orders prepares, places and settles orders; *order.Placer is it.
type Orders interface {
	Prepare(ctx context.Context, account, store string, faster bool) (order.Quote, error)
	Place(ctx context.Context, account, code, store string, total yandex.Money) (order.Result, error)
	CheckPayment(ctx context.Context, account string) (order.Result, error)
	Resolve(ctx context.Context, account, store string, ordered bool, evidence string) (order.Result, error)
	Unclear(ctx context.Context, account string, ids ...string) (map[string]string, error)
	Linked(ctx context.Context, account string) error
}

// AccountIDs derives an account id from an email, the way the account store does (vault.Vault does).
type AccountIDs interface{ AccountID(email string) string }
