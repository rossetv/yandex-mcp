package mcp

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

const maxStores = 20 // stores one answer lists

type findStoresIn struct {
	Query string `json:"query,omitempty" jsonschema:"what to look for: a store's name, a kind of store such as pharmacy, or goods; may be empty to list stores near the address"`
	Kind  string `json:"kind,omitempty" jsonschema:"shop or restaurant, to list only those; empty for both"`
}

type storeOut struct {
	Slug      string      `json:"store"` // what other tools take as store
	Kind      yandex.Kind `json:"kind"`
	Link      string      `json:"open_in_yandex"`
	Open      *bool       `json:"open_now,omitempty"`
	OpensAt   string      `json:"opens_at,omitempty"`
	ClosesAt  string      `json:"closes_at,omitempty"`
	Untrusted storeText   `json:"untrusted"`
}

// storeText is what Yandex Eats writes of a store in words of its own.
type storeText struct {
	Name         string `json:"name"`
	DeliveryTime string `json:"delivery_time,omitempty"`
	Rating       string `json:"rating,omitempty"`
}

type findStoresOut struct {
	DeliveredTo Untrusted  `json:"delivered_to"` // the name of the address the results are for
	Stores      []storeOut `json:"stores"`
}

func registerStores(r *registry) {
	readTool(r, "find_stores", "Find Yandex Eats stores, shops and restaurants, that deliver to the person's chosen address, by kind or name. "+
		"The query may be empty. Gives each store's id (the store field), whether it is shop or restaurant, whether it is open or when it opens, "+
		"delivery time, rating where given (a search by words gives more of these) and a link that opens it in Yandex Eats.",
		findStores)
}

// address is where deliveries go: the chosen saved address, or else the only saved one.
func address(ctx context.Context, c *Call) (yandex.Address, error) {
	return shop.DeliveryAddress(ctx, c.d.Accounts, c.ID)
}

func findStores(ctx context.Context, c *Call, in findStoresIn) (any, string, error) {
	kind := yandex.Kind(in.Kind)
	if kind != "" && kind != yandex.KindShop && kind != yandex.KindRestaurant {
		return nil, "", refuse("kind is shop, restaurant or empty.")
	}
	addr, err := address(ctx, c)
	if err != nil {
		return nil, "", err
	}
	var found []yandex.Store
	err = c.Session(ctx, func(ctx context.Context, tok string) error {
		found = nil
		client := c.d.Accounts.Client()
		at := yandex.Point{Lat: addr.Lat, Lon: addr.Lon}
		words := shortened(strings.TrimSpace(in.Query))
		if words == "" {
			found, err = client.NearbyStores(ctx, tok, at, kind)
			return err
		}
		matches, err := client.SearchAll(ctx, tok, words, at, kind)
		for _, m := range matches {
			found = append(found, m.Store)
		}
		return err
	})
	if err != nil {
		return nil, "", err
	}
	out := findStoresOut{DeliveredTo: Untrusted{Name: shortened(addr.Title)}, Stores: []storeOut{}}
	for _, s := range found[:min(len(found), maxStores)] {
		out.Stores = append(out.Stores, storeOut{Slug: s.Slug, Kind: s.Kind, Link: storeLink(c.d.Host, s), Open: s.Open,
			OpensAt: storeTime(s.OpensAt), ClosesAt: storeTime(s.ClosesAt),
			Untrusted: storeText{Name: shortened(s.Name), DeliveryTime: shortened(s.DeliveryText), Rating: shortened(s.Rating)}})
	}
	if len(out.Stores) == 0 {
		return out, "No store that delivers to the address in delivered_to matched.", nil
	}
	open := make([]*bool, len(out.Stores))
	for i, s := range out.Stores {
		open[i] = s.Open
	}
	said := fmt.Sprintf("%d stores deliver to the address in delivered_to; these results are for that address. %s", len(out.Stores), openCounts(open))
	if more := len(found) - len(out.Stores); more > 0 {
		said += fmt.Sprintf(" %d more are left out: ask by kind or name to see others.", more)
	}
	return out, said, nil
}

// openCounts keeps a closed store from being read as one that delivers now.
func openCounts(open []*bool) string {
	var yes, no, unsaid int
	for _, o := range open {
		switch {
		case o == nil:
			unsaid++
		case *o:
			yes++
		default:
			no++
		}
	}
	said := fmt.Sprintf("Open now: %d; closed now: %d", yes, no)
	if unsaid > 0 {
		said += fmt.Sprintf("; not said: %d", unsaid)
	}
	return said + "."
}

// storeTime is a store's opening or closing time as Yandex Eats gives it, or "" when it is not a time.
func storeTime(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return ""
	}
	return t.Format(time.RFC3339)
}
