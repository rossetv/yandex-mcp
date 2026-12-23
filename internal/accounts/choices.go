package accounts

import (
	"context"
	"errors"

	"github.com/rossetv/yandex-mcp/internal/yandex"
)

var (
	// ErrNoSuchChoice means the address or card is not in the person's current list at Yandex Eats.
	ErrNoSuchChoice = errors.New("accounts: that choice is not in the person's list at Yandex Eats")
	// ErrNeedBasket means cards cannot be listed until the person has a basket to name a store.
	ErrNeedBasket = errors.New("accounts: add a basket to change the card")
)

// AddressChoices are the saved addresses and which one is chosen (empty when none is).
type AddressChoices struct {
	Addresses []yandex.Address
	ChosenID  string
}

// Card is a card that Yandex offers to pay with.
type Card struct{ ID, Label string }

// CardList reads the cards the person can pay with now. Yandex names them only for a basket, so it
// answers ErrNeedBasket when there is none.
type CardList func(ctx context.Context, token string) ([]Card, error)

// CardChoices are the cards and which one is chosen. Without a basket Cards is empty, NeedsBasket is
// set and only the chosen card is known.
type CardChoices struct {
	Cards       []Card
	ChosenID    string // empty when none is chosen
	ChosenLabel string
	NeedsBasket bool
}

// Addresses lists the person's saved addresses.
func (s *Sessions) Addresses(ctx context.Context, id string) (AddressChoices, error) {
	out, _, err := s.addresses(ctx, id)
	return out, err
}

// addresses also gives the token the list was read with.
func (s *Sessions) addresses(ctx context.Context, id string) (out AddressChoices, used string, err error) {
	read := func(ctx context.Context, token string) error {
		used = token
		out.Addresses, err = s.yandex.Addresses(ctx, token)
		return err
	}
	err = s.WithSession(ctx, id, read)
	// A cookie no longer signed in can be answered with an empty list and a success.
	if err == nil && len(out.Addresses) == 0 {
		err = s.WithFreshSession(ctx, id, read)
	}
	if err != nil {
		return AddressChoices{}, "", err
	}
	rec, err := s.store.Get(id)
	if err != nil {
		return AddressChoices{}, "", err
	}
	out.ChosenID = rec.Settings.AddressID
	return out, used, nil
}

// ChooseAddress saves one of the person's current addresses as the delivery address.
func (s *Sessions) ChooseAddress(ctx context.Context, id, addressID string) error {
	c, used, err := s.addresses(ctx, id)
	if err != nil {
		return err
	}
	for _, a := range c.Addresses {
		if a.ID == addressID {
			return s.choose(id, used, func(set *Settings) { set.AddressID, set.AddressName = a.ID, a.Title })
		}
	}
	return ErrNoSuchChoice
}

// Cards lists the cards that list gives for the person.
func (s *Sessions) Cards(ctx context.Context, id string, list CardList) (CardChoices, error) {
	out, _, err := s.cards(ctx, id, list)
	return out, err
}

func (s *Sessions) cards(ctx context.Context, id string, list CardList) (out CardChoices, used string, err error) {
	err = s.WithSession(ctx, id, func(ctx context.Context, token string) error {
		used = token
		out.Cards, err = list(ctx, token)
		return err
	})
	if errors.Is(err, ErrNeedBasket) {
		out, err = CardChoices{NeedsBasket: true}, nil
	}
	if err != nil {
		return CardChoices{}, "", err
	}
	rec, err := s.store.Get(id)
	if err != nil {
		return CardChoices{}, "", err
	}
	out.ChosenID, out.ChosenLabel = rec.Settings.CardID, rec.Settings.CardLabel
	return out, used, nil
}

// ChooseCard saves one of the cards that list gives. An empty cardID chooses none.
func (s *Sessions) ChooseCard(ctx context.Context, id, cardID string, list CardList) error {
	if cardID == "" {
		return s.store.Update(id, func(r *Record) error {
			r.Settings.CardID, r.Settings.CardLabel = "", ""
			return nil
		})
	}
	c, used, err := s.cards(ctx, id, list)
	if err != nil {
		return err
	}
	if c.NeedsBasket {
		return ErrNeedBasket
	}
	for _, card := range c.Cards {
		if card.ID == cardID {
			return s.choose(id, used, func(set *Settings) { set.CardID, set.CardLabel = card.ID, card.Label })
		}
	}
	return ErrNoSuchChoice
}

// choose saves a choice made from a list read with that token. A list read with a cookie that has been
// replaced since may be another Yandex account's.
func (s *Sessions) choose(id, used string, set func(*Settings)) error {
	return s.store.Update(id, func(r *Record) error {
		if stateError(*r) != nil {
			return ErrNoSuchChoice
		}
		if now, err := r.Session.token(); err != nil || now != used {
			return ErrNoSuchChoice
		}
		set(&r.Settings)
		return nil
	})
}
