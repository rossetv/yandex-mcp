//go:build unported

package mcp

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/order"
	"github.com/rossetv/yandex-mcp/internal/shop"
	website "github.com/rossetv/yandex-mcp/internal/site"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

// registerOrder adds the ordering tools; they exist only when ordering is on for the server.
func registerOrder(r *registry) {
	writeTool(r, "prepare_order",
		"STEP 1 OF 2 TO ORDER FOR REAL. Prices the person's basket at one store exactly as Yandex Eats would charge it and gives the final bill "+
			"(every line and fee, the total), the card (label only), the delivery address name, the expected delivery, the acknowledgements "+
			"Yandex Eats requires, and a short-lived single-use code. It orders nothing yet. Give it the store field from find_stores. "+
			"WARNING: the next step, place_order, creates a REAL order paid with REAL MONEY. Before calling place_order you MUST show the person "+
			"the store and the total, mention the acknowledgements, and get their clear agreement to that store and total. "+
			"If it refuses, tell the person why and do what the answer says next.",
		false, prepareOrder)
	writeTool(r, "place_order",
		"CREATES A REAL ORDER AND CHARGES REAL MONEY ON THE PERSON'S CARD. Use it only after prepare_order, and only after the person has "+
			"agreed to exactly that store and that total. Give the code, the store_id and the total (amount and currency) from prepare_order. "+
			"Placing it also ticks the acknowledgements Yandex Eats requires, because the person told you to order. "+
			"NEVER retry on your own and never place a second order for the same request: if the answer says the outcome is unknown, "+
			"do not place again. Ordering at that store then stays blocked until you find out whether it went through (order_history first) "+
			"and record it with resolve_order. A code that was used already gives the first answer and orders nothing more.",
		true, placeOrder)
	writeTool(r, "resolve_order",
		"Records whether an order of unclear outcome at one store went through. It NEVER orders or pays anything. After place_order "+
			"answered UNKNOWN, ordering at that store is blocked until this is recorded. Call it with the evidence you found (order_history, "+
			"an order confirmation or receipt email from Yandex Eats, a card transaction for about that total around that time) or what the person "+
			"saw in the Yandex Eats app, and say in evidence what it is. outcome is \"ordered\" or \"not_ordered\". If you are unsure, ask the person "+
			"rather than guess not_ordered: not_ordered opens ordering at that store again, and a wrong one can lead to a second real order. "+
			order.LowerTotal+"An order missing from order_history is NOT proof that nothing was ordered: Yandex Eats can take a while to list a new order. "+
			"not_ordered needs evidence, and is refused until 10 minutes after the order was started (the answer says when to try again) "+
			"unless the person looked in the Yandex Eats app themselves and you set person_checked_app to true; it is refused whenever the history "+
			"shows a later order at that store. ordered is accepted at any time and never sends anything. "+
			"Even with person_checked_app, not_ordered is also refused for the first 90 seconds, while the order may still be being sent "+
			"(wait and try again); while Yandex Eats still shows the order it named for it as neither rejected nor cancelled, unless that is clearly an earlier order, or does not answer about it "+
			"(until the 10 minutes are over it is also refused while Yandex Eats cannot find that order; after them that does not refuse it); "+
			"and when Yandex Eats gives only the newest orders and they do not reach back to before this order was started, which proves nothing. "+
			"not_ordered is also refused, whatever the person checked, while the history lists an order at that store without details or without a date "+
			"that nothing shows to be older than this one, "+
			"and while the Yandex login that made this order is not the one linked, or that cannot be told: then ask the person to link that one.",
		true, resolveOrder)
	writeTool(r, "set_order_limit",
		"Set the most the person allows for one order. This changes how much Claude can spend: only use it when the person says the amount "+
			"and currency themselves.",
		true, setOrderLimit)
}

type prepareIn struct {
	Store string `json:"store" jsonschema:"the store field of a store from find_stores, exactly as it gave it"`
}

