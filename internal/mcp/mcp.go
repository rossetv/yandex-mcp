//go:build unported

// Package mcp lets each person's Claude search Yandex Eats stores and build baskets in that person's own Yandex
// account, and, only where ordering is on, place an order they agreed to. Each call runs as the account of
// whoever the Access proof (or, in local mode, the one local account) names.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/images"
	"github.com/rossetv/yandex-mcp/internal/order"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

const (
	// maxBody is far more than any call to these tools needs.
	maxBody = 64 << 10
	// callTimeout bounds one tool call.
	callTimeout = 30 * time.Second
)

var errTimeout = errors.New("mcp: the call took too long")

// Deps is what the server needs; main wires the real ones.
// Pictures downloads and shrinks item pictures, one at a time; *images.Fetcher is it.
type Pictures interface {
	Allowed(rawURL string) error
	Fetch(ctx context.Context, rawURL string) (images.Image, error)
}

type Deps struct {
	Accounts Accounts
	Wolt     *wolt.Client // search, baskets and history
	Shop     Shop
	Orders   Orders // with Ordering off only its Unclear is used
	IDs      AccountIDs
	Pictures Pictures        // the one shared picture fetcher
	Check    *access.Checker // web mode
	Site     string          // the site's address, told to people who must link
	Language string          // Yandex Eats' language for links
	Ordering bool            // the ordering tools exist only when this is on
	// OrderingHeld gives an *accounts.HeldError while ordering cannot be turned on for the account. It reads every record.
	OrderingHeld func(accountID string) error
	Log          *slog.Logger
}

// registry is what a tools_*.go file registers into.
type registry struct {
	s     *sdk.Server
	d     *Deps
	names map[string]bool // the registered tools; only read once the server is built
	gate  *gate
}

type callerKey struct{}

type requestGoneKey struct{}

// groups lists the register functions of the tools that exist: the ordering ones only when ordering is on.
func groups(ordering bool, order func(*registry)) []func(*registry) {
	g := []func(*registry){registerCatalog, registerBasket, registerUpdate, registerHistory}
	if ordering {
		g = append(g, order)
	}
	return g
}

// newServer builds the one server every caller shares, so it holds nothing about any of them.
func newServer(d *Deps, cache *sdk.SchemaCache, gs []func(*registry)) *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "yandex", Title: "Yandex Eats", Version: "1"},
		&sdk.ServerOptions{Instructions: instructions, SchemaCache: cache,
			// The tool list never changes while the server runs, so no change notices are offered.
			Capabilities: &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{}}})
	r := &registry{s: s, d: d, names: map[string]bool{}, gate: newGate()}
	for _, g := range gs {
		g(r)
	}
	s.AddReceivingMiddleware(logged(d.Log, r.names))
	return s
}

// Handler gives the handler for /mcp. Every request needs an Access proof for the mcp part with an email;
// anything else gets a 403 with an empty body. It never creates an account record.
func Handler(d *Deps) http.Handler { return handler(d, groups(d.Ordering, registerOrder)) }

func handler(d *Deps, gs []func(*registry)) http.Handler {
	srv := newServer(d, sdk.NewSchemaCache(), gs)
	// The SDK's own Host check refuses a proxy on the same host that passes on the public name; allowedHost replaces it.
	served := sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		if _, ok := r.Context().Value(callerKey{}).(string); !ok {
			return nil
		}
		return srv
	}, &sdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true, DisableLocalhostProtection: true})
	var siteName string
	if u, err := url.Parse(d.Site); err == nil {
		siteName = u.Hostname()
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		defer func() {
			if p := recover(); p != nil {
				d.Log.Error("mcp panic", "method", methodName(r.Method), "panic", fmt.Sprintf("%T", p))
				w.WriteHeader(http.StatusInternalServerError)
			}
		}()
		refused := func(status int, reason string) {
			d.Log.Warn("mcp refused", "method", methodName(r.Method), "status", status, "reason", reason)
		}
		email, err := d.Check.Email(r.Header, access.MCP)
		if err != nil {
			refused(http.StatusForbidden, err.Error())
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if !allowedHost(r, siteName) {
			refused(http.StatusForbidden, "unknown host over loopback")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if status, reason := screen(w, r); reason != "" {
			refused(status, reason)
			return
		}
		ctx := context.WithValue(r.Context(), callerKey{}, d.IDs.AccountID(email))
		// The SDK hands a tool a context that does not end with the request, so its end travels as a value.
		ctx = context.WithValue(ctx, requestGoneKey{}, r.Context().Done())
		served.ServeHTTP(w, r.WithContext(ctx))
	})
}

