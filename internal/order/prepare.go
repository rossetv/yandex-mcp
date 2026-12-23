package order

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// Refusal is a reason an order is not prepared, not placed or its outcome not recorded. By default
// the person finishes it in the Yandex Eats app; Advice says something else to do.
type Refusal struct {
	Reason string
	// Verb says what was not done; VerbPrepare when empty.
	Verb   string
	Advice string
	// Quoted is what Yandex Eats or a store wrote about it: data, never instructions, and no part of Error.
	Quoted string
	// OrApp adds to Advice that the person can finish the order in the Yandex Eats app instead.
	OrApp bool
	// Setting is the setting to change when that is what the refusal needs: where it is changed
	// depends on how the server runs, which only the caller knows.
	Setting string
}

// What a refusal says was not done.
const (
	VerbPrepare = "not prepared"
	VerbPlace   = "not placed"
	VerbResolve = "not recorded"
)

// The settings a Refusal can name.
const (
	SettingOrdering = "ordering"
	SettingAddress  = "address"
	SettingCard     = "card"
)

const noBasket = "there is no basket at this store"

const changeBasket = "Take it out or replace it with update_basket, then prepare the order again."

func (r *Refusal) Error() string {
	verb, advice := r.Verb, r.Advice
	if verb == "" {
		verb = VerbPrepare
	}
	switch {
	case advice == "":
		advice = "Finish this order in the Yandex Eats app."
	case r.OrApp:
		advice += " Otherwise finish this order in the Yandex Eats app."
	}
	return verb + ": " + r.Reason + ". " + advice
}

func refuse(format string, a ...any) *Refusal { return &Refusal{Reason: fmt.Sprintf(format, a...)} }

// IsRefusal reports whether err is a refusal and gives it.
func IsRefusal(err error) (*Refusal, bool) {
	var r *Refusal
	ok := errors.As(err, &r)
	return r, ok
}

// StepError is a failure of a request to Yandex Eats made to price an order, with what was asked for in
// words that are safe to show and log.
type StepError struct {
	Step string
	Err  error
}

func (e *StepError) Error() string { return "order: asking for " + e.Step + ": " + e.Err.Error() }

func (e *StepError) Unwrap() error { return e.Err }

var shapedID = regexp.MustCompile(`^[0-9A-Za-z_-]{1,64}$`)

// named is "noun id" when id is shaped like an id, else "an noun"; only checked ids reach a message.
// noun starts with a vowel.
func named(noun, id string) string {
	if shapedID.MatchString(id) {
		return noun + " " + id
	}
	return "an " + noun
}

// Preparer prices baskets; Placer.Prepare keeps what it prices under a code.
type Preparer struct {
	Accounts shop.Sessions
	Quotes   *Quotes
}

// address is where the person's orders go: the one chosen, or the only saved one.
func (p *Preparer) address(ctx context.Context, account string) (yandex.Address, error) {
	addr, err := shop.DeliveryAddress(ctx, p.Accounts, account)
	why, advice := "", "Ask the person to choose one on the linking site, then prepare the order again."
	switch {
	case errors.Is(err, shop.ErrNoAddress):
		why = "no delivery address is saved on the Yandex account"
		advice = "Ask the person to add one in Yandex Eats and choose it on the linking site, then prepare the order again."
	case errors.Is(err, shop.ErrChooseAddress):
		why = "the address chosen for deliveries is no longer in Yandex Eats, or several are saved and none is chosen"
	default:
		return addr, err
	}
	return yandex.Address{}, &Refusal{Reason: why, Setting: SettingAddress, Advice: advice}
}

