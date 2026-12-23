package accounts

import (
	"context"
	"errors"

	"github.com/rossetv/yandex-mcp/internal/wolt"
)

var (
	// ErrNoSuchChoice means the address or card is not in the person's current list at Yandex Eats.
	ErrNoSuchChoice = errors.New("accounts: that choice is not in the person's list at Yandex Eats")
	// ErrNeedBasket means cards cannot be listed until the person has a basket to name a store.
	ErrNeedBasket = errors.New("accounts: add a basket to change the card")
)

// AddressChoices are the saved addresses and which one is chosen (empty when none is).
type AddressChoices struct {
	Addresses []wolt.Address
	ChosenID  string
}

// CardChoices are the saved cards. Without a basket there is no store to ask about, so Cards is empty,
// NeedsBasket is set and only the chosen card is known.
type CardChoices struct {
	Cards       []wolt.Card
	ChosenID    string // empty when none is chosen
	ChosenLabel string
	// UsingDefault is set when no card is chosen: Yandex Eats' default card is what is used.
	UsingDefault bool
	NeedsBasket  bool
}

// Addresses lists the person's saved addresses.
func (s *Sessions) Addresses(ctx context.Context, id string) (AddressChoices, error) {
	var out AddressChoices
	err := s.WithSession(ctx, id, func(ctx context.Context, tok string) error {
		a, err := s.wolt.DeliveryInfo(ctx, tok)
		out.Addresses = a
		return err
	})
	if err != nil {
		return AddressChoices{}, err
	}
	rec, err := s.store.Get(id)
	if err != nil {
		return AddressChoices{}, err
	}
	out.ChosenID = rec.Settings.AddressID
	return out, nil
}

// ChooseAddress saves one of the person's current addresses as the delivery address.
func (s *Sessions) ChooseAddress(ctx context.Context, id, addressID string) error {
	linked, err := s.linkCount(id)
	if err != nil {
		return err
	}
	c, err := s.Addresses(ctx, id)
	if err != nil {
		return err
	}
	for _, a := range c.Addresses {
		if a.ID == addressID {
			return s.choose(id, linked, func(set *Settings) { set.AddressID, set.AddressName = a.ID, a.Name })
		}
	}
	return ErrNoSuchChoice
}

// Cards lists the person's saved cards, asking Yandex Eats about the store of their newest basket.
func (s *Sessions) Cards(ctx context.Context, id string) (CardChoices, error) {
	var out CardChoices
	err := s.WithSession(ctx, id, func(ctx context.Context, tok string) error {
		out = CardChoices{}
		baskets, err := s.wolt.Baskets(ctx, tok)
		if err != nil {
			return err
		}
		b, ok := newest(baskets)
		if !ok {
			out.NeedsBasket = true
			return nil
		}
		out.Cards, err = s.wolt.PaymentMethods(ctx, tok, b.VenueID, b.Country)
		return err
	})
	if err != nil {
		return CardChoices{}, err
	}
	rec, err := s.store.Get(id)
	if err != nil {
		return CardChoices{}, err
	}
	out.ChosenID, out.ChosenLabel = rec.Settings.CardID, rec.Settings.CardLabel
	out.UsingDefault = out.ChosenID == ""
	return out, nil
}

// ChooseCard saves one of the person's enabled cards. An empty cardID goes back to Yandex Eats' default card.
func (s *Sessions) ChooseCard(ctx context.Context, id, cardID string) error {
	if cardID == "" {
		return s.store.Update(id, func(r *Record) error {
			r.Settings.CardID, r.Settings.CardLabel = "", ""
			return nil
		})
	}
	linked, err := s.linkCount(id)
	if err != nil {
		return err
	}
	c, err := s.Cards(ctx, id)
	if err != nil {
		return err
	}
	if c.NeedsBasket {
		return ErrNeedBasket
	}
	for _, card := range c.Cards {
		if card.ID == cardID && card.Enabled {
			return s.choose(id, linked, func(set *Settings) { set.CardID, set.CardLabel = card.ID, card.Label() })
		}
	}
	return ErrNoSuchChoice
}

// linkCount is read under the record's lock, inside which a link raises it before writing its
// session: a session read afterwards is never older than the count.
func (s *Sessions) linkCount(id string) (n int, err error) {
	err = s.store.Update(id, func(*Record) error {
		n = s.linkedTimes(id)
		return errNoChange
	})
	switch {
	case errors.Is(err, errNoChange):
		return n, nil
	case errors.Is(err, ErrNotFound):
		return 0, ErrNotLinked
	}
	return 0, err
}

func (s *Sessions) linkedTimes(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.links[id]
}

// choose saves a choice made from a list read when the account had been linked that many times; a
// list from before a new link may be another Yandex account's.
func (s *Sessions) choose(id string, linked int, set func(*Settings)) error {
	return s.store.Update(id, func(r *Record) error {
		if s.linkedTimes(id) != linked {
			return ErrNoSuchChoice
		}
		set(&r.Settings)
		return nil
	})
}

func newest(bs []wolt.Basket) (wolt.Basket, bool) {
	var best wolt.Basket
	for i, b := range bs {
		if i == 0 || b.Updated > best.Updated {
			best = b
		}
	}
	return best, len(bs) > 0
}
