package shop

import (
	"crypto/sha256"
	"fmt"
	"sync"

	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// maxPrices bounds the lines whose first price is remembered, across everybody's baskets.
const maxPrices = 4096

type priceKey struct {
	client      *yandex.Client
	login       [sha256.Size]byte // of the cookie, which is not to be kept here
	store, line string
}

type firstPrice struct {
	goods string // the item and its choices
	price yandex.Money
}

// priceMemory holds what one of a line cost when this server first saw it: Yandex reprices a line with
// the menu, so nothing it sends tells of the change.
type priceMemory struct {
	mu    sync.Mutex
	seen  map[priceKey]firstPrice
	order []priceKey // oldest first
}

var prices = &priceMemory{}

// first gives the price the line had when first seen, which is now for a line not seen with these goods.
func (m *priceMemory) first(k priceKey, goods string, now yandex.Money) yandex.Money {
	m.mu.Lock()
	defer m.mu.Unlock()
	old, held := m.seen[k]
	if held && old.goods == goods {
		return old.price
	}
	if !held {
		if len(m.order) == maxPrices {
			delete(m.seen, m.order[0])
			m.order = m.order[1:]
		}
		m.order = append(m.order, k)
	}
	if m.seen == nil {
		m.seen = map[priceKey]firstPrice{}
	}
	m.seen[k] = firstPrice{goods, now}
	return now
}

// linePrice is what one of a line costs, by the kilo for goods sold by weight.
func linePrice(l yandex.CartLine) yandex.Money {
	if l.Weight != nil {
		return l.Weight.PerKg
	}
	return l.UnitPrice
}

func firstSeen(c *yandex.Client, token string, cart yandex.Cart, l yandex.CartLine) yandex.Money {
	k := priceKey{c, sha256.Sum256([]byte(token)), cart.Slug, l.ID}
	return prices.first(k, fmt.Sprint(l.ItemID, l.Picks.Canonical()), linePrice(l))
}
