package accounts

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/rossetv/yandex-mcp/internal/wolt"
)

// AttemptState is how far an order attempt got.
type AttemptState string

const (
	AttemptSending AttemptState = "sending"
	AttemptPlaced  AttemptState = "placed"
	AttemptFailed  AttemptState = "failed"
	AttemptUnknown AttemptState = "unknown"
)

// Attempt is one try at placing an order. It lives in the account record so a
// restart cannot forget a purchase that may have gone through.
type Attempt struct {
	Key   string `json:"key"` // AttemptKey of the order code
	Store string `json:"store"`
	// StoreName is the store's name as the person saw it, for telling them which order is unsettled.
	StoreName string     `json:"store_name,omitempty"`
	Total     wolt.Money `json:"total"`
	BasketID  string     `json:"basket_id,omitempty"` // the Yandex Eats basket the order was made from
	// BasketPending is set on a placed attempt while its basket is not known to be gone.
	BasketPending bool         `json:"basket_pending,omitempty"`
	State         AttemptState `json:"state"`
	StartedAt     time.Time    `json:"started_at"`
	FinishedAt    time.Time    `json:"finished_at,omitzero"`
	OrderID       string       `json:"order_id,omitempty"`
	Outcome       string       `json:"outcome,omitempty"`
	// Login is LoginKey of the Yandex login that the order was made with: what Yandex Eats answers under another
	// one says nothing of this attempt. Empty when it was not known.
	Login string `json:"login,omitempty"`
	// Evidence is what an unclear outcome was settled on, in the caller's words.
	Evidence string `json:"evidence,omitempty"`
}

var (
	// ErrStoreUnsettled means an earlier order at the store may have gone through and is not settled.
	ErrStoreUnsettled = errors.New("accounts: an earlier order at this store is not settled")
	// ErrBasketOrdered means the basket was already ordered and is not known to be gone since.
	ErrBasketOrdered = errors.New("accounts: this basket was already ordered")
	// ErrCodeUsed means an attempt was already made with this code.
	ErrCodeUsed = errors.New("accounts: this order code was already used")
)

// BeginAttempt records a as a new Sending attempt, and is the only way one is added. Call it in
// the same Update that is to keep it, so the check and the write cannot be split. It refuses when
// the store has a Sending or Unknown attempt, when a placed attempt was made from the same basket
// and that basket is not known to be gone (a basket with the id of one known gone is a new one),
// or when the code was used.
func BeginAttempt(rec *Record, a Attempt) error {
	for _, b := range rec.Attempts {
		switch {
		case b.Key == a.Key:
			return ErrCodeUsed
		case b.Store == a.Store && (b.State == AttemptSending || b.State == AttemptUnknown):
			return ErrStoreUnsettled
		case b.orderedFrom(a.BasketID):
			return ErrBasketOrdered
		}
	}
	a.State = AttemptSending
	rec.Attempts = append(rec.Attempts, a)
	return nil
}

// orderedFrom reports whether a is a placed attempt made from the basket with this id, which is
// not known to be gone.
func (a Attempt) orderedFrom(basketID string) bool {
	return basketID != "" && a.State == AttemptPlaced && a.BasketPending && a.BasketID == basketID
}

// BasketOrdered reports whether an order was placed from the basket with this id and the basket is
// not known to be gone, so ordering from it again could charge twice.
func BasketOrdered(rec *Record, basketID string) bool {
	for _, a := range rec.Attempts {
		if a.orderedFrom(basketID) {
			return true
		}
	}
	return false
}

// AttemptKey is the hex SHA-256 of an order code; the code itself is never stored.
func AttemptKey(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

// LoginKey is the hex SHA-256 of Yandex Eats' id of a login, or "" for none; the id itself is never stored.
func LoginKey(userID string) string {
	if userID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(userID))
	return hex.EncodeToString(sum[:])
}

// DeviceID is the device id that orders of the login with this key are sent with: the pasted one when
// there is one, else one made on first use. A new one for each order would look to Yandex Eats' fraud check
// like one card used from many devices.
func DeviceID(rec *Record, login string) string {
	if rec.Pasted != nil {
		return rec.Pasted.ID
	}
	if rec.Devices[login] == "" {
		if rec.Devices == nil {
			rec.Devices = map[string]string{}
		}
		rec.Devices[login] = wolt.NewDeviceID()
	}
	return rec.Devices[login]
}

// FindAttempt returns the attempt with this key, or nil. The pointer aims into rec.
func FindAttempt(rec *Record, key string) *Attempt {
	for i := range rec.Attempts {
		if rec.Attempts[i].Key == key {
			return &rec.Attempts[i]
		}
	}
	return nil
}

// MarkStaleSending turns every Sending attempt into Unknown, since whoever was
// sending it is gone. It reports whether anything changed.
func MarkStaleSending(rec *Record, now time.Time) bool {
	changed := false
	for i := range rec.Attempts {
		a := &rec.Attempts[i]
		if a.State == AttemptSending {
			a.State = AttemptUnknown
			a.FinishedAt = now
			changed = true
		}
	}
	return changed
}

// PruneAttempts drops Placed and Failed attempts finished more than keepFor ago. Sending and
// Unknown ones stay until they are settled, as does a placed one whose basket may still be there:
// BeginAttempt allows one unsettled attempt per store, so they stay few.
func PruneAttempts(rec *Record, now time.Time, keepFor time.Duration) {
	kept := rec.Attempts[:0]
	for _, a := range rec.Attempts {
		resolved := (a.State == AttemptPlaced && !a.BasketPending) || a.State == AttemptFailed
		if resolved && now.Sub(a.FinishedAt) > keepFor {
			continue
		}
		kept = append(kept, a)
	}
	rec.Attempts = kept
}