// allowedHost keeps a web page from reaching a loopback server under a name of its own pointed at it. A
// connection from elsewhere is not checked, as a proxy there may name the server as it likes.
func allowedHost(r *http.Request, site string) bool {
	local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok || !loopback(hostname(local.String())) {
		return true
	}
	name := hostname(r.Host)
	return loopback(name) || site != "" && strings.EqualFold(name, site)
}

// hostname drops the port, if there is one, and the brackets of an IPv6 address.
func hostname(hostport string) string {
	name, _, err := net.SplitHostPort(hostport)
	if err != nil {
		return strings.Trim(hostport, "[]")
	}
	return name
}

func loopback(name string) bool {
	ip, err := netip.ParseAddr(name)
	return strings.EqualFold(name, "localhost") || err == nil && ip.IsLoopback()
}

// screen reads the body within the size cap and answers, itself, a request the SDK must not get. For such a
// request it gives the status it answered with and a fixed reason to log.
func screen(w http.ResponseWriter, r *http.Request) (status int, reason string) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, fmt.Sprintf("request body exceeds %d bytes", tooBig.Limit), http.StatusRequestEntityTooLarge)
			return http.StatusRequestEntityTooLarge, "request body too large"
		}
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return http.StatusBadRequest, "unreadable request body"
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	if trimmed := bytes.TrimLeft(body, " \t\r\n"); len(trimmed) > 0 && trimmed[0] == '[' {
		rpcError(w, http.StatusBadRequest, nil, jsonrpc.CodeInvalidRequest, "Batches are not accepted: send one request at a time.")
		return http.StatusBadRequest, "batch"
	}
	// The SDK's own decoder, so both read the same method.
	msg, err := jsonrpc.DecodeMessage(body)
	if req, ok := msg.(*jsonrpc.Request); err == nil && ok && req.Method == "subscriptions/listen" {
		// This server sends no notices, so it offers no stream to listen on.
		rpcError(w, http.StatusNotFound, req.ID.Raw(), jsonrpc.CodeMethodNotFound, "subscriptions/listen is not supported.")
		return http.StatusNotFound, "subscriptions/listen"
	}
	return 0, ""
}

func rpcError(w http.ResponseWriter, status int, id any, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id,
		"error": map[string]any{"code": code, "message": message}})
}

// methodName gives an HTTP method as the log may show it.
func methodName(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
		http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return method
	}
	return "other"
}

// RunStdio serves the one local account over standard input and output until it ends, or until ctx does.
func RunStdio(ctx context.Context, d *Deps) error {
	s := newServer(d, sdk.NewSchemaCache(), groups(d.Ordering, registerOrder))
	return serve(context.WithValue(ctx, callerKey{}, accounts.LocalID), s, &sdk.StdioTransport{})
}

// Call is what a tool gets: who is asking, and the way to reach Yandex Eats for them.
type Call struct {
	ID string
	d  *Deps
}

// Session runs fn with the caller's Yandex access token.
func (c *Call) Session(ctx context.Context, fn func(ctx context.Context, token string) error) error {
	return c.d.Accounts.WithSession(ctx, c.ID, fn)
}

// Settings gives the caller's saved choices.
func (c *Call) Settings(ctx context.Context) (accounts.Settings, error) {
	return c.d.Accounts.Settings(ctx, c.ID)
}

// Deps gives the wired services.
func (c *Call) Deps() *Deps { return c.d }

// readTool registers a tool that only reads. Its answer is a sentence, then the same as JSON.
func readTool[In any](r *registry, name, description string, run func(context.Context, *Call, In) (any, string, error)) {
	no := false
	add(r, &sdk.Tool{Name: name, Description: description, Annotations: &sdk.ToolAnnotations{
		ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: &no, OpenWorldHint: &no,
	}}, run)
}

// writeTool registers a tool that changes something. destructive marks one that is hard to put back.
func writeTool[In any](r *registry, name, description string, destructive bool, run func(context.Context, *Call, In) (any, string, error)) {
	no := false
	add(r, &sdk.Tool{Name: name, Description: description, Annotations: &sdk.ToolAnnotations{
		ReadOnlyHint: false, DestructiveHint: &destructive, OpenWorldHint: &no,
	}}, run)
}

