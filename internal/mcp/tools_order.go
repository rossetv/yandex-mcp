package mcp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/order"
	website "github.com/rossetv/yandex-mcp/internal/site"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// registerOrder adds the ordering tools; they exist only when ordering is on for the server.
func registerOrder(r *registry) {
	writeTool(r, "prepare_order",
		"STEP 1 OF 2 TO ORDER FOR REAL. Prices the person's basket at one store exactly as Yandex Eats' checkout does and gives the final bill "+
			"(every line with its choices, every charge, delivery, the service fee, the total), the card's label, the delivery address's name, "+
			"the expected delivery, what Yandex Eats requires the person to acknowledge, and a short-lived single-use code. It orders nothing. "+
			"Delivery is the standard speed unless faster is true, only when the person asked for it. "+
			"WARNING: the next step, place_order, creates a REAL order paid with REAL MONEY. Before calling place_order you MUST show the person "+
			"every line with its choices and quantity, every charge, the delivery time, the store and the total, mention the "+
			"acknowledgements, and only then ask for their clear yes to exactly that store and total. "+
			"If it refuses, tell the person why and do what the answer says next.",
		false, prepareOrder)
	writeTool(r, "place_order",
		"CREATES A REAL ORDER AND CHARGES REAL MONEY ON THE PERSON'S CARD. Use it only after prepare_order, and only after the person has "+
			"said yes, in the chat, to exactly that store and that total. Give the code, the store and the total (amount and currency) from "+
			"prepare_order. Placing also gives the acknowledgements Yandex Eats requires, because the person told you to order. The answer is "+
			"placed, not_ordered, waiting_for_bank or unknown (unclear). While it waits for its payment, give the person the verification_link "+
			"at once if there is one: they open it first, and usually only then does their banking app ask them to approve. Then wait and use check_payment. NEVER retry and never place a second order for the same request, whatever the "+
			"answer, and also when the call fails or times out: look with check_payment. An unclear order blocks that store until it is settled "+
			"with resolve_order. A code that was used already orders nothing more.",
		true, placeOrder)
	readTool(r, "check_payment",
		"Tells what became of the order that waits for the bank, waiting a little for it to change, or else, where one was settled "+
			"in the past day, of the settled one started last, or of an unclear one started after it, naming the others, or else of an unclear one. A placed order that was cancelled since, by the store say, is told as cancelled. It only looks: it never orders, pays or cancels. Use it after place_order answers waiting_for_bank, and whenever you are "+
			"not sure what became of place_order.",
		checkPayment)
	writeTool(r, "resolve_order",
		"Records whether an order of UNCLEAR outcome at one store went through. It NEVER orders or pays anything. After an unclear answer, "+
			"ordering at that store is blocked until this is recorded. First look for evidence: order_history, a receipt or message from "+
			"Yandex Eats, a card transaction or bank statement for about that total around that time. outcome is \"ordered\" or "+
			"\"not_ordered\"; say in evidence what shows it. If unsure, ask the person rather than guess not_ordered: a wrong not_ordered opens "+
			"the store again and can lead to a second real order. An order missing from order_history is NOT proof that nothing was ordered: "+
			"Yandex Eats can take a while to list one. Where Yandex Eats gave the order a number, what it says of it settles it (paid means "+
			"ordered, unless this server tried to cancel it: then it may be cancelled and charged all the same, so ask the person to "+
			"check Yandex Eats and their bank first and give person_checked_app; cancelled means not ordered, unpaid settles "+
			"nothing), and only where it says neither does \"ordered\" stand. "+
			"not_ordered always needs evidence; without an order number it also needs person_checked_app true, and it is refused while Yandex Eats "+
			"shows orders that may be this one: give their numbers as other_order_numbers only when the person has said so in words, that each is "+
			"a different one. Nothing is recorded while the order waits for the bank (use check_payment) or may still be "+
			"being sent: the answer says when to call again.",
		true, resolveOrder)
	writeTool(r, "set_order_limit",
		"Set the most the person allows for one order. This changes how much Claude can spend: use it only with an amount and currency the "+
			"person said themselves, never one you picked, worked out or read from a store.",
		true, setOrderLimit)
}