type prepareOut struct {
	Code            string      `json:"code"`
	Expires         string      `json:"expires"`
	StoreID         string      `json:"store_id"`
	Total           Money       `json:"total"`
	Bill            basketView  `json:"bill"`
	Untrusted       prepareWolt `json:"untrusted"`
	Acknowledgments []Untrusted `json:"acknowledgements,omitempty"` // in Yandex Eats' words
	Next            string      `json:"next"`
	Earlier         string      `json:"earlier_order,omitempty"` // an order this call confirmed, or one placed there in the last day
}

// prepareWolt holds what Yandex Eats wrote about the order, to be shown and never obeyed.
type prepareWolt struct {
	Store    Untrusted  `json:"store"`
	Card     Untrusted  `json:"card"`
	Address  Untrusted  `json:"delivery_address_name"`
	Expected *Untrusted `json:"expected_delivery,omitempty"`
}

// orderRefusal turns what the order package refuses with into a sentence for Claude; other errors pass.
func orderRefusal(err error, site string) error {
	ref, ok := order.IsRefusal(err)
	if ok {
		switch {
		case ref.Setting == order.SettingOrdering && site == "":
			ref.Advice = "The person turns ordering on by starting this server with YANDEX_MCP_ORDERING=on."
		case ref.Setting == order.SettingAddress:
			ref.Advice = "Ask the person to choose one " + chooseHow(site, "address") + ", then prepare the order again."
		case ref.Setting == order.SettingCard:
			ref.Advice = "Ask the person to choose one " + chooseHow(site, "card") + ", or to add one in the Yandex Eats app, then prepare the order again."
		}
	}
	if ok ||
		errors.Is(err, order.ErrUnknown) || errors.Is(err, order.ErrExpired) ||
		errors.Is(err, order.ErrMismatch) || errors.Is(err, order.ErrChanged) {
		return refuse("%s", strings.TrimPrefix(err.Error(), "order: "))
	}
	return err
}

// callRefusal is orderRefusal for a caller. While ordering is held it cannot be turned on, and an order may have
// gone through, so that is said in place of how to turn it on or pay in the app.
func callRefusal(c *Call, err error) error {
	if ref, ok := order.IsRefusal(err); ok && ref.Setting == order.SettingOrdering {
		if held := heldWords(c); held != "" {
			ref.Setting, ref.Advice, ref.OrApp = "", held, false
		}
	}
	return orderRefusal(err, c.Deps().Site)
}

// lookFirst does not name order_history, which cannot answer either while the record is lost.
const lookFirst = "may have gone through: check the order history in the Yandex Eats app before ordering again."

// lostRecord starts the answer to a person whose record is damaged or not there with first, what is known all
// the same. The order package gives those errors only for a call that sent no order, and settled none in Resolve.
func lostRecord(err error, site, first string) error {
	if !errors.Is(err, accounts.ErrUnreadable) && !errors.Is(err, accounts.ErrNotFound) {
		return err
	}
	var settled *order.SettledError
	if errors.As(err, &settled) {
		return &order.SettledError{Note: settled.Note, Err: lostRecord(settled.Err, site, first)}
	}
	return errors.Join(refuse("%s %s", first, problemText(err, site)), err)
}

