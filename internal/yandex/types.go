package yandex

import (
	"cmp"
	"encoding/json"
	"slices"
)

// Money is an amount in minor units (cents) with its ISO currency code.
type Money struct {
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
}

// Point is a place on the map.
type Point struct{ Lat, Lon float64 }

// Address is a saved delivery address.
type Address struct {
	ID    string  `json:"id"`
	Title string  `json:"title"`
	Lat   float64 `json:"lat"`
	Lon   float64 `json:"lon"`
	// Full is the whole address object as Yandex gave it, with its keys sorted: checkout sends it back,
	// and two can be compared byte for byte.
	Full json.RawMessage `json:"-"`
	// LoginKey is the login the address was listed for.
	LoginKey string `json:"-"`
}

// Kind says what sort of store a store is.
type Kind string

const (
	KindShop       Kind = "shop"
	KindRestaurant Kind = "restaurant"
)

// Store is a shop or restaurant that delivers, named by its slug.
type Store struct {
	Slug         string `json:"slug"`
	Name         string `json:"name"`
	Kind         Kind   `json:"kind"`
	Brand        string `json:"brand,omitempty"`
	Open         *bool  `json:"open,omitempty"` // nil when Yandex does not say
	OpensAt      string `json:"opens_at,omitempty"`
	ClosesAt     string `json:"closes_at,omitempty"`
	DeliveryText string `json:"delivery,omitempty"`
	Rating       string `json:"rating,omitempty"`
	Link         string `json:"link,omitempty"`
}

// Weight describes goods sold by weight: a quantity of them is a number of steps.
type Weight struct {
	StepGrams int   `json:"step_grams"`
	PerKg     Money `json:"price_per_kg"`
}

// Item is a shop's product or a restaurant's dish.
type Item struct {
	// ID is the public UUID of a shop's product and the numeric id of a restaurant's dish.
	ID       string `json:"id"`
	Name     string `json:"name"`
	Price    Money  `json:"price"`
	OldPrice *Money `json:"old_price,omitempty"`
	Size     string `json:"size,omitempty"`
	InStock  *int   `json:"in_stock,omitempty"` // nil when Yandex does not count it
	Adult    bool   `json:"adult,omitempty"`
	// Choices are the choices that hold the words searched for, where the name and description do not.
	Choices  []string      `json:"matching_choices,omitempty"`
	Weight   *Weight       `json:"weight,omitempty"`
	ImageURL string        `json:"image_url,omitempty"`
	Groups   []OptionGroup `json:"option_groups,omitempty"`
}

// OptionGroup is one set of choices of an item. Min and Max count how many are taken, repeats included.
type OptionGroup struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Required bool     `json:"required"`
	Min      int      `json:"min"`
	Max      int      `json:"max"` // 0 means no limit
	Options  []Option `json:"options"`
}

// Option is one choice; Price is what it adds to the item's price.
type Option struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Price   Money  `json:"price"`
	MaxEach int    `json:"max_each"` // the most of this one option a person may take
}

// Pick is one chosen option of one group.
type Pick struct {
	GroupID  string `json:"group"`
	OptionID string `json:"option"`
	Count    int    `json:"count"`
}

// Picks are all the choices of one line.
type Picks []Pick

// Canonical gives the picks sorted by group and option, each option once with its counts added up and
// those that add up to nothing left out. p is not changed.
func (p Picks) Canonical() Picks {
	sorted := slices.Clone(p)
	slices.SortFunc(sorted, func(a, b Pick) int {
		return cmp.Or(cmp.Compare(a.GroupID, b.GroupID), cmp.Compare(a.OptionID, b.OptionID))
	})
	var out Picks
	for _, x := range sorted {
		if n := len(out); n > 0 && out[n-1].GroupID == x.GroupID && out[n-1].OptionID == x.OptionID {
			out[n-1].Count += x.Count
			continue
		}
		out = append(out, x)
	}
	return slices.DeleteFunc(out, func(x Pick) bool { return x.Count <= 0 })
}

// Equal reports whether two sets of picks choose the same things.
func (p Picks) Equal(q Picks) bool { return slices.Equal(p.Canonical(), q.Canonical()) }

// CartLine is one line of a cart.
type CartLine struct {
	ID        string   `json:"id"` // Yandex's line id, which stays when the picks change
	ItemID    string   `json:"item_id"`
	Name      string   `json:"name"`
	Quantity  int      `json:"quantity"`
	UnitPrice Money    `json:"unit_price"`
	Total     Money    `json:"total"`
	Picks     Picks    `json:"options,omitempty"`
	PickNames []string `json:"option_names,omitempty"`
	Available bool     `json:"available"`
	Weight    *Weight  `json:"weight,omitempty"`
	Adult     bool     `json:"adult,omitempty"`
	// NeedsDocs says the courier checks a document before handing the goods over.
	NeedsDocs bool `json:"needs_documents,omitempty"`
}