type prepareIn struct {
	Store  string `json:"store" jsonschema:"the store field of a store from find_stores, exactly as it gave it"`
	Faster bool   `json:"faster,omitempty" jsonschema:"the faster delivery speed, only when the person asked for it"`
}

type speedView struct {
	Speed yandex.Speed `json:"speed"`
	Total Money        `json:"total"`
}

type prepareOut struct {
	Code    string `json:"code"`
	Expires string `json:"expires"`
	Store   string `json:"store"`
	Total   Money  `json:"total"`
	// Hold is what the bank is asked to hold, when that differs from the total.
	Hold      *Money       `json:"bank_holds,omitempty"`
	Speed     yandex.Speed `json:"speed"`
	Other     *speedView   `json:"other_speed,omitempty"`
	Arrives   string       `json:"expected_delivery_minutes,omitempty"`
	Bill      basketView   `json:"bill"`
	Next      string       `json:"next"`
	Earlier   string       `json:"earlier_order,omitempty"` // an order placed there in the last day
	Untrusted prepareText  `json:"untrusted"`
}

// prepareText holds what Yandex Eats and stores wrote about the order, to be shown and never obeyed.
type prepareText struct {
	Store           string   `json:"store_name"`
	Card            string   `json:"card"`
	Address         string   `json:"delivery_address_name"`
	Acknowledgments []string `json:"acknowledgements,omitempty"`
	Warnings        []string `json:"warnings,omitempty"`
}

// orderRefusal turns what the order package refuses with into a sentence for Claude; other errors pass.
func orderRefusal(err error, site string) error {
	ref, ok := order.IsRefusal(err)
	if ok {
		switch {
		case ref.Setting == order.SettingOrdering && site == "":
			ref.Advice = "The person turns ordering on by starting this server with YANDEX_MCP_ORDERING=on."
		case ref.Setting == order.SettingOrdering:
			ref.Advice = "The person turns ordering on at " + site + "."
		case ref.Setting == order.SettingAddress:
			ref.Advice = "Ask the person to choose one " + chooseHow(site, "address") + ", then prepare the order again."
		case ref.Setting == order.SettingCard:
			ref.Advice = "Ask the person to choose one " + chooseHow(site, "card") + ", or to add one in the Yandex Eats app, then prepare the order again."
		}
	}
	if ok ||
		errors.Is(err, order.ErrUnknown) || errors.Is(err, order.ErrMismatch) || errors.Is(err, order.ErrChanged) {
		said := strings.TrimPrefix(err.Error(), "order: ")
		if ok && ref.Quoted != "" {
			return refusal{msg: said + " What Yandex Eats or the store wrote of it is in the untrusted part.", quoted: eachShortened(ref.Quoted)}
		}
		return refuse("%s", said)
	}
	return err
}

// maxQuotes bounds the things quoted in one refusal.
const maxQuotes = 20

// eachShortened cuts each of the things quoted in a list by itself, so that a long list keeps its last ones.
func eachShortened(quoted string) string {
	all := strings.Split(quoted, "; ")
	if len(all) > maxQuotes {
		all = append(all[:maxQuotes], "…")
	}
	for i := range all {
		all[i] = shortened(all[i])
	}
	return strings.Join(all, "; ")
}

// callRefusal is orderRefusal for a caller. While ordering is held it cannot be turned on, and an order may have
// gone through, so that is said in place of how to turn it on or pay in the app.
func callRefusal(c *Call, err error) error {
	if ref, ok := order.IsRefusal(err); ok && ref.Setting == order.SettingOrdering {
		if held := heldWords(c); held != "" {
			ref.Setting, ref.Advice, ref.OrApp = "", held, false
		}
	}
	return orderRefusal(err, c.d.Site)
}

// lookFirst does not name order_history, which cannot answer either while the record is lost.
const lookFirst = "may have gone through: check the order history in the Yandex Eats app before ordering again."