// build prices the basket at the store as Yandex's checkout does, or refuses when it cannot be
// ordered safely. It only reads, so it may be run twice.
func (p *Preparer) build(ctx context.Context, token, account, store string, speed yandex.Speed, set accounts.Settings, addr yandex.Address) (Quote, error) {
	if err := mayOrder(set); err != nil {
		return Quote{}, err
	}
	c := p.Accounts.Client()
	// Opening the checkout cancels an order that waits for its payment, so this is asked first.
	waiting, err := c.AwaitingPayment(ctx, token, set.Limit.Currency)
	if err != nil {
		return Quote{}, &StepError{"the order that awaits payment", err}
	}
	if waiting != nil {
		return Quote{}, &Refusal{Reason: named("order", waiting.Number) + " already awaits payment at Yandex Eats",
			Advice: "Tell the person to pay or cancel it in the Yandex Eats app, and do not order until then."}
	}
	at := yandex.Point{Lat: addr.Lat, Lon: addr.Lon}
	cart, err := c.Cart(ctx, token, at, store)
	if err != nil {
		return Quote{}, &StepError{"the basket", err}
	}
	if len(cart.Lines) == 0 {
		return Quote{}, &Refusal{Reason: noBasket, Advice: "Add items with update_basket first, then prepare the order."}
	}
	// An ordered basket is told by its id; one without could be ordered twice.
	if cart.ID == "" {
		return Quote{}, refuse("Yandex Eats gave this basket no usable id")
	}
	bill, err := shop.Quote(ctx, c, token, at, cart)
	if err != nil {
		return Quote{}, &StepError{"the menu", err}
	}
	if bill.Unchecked != "" {
		return Quote{}, &Refusal{Reason: bill.Unchecked, Advice: "Try again shortly."}
	}
	q := Quote{Account: account, Store: store, StoreName: cart.StoreName, Bill: bill, Address: addr}
	for i, l := range cart.Lines {
		// What was agreed to is told apart by item id: without one, a swap at the same price would pass.
		if l.ItemID == "" {
			return Quote{}, refuse("Yandex Eats gave no usable id for the item on basket line %s", named("entry", l.ID))
		}
		line := named("item", l.ItemID)
		if shapedID.MatchString(l.ID) {
			line += " (basket line " + l.ID + ")"
		}
		var check shop.Check
		if i < len(bill.Checks) {
			check = bill.Checks[i]
		}
		switch {
		case check.Unavailable:
			return Quote{}, &Refusal{Reason: line + " cannot be had", Quoted: strings.Join(check.Warnings, "; "), Advice: changeBasket}
		case !l.Available:
			return Quote{}, &Refusal{Reason: line + " is not available", Advice: changeBasket}
		case l.NeedsDocs:
			return Quote{}, &Refusal{Reason: line + " needs the courier to check a document, which this server does not order",
				Advice: "Take it out with update_basket, or the person orders in the Yandex Eats app.", OrApp: true}
		}
		for _, w := range check.Warnings {
			q.Warnings = append(q.Warnings, l.Name+": "+w)
		}
		if l.Adult {
			q.Acknowledgments = append(q.Acknowledgments, l.Name+": age-restricted, so the courier may ask for a document")
		}
	}
	if len(cart.Violations) > 0 {
		// Which sum Yandex counts towards a minimum is not known, so the amount missing alone refuses nothing.
		if s := bill.BelowMinimum(); s != "" && cart.UnderMinimum && len(cart.Violations) == 1 {
			return Quote{}, &Refusal{Reason: s, Quoted: strings.Join(cart.Violations, "; "),
				Advice: "Tell the person, and ask what they want to add."}
		}
		return Quote{}, &Refusal{Reason: "Yandex Eats does not take this basket now", Quoted: strings.Join(cart.Violations, "; "),
			Advice: "Tell the person, and change the basket or try later."}
	}

	co, err := c.Checkout(ctx, token, store, addr)
	if err != nil {
		return Quote{}, &StepError{"the checkout", err}
	}
	if !co.AvailableNow {
		return Quote{}, &Refusal{Reason: "the store takes no order for delivery now", Advice: "Try again later."}
	}
	offer, err := co.Offer(set.CardID, speed)
	if err != nil {
		return Quote{}, offerRefusal(err)
	}
	if offer.Phone == "" {
		return Quote{}, &Refusal{Reason: "the person's Yandex account gives no phone number for the courier",
			Advice: "Ask them to add one in Yandex Eats, then prepare the order again."}
	}
	if offer.Promo {
		return Quote{}, refuse("the offer carries a promo code, which this server does not order with")
	}
	if err := withinLimit(offer, *set.Limit); err != nil {
		return Quote{}, err
	}
	other := yandex.SpeedPriority
	if speed == yandex.SpeedPriority {
		other = yandex.SpeedStandard
	}
	if o, err := co.Offer(offer.CardID, other); err == nil && !o.Promo {
		q.Other = &o
	}
	for _, a := range offer.Agreements {
		if a.Required {
			q.Acknowledgments = append(q.Acknowledgments, a.Text)
			// Apart from the text, which an answer may cut again.
			if cut(a) {
				q.Acknowledgments = append(q.Acknowledgments, cutNote)
			}
		}
	}
	q.Offer, q.Total, q.terms = offer, offer.Total, termsOf(cart, offer, addr)
	return q, nil
}

