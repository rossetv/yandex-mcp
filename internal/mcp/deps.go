package mcp

import "github.com/rossetv/yandex-mcp/internal/shop"

// Accounts is what the tools need of the person's sign-in; *accounts.Sessions gives it.
//
// Every method gives accounts.ErrNotLinked or accounts.ErrExpired when the person has no usable link.
type Accounts interface{ shop.Sessions }

// AccountIDs derives an account id from an email, the way the account store does (vault.Vault does).
type AccountIDs interface{ AccountID(email string) string }