// lostRecord starts the answer to a person whose record is damaged or not there with first, what is known all
// the same. The order package gives those errors only for a call that sent no order, and settled none in Resolve.
func lostRecord(err error, site, first string) error {
	if !errors.Is(err, accounts.ErrUnreadable) && !errors.Is(err, accounts.ErrNotFound) {
		return err
	}
	return errors.Join(refuse("%s %s", first, problemText(err, site)), err)
}

func prepareOrder(ctx context.Context, c *Call, in prepareIn) (any, string, error) {
	q, err := c.d.Orders.Prepare(ctx, c.ID, in.Store, in.Faster)
	if err != nil {
		if _, ok := order.IsRefusal(err); ok {
			if _, at, aerr := deliveryPoint(ctx, c); aerr == nil && unknownStore(ctx, c, in.Store, at) {
				return nil, "", refuse(noStoreNamed)
			}
		}
		return nil, "", lostRecord(noSuchStore(callRefusal(c, err)), c.d.Site, "This call ordered nothing, but an earlier order "+lookFirst)
	}
	return quoteAnswer(c.d.Host, q)
}

const holdNote = "Some items are sold by weight, or the bank is to hold more than the total: the final charge can differ, so tell the person."

// quoteAnswer builds the answer to prepare_order. Yandex Eats' words go under the untrusted part and never into the
// sentence, which holds only our wording, the amounts and the code.
func quoteAnswer(host string, q order.Quote) (any, string, error) {
	bill, err := renderBill(host, q.Bill)
	if err != nil {
		return nil, "", err
	}
	var errs []error
	amount := func(m yandex.Money) Money {
		out, err := money(m)
		errs = append(errs, err)
		return out
	}
	// The basket's own delivery and fee are estimates: the checkout's offer is what the order costs.
	bill.Charges = slices.DeleteFunc(bill.Charges, func(x chargeView) bool { return x.Kind != yandex.ChargeOther })
	bill.Charges = append(bill.Charges,
		chargeView{Kind: yandex.ChargeDelivery, Amount: amount(q.Offer.Delivery)},
		chargeView{Kind: yandex.ChargeService, Amount: amount(q.Offer.ServiceFee)})
	// The checkout's total may hold a charge that neither the basket nor the offer names.
	rest := q.Total.Amount - q.Bill.Subtotal.Amount + q.Bill.Discount.Amount - q.Offer.Delivery.Amount - q.Offer.ServiceFee.Amount
	for _, x := range q.Bill.Charges {
		if x.Kind == yandex.ChargeOther {
			rest -= x.Amount.Amount
		}
	}
	if rest != 0 {
		bill.Charges = append(bill.Charges, chargeView{Kind: yandex.ChargeOther,
			Amount: amount(yandex.Money{Amount: rest, Currency: q.Total.Currency}), Untrusted: Untrusted{Text: "Not itemised by Yandex"}})
	}
	total := amount(q.Total)
	bill.Total, bill.Link, bill.CheaperWith = &total, "", nil

	out := prepareOut{
		Code: q.Code, Expires: inStoreTime(host, q.Expires).Format(time.RFC3339), Store: q.Store, Total: total,
		Speed: q.Offer.Speed, Bill: bill, Earlier: q.Earlier,
		Untrusted: prepareText{Store: shortened(q.StoreName), Card: shortened(q.Offer.CardLabel), Address: shortened(q.Address.Title)},
	}
	for _, a := range q.Acknowledgments {
		out.Untrusted.Acknowledgments = append(out.Untrusted.Acknowledgments, shortened(a))
	}
	for _, w := range q.Warnings {
		out.Untrusted.Warnings = append(out.Untrusted.Warnings, shortened(w))
	}
	if q.Bill.PricesUpdated {
		out.Untrusted.Warnings = append(out.Untrusted.Warnings, pricesUpdated)
	}
	if q.Offer.EtaMax > 0 {
		out.Arrives = fmt.Sprintf("%d-%d", q.Offer.EtaMin, q.Offer.EtaMax)
	}
	if o := q.Other; o != nil {
		out.Other = &speedView{Speed: o.Speed, Total: amount(o.Total)}
	}
	// What is named but not there reads to the person as missing.
	acks, warnings := len(out.Untrusted.Acknowledgments) > 0, len(out.Untrusted.Warnings) > 0
	out.Next = "Show the person every line with its choices and quantity, every charge, the delivery time, the store and the total"
	if acks {
		out.Next += ", and the acknowledgements"
	}
	out.Next += ". Then ask, and place_order only if they say yes to that store and total."
	if acks {
		out.Next += " Placing gives the acknowledgements because they told you to order."
	}
	said := "Ready to order. Total " + total.String() + "."
	held := q.Offer.Hold != q.Total
	if held {
		h := amount(q.Offer.Hold)
		out.Hold = &h
		said += " The bank is to hold " + h.String() + "."
	}
	there := []string{"store", "card", "delivery address"}
	if acks {
		there = append(there, "acknowledgements")
	}
	if warnings {
		there = append(there, "warnings")
	}
	said += " The " + strings.Join(there[:len(there)-1], ", ") + " and " + there[len(there)-1] + " are in the untrusted part: show them to the person."
	if acks {
		said += " Yandex Eats requires the acknowledgements, which placing the order gives because the person told you to order."
	} else {
		said += " There is nothing to acknowledge."
	}
	said += basketNotes(bill)
	if held || slices.ContainsFunc(q.Bill.Lines, func(l yandex.CartLine) bool { return l.Weight != nil }) {
		said += " " + holdNote
		out.Next += " " + holdNote
	}
	said += " Code " + q.Code + " (store " + q.Store + ") works once until " + out.Expires +
		". Nothing is ordered yet: place_order creates a REAL order paid with REAL MONEY, so first show the person every line with its " +
		"choices and quantity, every charge, the delivery time and the total, then get their yes to this store and total."
	if q.Earlier != "" {
		said = q.Earlier + " " + said
	}
	return out, said, errors.Join(errs...)
}

