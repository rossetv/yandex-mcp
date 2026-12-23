// Package shop reads, changes, prices and empties a person's baskets, one a store, and keeps two
// changes to one basket from crossing.
package shop

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// Sessions is the person's sign-in with Yandex, as *accounts.Sessions keeps it.
type Sessions interface {
	Client() *yandex.Client
	Addresses(ctx context.Context, id string) (accounts.AddressChoices, error)
	WithSession(ctx context.Context, id string, fn func(ctx context.Context, token string) error) error
	WithFreshSession(ctx context.Context, id string, fn func(ctx context.Context, token string) error) error
}

var (
	// ErrNoAddress means the person has no saved delivery address, without which no basket can be read.
	ErrNoAddress = errors.New("shop: there is no saved delivery address")
	// ErrChooseAddress means the person has to choose: the address they chose is gone, or they chose none
	// of several.
	ErrChooseAddress = errors.New("shop: no saved delivery address is chosen")
	// ErrOrderAwaits means an order waits for its payment, which opening a checkout could cancel.
	ErrOrderAwaits = errors.New("shop: an order waits for its payment at Yandex Eats, so the cards are not listed, " +
		"as that could cancel it: pay or cancel it in the Yandex Eats app first")
)

// DeliveryAddress is the address the person chose or, when they never chose, their only saved one.
func DeliveryAddress(ctx context.Context, s Sessions, account string) (yandex.Address, error) {
	ch, err := s.Addresses(ctx, account)
	if err != nil {
		return yandex.Address{}, err
	}
	if i := slices.IndexFunc(ch.Addresses, func(a yandex.Address) bool { return a.ID == ch.ChosenID }); i >= 0 {
		return ch.Addresses[i], nil
	}
	switch {
	case len(ch.Addresses) == 0:
		return yandex.Address{}, ErrNoAddress
	// One that was chosen and is gone is never swapped for another.
	case len(ch.Addresses) == 1 && ch.ChosenID == "":
		return ch.Addresses[0], nil
	}
	return yandex.Address{}, ErrChooseAddress
}

// View gives the person's basket at the store slug, or every basket when slug is "", each with its
// bill. A store with no basket gives none. Of every basket, one that Yandex refuses to show is named in
// refused beside the others.
func View(ctx context.Context, s Sessions, account string, at yandex.Point, slug string) (out []Bill, refused []string, _ error) {
	c := s.Client()
	read := func(ctx context.Context, token string) error {
		out, refused = nil, nil
		slugs := []string{slug}
		if slug == "" {
			carts, err := c.Carts(ctx, token, at)
			if err != nil {
				return err
			}
			slugs = slugs[:0]
			for _, k := range carts {
				if k.Unread {
					refused = append(refused, k.Slug)
					continue
				}
				slugs = append(slugs, k.Slug)
			}
		}
		for _, one := range slugs {
			cart, err := c.Cart(ctx, token, at, one)
			if err != nil {
				return err
			}
			if len(cart.Lines) == 0 && !cart.Combos {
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
	if err == nil && len(out) == 0 && len(refused) == 0 {
		err = s.WithFreshSession(ctx, account, read)
	}
	if err != nil {
		return nil, nil, err
	}
	return out, refused, nil
}

// Emptied says whether one store's basket was emptied.
type Emptied struct {
	Store   string `json:"store"`
	Name    string `json:"store_name,omitempty"`
	Emptied bool   `json:"emptied"`
	Reason  string `json:"reason,omitempty"` // why not
	// NoneSeen means no basket was seen at the store, so nothing was sent to it.
	NoneSeen bool `json:"-"`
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
	err := s.WithFreshSession(ctx, account, func(ctx context.Context, token string) error {
		cart, err := c.Cart(ctx, token, at, e.Store)
		if errors.Is(err, yandex.ErrInvalidID) {
			e.Reason = "that is not a store's name"
			return nil
		}
		var refusal *yandex.StatusError
		if errors.As(err, &refusal) {
			e.Reason, e.NoneSeen = "Yandex refused to show the basket at this store", true
			return nil
		}
		if err != nil {
			return err
		}
		if cart.StoreName != "" {
			e.Name = cart.StoreName
		}
		if len(cart.Lines) == 0 && !cart.Combos {
			e.Reason, e.NoneSeen = noBasket, true
			return nil
		}
		err = c.EmptyCart(ctx, token, at, e.Store)
		switch {
		case err == nil:
			e.Emptied, e.Reason = true, ""
		case errors.Is(err, yandex.ErrNotEmptied):
			e.Reason = stillHeld
		case errors.Is(err, yandex.ErrNotSent):
			e.Reason = "the request could not be sent"
		default:
			left, readErr := c.Cart(ctx, token, at, e.Store)
			e.Emptied = readErr == nil && len(left.Lines) == 0 && !left.Combos
			switch {
			case e.Emptied:
				e.Reason = ""
			// A refusal may be of the emptying or only of the reading back inside it.
			case readErr == nil && errors.As(err, &refusal):
				e.Reason = "Yandex refused to empty it"
			default:
				e.Reason = emptyUnsure
			}
			if refused(err) {
				return err
			}
		}
		return nil
	})
	// An ended sign-in, or one that could not be checked, can read as an empty basket, which is no proof
	// that this one went.
	if unproven(err) && e.Emptied {
		e.Emptied, e.Reason = false, emptyUnsure
	}
	return err
}

// unproven is an error after which what a basket read showed is not to be believed.
func unproven(err error) bool {
	return errors.Is(err, accounts.ErrExpired) || errors.Is(err, accounts.ErrNotLinked) || errors.Is(err, accounts.ErrUnchecked)
}

// refused is an error that says the cookie may no longer sign in, so the session is to hear of it.
func refused(err error) bool {
	return errors.Is(err, yandex.ErrUnauthorized) || errors.Is(err, yandex.ErrSignedOut)
}

// Cards lists the saved cards that Yandex's checkout offers, which it does only for a basket: it
// opens the checkout of one basket after another until one names cards. With no basket it answers
// accounts.ErrNeedBasket. Opening a checkout orders nothing, but could cancel an order that waits for its
// payment, so while there is one it answers ErrOrderAwaits.
func Cards(s Sessions, account string) accounts.CardList {
	return func(ctx context.Context, token string) ([]accounts.Card, error) {
		c := s.Client()
		// No currency: only the order's number is wanted.
		waiting, err := c.AwaitingPayment(ctx, token, "")
		if err != nil {
			return nil, err
		}
		if waiting != nil {
			return nil, fmt.Errorf("order %s: %w", waiting.Number, ErrOrderAwaits)
		}
		addr, err := DeliveryAddress(ctx, s, account)
		if err != nil {
			return nil, err
		}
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
