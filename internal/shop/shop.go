// Package shop reads, changes, prices and empties a person's baskets, one a store, and keeps two
// changes to one basket from crossing.
package shop

import (
	"context"
	"errors"
	"slices"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// Sessions is the person's sign-in with Yandex, as *accounts.Sessions keeps it. A function given to
// WithSession or WithFreshSession may be run twice.
type Sessions interface {
	Client() *yandex.Client
	Addresses(ctx context.Context, id string) (accounts.AddressChoices, error)
	WithSession(ctx context.Context, id string, fn func(ctx context.Context, token string) error) error
	WithFreshSession(ctx context.Context, id string, fn func(ctx context.Context, token string) error) error
}

// ErrNoAddress means the person has no saved delivery address, without which no basket can be read.
var ErrNoAddress = errors.New("shop: there is no saved delivery address")

// DeliveryAddress is the address the person chose, or their first saved one.
func DeliveryAddress(ctx context.Context, s Sessions, account string) (yandex.Address, error) {
	ch, err := s.Addresses(ctx, account)
	if err != nil {
		return yandex.Address{}, err
	}
	if len(ch.Addresses) == 0 {
		return yandex.Address{}, ErrNoAddress
	}
	i := slices.IndexFunc(ch.Addresses, func(a yandex.Address) bool { return a.ID == ch.ChosenID })
	return ch.Addresses[max(i, 0)], nil
}

// View gives the person's basket at the store slug, or every basket when slug is "", each with its
// bill. A store with no basket gives none.
func View(ctx context.Context, s Sessions, account string, at yandex.Point, slug string) ([]Bill, error) {
	c := s.Client()
	var out []Bill
	read := func(ctx context.Context, token string) error {
		out = nil
		slugs := []string{slug}
		if slug == "" {
			carts, err := c.Carts(ctx, token, at)
			if err != nil {
				return err
			}
			slugs = slugs[:0]
			for _, k := range carts {
				slugs = append(slugs, k.Slug)
			}
		}
		for _, one := range slugs {
			cart, err := c.Cart(ctx, token, at, one)
			if err != nil {
				return err
			}
			if len(cart.Lines) == 0 {
				continue
			}
			bill, err := Quote(ctx, c, token, at, cart)
			if err != nil {
				return err
			}
			out = append(out, bill)
		}
		return nil
	}
	err := s.WithSession(ctx, account, read)
	// A cookie no longer signed in can be answered with no basket and a success.
	if err == nil && len(out) == 0 {
		err = s.WithFreshSession(ctx, account, read)
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Emptied says whether one store's basket was emptied.
type Emptied struct {
	Store   string `json:"store"`
	Name    string `json:"store_name,omitempty"`
	Emptied bool   `json:"emptied"`
	Reason  string `json:"reason,omitempty"` // why not
}

const (
	notTried    = "it was not tried, as an earlier step failed"
	noBasket    = "there was no basket at this store"
	stillHeld   = "Yandex accepted the request but the basket still holds something"
	emptyUnsure = "it could not be told whether the basket was emptied; look at the basket before trying again"
)

// Empty empties the baskets at the stores, or every basket when all is set. It gives one answer a
// store, also with an error, which then stopped the stores not yet tried.
func Empty(ctx context.Context, s Sessions, account string, at yandex.Point, stores []string, all bool) ([]Emptied, error) {
	c := s.Client()
	var out []Emptied
	if all {
		err := s.WithFreshSession(ctx, account, func(ctx context.Context, token string) error {
			carts, err := c.Carts(ctx, token, at)
			out = nil
			for _, k := range carts {
				out = append(out, Emptied{Store: k.Slug, Name: k.Name, Reason: notTried})
			}
			return err
		})
		if err != nil {
			return nil, err
		}
	} else {
		for _, slug := range stores {
			if !slices.ContainsFunc(out, func(e Emptied) bool { return e.Store == slug }) {
				out = append(out, Emptied{Store: slug, Reason: notTried})
			}
		}
	}
	for i := range out {
		if err := emptyOne(ctx, s, account, at, &out[i]); err != nil {
			return out, err
		}
	}
	return out, nil
}

func emptyOne(ctx context.Context, s Sessions, account string, at yandex.Point, e *Emptied) error {
	defer Lock(account, e.Store)()
	c := s.Client()
	// tried: a removal went out. pending: and was not refused for the cookie, so it is not sent again.
	tried, pending := false, false
	err := s.WithFreshSession(ctx, account, func(ctx context.Context, token string) error {
		cart, err := c.Cart(ctx, token, at, e.Store)
		if errors.Is(err, yandex.ErrInvalidID) {
			e.Reason = "that is not a store's name"
			return nil
		}
		var refusal *yandex.StatusError
		if errors.As(err, &refusal) {
			e.Reason = "Yandex refused to show the basket at this store"
			return nil
		}
		if err != nil {
			return err
		}
		if cart.StoreName != "" {
			e.Name = cart.StoreName
		}
		switch {
		case len(cart.Lines) == 0 && tried:
			e.Emptied, e.Reason = true, ""
			return nil
		case len(cart.Lines) == 0:
			e.Reason = noBasket
			return nil
		case pending:
			e.Reason = emptyUnsure
			return nil
		}
		tried, pending = true, true
		err = c.EmptyCart(ctx, token, at, e.Store)
		switch {
		case err == nil:
			e.Emptied, e.Reason = true, ""
		case refused(err):
			pending = false
			e.Reason = emptyUnsure
			return err
		case errors.Is(err, yandex.ErrNotEmptied):
			e.Reason = stillHeld
		case errors.Is(err, yandex.ErrNotSent):
			e.Reason = "the request could not be sent"
		case errors.As(err, &refusal):
			e.Reason = "Yandex refused to empty it"
		default:
			left, readErr := c.Cart(ctx, token, at, e.Store)
			e.Emptied = readErr == nil && len(left.Lines) == 0
			e.Reason = ""
			if !e.Emptied {
				e.Reason = emptyUnsure
			}
		}
		return nil
	})
	return err
}

// refused is an error that says the cookie may no longer sign in, so the session is to hear of it.
func refused(err error) bool {
	return errors.Is(err, yandex.ErrUnauthorized) || errors.Is(err, yandex.ErrSignedOut)
}

// Cards lists the saved cards that Yandex's checkout offers, which it does only for a basket: it
// opens the checkout of one basket after another until one names cards. With no basket it answers
// accounts.ErrNeedBasket. Opening a checkout orders nothing.
func Cards(s Sessions, account string) accounts.CardList {
	return func(ctx context.Context, token string) ([]accounts.Card, error) {
		addr, err := DeliveryAddress(ctx, s, account)
		if err != nil {
			return nil, err
		}
		c := s.Client()
		at := yandex.Point{Lat: addr.Lat, Lon: addr.Lon}
		carts, err := c.Carts(ctx, token, at)
		if err == nil && len(carts) == 0 {
			err = s.WithFreshSession(ctx, account, func(ctx context.Context, token string) error {
				carts, err = c.Carts(ctx, token, at)
				return err
			})
		}
		if err != nil {
			return nil, err
		}
		if len(carts) == 0 {
			return nil, accounts.ErrNeedBasket
		}
		var lastRefusal error
		answered := false
		for _, k := range carts {
			co, err := c.Checkout(ctx, token, k.Slug, addr)
			var st *yandex.StatusError
			if errors.As(err, &st) {
				lastRefusal = err
				continue
			}
			if err != nil {
				return nil, err
			}
			answered = true
			if len(co.Cards) == 0 {
				continue
			}
			cards := make([]accounts.Card, len(co.Cards))
			for i, card := range co.Cards {
				cards[i] = accounts.Card{ID: card.ID, Label: card.Label}
			}
			return cards, nil
		}
		if !answered {
			return nil, lastRefusal
		}
		return nil, nil
	}
}
