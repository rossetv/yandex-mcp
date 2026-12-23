package mcp

import (
	"context"
	"fmt"
	"slices"

	"github.com/rossetv/yandex-mcp/internal/yandex"
)

const maxOptionItems = 5 // items in one item_options call

type itemOptionsIn struct {
	Store   string   `json:"store" jsonschema:"the store field from find_stores"`
	ItemIDs []string `json:"item_ids" jsonschema:"1 to 5 item ids from a search of this store"`
}

// optionOut and groupOut name their ids as update_basket takes them back: group and option.
type optionOut struct {
	ID        string    `json:"option"`
	Adds      Money     `json:"price_added"` // what each one taken adds to the item's price
	MaxEach   int       `json:"max_times"`
	Untrusted Untrusted `json:"untrusted"`
}

type groupOut struct {
	ID        string      `json:"group"`
	Required  bool        `json:"required"`
	Min       int         `json:"min"`
	Max       int         `json:"max"` // 0 means no limit
	Options   []optionOut `json:"options"`
	Untrusted Untrusted   `json:"untrusted"`
}

type choosableOut struct {
	ID        string     `json:"item_id"`
	Price     Money      `json:"price"` // before what the choices add
	InStock   bool       `json:"in_stock"`
	Groups    []groupOut `json:"option_groups"`
	Untrusted itemText   `json:"untrusted"`
}

type itemOptionsOut struct {
	Items    []choosableOut `json:"items"`
	NotFound []string       `json:"not_found,omitempty"`
}

func registerOptions(r *registry) {
	readTool(r, "item_options", "Get the choices of 1 to 5 items of one store, such as a combo's drink and sauce: each group with whether it is required, "+
		"how few (min) and how many (max, 0 = no limit) may be taken, counting repeats, and each option's price_added and max_times. "+
		"Two groups may have the same name: tell them apart by their group id. Yandex Eats marks no standard choice, so ask the person, "+
		"all of a dish's choices in one message, with the price of each paid one, naming the extras and leave-outs. "+
		"Send the picks to update_basket as options: [{group, option, count}].",
		itemOptions)
}

func groupViews(groups []yandex.OptionGroup) ([]groupOut, error) {
	out := []groupOut{}
	for _, g := range groups {
		view := groupOut{ID: g.ID, Required: g.Required, Min: g.Min, Max: g.Max, Options: []optionOut{}, Untrusted: Untrusted{Name: shortened(g.Name)}}
		for _, o := range g.Options {
			adds, err := money(o.Price)
			if err != nil {
				return nil, err
			}
			view.Options = append(view.Options, optionOut{ID: o.ID, Adds: adds, MaxEach: o.MaxEach, Untrusted: Untrusted{Name: shortened(o.Name)}})
		}
		out = append(out, view)
	}
	return out, nil
}

func itemOptions(ctx context.Context, c *Call, in itemOptionsIn) (any, string, error) {
	if len(in.ItemIDs) == 0 || len(in.ItemIDs) > maxOptionItems {
		return nil, "", refuse("Give between 1 and %d item ids.", maxOptionItems)
	}
	_, at, err := deliveryPoint(ctx, c)
	if err != nil {
		return nil, "", err
	}
	var items []yandex.Item
	var kind yandex.Kind
	err = c.Session(ctx, func(ctx context.Context, tok string) error {
		client := c.d.Accounts.Client()
		if items, err = client.ItemsByID(ctx, tok, in.Store, in.ItemIDs, at); err != nil {
			return noSuchStore(err)
		}
		kind, err = client.StoreKind(ctx, tok, in.Store, at)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	out := itemOptionsOut{Items: []choosableOut{}}
	choices := 0
	for _, it := range items {
		price, err := money(it.Price)
		if err != nil {
			return nil, "", err
		}
		groups, err := groupViews(it.Groups)
		if err != nil {
			return nil, "", err
		}
		choices += len(groups)
		out.Items = append(out.Items, choosableOut{ID: it.ID, Price: price, InStock: it.InStock == nil || *it.InStock > 0, Groups: groups,
			Untrusted: itemText{Name: shortened(it.Name), Size: shortened(it.Size)}})
	}
	for _, id := range in.ItemIDs {
		if !slices.ContainsFunc(items, func(it yandex.Item) bool { return it.ID == id }) {
			out.NotFound = append(out.NotFound, shortened(id))
		}
	}
	said := fmt.Sprintf("%d items, with %d groups of choices.", len(out.Items), choices)
	if choices > 0 {
		said += " Ask about all of an item's choices in one message, with the price of each paid one; none is marked as standard, so do not guess."
	}
	if len(out.NotFound) > 0 {
		if kind == yandex.KindRestaurant {
			said += " The ids in not_found are not on the menu today."
		} else {
			said += " The ids in not_found are unknown here: search the store for them first, then ask again."
		}
	}
	return out, said, nil
}