type placeIn struct {
	Code  string `json:"code" jsonschema:"the code from prepare_order"`
	Store string `json:"store" jsonschema:"the store from prepare_order"`
	Total Money  `json:"total" jsonschema:"the total from prepare_order that the person agreed to"`
}

// orderOut is what became of an order.
type orderOut struct {
	Status      string     `json:"status"`
	Store       string     `json:"store,omitempty"`
	OrderNumber string     `json:"order_number,omitempty"`
	Total       *Money     `json:"total,omitempty"`
	Started     string     `json:"started,omitempty"` // in the store's time
	Notes       []string   `json:"notes,omitempty"`
	VerifyLink  string     `json:"verification_link,omitempty"` // the bank's page, while it waits
	Untrusted   resultText `json:"untrusted"`
}

type resultText struct {
	Store  string `json:"store_name,omitempty"`
	Reason string `json:"reason,omitempty"` // why nothing was ordered, which may quote Yandex Eats
}

// inStoreTime is at as the clocks at the stores of host show it, and in UTC where their zone is not known.
func inStoreTime(host string, at time.Time) time.Time {
	if zone := yandex.StoreZone(host); zone != nil {
		return at.In(zone)
	}
	return at.UTC()
}

// resultAnswer words an outcome as the order package gives it: none is softened into another.
func resultAnswer(host string, res order.Result) (orderOut, string, error) {
	out := orderOut{Status: res.Status, Store: shortened(res.Store), Notes: res.Notes,
		Untrusted: resultText{Store: shortened(res.StoreName), Reason: shortened(res.Reason)}}
	which := ""
	if res.OrderNr != "" && yandex.CheckOrderNr(res.OrderNr) == nil {
		out.OrderNumber, which = res.OrderNr, " "+res.OrderNr
	}
	sum := ""
	if res.Total.Currency != "" {
		m, err := money(res.Total)
		if err != nil {
			return out, "", err
		}
		out.Total, sum = &m, " for "+m.String()
	}
	// Which order is told of: the store's slug is what the other tools take.
	if yandex.CheckSlug(res.Store) == nil {
		sum += " at store " + res.Store
	}
	if !res.Started.IsZero() {
		out.Started = inStoreTime(host, res.Started).Format(order.ToldLayout)
	}
	var said string
	switch res.Status {
	case order.StatusPlaced:
		said = "The order" + which + sum + " is PLACED."
		if res.Paid {
			said = "The order" + which + sum + " is PLACED and paid."
		}
		if out.OrderNumber != "" {
			said += " For its expected arrival and the link to follow it, call track_order with order_number " + out.OrderNumber + "."
		}
	case order.StatusWaiting:
		if res.GivingUp {
			said = "BEING GIVEN UP: order" + which + sum + " is made and NOT paid, and its payment must not be approved."
			break
		}
		out.VerifyLink = res.VerifyURL
		if res.BankAsked {
			said = "WAITING FOR THE BANK: order" + which + sum + " is made and NOT yet paid."
			if out.VerifyLink == "" {
				said += " No link to the bank's page is known: their banking app may show a prompt to approve it."
			}
			break
		}
		said = "NOT YET PAID: order" + which + sum + " is made and Yandex Eats is still taking the payment. If the person's banking app " +
			"shows a prompt, tell them to approve it."
	case order.StatusCancelled:
		said = "CANCELLED: the order" + which + sum + " was placed, and Yandex Eats shows it cancelled since."
	case order.StatusNotOrdered:
		said = "NOT ORDERED" + sum + "."
		if res.Reason != "" {
			said += " The reason is in the untrusted part."
		}
	case order.StatusNone:
		return out, "No order waits for the bank and none was settled in the past day. That says nothing of older orders: look with order_history.", nil
	default:
		out.Status = order.StatusUnknown
		said = "UNCLEAR: the order" + sum + " may or may not have gone through."
	}
	if out.Started != "" {
		said += " It was started " + out.Started + "."
	}
	if len(res.Notes) > 0 {
		said += " " + strings.Join(res.Notes, " ")
	}
	return out, said, nil
}