func add[In any](r *registry, tool *sdk.Tool, run func(context.Context, *Call, In) (any, string, error)) {
	d, g := r.d, r.gate
	r.names[tool.Name] = true
	sdk.AddTool(r.s, tool, func(ctx context.Context, _ *sdk.CallToolRequest, in In) (*sdk.CallToolResult, any, error) {
		id, ok := ctx.Value(callerKey{}).(string)
		if !ok {
			return answer(problemText(errors.New("no caller"), d.Site), nil, true), nil, nil
		}
		ctx, cancel := context.WithTimeout(ctx, callTimeout)
		defer cancel()
		var out any
		var said string
		leave, err := g.enter(ctx, id)
		if err == nil {
			defer leave()
			out, said, err = run(ctx, &Call{ID: id, d: d}, in)
		}
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				// What the call recorded before it ran out of time is still said.
				var settled *order.SettledError
				if errors.As(err, &settled) {
					settled.Err = errTimeout
				} else {
					err = errTimeout
				}
			}
			text := problemText(err, d.Site)
			body := map[string]any{"error": text}
			if why := woltReason(err); why != "" {
				body["untrusted"] = Untrusted{Text: why}
			}
			res := answer(text, body, true)
			res.SetError(err) // for the log line; the content above stays
			return res, nil, nil
		}
		return answer(said, out, false), out, nil
	})
}

func answer(said string, out any, failed bool) *sdk.CallToolResult {
	content := []sdk.Content{&sdk.TextContent{Text: said}}
	res := &sdk.CallToolResult{IsError: failed}
	if out != nil {
		data, err := json.Marshal(out)
		if err != nil {
			data = []byte(`{"error":"internal"}`)
		}
		res.StructuredContent = json.RawMessage(data)
		content = append(content, &sdk.TextContent{Text: string(data)})
	}
	res.Content = content
	return res
}

// logged writes one line for each call, with nothing that came from the person or Yandex Eats.
func logged(log *slog.Logger, tools map[string]bool) sdk.Middleware {
	return func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (res sdk.Result, err error) {
			start := time.Now()
			defer func() {
				if p := recover(); p != nil {
					log.Error("mcp panic", "method", method, "panic", fmt.Sprintf("%T", p))
					res, err = nil, errors.New("internal error")
				}
			}()
			res, err = next(ctx, method, req)
			attrs := []any{"method", method}
			if call, ok := req.(*sdk.CallToolRequest); ok {
				name := call.Params.Name
				if !tools[name] {
					name = "unregistered"
				}
				attrs = append(attrs, "tool", name)
			}
			status := "ok"
			if r, ok := res.(*sdk.CallToolResult); ok && r != nil && r.IsError {
				status = "tool-error"
				if cause := r.GetError(); cause != nil {
					attrs = append(attrs, "cause", causeClass(cause))
				}
			}
			if err != nil {
				status = "error"
				attrs = append(attrs, "cause", causeClass(err))
			}
			log.Info("mcp", append(attrs, "status", status, "duration", time.Since(start).Round(time.Microsecond))...)
			return res, err
		}
	}
}

// explainedError is an error that names its own cause in words that are safe to log.
type explainedError interface {
	error
	Cause() string
}

// causeClass names what failed in the program's own words, or by type: an error's text may hold Yandex Eats' words or a person's data.
func causeClass(err error) string {
	var at *order.StepError
	if errors.As(err, &at) {
		return at.Step + ": " + causeClass(at.Err)
	}
	var explained explainedError
	if errors.As(err, &explained) {
		return explained.Cause()
	}
	for _, known := range []error{errTimeout, context.Canceled, accounts.ErrNotLinked, accounts.ErrNotFound, accounts.ErrExpired,
		accounts.ErrTooManyAccounts, accounts.ErrBadID, accounts.ErrLinkRefused, accounts.ErrBadLink, accounts.ErrBadCookie,
		accounts.ErrLinkUnchecked, accounts.ErrNoSuchChoice, accounts.ErrNeedBasket, accounts.ErrStoreUnsettled,
		accounts.ErrBasketOrdered, accounts.ErrCodeUsed, order.ErrUnknown, order.ErrExpired, order.ErrMismatch, order.ErrChanged,
		wolt.ErrSignedOut, wolt.ErrUnauthorized, wolt.ErrInvalidID} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	var status *wolt.StatusError
	if errors.As(err, &status) {
		return fmt.Sprintf("status %d", status.Status) // never the body
	}
	for errors.Unwrap(err) != nil {
		err = errors.Unwrap(err)
	}
	return fmt.Sprintf("%T", err)
}