// ChargeKind says what a charge is for, so that nothing has to tell it by its title.
type ChargeKind string

const (
	ChargeService  ChargeKind = "service"
	ChargeDelivery ChargeKind = "delivery"
	ChargeOther    ChargeKind = "other"
)

// Charge is an amount Yandex adds to a cart by itself, such as a bag.
type Charge struct {
	Title  string     `json:"title"`
	Amount Money      `json:"amount"`
	Kind   ChargeKind `json:"kind"`
}

// Cart is the basket at one store with Yandex's bill for it.
type Cart struct {
	ID         string     `json:"id"`
	Revision   string     `json:"revision,omitempty"`
	Slug       string     `json:"store"`
	Kind       Kind       `json:"kind"`
	Brand      string     `json:"brand,omitempty"`
	StoreName  string     `json:"store_name"`
	Currency   string     `json:"currency"`
	Lines      []CartLine `json:"lines"`
	Charges    []Charge   `json:"charges,omitempty"`
	Subtotal   Money      `json:"subtotal"` // the goods, at the prices they are offered at
	Delivery   Money      `json:"delivery"`
	Discount   Money      `json:"discount"` // taken off the goods and charges
	Total      Money      `json:"total"`    // Yandex's own
	MinOrder   Money      `json:"min_order"`
	Violations []string   `json:"violations,omitempty"`
	// Combos says the basket holds a combo, which is no line here and whose price is among the charges.
	Combos bool `json:"combos,omitempty"`
	// UnderMinimum says Yandex counts the goods short of the store's minimum order.
	UnderMinimum bool `json:"under_minimum,omitempty"`
	// PricesUpdated is Yandex's own word that prices in this basket have been updated.
	PricesUpdated bool `json:"prices_updated,omitempty"`
}

// Speed is how fast a delivery is.
type Speed string

const (
	SpeedStandard Speed = "standard"
	SpeedPriority Speed = "priority"
)

// Agreement is something checkout asks the person to acknowledge.
type Agreement struct {
	ID       string `json:"id"`
	Text     string `json:"text"`
	Required bool   `json:"required"`
	// Whole is the text uncut, so that a change past what Text holds is still seen.
	Whole string `json:"-"`
}

// Offer is one checkout offer: a way to pay together with a delivery speed.
type Offer struct {
	RequestID string `json:"-"`
	Speed     Speed  `json:"speed"`
	CardID    string `json:"card_id"`
	CardLabel string `json:"card"`
	Total     Money  `json:"total"`
	// Hold is what the bank is asked to hold, which can be more than Total.
	Hold               Money `json:"hold"`
	ServiceFee         Money `json:"service_fee"`
	Delivery           Money `json:"delivery"`
	EtaMin             int   `json:"eta_min"` // minutes
	EtaMax             int   `json:"eta_max"`
	LeaveAtDoorVisible bool  `json:"-"`
	// Promo says a promo code is applied to the offer's price.
	Promo      bool        `json:"-"`
	Agreements []Agreement `json:"agreements,omitempty"`
	// Phone is the number the checkout answer names, which the order must carry.
	Phone string `json:"-"`
}

// PaymentState is where the payment of an order stands.
type PaymentState string

const (
	PaymentWaiting   PaymentState = "waiting"
	PaymentBank      PaymentState = "bank" // the bank wants the person's approval
	PaymentDone      PaymentState = "done"
	PaymentRefused   PaymentState = "refused"
	PaymentCancelled PaymentState = "cancelled"
)

// Payment is one reading of an order's payment.
type Payment struct {
	State     PaymentState `json:"state"`
	VerifyURL string       `json:"verify_url,omitempty"` // the bank's page
	Words     string       `json:"words,omitempty"`      // Yandex's own words
	// MaybeCharged is set on a cancelled order whose payment was over: Yandex says the same of one that was
	// paid and one that never was.
	MaybeCharged bool `json:"maybe_charged,omitempty"`
}

// Order is one order of the history list.
type Order struct {
	Number    string   `json:"order_number"`
	StoreName string   `json:"store_name"`
	Date      string   `json:"date"` // as Yandex words it
	Status    string   `json:"status"`
	Total     *Money   `json:"total,omitempty"` // nil when Yandex's list gives no readable amount
	Items     []string `json:"items"`           // titles only
	ItemCount int      `json:"item_count"`
	// Followed says Yandex shows the order's progress, which it still does for a while of one just cancelled.
	Followed bool `json:"followed"`
}

// Tracking is the live state of an order on its way.
type Tracking struct {
	Number    string `json:"order_number"`
	StoreName string `json:"store_name"`
	StoreSlug string `json:"store"`
	Status    string `json:"status"`  // Yandex's status code
	Arrival   string `json:"arrival"` // Yandex's words
	Words     string `json:"words,omitempty"`
}
