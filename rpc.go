package regtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/rpcclient"
)

// Client returns a btcd RPC client for RPCs this package doesn't wrap. It is
// nil before Start and after Stop. The client is shared,
// so don't call its Shutdown method.
func (r *Regtest) Client() *rpcclient.Client {
	r.clientMu.RLock()
	defer r.clientMu.RUnlock()
	return r.client
}

// GetBlockCount returns the height of the chain tip, which is 0 on a fresh
// node.
func (r *Regtest) GetBlockCount() (int64, error) {
	return r.GetBlockCountContext(context.Background())
}

// GetBlockCountContext is like GetBlockCount but takes a context.
func (r *Regtest) GetBlockCountContext(ctx context.Context) (int64, error) {
	return call[int64](ctx, r, "getblockcount")
}

// HealthCheck returns an error if the node doesn't answer a getblockcount
// call.
func (r *Regtest) HealthCheck() error {
	return r.HealthCheckContext(context.Background())
}

// HealthCheckContext is like HealthCheck but takes a context.
func (r *Regtest) HealthCheckContext(ctx context.Context) error {
	if _, err := r.GetBlockCountContext(ctx); err != nil {
		return fmt.Errorf("failed to get block count (health check): %w", err)
	}
	return nil
}

// rawRPC sends method to the node's RPC endpoint and returns the raw
// result. Each arg is JSON-marshaled; json.RawMessage values pass through.
func (r *Regtest) rawRPC(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	e, err := r.endpoint("/")
	if err != nil {
		return nil, err
	}
	return e.rawRPC(ctx, method, args...)
}

// endpoint returns the shared transport and Config credentials for path,
// or ErrNotConnected before Start or after Stop. The *http.Client is safe
// to use after clientMu is released; only the pointer slot needs the lock.
func (r *Regtest) endpoint(path string) (rpcEndpoint, error) {
	r.clientMu.RLock()
	hc, connCtx := r.httpClient, r.connCtx
	r.clientMu.RUnlock()
	if hc == nil {
		return rpcEndpoint{}, ErrNotConnected
	}
	e := r.endpointWith(hc, path, r.config.User, r.config.Pass)
	e.connCtx = connCtx
	return e, nil
}

func (r *Regtest) endpointWith(hc *http.Client, path, user, pass string) rpcEndpoint {
	return rpcEndpoint{client: hc, url: "http://" + r.config.Host + path, user: user, pass: pass}
}

// newHTTPClient returns a client with its own transport, so closing its idle
// connections doesn't touch other instances. It ignores proxy settings (the
// node is always local) and doesn't follow redirects, which bitcoind never
// sends. connCtx is the connection's lifetime: once it ends, the client dials
// no new connections. MaxConnsPerHost stays under Core's default
// -rpcworkqueue of 16, so concurrent callers queue here instead of getting
// HTTP 503 from bitcoind.
func newHTTPClient(connCtx context.Context) *http.Client {
	d := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if connCtx.Err() != nil {
					return nil, ErrNotConnected
				}
				return d.DialContext(ctx, network, addr)
			},
			MaxConnsPerHost:     8,
			MaxIdleConnsPerHost: 8,
			IdleConnTimeout:     30 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// defaultRPCTimeout bounds a request whose ctx has no deadline, as btcd's
// client did. A variable so tests can shorten it.
var defaultRPCTimeout = 60 * time.Second

// rpcEndpoint is a JSON-RPC URL plus the client and credentials to call it
// with. A non-nil connCtx is the connection's lifetime: once Stop cancels
// it, requests fail with ErrNotConnected, so one that started before a Stop
// can't reach a node started after it.
type rpcEndpoint struct {
	client     *http.Client
	connCtx    context.Context
	url        string
	user, pass string
}

var rpcSeq atomic.Uint64