func placeOrder(ctx context.Context, c *Call, in placeIn) (any, string, error) {
	cur := strings.ToUpper(in.Total.Currency)
	amount, ok := website.ParseAmount(in.Total.Amount, cur)
	if !ok || amount <= 0 || in.Code == "" || in.Store == "" {
		return nil, "", refuse("Give the code, the store and the total (amount and currency) exactly as prepare_order showed them.")
	}
	res, err := c.d.Orders.Place(ctx, c.ID, in.Code, in.Store, yandex.Money{Amount: amount, Currency: cur})
	if err != nil {
		return nil, "", lostRecord(callRefusal(c, err), c.d.Site,
			"This call ordered nothing, but an earlier order, perhaps with this same code, "+lookFirst)
	}
	return resultAnswer(c.d.Host, res)
}

func checkPayment(ctx context.Context, c *Call, _ struct{}) (any, string, error) {
	res, err := c.d.Orders.CheckPayment(ctx, c.ID)
	if err != nil {
		return nil, "", lostRecord(err, c.d.Site, "Nothing was looked at, but an order "+lookFirst)
	}
	out, said, err := resultAnswer(c.d.Host, res)
	if !res.JustSettled && (res.Status == order.StatusPlaced || res.Status == order.StatusCancelled || res.Status == order.StatusNotOrdered) {
		if out.OrderNumber != "" {
			said += " This is the last one on record: if this is not the order number that place_order gave, that call may have sent nothing."
		} else {
			said += " This is the last one on record: a later place_order may have sent nothing, so it may not be the one just asked about."
		}
	}
	return out, said + signInGone(ctx, c), err
}

// signInGone adds to an answer given from the record that the person has to link again.
func signInGone(ctx context.Context, c *Call) string {
	switch err := c.d.Orders.Linked(ctx, c.ID); {
	case errors.Is(err, accounts.ErrExpired):
		return " The Yandex sign-in has ended: link the Yandex account again " + linkHow(c.d.Site) + "."
	case errors.Is(err, accounts.ErrNotLinked):
		return " No Yandex account is linked now: link one " + linkHow(c.d.Site) + "."
	}
	return ""
}

