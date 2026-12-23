//go:build unported

package mcp

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// quietCancel is the first protocol version whose cancelled calls get no answer.
const quietCancel = "2026-07-28"

// serve runs s over t until the other side closes, or until ctx ends and every call read before that has been
// answered. The SDK's Server.Run would end the session at once, and write no answer after that.
func serve(ctx context.Context, s *sdk.Server, t sdk.Transport) error {
	c := &drainConn{stop: ctx, t: t, open: map[jsonrpc.ID]openCall{}, drained: make(chan struct{})}
	ss, err := s.Connect(context.WithoutCancel(ctx), c, nil)
	if err != nil {
		return err
	}
	ended := make(chan error, 1)
	go func() { ended <- ss.Wait() }()
	select {
	case err := <-ended:
		return err
	case <-ctx.Done():
	}
	c.drain()
	select {
	case <-c.drained:
		_ = ss.Close()
		<-ended
	case <-ended:
	}
	return ctx.Err()
}

// drainConn is a transport's connection that knows which calls still wait for their answer, and refuses the
// ones that arrive after the stop. Wrapped, the SDK's connection is not told the protocol version, so what
// that decided for a cancelled call is decided here, and batches are no longer refused on newer versions.
type drainConn struct {
	sdk.Connection
	t    sdk.Transport
	stop context.Context

	mu       sync.Mutex
	open     map[jsonrpc.ID]openCall
	writing  int
	draining bool
	drained  chan struct{} // closed once draining with nothing left to write
}

type openCall struct{ quiet, cancelled bool }

func (c *drainConn) Connect(ctx context.Context) (sdk.Connection, error) {
	conn, err := c.t.Connect(ctx)
	c.Connection = conn
	return c, err
}

func (c *drainConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	for {
		msg, err := c.Connection.Read(ctx)
		req, ok := msg.(*jsonrpc.Request)
		if err != nil || !ok || !req.IsCall() {
			return msg, err
		}
		c.mu.Lock()
		refused := c.stop.Err() != nil
		if refused {
			c.writing++
		} else {
			c.open[req.ID] = openCall{quiet: protocolOf(req) >= quietCancel}
		}
		c.mu.Unlock()
		if !refused {
			return msg, nil
		}
		// A failed write leaves nothing to do: the calls under way still have to finish.
		_ = c.Connection.Write(ctx, &jsonrpc.Response{ID: req.ID, Error: &jsonrpc.Error{Code: codeNotStarted,
			Message: "The server is stopping. This call was not started: it ordered and changed nothing."}})
		c.written()
	}
}

func protocolOf(req *jsonrpc.Request) string {
	var params struct {
		Meta map[string]any `json:"_meta"`
	}
	_ = json.Unmarshal(req.Params, &params) // unreadable params declare no version; the SDK refuses them
	version, _ := params.Meta[sdk.MetaKeyProtocolVersion].(string)
	return version
}

func (c *drainConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	res, ok := msg.(*jsonrpc.Response)
	if !ok {
		return c.Connection.Write(ctx, msg)
	}
	c.mu.Lock()
	call := c.open[res.ID]
	delete(c.open, res.ID) // before writing: once the answer is out, the id may be used again
	c.writing++
	c.mu.Unlock()
	defer c.written()
	if call.quiet && call.cancelled {
		return nil
	}
	return c.Connection.Write(ctx, msg)
}

// DropResponse is how the SDK says that the other side cancelled a call.
func (c *drainConn) DropResponse(id jsonrpc.ID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if call, ok := c.open[id]; ok {
		call.cancelled = true
		c.open[id] = call
	}
}

func (c *drainConn) drain() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.draining = true
	c.check()
}

func (c *drainConn) written() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writing--
	c.check()
}

// check closes drained when the time has come. The caller holds mu.
func (c *drainConn) check() {
	if !c.draining || c.writing > 0 || len(c.open) > 0 {
		return
	}
	select {
	case <-c.drained:
	default:
		close(c.drained)
	}
}