// rawRPC sends a JSON-RPC 1.0 request and returns its result. An error
// object in the response is returned as a wrapped *btcjson.RPCError,
// whatever the HTTP status: bitcoind answers RPC errors with HTTP 500 or 404.
func (e rpcEndpoint) rawRPC(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	body, err := encodeRequest(method, args)
	if err != nil {
		return nil, err
	}
	// http.Client.Do may still dial with a done ctx; never send in that case.
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("rawRPC %q: %w", method, err)
	}
	if e.stopped() {
		return nil, fmt.Errorf("rawRPC %q: %w", method, ErrNotConnected)
	}

	reqCtx, cancel, err := e.requestContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("rawRPC %q: %w", method, err)
	}
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, e.url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("rawRPC %q: %w", method, err)
	}
	req.SetBasicAuth(e.user, e.pass)
	req.Header.Set("Content-Type", "application/json")

	resp, err := e.client.Do(req)
	if err != nil {
		return nil, e.transportErr(ctx, reqCtx, method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	ok := resp.StatusCode >= 200 && resp.StatusCode <= 299
	if err != nil {
		if ok || ctx.Err() != nil || e.stopped() {
			return nil, e.transportErr(ctx, reqCtx, method, err)
		}
		return nil, fmt.Errorf("rawRPC %q failed: %w", method, &httpStatusError{Status: resp.Status, ReadErr: err})
	}
	return decodeResponse(method, resp.Status, ok, data)
}

// encodeRequest marshals a JSON-RPC 1.0 request body. Each arg is
// JSON-marshaled; json.RawMessage values pass through.
func encodeRequest(method string, args []any) ([]byte, error) {
	params := make([]json.RawMessage, len(args))
	for i, a := range args {
		if rm, ok := a.(json.RawMessage); ok {
			params[i] = rm
			continue
		}
		b, err := json.Marshal(a)
		if err != nil {
			return nil, fmt.Errorf("rawRPC %q: failed to marshal param %d: %w", method, i, err)
		}
		params[i] = b
	}
	body, err := json.Marshal(struct {
		JSONRPC string            `json:"jsonrpc"`
		ID      uint64            `json:"id"`
		Method  string            `json:"method"`
		Params  []json.RawMessage `json:"params"`
	}{"1.0", rpcSeq.Add(1), method, params})
	if err != nil {
		return nil, fmt.Errorf("rawRPC %q: marshal request: %w", method, err)
	}
	return body, nil
}

// stopped reports whether Stop has ended the connection e belongs to.
func (e rpcEndpoint) stopped() bool {
	return e.connCtx != nil && e.connCtx.Err() != nil
}

// requestContext derives the request's context from ctx: it ends with the
// connection, and after defaultRPCTimeout if ctx has no deadline. It returns
// ErrNotConnected if the connection has already ended.
func (e rpcEndpoint) requestContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	reqCtx, cancel := context.WithCancel(ctx)
	stop := func() bool { return false }
	if e.connCtx != nil {
		stop = context.AfterFunc(e.connCtx, cancel)
		// AfterFunc cancels in its own goroutine; don't let Do race it.
		if e.connCtx.Err() != nil {
			stop()
			cancel()
			return nil, nil, ErrNotConnected
		}
	}
	cancelTimeout := context.CancelFunc(func() {})
	if _, ok := ctx.Deadline(); !ok && defaultRPCTimeout > 0 {
		reqCtx, cancelTimeout = context.WithTimeout(reqCtx, defaultRPCTimeout)
	}
	return reqCtx, func() {
		cancelTimeout()
		stop()
		cancel()
	}, nil
}

// decodeResponse returns the result in a JSON-RPC response body, or its
// error object, or an *httpStatusError for a non-2xx response without one.
func decodeResponse(method, status string, ok bool, data []byte) (json.RawMessage, error) {
	var out struct {
		Result json.RawMessage   `json:"result"`
		Error  *btcjson.RPCError `json:"error"`
	}
	jsonErr := json.Unmarshal(data, &out)
	if jsonErr == nil && out.Error != nil {
		return nil, fmt.Errorf("rawRPC %q failed: %w", method, out.Error)
	}
	if !ok {
		return nil, fmt.Errorf("rawRPC %q failed: %w", method, &httpStatusError{Status: status, Body: string(bytes.TrimSpace(data))})
	}
	if jsonErr != nil {
		return nil, fmt.Errorf("rawRPC %q: decode response: %w", method, jsonErr)
	}
	return out.Result, nil
}

// transportErr wraps a failed request. If the caller's ctx is done it wraps
// ctx's error, if Stop ended the connection ErrNotConnected, and if
// defaultRPCTimeout expired context.DeadlineExceeded, so callers can match
// each with errors.Is.
func (e rpcEndpoint) transportErr(ctx, reqCtx context.Context, method string, err error) error {
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("rawRPC %q: %w", method, ctx.Err())
	case e.stopped():
		return fmt.Errorf("rawRPC %q: %w", method, ErrNotConnected)
	case reqCtx.Err() != nil:
		return fmt.Errorf("rawRPC %q: %w", method, reqCtx.Err())
	}
	return fmt.Errorf("rawRPC %q failed: %w", method, err)
}

// httpStatusError is a non-2xx response without a JSON-RPC error object.
type httpStatusError struct {
	Status  string // as in http.Response.Status
	Body    string
	ReadErr error // set if the body couldn't be read
}

func (e *httpStatusError) Error() string {
	if e.ReadErr != nil {
		return fmt.Sprintf("HTTP %s (read body: %v)", e.Status, e.ReadErr)
	}
	if e.Body == "" {
		return "HTTP " + e.Status
	}
	return "HTTP " + e.Status + ": " + e.Body
}

func (e *httpStatusError) Unwrap() error { return e.ReadErr }

// caller sends a raw RPC: *Regtest to the node (and its default wallet),
// *Wallet to one wallet's endpoint.
type caller interface {
	rawRPC(ctx context.Context, method string, args ...any) (json.RawMessage, error)
}

// call issues method via rawRPC and JSON-decodes the result into T. A JSON
// null result leaves T at its zero value, so use a pointer T for RPCs that
// return null to mean "not found".
func call[T any](ctx context.Context, r caller, method string, args ...any) (T, error) {
	var out T
	raw, err := r.rawRPC(ctx, method, args...)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("unmarshal %s: %w", method, err)
	}
	return out, nil
}

// callHash is call for RPCs whose result is a hex hash string (a txid or a
// block hash).
func callHash(ctx context.Context, r caller, method string, args ...any) (*chainhash.Hash, error) {
	s, err := call[string](ctx, r, method, args...)
	if err != nil {
		return nil, err
	}
	h, err := chainhash.NewHashFromStr(s)
	if err != nil {
		return nil, fmt.Errorf("parse %s result: %w", method, err)
	}
	return h, nil
}

// asRPCError returns the *btcjson.RPCError (bitcoind's error code and message)
// in err's chain, or nil if there is none.
func asRPCError(err error) *btcjson.RPCError {
	var rpcErr *btcjson.RPCError
	if errors.As(err, &rpcErr) {
		return rpcErr
	}
	return nil
}
