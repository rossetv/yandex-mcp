package accounts

import (
	"context"
	"errors"
	"testing"

	"github.com/rossetv/yandex-mcp/internal/devyandex"
)

func cardList(cards ...Card) CardList {
	return func(context.Context, string) ([]Card, error) { return cards, nil }
}

func noBasket(context.Context, string) ([]Card, error) { return nil, ErrNeedBasket }

func TestChooseAddressSavesOnlyOneOfThePersonsOwn(t *testing.T) {
	e := newEnv(t).linked(t)
	c, err := e.sess.Addresses(context.Background(), e.id)
	if err != nil || len(c.Addresses) != 2 || c.ChosenID != "" {
		t.Fatalf("addresses: %+v %v", c, err)
	}
	if err := e.sess.ChooseAddress(context.Background(), e.id, "102"); err != nil {
		t.Fatal(err)
	}
	// 201 is the other person's.
	if err := e.sess.ChooseAddress(context.Background(), e.id, "201"); !errors.Is(err, ErrNoSuchChoice) {
		t.Fatalf("err = %v, want ErrNoSuchChoice", err)
	}
	if s := e.state(t).Settings; s.AddressID != "102" || s.AddressName != "work" {
		t.Fatalf("saved %+v", s)
	}
}

func TestChooseCardSavesOnlyOneThatIsOffered(t *testing.T) {
	e := newEnv(t).linked(t)
	ctx, offered := context.Background(), cardList(Card{ID: "card-1", Label: "Visa 1234"})
	if err := e.sess.ChooseCard(ctx, e.id, "card-1", offered); err != nil {
		t.Fatal(err)
	}
	if err := e.sess.ChooseCard(ctx, e.id, "card-2", offered); !errors.Is(err, ErrNoSuchChoice) {
		t.Fatalf("err = %v, want ErrNoSuchChoice", err)
	}
	c, err := e.sess.Cards(ctx, e.id, offered)
	if err != nil || c.ChosenID != "card-1" || c.ChosenLabel != "Visa 1234" || len(c.Cards) != 1 {
		t.Fatalf("cards: %+v %v", c, err)
	}
	if err := e.sess.ChooseCard(ctx, e.id, "", offered); err != nil || e.state(t).Settings.CardID != "" {
		t.Fatalf("clearing the card: %v", err)
	}
}

func TestCardsNeedABasket(t *testing.T) {
	e := newEnv(t).linked(t)
	c, err := e.sess.Cards(context.Background(), e.id, noBasket)
	if err != nil || !c.NeedsBasket || len(c.Cards) != 0 {
		t.Fatalf("cards without a basket: %+v %v", c, err)
	}
	if err := e.sess.ChooseCard(context.Background(), e.id, "card-1", noBasket); !errors.Is(err, ErrNeedBasket) {
		t.Fatalf("err = %v, want ErrNeedBasket", err)
	}
}

func TestAChoiceFromAListReadBeforeANewLinkIsRefused(t *testing.T) {
	e := newEnv(t).linked(t)
	err := e.sess.ChooseCard(context.Background(), e.id, "card-1", func(context.Context, string) ([]Card, error) {
		e.link(t, e.id, devyandex.SessionB)
		return []Card{{ID: "card-1"}}, nil
	})
	if !errors.Is(err, ErrNoSuchChoice) || e.state(t).Settings.CardID != "" {
		t.Fatalf("err = %v, saved %+v", err, e.state(t).Settings)
	}
}