type resolveIn struct {
	Store    string `json:"store" jsonschema:"the store of the order of unclear outcome, as prepare_order gave it"`
	Outcome  string `json:"outcome" jsonschema:"ordered or not_ordered"`
	Evidence string `json:"evidence,omitempty" jsonschema:"a short note of what shows the outcome, such as a receipt from Yandex Eats or a card transaction; required for not_ordered"`
	// PersonChecked is for a person who looked for themselves and found no such order.
	PersonChecked bool `json:"person_checked_app,omitempty" jsonschema:"true only when the person themselves looked at their bank statement or Yandex Eats' message"`
	// OtherOrders are orders the person tells apart from the unclear one.
	OtherOrders []string `json:"other_order_numbers,omitempty" jsonschema:"the numbers of orders in Yandex Eats that the person has said in words are different ones from the unclear one; only with person_checked_app"`
}

func resolveOrder(ctx context.Context, c *Call, in resolveIn) (any, string, error) {
	ordered := in.Outcome == "ordered"
	if (!ordered && in.Outcome != "not_ordered") || yandex.CheckSlug(in.Store) != nil {
		return nil, "", refuse("Give the store from prepare_order and an outcome of ordered or not_ordered.")
	}
	if in.PersonChecked {
		ctx = order.WithPersonChecked(ctx)
	}
	ctx = order.WithOtherOrder(ctx, in.OtherOrders...)
	res, err := c.d.Orders.Resolve(ctx, c.ID, in.Store, ordered, in.Evidence)
	if err != nil {
		refused := orderRefusal(err, c.d.Site)
		var r refusal
		if errors.As(refused, &r) {
			r.msg += signInGone(ctx, c)
			refused = r
		}
		return nil, "", lostRecord(refused, c.d.Site, "This call recorded nothing, and the order "+lookFirst)
	}
	out, said, err := resultAnswer(c.d.Host, res)
	return out, said + " Nothing was ordered or paid by this call." + signInGone(ctx, c), err
}

type limitIn struct {
	Amount   string `json:"amount" jsonschema:"the limit the person said, as a decimal number in whole units of the currency, such as 8000 or 25.50"`
	Currency string `json:"currency" jsonschema:"the currency code the person said"`
}

type limitOut struct {
	Before *Money `json:"limit_before,omitempty"`
	Limit  Money  `json:"limit"`
}

func setOrderLimit(ctx context.Context, c *Call, in limitIn) (any, string, error) {
	// The limit is what Claude may spend under a sign-in: with none, nothing is changed or promised.
	if err := c.d.Orders.Linked(ctx, c.ID); err != nil {
		return nil, "", err
	}
	cur := strings.ToUpper(strings.TrimSpace(in.Currency))
	amount, ok := website.ParseAmount(in.Amount, cur)
	m := yandex.Money{Amount: amount, Currency: cur}
	if !ok || accounts.ValidateLimit(m) != nil {
		return nil, "", refuse("The limit must be an amount above zero with a currency Yandex Eats uses, such as 8000 %s, "+
			"with no more decimals than the currency has.", yandex.StoreCurrency(c.d.Host))
	}
	shown, err := money(m)
	if err != nil {
		return nil, "", err
	}
	set, err := c.Settings(ctx)
	if err != nil {
		return nil, "", err
	}
	out := limitOut{Limit: shown}
	changed := "There was no per-order limit before; it is now " + shown.String()
	if set.Limit != nil {
		before, err := money(*set.Limit)
		if err != nil {
			return nil, "", err
		}
		out.Before = &before
		changed = "The per-order limit was " + before.String() + " and is now " + shown.String()
	}
	if err := c.d.Accounts.SetLimit(ctx, c.ID, m); err != nil {
		return nil, "", err
	}
	said := changed + ". Claude may place orders up to that amount once the person says yes to them."
	if !set.Ordering {
		turnOn := "they turn it on at " + c.d.Site
		if c.d.Site == "" {
			turnOn = "this server is started with YANDEX_MCP_ORDERING=on"
		}
		said = changed + ", but ordering is turned off for this person, so no order can be placed "
		if held := heldWords(c); held != "" {
			said += "now. " + held
		} else {
			said += "until " + turnOn + "."
		}
	}
	return out, said, nil
}

