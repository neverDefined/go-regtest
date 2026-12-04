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

// Client returns the btcd RPC client the wrappers use, for RPCs this package
// doesn't wrap. It is nil before Start and after Stop. The client is shared,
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
	return e.call(ctx, method, args...)
}

// endpoint returns the shared transport and Config credentials for path,
// or ErrNotConnected before Start or after Stop. The *http.Client is safe
// to use after clientMu is released; only the pointer slot needs the lock.
func (r *Regtest) endpoint(path string) (rpcEndpoint, error) {
	r.clientMu.RLock()
	hc := r.httpClient
	r.clientMu.RUnlock()
	if hc == nil {
		return rpcEndpoint{}, ErrNotConnected
	}
	return r.endpointWith(hc, path, r.config.User, r.config.Pass), nil
}

func (r *Regtest) endpointWith(hc *http.Client, path, user, pass string) rpcEndpoint {
	return rpcEndpoint{client: hc, url: "http://" + r.config.Host + path, user: user, pass: pass}
}

// newHTTPClient returns a client with its own transport, so closing its idle
// connections doesn't touch other instances. It ignores proxy settings: the
// node is always local.
func newHTTPClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     30 * time.Second,
	}}
}

// rpcEndpoint is a JSON-RPC URL plus the client and credentials to call it
// with.
type rpcEndpoint struct {
	client     *http.Client
	url        string
	user, pass string
}

var rpcSeq atomic.Uint64

// call sends a JSON-RPC 1.0 request and returns its result. An error object
// in the response is returned as a wrapped *btcjson.RPCError, whatever the
// HTTP status: bitcoind answers RPC errors with HTTP 500 or 404.
func (e rpcEndpoint) call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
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
	// http.Client.Do may still dial with a done ctx; never send in that case.
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("rawRPC %q: %w", method, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("rawRPC %q: %w", method, err)
	}
	req.SetBasicAuth(e.user, e.pass)
	req.Header.Set("Content-Type", "application/json")

	resp, err := e.client.Do(req)
	if err != nil {
		return nil, rpcTransportErr(ctx, method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, rpcTransportErr(ctx, method, err)
	}

	var out struct {
		Result json.RawMessage   `json:"result"`
		Error  *btcjson.RPCError `json:"error"`
	}
	jsonErr := json.Unmarshal(data, &out)
	if jsonErr == nil && out.Error != nil {
		return nil, fmt.Errorf("rawRPC %q failed: %w", method, out.Error)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("rawRPC %q failed: HTTP %s: %s", method, resp.Status, bytes.TrimSpace(data))
	}
	if jsonErr != nil {
		return nil, fmt.Errorf("rawRPC %q: decode response: %w", method, jsonErr)
	}
	return out.Result, nil
}

// rpcTransportErr wraps a failed request, preferring ctx's error when ctx is
// done so callers can match it with errors.Is.
func rpcTransportErr(ctx context.Context, method string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("rawRPC %q: %w", method, ctxErr)
	}
	return fmt.Errorf("rawRPC %q failed: %w", method, err)
}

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