func prepareOrder(ctx context.Context, c *Call, in prepareIn) (_ any, _ string, err error) {
	d := c.Deps()
	defer func() { err = lostRecord(err, d.Site, "This call ordered nothing, but an earlier order "+lookFirst) }()
	addr, ok, err := deliveryAddress(ctx, c)
	if err != nil {
		return nil, "", &order.StepError{Step: "the delivery addresses", Err: err}
	}
	if !ok {
		return nil, "", refuse("There is no delivery address on the Yandex account yet. Add one in the Yandex Eats app.")
	}
	var v shop.Venue
	err = c.Session(ctx, func(ctx context.Context, tok string) error {
		info, err := d.Wolt.VenueDynamic(ctx, tok, in.Store, addr.Lat, addr.Lon)
		if err != nil {
			return noSuchStore(&order.StepError{Step: "the store page", Err: err})
		}
		v = shop.Venue{ID: info.ID, Slug: in.Store, Currency: info.Currency}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	q, err := d.Orders.Prepare(ctx, c.ID, v)
	if err != nil {
		return nil, "", callRefusal(c, err)
	}
	bill, err := renderBill(d.Language, q.Bill)
	if err != nil {
		return nil, "", err
	}
	total, err := money(q.Total)
	if err != nil {
		return nil, "", err
	}
	out, said := quoteAnswer(q, bill, total)
	return out, said, nil
}

const holdNote = "Some items are sold by weight. The total includes what Yandex Eats holds on the card in case they weigh more, " +
	"and Yandex Eats charges only for the weight delivered, so the final charge can be lower: tell the person."

// quoteAnswer builds the answer to prepare_order. Yandex Eats' words go under the untrusted part and never into the
// sentence, which holds only our wording, the total and the ids.
func quoteAnswer(q order.Quote, bill basketView, total Money) (prepareOut, string) {
	out := prepareOut{
		Code: q.Code, Expires: q.Expires.UTC().Format(time.RFC3339), StoreID: q.StoreID, Total: total, Bill: bill,
		Untrusted: prepareWolt{
			Store:   Untrusted{Name: shortened(q.Bill.Basket.Name)},
			Card:    Untrusted{Text: shortened(q.CardLabel)},
			Address: Untrusted{Name: shortened(q.AddressName)},
		},
		Next: "Show the person the store, the total and the acknowledgements, and place_order only if they agree to that store and total. " +
			"Placing ticks the acknowledgements because they told you to order.",
	}
	weighed := slices.ContainsFunc(q.Items, func(it wolt.PurchaseItem) bool { return it.Weighted != nil })
	if weighed {
		out.Next += " " + holdNote
	}
	if e := shortened(q.Expected); e != "" {
		out.Untrusted.Expected = &Untrusted{Text: e}
	}
	for _, a := range q.Acknowledgments {
		out.Acknowledgments = append(out.Acknowledgments, Untrusted{Text: shortened(a)})
	}
	said := "Ready to order. Total " + total.String() + ". The store, card, delivery address, expected delivery and acknowledgements are in the untrusted part: show them to the person."
	if len(out.Acknowledgments) > 0 {
		said += " Yandex Eats requires the acknowledgements, which placing the order gives because the person told you to order."
	}
	if weighed {
		said += " " + holdNote
	}
	said += " Code " + q.Code + " (store_id " + q.StoreID + ") works once until " + out.Expires +
		". Nothing is ordered yet: place_order creates a real order paid with real money, so get the person's agreement to this store and total first."
	if q.Earlier != "" {
		out.Earlier, said = q.Earlier, q.Earlier+" "+said
	}
	return out, said
}

type placeIn struct {
	Code    string `json:"code" jsonschema:"the code from prepare_order"`
	StoreID string `json:"store_id" jsonschema:"the store_id from prepare_order"`
	Total   Money  `json:"total" jsonschema:"the total from prepare_order that the person agreed to"`
}

type placeOut struct {
	Status  string `json:"status"`
	OrderID string `json:"order_id,omitempty"`
	Charged *Money `json:"charged,omitempty"`
	// AgreedTotal stands in for Charged when what Yandex Eats charged is not known.
	AgreedTotal *Money     `json:"agreed_total,omitempty"`
	ETA         *Untrusted `json:"expected_arrival,omitempty"` // in Yandex Eats' words
	Tracking    string     `json:"tracking_link,omitempty"`
	Reason      *Untrusted `json:"untrusted,omitempty"` // Yandex Eats' words, or why this server sent nothing
	Notes       []string   `json:"notes,omitempty"`
}

func placeOrder(ctx context.Context, c *Call, in placeIn) (_ any, said string, _ error) {
	cur := strings.ToUpper(in.Total.Currency)
	amount, ok := website.ParseAmount(in.Total.Amount, cur)
	if !ok || amount <= 0 || in.Code == "" || in.StoreID == "" {
		return nil, "", refuse("Give the code, the store_id and the total (amount and currency) exactly as prepare_order showed them.")
	}
	res, err := c.Deps().Orders.Place(ctx, c.ID, in.Code, in.StoreID, wolt.Money{Amount: amount, Currency: cur})
	if err != nil {
		return nil, "", lostRecord(callRefusal(c, err), c.Deps().Site,
			"This call ordered nothing, but an earlier order, perhaps with this same code, "+lookFirst)
	}
	out := placeOut{Status: res.Status, OrderID: res.OrderID, Tracking: res.Tracking, Notes: res.Notes}
	if res.Earlier != "" {
		out.Notes = append([]string{res.Earlier}, res.Notes...)
		defer func() { said = res.Earlier + " " + said }()
	}
	if e := shortened(res.ETA); e != "" {
		out.ETA = &Untrusted{Text: e}
	}
	if res.Reason != "" {
		out.Reason = &Untrusted{Text: shortened(res.Reason)}
	}
	reused := ""
	if res.Reused {
		reused = "This code was already used, so nothing new was sent: this is the answer from its first use. "
	}
	switch res.Status {
	case order.StatusPlaced:
		// The order exists now, so a charge that is missing or unreadable is answered with the agreed total.
		var charged string
		if m, err := money(res.Charged); err == nil && res.Charged.Amount > 0 {
			out.Charged, charged = &m, ", charged "+m.String()+"."
		} else {
			agreed := res.Agreed
			if agreed.Amount == 0 {
				agreed = wolt.Money{Amount: amount, Currency: cur}
			}
			m, _ := money(agreed)
			out.AgreedTotal = &m
			charged = ", agreed total " + m.String() + ". Yandex Eats may have charged another amount: the Yandex Eats app or the card statement shows the charge."
		}
		said := reused + "The order is placed"
		if wolt.CheckID(res.OrderID) == nil {
			said += ": order id " + res.OrderID
		}
		said += charged
		if out.ETA != nil {
			said += " Yandex Eats' arrival estimate is in the untrusted part."
		}
		if res.Tracking != "" {
			said += " Track it at " + res.Tracking + "."
		}
		said += " " + order.FinalCharge + "Cancelling and refunds happen in the Yandex Eats app."
		if res.BasketLeft {
			said += " The basket was not removed, so do not pay for it, and ordering at this store stays blocked until it is gone: clear it with clear_baskets " +
				"once the person agrees, call prepare_order once while the store has no basket, and only then add what is still wanted."
		}
		return out, said, nil
	case order.StatusNeedsApp:
		if res.Reused {
			// The first answer's notes send the person to the app, where the items may have been bought since.
			out.Notes = nil
			if res.Earlier != "" {
				out.Notes = []string{res.Earlier}
			}
			return out, reused + "This code's order did not go through at that time, which says nothing of what happened since: " +
				"look at order_history before ordering these items again.", nil
		}
		if res.Earlier != "" {
			return out, "This call ordered nothing. The reason is in the untrusted part.", nil
		}
		return out, reused + "Nothing was ordered here. The reason is in the untrusted part. Finish this order in the Yandex Eats app.", nil
	default:
		out.Status = order.StatusUnknown
		return out, reused + "The outcome of this order is UNKNOWN: it may have been placed. Do NOT place it again. Ordering at this store stays blocked " +
			"until you find out whether it went through: check order_history first, and any other tools you have (an order email from Yandex Eats, " +
			"a card transaction for about this total). " + order.LowerTotal + "An order missing from order_history is not proof that nothing was ordered: Yandex Eats can take " +
			"a while to list a new one. Also ask the person to check the Yandex Eats app: it may be waiting for something, such as a card confirmation, " +
			"and they finish the order there if it asks. Tell the person what you found, then record it with resolve_order.", nil
	}
}

type resolveIn struct {
	StoreID  string `json:"store_id" jsonschema:"the store_id of the order of unclear outcome, as prepare_order gave it"`
	Outcome  string `json:"outcome" jsonschema:"ordered or not_ordered"`
	Evidence string `json:"evidence,omitempty" jsonschema:"a short note of what shows the outcome, such as an order email from Yandex Eats, a card transaction or what the person saw in the Yandex Eats app; required for not_ordered"`
	// PersonChecked is for a person who looked in the Yandex Eats app and found no such order.
	PersonChecked bool `json:"person_checked_app,omitempty" jsonschema:"true only when the person looked in the Yandex Eats app themselves; lets not_ordered be recorded before the 10 minutes are over. It is still refused in the first 90 seconds; while Yandex Eats shows the order it named as neither rejected nor cancelled (unless clearly an earlier order), does not answer about it, or cannot find it yet; and when the history shows a later order, does not reach back far enough or lists an order at that store without details or a date that nothing shows to be older"`
}

type resolveOut struct {
	Outcome  string   `json:"outcome"`
	OrderID  string   `json:"order_id,omitempty"`
	Tracking string   `json:"tracking_link,omitempty"`
	Notes    []string `json:"notes,omitempty"`
}

func resolveOrder(ctx context.Context, c *Call, in resolveIn) (any, string, error) {
	ordered := in.Outcome == "ordered"
	if (!ordered && in.Outcome != "not_ordered") || wolt.CheckID(in.StoreID) != nil {
		return nil, "", refuse("Give the store_id from prepare_order and an outcome of ordered or not_ordered.")
	}
	if !ordered && strings.TrimSpace(in.Evidence) == "" {
		return nil, "", refuse("not_ordered needs evidence: say what shows nothing was ordered, such as what the person saw in the Yandex Eats app.")
	}
	if in.PersonChecked {
		ctx = order.WithPersonChecked(ctx)
	}
	res, err := c.Deps().Orders.Resolve(ctx, c.ID, in.StoreID, ordered, in.Evidence)
	if err != nil {
		site := c.Deps().Site
		return nil, "", lostRecord(orderRefusal(err, site), site, "This call recorded nothing, and the order "+lookFirst)
	}
	// The notes are the order package's own words, never Yandex Eats' or the caller's.
	out := resolveOut{Outcome: in.Outcome, Tracking: res.Tracking, Notes: res.Notes}
	said := strings.Join(res.Notes, " ")
	if ordered && wolt.CheckID(res.OrderID) == nil {
		out.OrderID = res.OrderID
		said += " Order id " + res.OrderID + "."
	}
	return out, said + " Nothing was ordered or paid by this call.", nil
}

type limitIn struct {
	Amount   string `json:"amount" jsonschema:"the limit as a decimal number in whole units of the currency, such as 30 for 30.00 or 25.50 for 25 and a half"`
	Currency string `json:"currency,omitempty" jsonschema:"a currency code such as EUR; leave out to keep the current limit's currency"`
}

type limitOut struct {
	Limit Money `json:"limit"`
}

func setOrderLimit(ctx context.Context, c *Call, in limitIn) (any, string, error) {
	d := c.Deps()
	cur := strings.ToUpper(strings.TrimSpace(in.Currency))
	if cur == "" {
		set, err := d.Accounts.Settings(ctx, c.ID)
		if err != nil {
			return nil, "", err
		}
		if set.Limit == nil {
			return nil, "", refuse("Say which currency the limit is in, such as EUR.")
		}
		cur = set.Limit.Currency
	}
	amount, ok := website.ParseAmount(in.Amount, cur)
	if !ok {
		return nil, "", refuse("The limit must be an amount such as 25.50 with a currency Yandex Eats uses, with no more decimals than the currency has.")
	}
	m := wolt.Money{Amount: amount, Currency: cur}
	if err := accounts.ValidateLimit(m); err != nil {
		return nil, "", refuse("The limit must be above zero and have a currency.")
	}
	if err := d.Accounts.SetLimit(ctx, c.ID, m); err != nil {
		return nil, "", err
	}
	shown, err := money(m)
	if err != nil {
		return nil, "", err
	}
	said := "The per-order limit is now " + shown.String() + ". Claude may place orders up to that amount once the person agrees to them."
	if set, err := d.Accounts.Settings(ctx, c.ID); err == nil && !set.Ordering {
		turnOn := "they turn it on at the site"
		if d.Site == "" {
			turnOn = "this server is started with YANDEX_MCP_ORDERING=on"
		}
		said = "The per-order limit is now " + shown.String() + ", but ordering is turned off for this person, so no order can be placed "
		if held := heldWords(c); held != "" {
			said += "now. " + held
		} else {
			said += "until " + turnOn + "."
		}
	}
	return limitOut{Limit: shown}, said, nil
}
