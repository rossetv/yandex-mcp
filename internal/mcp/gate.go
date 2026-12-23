package mcp

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/accounts"
	pages "github.com/rossetv/yandex-mcp/internal/site"
)

const (
	// sendTime is the longest an order may take to be sent after it was priced.
	sendTime = 20 * time.Second
	// callsAtOnce is how many requests or tool calls one person may have in progress; the rate to Yandex Eats is shared by everyone.
	callsAtOnce = 4
	// callsInLine is how many of one person's requests may be here at all, in progress or waiting with their bodies in memory.
	callsInLine = 20
	// requestsAtOnce is how many requests the whole server handles at once, whoever sent them.
	requestsAtOnce = 16
	// seatWait is how long after it arrives a request may still start. It is long enough for a burst of slow calls,
	// such as pictures, and its refusal still goes out within the web server's own time limit for writing.
	seatWait = 25 * time.Second
	// answerWithin is how long a request that has started has to be answered. The longest call prices an order for
	// callTimeout and then sends it; the rest is for one that waits behind another order at the same store.
	answerWithin = callTimeout + sendTime + 30*time.Second
	// maxPeek is how much is read of a request past callsInLine, enough to find its id and too little to fill the memory.
	maxPeek = 4 << 10
	// maxID caps, in bytes, the text of a request id that is repeated in a refusal.
	maxID = 128
	// codeNotStarted is from the range JSON-RPC leaves to servers.
	codeNotStarted = -32000
)

// gate counts each account's calls in progress. An account with none has no entry.
type gate struct {
	mu   sync.Mutex
	held map[string]*seats
}

type seats struct {
	taken chan struct{}
	users int // calls inside or waiting
}

func newGate() *gate { return &gate{held: map[string]*seats{}} }

// join counts one more call of the account, inside or waiting, and says how many that makes. The caller runs
// forget when the call is over.
func (g *gate) join(id string) (s *seats, users int, forget func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s = g.held[id]
	if s == nil {
		s = &seats{taken: make(chan struct{}, callsAtOnce)}
		g.held[id] = s
	}
	s.users++
	return s, s.users, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if s.users--; s.users == 0 {
			delete(g.held, id)
		}
	}
}

// seatedKey marks the context of a request that Limit let in, whose tool call needs no second seat.
type seatedKey struct{}

// enter waits for a seat for the account until ctx ends or the HTTP request that asked for it is gone, so no
// call starts for nobody. The caller runs leave when done.
func (g *gate) enter(ctx context.Context, id string) (leave func(), err error) {
	// Nil, so never ready, where no HTTP request carries the call.
	gone, _ := ctx.Value(requestGoneKey{}).(<-chan struct{})
	if ctx.Value(seatedKey{}) != nil {
		select {
		case <-gone:
			return nil, context.Canceled
		default:
			return func() {}, nil
		}
	}
	s, _, forget := g.join(id)
	select {
	case s.taken <- struct{}{}:
		// A seat can come free just as the request goes, and select then picks either.
		select {
		case <-gone:
			<-s.taken
		default:
			return func() { <-s.taken; forget() }, nil
		}
	case <-gone:
	case <-ctx.Done():
		forget()
		return nil, ctx.Err()
	}
	forget()
	return nil, context.Canceled
}

// Limit shares the server out between the people who use it, over the site and /mcp together. It acts only
// before a request's work starts: one that has its seat keeps it to the end.
type Limit struct {
	d       *Deps
	persons *gate
	all     chan struct{}
}

// NewLimit makes the one limit that every part of the server goes through.
func NewLimit(d *Deps) *Limit {
	return &Limit{d: d, persons: newGate(), all: make(chan struct{}, requestsAtOnce)}
}

// Handler lets a request through to next, a part of the site, once there is a seat for the person who sent it
// and then a place on the server, so nobody waits for a place with more requests than they have seats.
func (l *Limit) Handler(part access.Part, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		email, err := l.d.Check.Email(r.Header, part)
		if err != nil {
			next.ServeHTTP(w, r) // which refuses it, in its own way, before any work
			return
		}
		id := l.d.IDs.AccountID(email)
		s, users, forget := l.persons.join(id)
		defer forget()
		most := maxBody
		if users > callsInLine {
			most = maxPeek
		}
		r = r.WithContext(context.WithValue(r.Context(), seatedKey{}, true))
		body, err := readAhead(r, most)
		// Every refusal is written, even to a client that seems gone: an empty answer would go out as a 200.
		refuse := func(status int, said string) {
			if r.Context().Err() == nil || status == http.StatusRequestTimeout {
				l.d.Log.Warn("request refused before it started", "account", accounts.ShortID(id), "status", status)
			}
			w.Header().Set("Cache-Control", "no-store")
			if part == access.MCP {
				rpcError(w, status, requestID(body), codeNotStarted, said+" This call was not started: it ordered and changed nothing.")
				return
			}
			if r.Method == http.MethodPost {
				pages.NotStarted(w, status, said)
				return
			}
			http.Error(w, said, status)
		}
		busy := func() {
			w.Header().Set("Retry-After", "5")
			refuse(http.StatusServiceUnavailable, "Too many requests at once. Try again in a moment.")
		}
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, os.ErrDeadlineExceeded) {
				status = http.StatusRequestTimeout
			}
			refuse(status, "The request did not arrive whole. Try again.")
			return
		}
		if users > callsInLine {
			busy()
			return
		}

		wait, cancel := context.WithDeadline(r.Context(), start.Add(seatWait))
		defer cancel()
		if !take(wait, s.taken) {
			busy()
			return
		}
		defer func() { <-s.taken }()
		if !take(wait, l.all) {
			busy()
			return
		}
		defer func() { <-l.all }()
		// The server's own limit counts from the request's arrival, and an order's answer must not be lost to it.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(answerWithin))
		next.ServeHTTP(w, r)
	})
}

// take waits for a place in c until ctx ends.
func take(ctx context.Context, c chan struct{}) bool {
	select {
	case c <- struct{}{}:
		// A place can come free just as ctx ends, and select then picks either.
		if ctx.Err() == nil {
			return true
		}
		<-c
	case <-ctx.Done():
	}
	return false
}

// readAhead takes in the body, up to most bytes and one more, and fails when it does not arrive. What it gives
// is good until r.Body is read. The server notices that a client has gone only once the body is read, and a
// slow body then holds no seat.
func readAhead(r *http.Request, most int) ([]byte, error) {
	if n := r.ContentLength; n >= 0 && n < int64(most) {
		most = int(n)
	}
	ahead := bufio.NewReaderSize(r.Body, most+1)
	body, err := ahead.Peek(most + 1)
	r.Body = struct {
		io.Reader
		io.Closer
	}{ahead, r.Body}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return body, err
}

// requestID gives the id to answer a body with, or nil when it is no single request or its id is too long to repeat.
func requestID(body []byte) any {
	msg, err := jsonrpc.DecodeMessage(body)
	req, ok := msg.(*jsonrpc.Request)
	if err != nil || !ok {
		return nil
	}
	id := req.ID.Raw()
	if text, ok := id.(string); ok && len(text) > maxID {
		return nil
	}
	return id
}