// heldWords says why ordering is held for the caller, or "". Finding out reads every record, so it is only
// for an answer where ordering is off for the person.
func heldWords(c *Call) string {
	var held *accounts.HeldError
	if c.d.OrderingHeld == nil || !errors.As(c.d.OrderingHeld(c.ID), &held) {
		return ""
	}
	words := "An earlier record on this server could not be read, so an order made here before may have gone through: " +
		"check the Yandex Eats order history before paying or ordering again."
	if !c.d.Ordering {
		return words
	}
	when := "once its file can be checked"
	if !held.Until.IsZero() {
		when = "from " + held.UntilText()
	}
	return words + " Ordering can be turned on " + when + "."
}

// markOrders warns on each basket already ordered, or at a store where an order waits for the bank or may have
// gone through, and takes away its checkout link: paying there could pay twice. While an order at any store is
// being sent or waits for the bank it takes away every link: opening Yandex Eats' checkout could cancel it.
func markOrders(ctx context.Context, c *Call, baskets []basketView) string {
	if len(baskets) == 0 {
		return ""
	}
	var ids []string
	for _, b := range baskets {
		ids = append(ids, b.Slug)
		if b.cartID != "" {
			ids = append(ids, b.cartID)
		}
	}
	warnings, err := c.d.Orders.Unclear(ctx, c.ID, ids...)
	var attempts []accounts.Attempt
	if err == nil {
		attempts, err = c.d.Accounts.Attempts(ctx, c.ID)
	}
	if err != nil {
		c.d.Log.Warn("mcp earlier orders unread", "cause", causeClass(err))
		const unchecked = "Whether this basket was already ordered, or an earlier order at this store is unclear, could not be checked, so " +
			"no checkout link is given: look in the Yandex Eats order history before paying for this basket or ordering it again."
		for i := range baskets {
			baskets[i].Warning, baskets[i].Link = unchecked, ""
		}
		return " " + unchecked
	}
	onItsWay := ""
	if i := slices.IndexFunc(attempts, func(a accounts.Attempt) bool {
		return a.State == accounts.AttemptSending || a.State == accounts.AttemptWaiting
	}); i >= 0 {
		onItsWay = "No checkout link is given for any basket: an order at store " + shortened(attempts[i].Store) +
			" is still being sent or is not yet paid, and opening Yandex Eats' checkout could cancel it."
	}
	said := ""
	for i, b := range baskets {
		var warns []string
		for _, id := range []string{b.cartID, b.Slug} {
			if w := warnings[id]; w != "" {
				warns = append(warns, w)
			}
		}
		if slices.ContainsFunc(attempts, func(a accounts.Attempt) bool { return mayPayTwice(a, b) }) {
			baskets[i].Link = ""
			warns = append(warns, "No checkout link is given for this basket: paying there could pay twice.")
		}
		if onItsWay != "" {
			baskets[i].Link = ""
			warns = append(warns, onItsWay)
		}
		if len(warns) > 0 {
			baskets[i].Warning = strings.Join(warns, " ")
			said += " WARNING for the basket at " + shortened(b.Slug) + ": " + baskets[i].Warning
		}
	}
	return said + markHeld(ctx, c, baskets)
}

// mayPayTwice reports an order of the basket that is not over: paying for the basket at Yandex Eats' checkout
// could then pay for it a second time.
func mayPayTwice(a accounts.Attempt, b basketView) bool {
	switch a.State {
	case accounts.AttemptSending, accounts.AttemptWaiting, accounts.AttemptUnknown:
		return a.Store == b.Slug
	case accounts.AttemptPlaced:
		return a.BasketPending && b.cartID != "" && a.BasketID == b.cartID
	}
	return false
}

// markHeld adds, where ordering is off for the person and held, that an earlier order may have gone through.
func markHeld(ctx context.Context, c *Call, baskets []basketView) string {
	if c.d.Ordering {
		if set, err := c.Settings(ctx); err != nil || set.Ordering {
			return ""
		}
	}
	held := heldWords(c)
	if held == "" {
		return ""
	}
	for i := range baskets {
		baskets[i].Warning = strings.TrimSpace(baskets[i].Warning + " " + held)
	}
	return " " + held
}
