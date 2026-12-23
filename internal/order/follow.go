package order

import (
	"strings"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// Follow starts following one attempt that is waiting for its payment, or whose outcome is unknown.
func (p *Placer) Follow(account, key string) {
	if p.follow != nil {
		p.follow(account, key)
	}
}

// Reading is what one look at an order's payment says of the person's money.
type Reading int

const (
	// ReadingNeither says nothing either way, as a failed read does: no order is given up or
	// called paid on it.
	ReadingNeither Reading = iota
	ReadingUnpaid
	ReadingPaid
)

// ReadingOf reads what Client.PaymentStatus gave. A cancelled order is neither: it is told by its state.
func ReadingOf(pay yandex.Payment, err error) Reading {
	if err != nil {
		return ReadingNeither
	}
	switch pay.State {
	case yandex.PaymentDone:
		return ReadingPaid
	case yandex.PaymentWaiting, yandex.PaymentBank, yandex.PaymentRefused:
		return ReadingUnpaid
	}
	return ReadingNeither
}

// SetVerifyURL keeps the bank's page for the answers given while the attempt waits. It is held in
// memory only; "" leaves the one kept.
func (p *Placer) SetVerifyURL(account, key, url string) {
	if url == "" {
		return
	}
	p.links.mu.Lock()
	defer p.links.mu.Unlock()
	if p.links.urls == nil {
		p.links.urls = map[string]string{}
	}
	p.links.urls[account+" "+key] = strings.Clone(url)
}

func (p *Placer) verifyURL(account, key string) string {
	p.links.mu.Lock()
	defer p.links.mu.Unlock()
	return p.links.urls[account+" "+key]
}

func (p *Placer) forgetURL(account, key string) {
	p.links.mu.Lock()
	defer p.links.mu.Unlock()
	delete(p.links.urls, account+" "+key)
}

// Settle ends an open attempt as placed or failed, by compare-and-set from the state and order number
// that a has. applied is false when the record moved on meanwhile, and the attempt given is then the
// record's. A placed one's basket is to be emptied (EmptyOrdered). The store's unused codes are dropped.
func (p *Placer) Settle(account string, a accounts.Attempt, to accounts.AttemptState, outcome, evidence string) (accounts.Attempt, bool, error) {
	now := p.now()
	applied, err := p.Attempts.ChangeAttempt(account, a.Key, a.State, a.OrderNr, func(x *accounts.Attempt) {
		x.State, x.FinishedAt, x.Outcome, x.Evidence = to, now, outcome, evidence
		x.BasketPending = to == accounts.AttemptPlaced && x.BasketID != ""
	})
	if err != nil {
		logUnrecorded(account, "the end of an attempt", err)
		return accounts.Attempt{}, false, err
	}
	kept, err := p.attempt(account, a.Key)
	if applied {
		p.forgetURL(account, a.Key)
		if p.Preparer != nil {
			p.Preparer.Quotes.DropStore(account, a.Store)
		}
	}
	return kept, applied, err
}
