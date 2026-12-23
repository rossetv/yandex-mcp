package accounts

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/devwolt"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

const (
	testVenue = "8103c4446a50ecfeeda48265"
	testItem  = "8d3adf81d8bd50a1bfaf646f"
)

func (e *env) withBasket(t *testing.T) {
	t.Helper()
	tok, err := e.token(e.id)
	if err != nil {
		t.Fatal(err)
	}
	line := wolt.WriteLine{ID: testItem, Count: 1, Name: "Milk", Price: 129}
	if err := e.sess.wolt.WriteBasket(context.Background(), tok, testVenue, "EUR", []wolt.WriteLine{line}); err != nil {
		t.Fatal(err)
	}
}

func TestChooseAddressSavesIDAndName(t *testing.T) {
	e := newEnv(t).linked(t)
	c, err := e.sess.Addresses(context.Background(), e.id)
	if err != nil || len(c.Addresses) == 0 || c.ChosenID != "" {
		t.Fatalf("addresses: %+v %v", c, err)
	}
	if err := e.sess.ChooseAddress(context.Background(), e.id, c.Addresses[0].ID); err != nil {
		t.Fatal(err)
	}
	s := e.state(t).Settings
	if s.AddressID != c.Addresses[0].ID || s.AddressName != c.Addresses[0].Name {
		t.Fatalf("not saved: %+v", s)
	}
	if err := e.sess.ChooseAddress(context.Background(), e.id, "000000000000000000000000"); !errors.Is(err, ErrNoSuchChoice) {
		t.Fatalf("err = %v, want ErrNoSuchChoice", err)
	}
	if e.state(t).Settings.AddressID != s.AddressID {
		t.Fatal("a refused choice changed the saved address")
	}
}

func TestCardsNeedABasketToChange(t *testing.T) {
	e := newEnv(t).linked(t)
	c, err := e.sess.Cards(context.Background(), e.id)
	if err != nil || !c.NeedsBasket || len(c.Cards) != 0 || !c.UsingDefault {
		t.Fatalf("cards without a basket: %+v %v", c, err)
	}
	if err := e.sess.ChooseCard(context.Background(), e.id, "anything"); !errors.Is(err, ErrNeedBasket) {
		t.Fatalf("err = %v, want ErrNeedBasket", err)
	}
}

func TestChooseCardSavesLabelAndDefaultReturns(t *testing.T) {
	e := newEnv(t).linked(t)
	e.withBasket(t)
	c, err := e.sess.Cards(context.Background(), e.id)
	if err != nil || c.NeedsBasket || len(c.Cards) != 1 || !c.UsingDefault {
		t.Fatalf("cards: %+v %v", c, err)
	}
	if err := e.sess.ChooseCard(context.Background(), e.id, c.Cards[0].ID); err != nil {
		t.Fatal(err)
	}
	if s := e.state(t).Settings; s.CardID != c.Cards[0].ID || s.CardLabel != "Visa ·· 1234" {
		t.Fatalf("not saved: %+v", s)
	}
	c, _ = e.sess.Cards(context.Background(), e.id)
	if c.UsingDefault || c.ChosenLabel != "Visa ·· 1234" {
		t.Fatalf("chosen card not reported: %+v", c)
	}
	if err := e.sess.ChooseCard(context.Background(), e.id, "ffffffffffffffffffffffffffffffff"); !errors.Is(err, ErrNoSuchChoice) {
		t.Fatalf("err = %v, want ErrNoSuchChoice", err)
	}
	if err := e.sess.ChooseCard(context.Background(), e.id, ""); err != nil || e.state(t).Settings.CardID != "" {
		t.Fatalf("clearing the card: %v", err)
	}
}

func TestNewestBasketWins(t *testing.T) {
	b, ok := newest([]wolt.Basket{{VenueID: "a", Updated: 5}, {VenueID: "b", Updated: 9}, {VenueID: "c", Updated: 7}})
	if !ok || b.VenueID != "b" {
		t.Fatalf("got %v", b.VenueID)
	}
	if _, ok := newest(nil); ok {
		t.Fatal("no baskets, no newest")
	}
}

func TestAChoiceIsRefusedWhenTheAccountWasLinkedAgainSinceTheListWasRead(t *testing.T) {
	e := newEnv(t).linked(t)
	e.withBasket(t)
	addresses, err := e.sess.Addresses(context.Background(), e.id)
	if err != nil {
		t.Fatal(err)
	}
	cards, err := e.sess.Cards(context.Background(), e.id)
	if err != nil {
		t.Fatal(err)
	}
	relink := func() {
		if err := e.sess.LinkWithCookie(context.Background(), e.id, devwolt.DevRefreshToken, nil); err != nil {
			t.Error(err)
		}
	}
	for name, c := range map[string]struct {
		path   string
		choose func() error
	}{
		"address": {"/v2/delivery/info", func() error {
			return e.sess.ChooseAddress(context.Background(), e.id, addresses.Addresses[0].ID)
		}},
		"card": {"/order-xp/web/v1/pages/baskets", func() error {
			return e.sess.ChooseCard(context.Background(), e.id, cards.Cards[0].ID)
		}},
	} {
		e.onPath(c.path, relink)
		if err := c.choose(); !errors.Is(err, ErrNoSuchChoice) {
			t.Errorf("%s: err = %v, want ErrNoSuchChoice", name, err)
		}
		if s := e.state(t).Settings; s.AddressID != "" || s.CardID != "" {
			t.Errorf("%s: a choice from before the link was saved: %+v", name, s)
		}
	}
}

func TestAChoiceReadsNoListWhileALinkIsBeingWritten(t *testing.T) {
	e := newEnv(t).linked(t)
	// As a link does: the count goes up inside the record's update, before the record is written.
	counted, write := make(chan struct{}), make(chan struct{})
	written := make(chan error, 1)
	go func() {
		written <- e.store.Update(e.id, func(*Record) error {
			e.sess.mu.Lock()
			e.sess.links[e.id]++
			e.sess.mu.Unlock()
			close(counted)
			<-write
			return nil
		})
	}()
	<-counted
	asked := make(chan struct{})
	e.onPath("/v2/delivery/info", func() { close(asked) })
	chosen := make(chan error, 1)
	go func() { chosen <- e.sess.ChooseAddress(context.Background(), e.id, "no-such-address") }()
	select {
	case <-asked:
		t.Error("the list was read with the session the link was about to replace")
	case <-time.After(200 * time.Millisecond):
	}
	close(write)
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	if err := <-chosen; !errors.Is(err, ErrNoSuchChoice) {
		t.Fatalf("err = %v", err)
	}
}
