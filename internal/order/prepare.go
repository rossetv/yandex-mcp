//go:build unported

package order

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

// Refusal is a reason an order is not prepared, not placed or its outcome not recorded. By default
// the person finishes it in the Yandex Eats app; Advice says something else to do.
type Refusal struct {
	Reason string
	// Verb says what was not done; VerbPrepare when empty.
	Verb   string
	Advice string
	// OrApp adds to Advice that the person can finish the order in the Yandex Eats app instead.
	OrApp bool
	// Setting is the setting to change when that is what the refusal needs: where it is changed
	// depends on how the server runs, which only the caller knows.
	Setting string
	// final is what no change the person can make undoes: a spent code is answered with all of it.
	final bool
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

func refuse(format string, a ...any) error { return &Refusal{Reason: fmt.Sprintf(format, a...)} }

// StepError is a failure of a request to Yandex Eats made to price an order, with what was asked for in
// words that are safe to show and log.
type StepError struct {
	Step string
	Err  error
}

func (e *StepError) Error() string { return "order: asking for " + e.Step + ": " + e.Err.Error() }

func (e *StepError) Unwrap() error { return e.Err }

// SettledError is the failure of a call at a store where an order stands that Note names: one that the
// call first recorded as placed, or one placed there within the last day.
type SettledError struct {
	Note string
	Err  error
}

func (e *SettledError) Error() string {
	return e.Note + " " + strings.TrimPrefix(e.Err.Error(), "order: ")
}

func (e *SettledError) Unwrap() error { return e.Err }

// named is "noun id" when id is shaped like a Yandex Eats id, else "an noun"; only checked ids reach a
// message. noun starts with a vowel.
func named(noun, id string) string {
	if wolt.CheckID(id) == nil {
		return noun + " " + id
	}
	return "an " + noun
}

// Accounts is what Prepare needs of the account store.
type Accounts interface {
	WithSession(ctx context.Context, id string, fn func(ctx context.Context, token string) error) error
	Settings(ctx context.Context, id string) (accounts.Settings, error)
}

// Yandex Eats is what Prepare reads from Yandex Eats; *wolt.Client gives all of it.
type Wolt interface {
	Baskets(ctx context.Context, tok string) ([]wolt.Basket, error)
	DeliveryInfo(ctx context.Context, tok string) ([]wolt.Address, error)
	VenueDynamic(ctx context.Context, tok, slug string, lat, lon float64) (wolt.VenueInfo, error)
	PaymentMethods(ctx context.Context, tok, venueID, country string) ([]wolt.Card, error)
}

// Pricer prices a basket for an address; shop.Quote over the Yandex Eats client does.
type Pricer interface {
	Quote(ctx context.Context, tok string, b wolt.Basket, addr wolt.Address) (shop.Bill, error)
}

// Preparer prices baskets; Placer.Prepare keeps what it prices under a code.
type Preparer struct {
	Accounts Accounts
	Wolt     Wolt
	Shop     Pricer
	Quotes   *Quotes

	logins logins
}

// logins remembers whose access token each account used last: a token is only ever one login's, so
// Yandex Eats has to be asked again only when the token is another one.
type logins struct {
	mu   sync.Mutex
	last map[string]tokenLogin // by account
}

type tokenLogin struct {
	tok   [sha256.Size]byte
	login string
}

// keep works out the login from the addresses that Yandex Eats gave for the token, and remembers it. It is
// empty when they do not say, or name more than one.
func (l *logins) keep(account, tok string, addrs []wolt.Address) string {
	user := ""
	for _, a := range addrs {
		if a.UserID == "" {
			continue
		}
		if user != "" && a.UserID != user {
			return ""
		}
		user = a.UserID
	}
	login := accounts.LoginKey(user)
	if login == "" {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == nil {
		l.last = map[string]tokenLogin{}
	}
	l.last[account] = tokenLogin{sha256.Sum256([]byte(tok)), login}
	return login
}

// loginOf is the accounts.LoginKey of the Yandex login the token is for, or "" when Yandex Eats does not say.
func (p *Preparer) loginOf(ctx context.Context, account, tok string) (string, error) {
	p.logins.mu.Lock()
	known, ok := p.logins.last[account]
	p.logins.mu.Unlock()
	if ok && known.tok == sha256.Sum256([]byte(tok)) {
		return known.login, nil
	}
	addrs, err := p.Wolt.DeliveryInfo(ctx, tok)
	if err != nil {
		return "", &StepError{"the delivery addresses", err}
	}
	return p.logins.keep(account, tok, addrs), nil
}

// Preview is the quote as the basket stands now, with item names in the store's menu language (lang
// when Yandex Eats gives none), or a *Refusal when the order cannot be placed safely. It keeps no code.
func (p *Preparer) Preview(ctx context.Context, account string, v shop.Venue, lang string) (Quote, error) {
	set, err := p.Accounts.Settings(ctx, account)
	if err != nil {
		return Quote{}, err
	}
	if err := mayOrder(set); err != nil {
		return Quote{}, err
	}

	var q Quote
	err = p.Accounts.WithSession(ctx, account, func(ctx context.Context, tok string) error {
		var err error
		q, err = p.build(ctx, tok, account, v, set, lang)
		return err
	})
	return q, err
}

func (p *Preparer) build(ctx context.Context, tok, account string, v shop.Venue, set accounts.Settings, lang string) (Quote, error) {
	baskets, err := p.Wolt.Baskets(ctx, tok)
	if err != nil {
		return Quote{}, &StepError{"the baskets", err}
	}
	b, ok := shop.FindBasket(baskets, v.ID)
	if !ok || len(b.Items) == 0 {
		return Quote{}, &Refusal{Reason: noBasket, Advice: "Add items with update_basket first, then prepare the order."}
	}
	// The basket is removed by its id once ordered; one that cannot be removed could be ordered twice.
	if wolt.CheckID(b.ID) != nil {
		return Quote{}, refuse("Yandex Eats gave this basket no usable id")
	}
	if b.Language != "" {
		lang = b.Language
	}
	for _, l := range b.Items {
		if !l.Available {
			return Quote{}, &Refusal{Reason: named("item", l.ID) + " is not available", Advice: changeBasket}
		}
	}

	addrs, err := p.Wolt.DeliveryInfo(ctx, tok)
	if err != nil {
		return Quote{}, &StepError{"the delivery addresses", err}
	}
	login := p.logins.keep(account, tok, addrs)
	addr, ok := findAddress(addrs, set.AddressID)
	if !ok {
		return Quote{}, &Refusal{Reason: "no delivery address is chosen, or it is no longer saved", Setting: SettingAddress,
			Advice: "Ask the person to choose one in this server's settings, then prepare the order again."}
	}
	cards, err := p.Wolt.PaymentMethods(ctx, tok, b.VenueID, b.Country)
	if err != nil {
		return Quote{}, &StepError{"the saved cards", err}
	}
	card, ok := pickCard(cards, set.CardID)
	if !ok {
		return Quote{}, &Refusal{Reason: "no usable saved card", Setting: SettingCard,
			Advice: "Ask the person to choose one in this server's settings, or to add one in the Yandex Eats app, then prepare the order again."}
	}

	info, err := p.Wolt.VenueDynamic(ctx, tok, b.Slug, addr.Lat, addr.Lon)
	if err != nil {
		return Quote{}, &StepError{"the store page", err}
	}
	if !info.Open {
		return Quote{}, &Refusal{Reason: "the store is closed", Advice: "Prepare the order again when the store is open."}
	}

	bill, err := p.Shop.Quote(shop.WithStorePage(ctx, info), tok, b, addr)
	if err != nil {
		return Quote{}, &StepError{"the bill", err}
	}
	if !bill.Priced {
		if bill.Err != nil {
			return Quote{}, &StepError{"the bill", bill.Err}
		}
		if bill.Basket.Currency == "" {
			return Quote{}, refuse("the currency of this basket is unknown, as neither Yandex Eats nor the store gave one")
		}
		if bill.Unlisted {
			what := "an item"
			var ids []string
			for _, l := range bill.UnlistedLines {
				ids = append(ids, named("item", l.ID))
			}
			if len(ids) > 0 {
				what = strings.Join(ids, " and ") + " (see view_baskets)"
			}
			return Quote{}, &Refusal{Reason: "the store no longer sells " + what + " in this basket", Advice: changeBasket}
		}
		return Quote{}, refuse("Yandex Eats did not give a bill for this basket")
	}
	// The bill's basket has the store's currency where Yandex Eats' baskets page gives none.
	b = bill.Basket
	lines, err := purchaseItems(b, bill.Items, lang)
	if err != nil {
		return Quote{}, err
	}
	co := bill.Checkout
	switch {
	case co.PurchasingDisabled:
		return Quote{}, refuse("Yandex Eats will not take this order now")
	case co.ScheduledOnly:
		return Quote{}, refuse("the order needs a scheduled delivery")
	case co.CreditsApplied || co.Payable.Amount != co.Total.Amount:
		return Quote{}, refuse("the order would use Yandex Eats credits or a promo")
	case co.ContinueDisabled:
		return Quote{}, refuse("Yandex Eats asks for something more before this order can be placed")
	}
	for _, part := range co.Parts {
		if part.Type != "" && part.Type != "card" {
			return Quote{}, refuse("the order would be paid another way than by card")
		}
	}
	if err := withinLimit(co.Total, *set.Limit); err != nil {
		return Quote{}, err
	}

	var acks []string
	for _, t := range co.Toasts {
		if s := strings.TrimSpace(t.Text); s != "" {
			acks = append(acks, s)
		}
	}
	for _, it := range lines {
		for _, r := range it.Restrictions {
			acks = append(acks, restrictionWords(it.Name, r))
		}
	}
	expected := info.EstimateLabel
	if expected == "" && info.EstimateMinutes > 0 {
		expected = fmt.Sprintf("about %d minutes", info.EstimateMinutes)
	}
	bag, err := bagFee(co)
	if err != nil {
		return Quote{}, err
	}
	return Quote{
		Account: account, StoreID: v.ID, StoreName: b.Name, Bill: bill, Total: co.Total,
		Card: card, CardLabel: card.Label(), Address: addr, AddressName: addr.Name,
		Expected: expected, Acknowledgments: acks,
		Items: lines, DeliveryPrice: deliveryPrice(co, info.DeliveryFee.Amount), BagFee: bag, PreEstimate: preEstimate(info.EstimateLabel),
		Fingerprint: Fingerprint(bill, card.ID, addr, acks), login: login,
	}, nil
}

// purchaseItems turns the basket's lines into the lines the order carries, each with the
// restrictions Yandex Eats gave for its item: they are how the acknowledgements are ticked.
func purchaseItems(b wolt.Basket, items []wolt.Item, lang string) ([]wolt.PurchaseItem, error) {
	byID := make(map[string]wolt.Item, len(items))
	for _, it := range items {
		byID[it.ID] = it
	}
	out := make([]wolt.PurchaseItem, 0, len(b.Items))
	for _, l := range b.Items {
		it, ok := byID[l.ID]
		if !ok {
			return nil, &Refusal{Reason: "Yandex Eats no longer lists " + named("item", l.ID), Advice: changeBasket}
		}
		if err := weighable(l, it); err != nil {
			return nil, err
		}
		pi := wolt.PurchaseItem{
			ID: l.ID, Count: l.Count, Name: []wolt.LocalName{{Value: l.Name, Lang: lang}},
			AlcoholPercentage: it.AlcoholPermille, BasePrice: it.Price.Amount, EndAmount: l.Price,
			ProductHierarchyTags: it.ProductTags, Category: firstOf(it.CategoryIDs),
			Checksum: it.Checksum, VATCategoryCode: it.VATCategoryCode,
			VATPercentage: it.VATPercentage, VATPercentageDecimal: it.VATPercentageDecimal,
			OriginalPrice: it.Price.Amount,
		}
		if it.OriginalPrice != nil {
			pi.OriginalPrice = it.OriginalPrice.Amount
		}
		if w := it.Weigh(l.Weighted); w != nil {
			pi.Weighted, pi.BasePrice = w, w.PricePerKg
		}
		if len(it.Restrictions) > 0 {
			if err := json.Unmarshal(it.Restrictions, &pi.Restrictions); err != nil {
				return nil, refuse("Yandex Eats' restrictions for %s could not be read", named("item", l.ID))
			}
		}
		if len(l.Options) > 0 {
			if err := json.Unmarshal(l.Options, &pi.Options); err != nil {
				return nil, refuse("the options of %s could not be read", named("item", l.ID))
			}
		}
		out = append(out, pi)
	}
	return out, nil
}

// deliveryPrice is the delivery fee in the bill Yandex Eats gave, which is what the order has to carry; the
// venue's base fee is only the fallback when the bill does not say.
func deliveryPrice(co wolt.Checkout, fallback int64) int64 {
	var v struct {
		DeliveryPrice *int64 `json:"delivery_price"`
	}
	if json.Unmarshal(co.PurchaseValidation, &v) == nil && v.DeliveryPrice != nil {
		return *v.DeliveryPrice
	}
	return fallback
}

// bagFee is the bag fee in the bill Yandex Eats gave, which the order has to carry too; nil without one.
func bagFee(co wolt.Checkout) (fee *int64, err error) {
	var v struct {
		BagFee json.RawMessage `json:"bag_fee"`
	}
	if json.Unmarshal(co.PurchaseValidation, &v) != nil || len(v.BagFee) == 0 {
		return nil, nil
	}
	if json.Unmarshal(v.BagFee, &fee) != nil {
		return nil, refuse("the bag fee of this bill could not be read")
	}
	return fee, nil
}

// weighable refuses a line whose weight cannot be ordered as it stands in the basket.
func weighable(l wolt.BasketItem, it wolt.Item) error {
	switch {
	case it.ByWeight != (l.Weighted != nil):
		return &Refusal{Reason: "the store changed whether " + named("item", l.ID) + " is sold by weight", Advice: changeBasket}
	case l.Weighted == nil:
		return nil
	case it.WeightInput != wolt.ByGrams && it.WeightInput != wolt.ByPiece:
		return refuse("%s is priced by weight in a way that is not known here, so it cannot be ordered here", named("item", l.ID))
	case it.Weigh(l.Weighted) == nil, it.GramsPerStep <= 0, l.Count != 1, it.WeightInput == wolt.ByGrams && l.Weighted.Count != 1:
		return refuse("the weight or the price per kg of %s could not be read", named("item", l.ID))
	case l.Weighted.PurchasedGrams%it.GramsPerStep != 0:
		return &Refusal{Reason: fmt.Sprintf("%s is sold in steps of %d g, and the basket has %d g", named("item", l.ID), it.GramsPerStep, l.Weighted.PurchasedGrams),
			Advice: "Set its grams to a multiple of that with update_basket, then prepare the order again."}
	case l.Weighted.Count != it.WeightCount(l.Weighted.PurchasedGrams):
		return &Refusal{Reason: "the pieces and the weight of " + named("item", l.ID) + " in the basket do not match",
			Advice: "Set its quantity again with update_basket, then prepare the order again."}
	}
	return nil
}

// preEstimate is the bare range of a delivery estimate label, such as "30-40" from "30-40 min", as
// the order carries it; empty when the label holds no range.
func preEstimate(label string) string {
	m := estimateRange.FindStringSubmatch(label)
	if m == nil {
		return ""
	}
	return m[1] + "-" + m[2]
}

var estimateRange = regexp.MustCompile(`^\s*(\d{1,3})\s*[-–]\s*(\d{1,3})\b`)

func firstOf(s []string) string {
	if len(s) > 0 {
		return s[0]
	}
	return ""
}

// restrictionWords says what Yandex Eats requires for a restricted line, in plain words, from the type Yandex Eats
// gave it (such as "delivery_handshake") and the age limit when there is one.
func restrictionWords(name []wolt.LocalName, raw json.RawMessage) string {
	var r struct {
		Type     string `json:"type"`
		AgeLimit *int   `json:"age_limit"`
	}
	_ = json.Unmarshal(raw, &r)
	age := ""
	if r.AgeLimit != nil && *r.AgeLimit > 0 {
		age = fmt.Sprintf(" (%d+)", *r.AgeLimit)
	}
	item := "an item"
	if len(name) > 0 {
		item = name[0].Value
	}
	switch r.Type {
	case "delivery_handshake":
		return item + ": Order must be received in person"
	case "alcohol":
		return item + ": Age-restricted item" + age + ": the courier checks ID"
	case "":
		return item + ": a restriction"
	}
	return item + ": " + strings.ReplaceAll(r.Type, "_", " ") + age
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

func withinLimit(total, limit wolt.Money) error {
	if total.Currency != limit.Currency {
		ref := &Refusal{Reason: "the spending limit is in " + limit.Currency + " but this order is in " + total.Currency}
		// set_order_limit refuses a currency whose decimals are unknown.
		if _, ok := wolt.CurrencyExponent(total.Currency); ok {
			ref.Advice = "If the person wants a limit in " + total.Currency + ", set_order_limit sets one, which replaces the present one: " +
				"only use it when the person says the amount and currency themselves, so ask them and never pick an amount."
			ref.OrApp = true
		}
		return ref
	}
	if total.Amount > limit.Amount {
		return &Refusal{Reason: "the total " + moneyText(total) + " is above the spending limit of " + moneyText(limit),
			Advice: "The person can change the limit with set_order_limit.", OrApp: true}
	}
	return nil
}

// findAddress is the chosen address, or the only saved one when none is chosen.
func findAddress(addrs []wolt.Address, id string) (wolt.Address, bool) {
	if id == "" && len(addrs) == 1 {
		return addrs[0], true
	}
	for _, a := range addrs {
		if id != "" && a.ID == id {
			return a, true
		}
	}
	return wolt.Address{}, false
}

// pickCard is the chosen card, or Yandex Eats' default when none is chosen. It must be enabled.
func pickCard(cards []wolt.Card, id string) (wolt.Card, bool) {
	for _, c := range cards {
		if c.Enabled && ((id != "" && c.ID == id) || (id == "" && c.Default)) {
			return c, true
		}
	}
	return wolt.Card{}, false
}

// IsRefusal reports whether err is a refusal and gives it.
func IsRefusal(err error) (*Refusal, bool) {
	var r *Refusal
	ok := errors.As(err, &r)
	return r, ok
}