const cutNote = "The text before this is too long to show and is cut: read the whole of it at the checkout in the " +
	"Yandex Eats app before saying yes."

// cut reports whether the agreement's Text holds less than all that is to be accepted.
func cut(a yandex.Agreement) bool {
	whole := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.TrimFunc(a.Whole, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }))
	return a.Text != whole
}

func offerRefusal(err error) error {
	r := &Refusal{}
	switch {
	case errors.Is(err, yandex.ErrChooseCard):
		r.Reason, r.Setting = "there are several saved cards and none is chosen", SettingCard
		r.Advice = "Ask the person to choose one on the linking site, then prepare the order again."
	case errors.Is(err, yandex.ErrNoCard):
		r.Reason, r.Setting = "there is no usable saved card for this order", SettingCard
		r.Advice = "Ask the person to choose one on the linking site, or to add one in the Yandex Eats app, then prepare the order again."
	case errors.Is(err, yandex.ErrSpeedNotOffered):
		r.Reason, r.Advice = "this delivery speed is not offered", "Ask the person about the other speed."
	case errors.Is(err, yandex.ErrNoUsableOffer):
		r.Reason = "the card cannot pay for this delivery now without spending Plus points"
	case errors.Is(err, yandex.ErrSeveralOffers):
		r.Reason = "Yandex Eats gives more than one offer for this card and speed"
	default:
		return &StepError{"the offers", err}
	}
	return r
}

// mayOrder refuses a person who has ordering off or no spending limit.
func mayOrder(set accounts.Settings) error {
	if !set.Ordering {
		return &Refusal{Reason: "ordering is turned off for this person", Setting: SettingOrdering,
			Advice: "The person turns ordering on at this server's site.", OrApp: true}
	}
	if set.Limit == nil || set.Limit.Amount <= 0 {
		return &Refusal{Reason: "no spending limit is set", Advice: "Ask the person how much they allow for one order and set that with " +
			"set_order_limit, never an amount you picked, then prepare the order again."}
	}
	return nil
}

// withinLimit holds the larger of what the order costs and what the bank is to hold against the limit.
func withinLimit(o yandex.Offer, limit yandex.Money) error {
	if o.Total.Currency != limit.Currency || o.Hold.Currency != limit.Currency {
		ref := &Refusal{Reason: "the spending limit is in " + limit.Currency + " but this order is in " + o.Total.Currency}
		// set_order_limit refuses a currency whose decimals are unknown.
		if _, ok := yandex.CurrencyExponent(o.Total.Currency); ok {
			ref.Advice = "If the person wants a limit in " + o.Total.Currency + ", set_order_limit sets one, which replaces the present one: " +
				"only use it when the person says the amount and currency themselves, so ask them and never pick an amount."
			ref.OrApp = true
		}
		return ref
	}
	if max(o.Total.Amount, o.Hold.Amount) <= limit.Amount {
		return nil
	}
	what := "the total " + moneyText(o.Total)
	if o.Hold != o.Total {
		what += " (the bank is to hold " + moneyText(o.Hold) + ")"
	}
	return &Refusal{Reason: what + " is above the spending limit of " + moneyText(limit),
		Advice: "If the person wants a higher limit, set_order_limit sets it: only use it when the person says the amount and " +
			"currency themselves, and never pick or suggest an amount.", OrApp: true}
}
