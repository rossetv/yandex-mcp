package devwolt

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"
)

// PurchaseMode is how the Server answers an order request.
type PurchaseMode int

const (
	PurchaseOK               PurchaseMode = iota // confirm the order
	PurchaseCardConfirmation                     // ask for a card confirmation instead of ordering
	PurchaseRefused                              // refuse with a 422
	PurchaseTimeout                              // never answer
	PurchaseCut                                  // drop the connection without an answer
	PurchaseUnpaid                               // make the order, fail its payment and refuse
)

// maxKept is how many orders and received order requests the Server keeps, the newest.
const maxKept = 200

// desk is what the Server keeps about order requests.
type desk struct {
	mu       sync.Mutex
	mode     PurchaseMode
	consent  string
	received [][]byte
}

// SetPurchaseMode chooses how the next order requests are answered.
func (s *Server) SetPurchaseMode(m PurchaseMode) {
	s.desk.mu.Lock()
	defer s.desk.mu.Unlock()
	s.desk.mode = m
}

// RequireConsent makes the check before an order ask for a consent with these words ("" for none).
func (s *Server) RequireConsent(words string) {
	s.desk.mu.Lock()
	defer s.desk.mu.Unlock()
	s.desk.consent = words
}

// Purchases returns the bodies of the order requests received, in order.
func (s *Server) Purchases() [][]byte {
	s.desk.mu.Lock()
	defer s.desk.mu.Unlock()
	return append([][]byte(nil), s.desk.received...)
}

func (s *Server) postCheckoutConfig(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 1<<20))
	s.desk.mu.Lock()
	words := s.desk.consent
	s.desk.mu.Unlock()
	req := []any{}
	if words != "" {
		req = append(req, map[string]any{"title": words})
	}
	writeJSON(w, 200, map[string]any{"required_consents": req})
}

func (s *Server) purchase(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	s.desk.mu.Lock()
	s.desk.received = append(s.desk.received, body)
	if len(s.desk.received) > maxKept {
		s.desk.received = append(s.desk.received[:0], s.desk.received[len(s.desk.received)-maxKept:]...)
	}
	mode := s.desk.mode
	s.desk.mu.Unlock()
	switch mode {
	case PurchaseTimeout:
		<-r.Context().Done()
	case PurchaseCut:
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.Close()
		}
	case PurchaseRefused:
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "This order cannot be placed"})
	case PurchaseCardConfirmation:
		writeJSON(w, 200, map[string]any{"results": nil, "message": "Confirm the payment with your card issuer"})
	case PurchaseUnpaid:
		s.confirm(httptest.NewRecorder(), body)
		s.set(func() {
			if n := len(s.orders); n > 0 {
				s.orders[n-1].status = StatusUnpaid
			}
		})
		writeJSON(w, http.StatusBadRequest, map[string]any{"msg": "failed to process card"})
	default:
		s.confirm(w, body)
	}
}

// confirm records the order in the person's history and answers as Wolt does when it takes one.
func (s *Server) confirm(w http.ResponseWriter, body []byte) {
	var in struct {
		VenueID     string `json:"venue_id"`
		Currency    string `json:"currency"`
		EndAmount   int64  `json:"end_amount"`
		PreEstimate string `json:"client_pre_estimate"`
		Items       []struct {
			ID       string          `json:"id"`
			Count    int             `json:"count"`
			Amount   int64           `json:"end_amount"`
			Weighted json.RawMessage `json:"weighted_item_info"`
		} `json:"items"`
	}
	if json.Unmarshal(body, &in) != nil || storeByID(in.VenueID) == nil {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	st := storeByID(in.VenueID)
	var lines []line
	for _, it := range in.Items {
		for _, si := range st.items {
			if si.id == it.ID {
				var sent weight
				if si.perKg > 0 && (it.Count != 1 || json.Unmarshal(it.Weighted, &sent) != nil || !sent.of(&si)) {
					fail(w, http.StatusBadRequest, "bad_weight")
					return
				}
				amount := it.Amount
				lines = append(lines, line{ID: it.ID, Name: si.name, Count: it.Count, Price: &amount, Weighted: it.Weighted})
			}
		}
	}
	id := s.addOrder(st, lines, StatusReceived, time.Now())
	writeJSON(w, 200, map[string]any{"results": map[string]any{
		"id": map[string]any{"$oid": id}, "status": "received", "amount": in.EndAmount, "currency": in.Currency,
		"client_pre_estimate": in.PreEstimate, "venue": in.VenueID,
	}})
}
