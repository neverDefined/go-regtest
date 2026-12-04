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
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
)

// fakeRPC returns a Regtest wired to an in-process JSON-RPC server, so the
// call helpers can be tested without bitcoind. reply receives each request's
// method and compacted params and returns the raw JSON for the response's
// "result" and "error" members.
func fakeRPC(t *testing.T, reply func(method, params string) (result, rpcErr string)) *Regtest {
	t.Helper()
	return fakeServer(t, func(w http.ResponseWriter, req *http.Request) {
		if user, pass, _ := req.BasicAuth(); user != "user" || pass != "pass" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var in struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var params bytes.Buffer
		_ = json.Compact(&params, in.Params)
		result, rpcErr := reply(in.Method, params.String())
		w.Header().Set("Content-Type", "application/json")
		if rpcErr != "null" {
			w.WriteHeader(http.StatusInternalServerError) // as bitcoind does
		}
		fmt.Fprintf(w, `{"result":%s,"error":%s,"id":%s}`, result, rpcErr, in.ID)
	})
}

// fakeServer returns a connected Regtest whose RPC endpoint is h, with
// Config User "user" and Pass "pass".
func fakeServer(t *testing.T, h http.HandlerFunc) *Regtest {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	rt := &Regtest{config: &Config{Host: srv.Listener.Addr().String(), User: "user", Pass: "pass"}}
	if err := rt.connectClient(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.disconnectClient)
	return rt
}

func TestConfig(t *testing.T) {
	requireBitcoind(t) // checks New(nil) and an explicit BinaryPath
	// Test default config
	defaultCfg := DefaultConfig()
	if defaultCfg.Host != "127.0.0.1:18443" {
		t.Errorf("expected default host 127.0.0.1:18443, got %s", defaultCfg.Host)
	}
	if defaultCfg.User != "user" {
		t.Errorf("expected default user 'user', got %s", defaultCfg.User)
	}
	if defaultCfg.Pass != "pass" {
		t.Errorf("expected default pass 'pass', got %s", defaultCfg.Pass)
	}

	// Test creating instance with nil config uses defaults
	rt1, err := New(nil)
	if err != nil {
		t.Fatalf("failed to create regtest with default config: %v", err)
	}
	cfg1 := rt1.Config()
	if cfg1.Host != defaultCfg.Host || cfg1.User != defaultCfg.User {
		t.Error("New(nil) should use default config")
	}

	// Test creating instance with custom config
	bitcoindPath, err := exec.LookPath("bitcoind")
	if err != nil {
		t.Fatalf("bitcoind not found in PATH: %v", err)
	}
	customCfg := &Config{
		Host:            "127.0.0.1:18444",
		User:            "testuser",
		Pass:            "testpass",
		DataDir:         "/tmp/test_regtest",
		ExtraArgs:       []string{"-txindex=1"},
		VBParams:        []VBParam{VBAlwaysActive("testdummy")},
		AcceptNonstdTxn: true,
		BinaryPath:      bitcoindPath,
	}
	rt2, err := New(customCfg)
	if err != nil {
		t.Fatalf("failed to create regtest with custom config: %v", err)
	}

	// Verify custom config is used
	cfg2 := rt2.Config()
	if cfg2.Host != customCfg.Host {
		t.Errorf("expected host %s, got %s", customCfg.Host, cfg2.Host)
	}
	if cfg2.User != customCfg.User {
		t.Errorf("expected user %s, got %s", customCfg.User, cfg2.User)
	}
	if cfg2.Pass != customCfg.Pass {
		t.Errorf("expected pass %s, got %s", customCfg.Pass, cfg2.Pass)
	}
	if cfg2.DataDir != customCfg.DataDir {
		t.Errorf("expected datadir %s, got %s", customCfg.DataDir, cfg2.DataDir)
	}
	if len(cfg2.ExtraArgs) != 1 || cfg2.ExtraArgs[0] != "-txindex=1" {
		t.Errorf("expected extra args [-txindex=1], got %v", cfg2.ExtraArgs)
	}
	if len(cfg2.VBParams) != 1 || cfg2.VBParams[0].Deployment != "testdummy" {
		t.Errorf("expected VBParams [testdummy], got %v", cfg2.VBParams)
	}
	if !cfg2.AcceptNonstdTxn {
		t.Error("expected AcceptNonstdTxn=true to round-trip")
	}
	if cfg2.BinaryPath != bitcoindPath {
		t.Errorf("expected BinaryPath %s to round-trip, got %s", bitcoindPath, cfg2.BinaryPath)
	}

	// Test that RPCConfig uses the instance's config
	rpcCfg := rt2.RPCConfig()
	if rpcCfg.Host != customCfg.Host {
		t.Errorf("RPCConfig should use instance's host, got %s", rpcCfg.Host)
	}
	if rpcCfg.User != customCfg.User {
		t.Errorf("RPCConfig should use instance's user, got %s", rpcCfg.User)
	}

	// Test immutability - modifying returned config shouldn't affect stored config
	cfg := rt2.Config()
	cfg.Host = "modified"
	cfg2Again := rt2.Config()
	if cfg2Again.Host == "modified" {
		t.Error("Config() should return a copy, not the original config")
	}

	// Test that each instance is independent
	if rt1.Config().Host == rt2.Config().Host {
		t.Error("different instances should have independent configs")
	}
}

// TestParseRPCPort pins the Config.Host parsing contract.
func TestParseRPCPort(t *testing.T) {
	cases := []struct {
		host    string
		want    int
		wantErr bool
	}{
		{"127.0.0.1:18443", 18443, false},
		{"localhost:8332", 8332, false},
		{"LOCALHOST:8332", 8332, false},
		{"localho\u017ft:18443", 0, true}, // Unicode fold of "localhost"
		{"[::1]:20000", 0, true},          // bitcoind binds 127.0.0.1 only
		{"0.0.0.0:20000", 0, true},        // wildcard
		{"192.168.1.1:20000", 0, true},    // remote IP
		{"example.com:20000", 0, true},    // other hostname
		{":20000", 0, true},               // empty host
		{"127.0.0.1", 0, true},            // no port
		{"", 0, true},                     // empty
		{"127.0.0.1:", 0, true},           // empty port
		{"127.0.0.1:abc", 0, true},        // non-numeric
		{"127.0.0.1:65535", 0, true},      // no room for the P2P port
		{"127.0.0.1:0", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.host, func(t *testing.T) {
			got, err := parseRPCPort(tc.host)
			if (err != nil) != tc.wantErr {
				t.Fatalf("parseRPCPort(%q) err = %v, wantErr %v", tc.host, err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("parseRPCPort(%q) = %d, want %d", tc.host, got, tc.want)
			}
		})
	}
}

// TestPeerAddress checks the P2P address is the RPC host at RPC port + 1.
func TestPeerAddress(t *testing.T) {
	rt, err := New(&Config{BinaryPath: os.Args[0], Host: "127.0.0.1:20000"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got, err := peerAddress(rt)
	if err != nil {
		t.Fatalf("peerAddress: %v", err)
	}
	if got != "127.0.0.1:20001" {
		t.Errorf("peerAddress = %q, want 127.0.0.1:20001", got)
	}
	if _, err := peerAddress(nil); err == nil {
		t.Error("peerAddress(nil) should fail")
	}
}

// TestNew_InvalidHost checks that a Host without a usable port fails at New.
func TestNew_InvalidHost(t *testing.T) {
	if _, err := New(&Config{Host: "127.0.0.1"}); err == nil {
		t.Fatal("expected New to reject a Host without a port")
	}
}

// TestNew_PartialConfigDefaults checks that empty Config fields fall back to
// DefaultConfig values.
func TestNew_PartialConfigDefaults(t *testing.T) {
	rt, err := New(&Config{BinaryPath: os.Args[0], ExtraArgs: []string{"-debug=net"}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got, def := rt.Config(), DefaultConfig()
	if got.Host != def.Host || got.User != def.User || got.Pass != def.Pass || got.DataDir != def.DataDir {
		t.Errorf("empty fields should take defaults, got %+v", got)
	}
	if len(got.ExtraArgs) != 1 {
		t.Errorf("ExtraArgs should be kept, got %v", got.ExtraArgs)
	}
}

// TestConfig_BinaryPath_Invalid confirms that pointing BinaryPath at a
// nonexistent file fails fast at New() with a wrapped error mentioning the
// supplied path.
func TestConfig_BinaryPath_Invalid(t *testing.T) {
	bogus := "/nonexistent/go-regtest-test/bitcoind"
	_, err := New(&Config{BinaryPath: bogus})
	if err == nil {
		t.Fatal("expected New to fail for nonexistent BinaryPath, got nil")
	}
	if !strings.Contains(err.Error(), bogus) {
		t.Errorf("error %q should mention the bogus path %q", err.Error(), bogus)
	}
	if !errors.Is(err, ErrBinaryNotFound) {
		t.Errorf("error should wrap ErrBinaryNotFound, got %v", err)
	}
}

// TestRPC_CancelInFlight checks cancelling ctx aborts the HTTP request the
// server is handling, and a done ctx never reaches the server.
func TestRPC_CancelInFlight(t *testing.T) {
	var hits atomic.Int32
	entered, aborted := make(chan struct{}), make(chan struct{})
	rt := fakeServer(t, func(w http.ResponseWriter, req *http.Request) {
		hits.Add(1)
		// net/http notices a closed connection only once the body is read.
		_, _ = io.Copy(io.Discard, req.Body)
		close(entered)
		select {
		case <-req.Context().Done():
			close(aborted)
		case <-time.After(10 * time.Second):
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := rt.rawRPC(ctx, "getblockcount"); !errors.Is(err, context.Canceled) {
		t.Errorf("pre-cancelled: expected context.Canceled, got %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("pre-cancelled ctx sent %d requests", n)
	}

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-entered
		cancel()
	}()
	start := time.Now()
	if _, err := rt.rawRPC(ctx, "getblockcount"); !errors.Is(err, context.Canceled) {
		t.Errorf("in flight: expected context.Canceled, got %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("rawRPC returned after %v", d)
	}
	select {
	case <-aborted:
	case <-time.After(5 * time.Second):
		t.Error("server request was not cancelled")
	}
}

// TestRPC_HTTPErrors pins how HTTP statuses and JSON-RPC error objects map
// to errors.
func TestRPC_HTTPErrors(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		wantCode btcjson.RPCErrorCode // 0: no *btcjson.RPCError expected
		wantText string
	}{
		{"500 with RPC error", 500, `{"result":null,"error":{"code":-18,"message":"Path does not exist."},"id":1}`,
			btcjson.ErrRPCWalletNotFound, "Path does not exist."},
		{"404 method not found", 404, `{"result":null,"error":{"code":-32601,"message":"Method not found"},"id":1}`,
			btcjson.ErrRPCMethodNotFound.Code, "Method not found"},
		{"401 empty body", 401, ``, 0, "HTTP 401"},
		{"403 text body", 403, `forbidden`, 0, "HTTP 403 Forbidden: forbidden"},
		{"500 without RPC error", 500, `oops`, 0, "HTTP 500"},
		{"200 bad JSON", 200, `{`, 0, "decode response"},
		{"302 not followed", 302, ``, 0, "HTTP 302 Found"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rt := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.body)
			})
			_, err := rt.GetBlockCount()
			if err == nil || !strings.Contains(err.Error(), c.wantText) {
				t.Fatalf("err = %v, want it to contain %q", err, c.wantText)
			}
			var rpcErr *btcjson.RPCError
			switch {
			case c.wantCode == 0 && errors.As(err, &rpcErr):
				t.Errorf("unexpected *btcjson.RPCError %v", rpcErr)
			case c.wantCode != 0 && (!errors.As(err, &rpcErr) || rpcErr.Code != c.wantCode):
				t.Errorf("want *btcjson.RPCError code %d, got %v", c.wantCode, err)
			}
		})
	}
}

// TestRPC_EndpointAfterDisconnect checks an endpoint taken before Stop
// can't reach the server afterwards, even once a new connection exists, and
// that Stop aborts a request in flight with ErrNotConnected.
func TestRPC_EndpointAfterDisconnect(t *testing.T) {
	var hits atomic.Int32
	block := make(chan struct{})
	entered, aborted := make(chan struct{}, 1), make(chan struct{}, 1)
	rt := fakeServer(t, func(w http.ResponseWriter, req *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, req.Body)
		select {
		case <-block:
			entered <- struct{}{}
			select {
			case <-req.Context().Done():
				aborted <- struct{}{}
			case <-time.After(10 * time.Second):
			}
		default:
			_, _ = io.WriteString(w, `{"result":1,"error":null,"id":1}`)
		}
	})

	old, err := rt.endpoint("/")
	if err != nil {
		t.Fatal(err)
	}
	rt.disconnectClient()
	if err := rt.connectClient(); err != nil {
		t.Fatal(err)
	}
	if _, err := old.rawRPC(context.Background(), "getblockcount"); !errors.Is(err, ErrNotConnected) {
		t.Errorf("stale endpoint: expected ErrNotConnected, got %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("stale endpoint sent %d requests", n)
	}
	if _, err := rt.GetBlockCount(); err != nil {
		t.Errorf("new connection: %v", err)
	}

	close(block)
	errc := make(chan error, 1)
	go func() {
		_, err := rt.GetBlockCount()
		errc <- err
	}()
	<-entered
	rt.disconnectClient()
	select {
	case err := <-errc:
		if !errors.Is(err, ErrNotConnected) {
			t.Errorf("in flight: expected ErrNotConnected, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("disconnect didn't abort the request in flight")
	}
	select {
	case <-aborted:
	case <-time.After(5 * time.Second):
		t.Error("server request was not cancelled")
	}
}

// TestRPC_DefaultTimeout checks a call without a deadline gives up on a
// stalled response after defaultRPCTimeout. It changes a package variable,
// so it must not run in parallel.
func TestRPC_DefaultTimeout(t *testing.T) {
	saved := defaultRPCTimeout
	defaultRPCTimeout = 200 * time.Millisecond
	t.Cleanup(func() { defaultRPCTimeout = saved })

	rt := fakeServer(t, func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, `{"result":`)
		w.(http.Flusher).Flush()
		select {
		case <-req.Context().Done():
		case <-time.After(10 * time.Second):
		}
	})
	start := time.Now()
	if _, err := rt.GetBlockCount(); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("expected context.DeadlineExceeded, got %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("GetBlockCount returned after %v", d)
	}
}

// TestRPC_MalformedBlockCount checks readiness and IsRunning need an
// integer getblockcount result, not just any successful response.
func TestRPC_MalformedBlockCount(t *testing.T) {
	probe, err := newStartProbe()
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range []string{`7`, `{}`, `"ready"`, `null`, `1.5`} {
		t.Run(result, func(t *testing.T) {
			rt := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"result":%s,"error":null,"id":1}`, result)
			})
			want := result == `7`
			hc := newHTTPClient(context.Background())
			defer hc.CloseIdleConnections()
			if got := rt.rpcReady(context.Background(), hc, probe); got != want {
				t.Errorf("rpcReady = %v, want %v", got, want)
			}
			running, err := rt.IsRunning()
			if running != want || (err == nil) != want {
				t.Errorf("IsRunning = %v, %v; want running %v", running, err, want)
			}
		})
	}
}

// hijack writes raw to the client connection and closes it.
func hijack(w http.ResponseWriter, raw string) {
	conn, buf, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	_, _ = buf.WriteString(raw)
	_ = buf.Flush()
	_ = conn.Close()
}

// TestRPC_TruncatedErrorBody checks a non-2xx response whose body is cut
// short still reports the HTTP status, and IsRunning returns it as an error
// rather than "not running".
func TestRPC_TruncatedErrorBody(t *testing.T) {
	rt := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hijack(w, "HTTP/1.1 403 Forbidden\r\nContent-Length: 100\r\n\r\npartial")
	})
	_, err := rt.GetBlockCount()
	var statusErr *httpStatusError
	if !errors.As(err, &statusErr) || !strings.Contains(err.Error(), "HTTP 403 Forbidden (read body:") {
		t.Errorf("GetBlockCount: expected HTTP 403 error, got %v", err)
	}
	running, err := rt.IsRunning()
	if running || err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Errorf("IsRunning = %v, %v; want false and an HTTP 403 error", running, err)
	}
}

// TestIsRunning_RetriesDroppedConnection checks IsRunning retries once when
// the connection drops before a response.
func TestIsRunning_RetriesDroppedConnection(t *testing.T) {
	var hits atomic.Int32
	rt := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			hijack(w, "")
			return
		}
		_, _ = io.WriteString(w, `{"result":1,"error":null,"id":1}`)
	})
	if running, err := rt.IsRunning(); !running || err != nil {
		t.Errorf("IsRunning = %v, %v; want true, nil", running, err)
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("server saw %d requests, want 2", n)
	}
}

// TestRPC_AuthFailure checks a rejected credential surfaces as an HTTP 401
// error from RPCs and from IsRunning.
func TestRPC_AuthFailure(t *testing.T) {
	rt := fakeRPC(t, func(string, string) (string, string) { return `1`, `null` })
	rt.config.Pass = "wrong"
	if _, err := rt.GetBlockCount(); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Errorf("GetBlockCount: expected HTTP 401 error, got %v", err)
	}
	if running, err := rt.IsRunning(); running || err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("IsRunning = %v, %v; want false and a 401 error", running, err)
	}
}

// TestRPC_WalletPath checks wallet RPCs go to /wallet/<escaped name> and
// node RPCs to /.
func TestRPC_WalletPath(t *testing.T) {
	var mu sync.Mutex
	var path string
	rt := fakeServer(t, func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		path = req.URL.EscapedPath()
		mu.Unlock()
		_, _ = io.WriteString(w, `{"result":{"walletname":"x"},"error":null,"id":1}`)
	})
	cases := []struct {
		c    caller
		want string
	}{
		{rt, "/"},
		{rt.Wallet("w"), "/wallet/w"},
		{rt.Wallet("a b/c"), "/wallet/a%20b%2Fc"},
		{rt.Wallet("50%"), "/wallet/50%25"},
	}
	for _, c := range cases {
		if _, err := c.c.rawRPC(context.Background(), "getwalletinfo"); err != nil {
			t.Fatalf("rawRPC: %v", err)
		}
		mu.Lock()
		if path != c.want {
			t.Errorf("path = %q, want %q", path, c.want)
		}
		mu.Unlock()
	}
}

// TestRPC_NotConnectedAfterDisconnect checks the transport is cleared with
// the btcd client.
func TestRPC_NotConnectedAfterDisconnect(t *testing.T) {
	rt := fakeRPC(t, func(string, string) (string, string) { return `1`, `null` })
	if rt.Client() == nil {
		t.Fatal("Client() is nil while connected")
	}
	rt.disconnectClient()
	if rt.Client() != nil {
		t.Error("Client() is not nil after disconnect")
	}
	if _, err := rt.Wallet("w").Info(); !errors.Is(err, ErrNotConnected) {
		t.Errorf("wallet RPC: expected ErrNotConnected, got %v", err)
	}
}

// TestHexHelpers round-trips transactions, blocks, and headers through the
// encode.go helpers, including the legacy-encoding fallback for a tx with no
// inputs.
func TestHexHelpers(t *testing.T) {
	witnessTx := wire.NewMsgTx(2)
	witnessTx.AddTxIn(&wire.TxIn{Witness: wire.TxWitness{{0x01, 0x02}}})
	witnessTx.AddTxOut(wire.NewTxOut(1000, []byte{0x51}))

	noInputTx := wire.NewMsgTx(2)
	noInputTx.AddTxOut(wire.NewTxOut(1000, []byte{0x51}))
	noInputTx.AddTxOut(wire.NewTxOut(2000, []byte{0x52}))

	for name, tx := range map[string]*wire.MsgTx{"witness": witnessTx, "no inputs": noInputTx} {
		h, err := txHex(tx)
		if err != nil {
			t.Fatalf("%s: txHex: %v", name, err)
		}
		got, err := decodeTxHex(h)
		if err != nil {
			t.Fatalf("%s: decodeTxHex: %v", name, err)
		}
		if got.TxHash() != tx.TxHash() || got.WitnessHash() != tx.WitnessHash() {
			t.Errorf("%s: round-trip changed the tx", name)
		}
	}

	block := &wire.MsgBlock{Header: wire.BlockHeader{Version: 4, Nonce: 7}}
	block.AddTransaction(witnessTx)
	h, err := blockHex(block)
	if err != nil {
		t.Fatalf("blockHex: %v", err)
	}
	gotBlock, err := decodeBlockHex(h)
	if err != nil {
		t.Fatalf("decodeBlockHex: %v", err)
	}
	if gotBlock.BlockHash() != block.BlockHash() || len(gotBlock.Transactions) != 1 {
		t.Error("block round-trip changed the block")
	}

	gotHdr, err := decodeHeaderHex(h[:160]) // the header is the first 80 bytes
	if err != nil {
		t.Fatalf("decodeHeaderHex: %v", err)
	}
	if gotHdr.BlockHash() != block.BlockHash() {
		t.Error("header round-trip changed the header")
	}

	if _, err := txHex(nil); err == nil {
		t.Error("txHex accepted a nil tx")
	}
	if _, err := blockHex(nil); err == nil {
		t.Error("blockHex accepted a nil block")
	}
	nilIn := wire.NewMsgTx(2)
	nilIn.TxIn = []*wire.TxIn{nil}
	nilOut := wire.NewMsgTx(2)
	nilOut.TxOut = []*wire.TxOut{nil}
	for name, tx := range map[string]*wire.MsgTx{"nil input": nilIn, "nil output": nilOut} {
		if _, err := txHex(tx); err == nil {
			t.Errorf("txHex accepted a tx with a %s", name)
		}
		if _, err := blockHex(&wire.MsgBlock{Transactions: []*wire.MsgTx{tx}}); err == nil {
			t.Errorf("blockHex accepted a block tx with a %s", name)
		}
	}
	if _, err := blockHex(&wire.MsgBlock{Transactions: []*wire.MsgTx{nil}}); err == nil {
		t.Error("blockHex accepted a nil block tx")
	}
	if _, err := decodeTxHex("zz"); err == nil {
		t.Error("decodeTxHex accepted invalid hex")
	}
	if _, err := decodeBlockHex("00"); err == nil {
		t.Error("decodeBlockHex accepted a truncated block")
	}
}

// TestCall_FakeRPC pins call/callHash decoding and error wrapping, and the
// RPCs whose null result is meaningful (submitblock, gettxout).
func TestCall_FakeRPC(t *testing.T) {
	ctx := context.Background()
	const hash = "0f9188f13cb7b2c71f2a335e3a4fc328bf5beb436012afca590b1a11466e2206"
	var mu sync.Mutex
	var result, rpcErr string
	rt := fakeRPC(t, func(string, string) (string, string) {
		mu.Lock()
		defer mu.Unlock()
		return result, rpcErr
	})
	set := func(res, e string) {
		mu.Lock()
		defer mu.Unlock()
		result, rpcErr = res, e
	}

	set(`42`, `null`)
	if n, err := call[int64](ctx, rt, "getblockcount"); err != nil || n != 42 {
		t.Errorf("call[int64] = %d, %v; want 42, nil", n, err)
	}

	set(`"abc"`, `null`)
	_, err := call[int64](ctx, rt, "getblockcount")
	var typeErr *json.UnmarshalTypeError
	if !errors.As(err, &typeErr) || !strings.Contains(err.Error(), "unmarshal getblockcount") {
		t.Errorf("expected wrapped unmarshal error, got %v", err)
	}

	set(`null`, `{"code":-18,"message":"Path does not exist."}`)
	_, err = rt.LoadWallet("w")
	if e := asRPCError(err); e == nil || e.Code != btcjson.ErrRPCWalletNotFound {
		t.Errorf("expected *btcjson.RPCError with code -18 in chain, got %v", err)
	}

	set(`"`+hash+`"`, `null`)
	if h, err := rt.GetBestBlockHash(); err != nil || h.String() != hash {
		t.Errorf("GetBestBlockHash = %v, %v; want %s", h, err, hash)
	}
	set(`"not-a-hash"`, `null`)
	if _, err := rt.GetBestBlockHash(); err == nil || !strings.Contains(err.Error(), "parse getbestblockhash result") {
		t.Errorf("expected hash parse error, got %v", err)
	}

	set(`null`, `null`)
	if err := rt.SubmitBlock(&wire.MsgBlock{}); err != nil {
		t.Errorf("SubmitBlock with null result: %v", err)
	}
	set(`"bad-cb-amount"`, `null`)
	if err := rt.SubmitBlock(&wire.MsgBlock{}); err == nil || !strings.Contains(err.Error(), "bad-cb-amount") {
		t.Errorf("expected SubmitBlock to surface the reject reason, got %v", err)
	}

	set(`null`, `null`)
	if out, err := rt.GetTxOut(&chainhash.Hash{}, 0, true); out != nil || err != nil {
		t.Errorf("GetTxOut with null result = %v, %v; want nil, nil", out, err)
	}
}

// TestRPCParams_FakeRPC pins the JSON params each converted wrapper sends.
func TestRPCParams_FakeRPC(t *testing.T) {
	var mu sync.Mutex
	var got []string
	rt := fakeRPC(t, func(method, params string) (string, string) {
		mu.Lock()
		got = append(got, method+" "+params)
		mu.Unlock()
		return `null`, `null`
	})
	last := func() string {
		mu.Lock()
		defer mu.Unlock()
		return got[len(got)-1]
	}

	const addrStr = "bcrt1qvhadhnxjjeczwgm7y54m2dplur6q2895gtnthl"
	addr, err := btcutil.DecodeAddress(addrStr, &chaincfg.RegressionNetParams)
	if err != nil {
		t.Fatal(err)
	}
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{})
	tx.AddTxOut(wire.NewTxOut(0, []byte{0x6a}))
	txh, _ := txHex(tx)
	var hash chainhash.Hash
	lockTime := int64(5)

	cases := []struct {
		call func()
		want string
	}{
		{func() { _, _ = rt.TestMempoolAccept(tx) }, `testmempoolaccept [["` + txh + `"],0]`},
		{func() { _, _ = rt.CreateRawTransaction(nil, map[btcutil.Address]btcutil.Amount{addr: 100_000}, nil) },
			`createrawtransaction [[],{"` + addrStr + `":0.001}]`},
		{func() {
			_, _ = rt.CreateRawTransaction([]btcjson.TransactionInput{{Txid: "ab", Vout: 1}}, nil, &lockTime)
		}, `createrawtransaction [[{"txid":"ab","vout":1}],{},5]`},
		{func() { _, _ = rt.FundRawTransaction(tx, nil) }, `fundrawtransaction ["` + txh + `",{}]`},
		{func() { _, _ = rt.SendToAddress(addrStr, 100_000) }, `sendtoaddress ["` + addrStr + `",0.001]`},
		{func() { _ = rt.Warp(3, addrStr) }, `generatetoaddress [3,"` + addrStr + `"]`},
		{func() { _, _ = rt.GetBlock(&hash) }, `getblock ["` + hash.String() + `",0]`},
		{func() { _, _ = rt.GetBlockVerbose(&hash) }, `getblock ["` + hash.String() + `",1]`},
		{func() { _, _ = rt.GetBlockHeader(&hash) }, `getblockheader ["` + hash.String() + `",false]`},
		{func() { _, _ = rt.GetBlockTemplate(nil) }, `getblocktemplate []`},
		{func() {
			_, _ = rt.GetBlockTemplate(&btcjson.TemplateRequest{Mode: "template", Rules: []string{"segwit"}})
		}, `getblocktemplate [{"mode":"template","rules":["segwit"]}]`},
		{func() { _, _ = rt.GetTxOut(&hash, 2, true) }, `gettxout ["` + hash.String() + `",2,true]`},
		{func() { _, _ = rt.CreateWallet("w") }, `createwallet ["w"]`},
		{func() { _ = rt.UnloadWallet("w") }, `unloadwallet ["w"]`},
		{func() { _ = rt.AddNode("127.0.0.1:1") }, `addnode ["127.0.0.1:1","add"]`},
		{func() { _ = rt.InvalidateBlock(&hash) }, `invalidateblock ["` + hash.String() + `"]`},
	}
	for _, c := range cases {
		c.call()
		if g := last(); g != c.want {
			t.Errorf("sent %s\nwant %s", g, c.want)
		}
	}
}

// TestEnsureWallet_FakeRPC walks EnsureWallet's branches using the Core v30
// error codes: -35 for an already-loaded wallet, -18 for a missing one, and
// the generic -4 (with "already exists") for createwallet on an existing one.
func TestEnsureWallet_FakeRPC(t *testing.T) {
	const (
		ok          = `null`
		notFound    = `{"code":-18,"message":"Wallet file verification failed. Path does not exist."}`
		loaded      = `{"code":-35,"message":"Wallet \"w\" is already loaded."}`
		exists      = `{"code":-4,"message":"Wallet file verification failed. Database already exists."}`
		otherWallet = `{"code":-4,"message":"Wallet file verification failed. Something else."}`
	)
	cases := []struct {
		name    string
		replies []string // error JSON for each successive call
		want    []string // methods called
		wantErr bool
	}{
		{"loads", []string{ok}, []string{"loadwallet"}, false},
		{"already loaded", []string{loaded}, []string{"loadwallet"}, false},
		{"creates", []string{notFound, ok}, []string{"loadwallet", "createwallet"}, false},
		{"create races existing", []string{notFound, exists, ok},
			[]string{"loadwallet", "createwallet", "loadwallet"}, false},
		{"create races concurrent load", []string{notFound, exists, loaded},
			[]string{"loadwallet", "createwallet", "loadwallet"}, false},
		{"create races load fails", []string{notFound, exists, notFound},
			[]string{"loadwallet", "createwallet", "loadwallet"}, true},
		{"create fails", []string{notFound, otherWallet}, []string{"loadwallet", "createwallet"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			var methods []string
			rt := fakeRPC(t, func(method, _ string) (string, string) {
				mu.Lock()
				defer mu.Unlock()
				methods = append(methods, method)
				e := c.replies[len(methods)-1]
				if e == ok {
					return `{"name":"w"}`, `null`
				}
				return `null`, e
			})
			err := rt.EnsureWallet("w")
			if (err != nil) != c.wantErr {
				t.Errorf("EnsureWallet err = %v, wantErr %v", err, c.wantErr)
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(methods, c.want) {
				t.Errorf("called %v, want %v", methods, c.want)
			}
		})
	}
}

// TestRPC_MaxConnsPerHost checks concurrent RPCs on one node never have more
// than 8 requests in flight, and none are dropped.
func TestRPC_MaxConnsPerHost(t *testing.T) {
	var inFlight, peak atomic.Int32
	rt := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		_, _ = io.WriteString(w, `{"result":1,"error":null,"id":1}`)
	})
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for range 32 {
		wg.Go(func() {
			if _, err := rt.GetBlockCount(); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("GetBlockCount: %v", err)
	}
	if p := peak.Load(); p > 8 {
		t.Errorf("peak in-flight requests = %d, want at most 8", p)
	}
}

// TestRPC_NoDialAfterStop checks a stopped connection neither sends a
// request nor dials a new socket.
func TestRPC_NoDialAfterStop(t *testing.T) {
	var hits atomic.Int32
	rt := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, `{"result":1,"error":null,"id":1}`)
	})
	e, err := rt.endpoint("/")
	if err != nil {
		t.Fatal(err)
	}
	rt.disconnectClient()
	if _, err := e.rawRPC(context.Background(), "getblockcount"); !errors.Is(err, ErrNotConnected) {
		t.Errorf("rawRPC after stop: got %v, want ErrNotConnected", err)
	}
	if _, _, err := e.requestContext(context.Background()); !errors.Is(err, ErrNotConnected) {
		t.Errorf("requestContext after stop: got %v, want ErrNotConnected", err)
	}
	req, _ := http.NewRequest(http.MethodPost, e.url, nil)
	if _, err := e.client.Do(req); !errors.Is(err, ErrNotConnected) {
		t.Errorf("Do after stop: got %v, want ErrNotConnected from dial", err)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("server saw %d requests after stop, want 0", n)
	}
}

// TestIsRunning_RetriesConnectionReset checks IsRunning retries once when
// the server resets the connection before sending a response.
func TestIsRunning_RetriesConnectionReset(t *testing.T) {
	var hits atomic.Int32
	rt := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			_ = conn.(*net.TCPConn).SetLinger(0) // close with RST
			_ = conn.Close()
			return
		}
		_, _ = io.WriteString(w, `{"result":1,"error":null,"id":1}`)
	})
	if running, err := rt.IsRunning(); !running || err != nil {
		t.Errorf("IsRunning = %v, %v; want true, nil", running, err)
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("server saw %d requests, want 2", n)
	}
}

// TestIsRunning_RPCErrorWithEOF checks an RPC error whose message contains
// "EOF" is returned, not retried or taken for a dropped connection.
func TestIsRunning_RPCErrorWithEOF(t *testing.T) {
	var hits atomic.Int32
	rt := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"result":null,"error":{"code":-1,"message":"unexpected EOF"},"id":1}`)
	})
	running, err := rt.IsRunning()
	var rpcErr *btcjson.RPCError
	if running || !errors.As(err, &rpcErr) {
		t.Errorf("IsRunning = %v, %v; want false and an RPC error", running, err)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server saw %d requests, want 1", n)
	}
}

// TestIsRunning_StatusBodyTimeout checks a 403 whose body read hits
// defaultRPCTimeout is returned as the HTTP error, not as "not running". It
// changes a package variable, so it doesn't run in parallel.
func TestIsRunning_StatusBodyTimeout(t *testing.T) {
	saved := defaultRPCTimeout
	defaultRPCTimeout = 200 * time.Millisecond
	t.Cleanup(func() { defaultRPCTimeout = saved })
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	rt := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = buf.WriteString("HTTP/1.1 403 Forbidden\r\nContent-Length: 100\r\n\r\npartial")
		_ = buf.Flush()
		<-done
	})
	running, err := rt.IsRunningContext(context.Background())
	var statusErr *httpStatusError
	if running || !errors.As(err, &statusErr) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("IsRunningContext = %v, %v; want false and an HTTP 403 error wrapping DeadlineExceeded", running, err)
	}
}

// TestNilArgs_Unstarted checks that nil transactions and addresses fail
// argument validation before any RPC, so an unstarted Regtest neither panics
// nor reports ErrNotConnected.
func TestNilArgs_Unstarted(t *testing.T) {
	rt, err := New(&Config{BinaryPath: os.Args[0], Host: "127.0.0.1:20000"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	validTx := wire.NewMsgTx(2)
	validTx.AddTxOut(wire.NewTxOut(1000, []byte{0x51}))
	cases := []struct {
		name string
		call func() error
	}{
		{"BroadcastTransaction", func() error { _, err := rt.BroadcastTransaction(nil); return err }},
		{"TestMempoolAccept nil", func() error { _, err := rt.TestMempoolAccept(nil); return err }},
		{"TestMempoolAccept second nil", func() error { _, err := rt.TestMempoolAccept(validTx, nil); return err }},
		{"CreateRawTransaction", func() error {
			_, err := rt.CreateRawTransaction(nil, map[btcutil.Address]btcutil.Amount{nil: 1000}, nil)
			return err
		}},
		{"CreateRawTransaction typed nil", func() error {
			var addr *btcutil.AddressPubKeyHash
			_, err := rt.CreateRawTransaction(nil, map[btcutil.Address]btcutil.Amount{addr: 1000}, nil)
			return err
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.call()
			if err == nil || errors.Is(err, ErrNotConnected) || !strings.Contains(err.Error(), "must not be nil") {
				t.Errorf("err = %v, want a nil-argument error", err)
			}
		})
	}
}

// TestWarpTime_RoundsUp_FakeRPC checks that WarpTime sets the mock time to
// the MTP plus duration rounded up to whole seconds.
func TestWarpTime_RoundsUp_FakeRPC(t *testing.T) {
	const mtp = 1_700_000_000
	miner, err := btcutil.NewAddressWitnessPubKeyHash(make([]byte, 20), &chaincfg.RegressionNetParams)
	if err != nil {
		t.Fatalf("NewAddressWitnessPubKeyHash: %v", err)
	}
	cases := []struct {
		d    time.Duration
		want int64
	}{
		{500 * time.Millisecond, mtp + 1},
		{1500 * time.Millisecond, mtp + 2},
		{2 * time.Second, mtp + 2},
		{time.Nanosecond, mtp + 1},
	}
	for _, c := range cases {
		t.Run(c.d.String(), func(t *testing.T) {
			var mu sync.Mutex
			var mock string
			rt := fakeRPC(t, func(method, params string) (string, string) {
				mu.Lock()
				defer mu.Unlock()
				switch method {
				case "getblockchaininfo":
					return fmt.Sprintf(`{"mediantime":%d}`, mtp), `null`
				case "setmocktime":
					mock = params
				}
				return `null`, `null`
			})
			if _, err := rt.WarpTime(c.d, miner.EncodeAddress()); err != nil {
				t.Fatalf("WarpTime: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if want := fmt.Sprintf("[%d]", c.want); mock != want {
				t.Errorf("setmocktime params = %s, want %s", mock, want)
			}
		})
	}
}

// TestWarpTime_CapFakeRPC checks that a target at the uint32 block-time cap
// fails before setmocktime: the blocks after the MTP reaches target would need
// target+1, which overflows.
func TestWarpTime_CapFakeRPC(t *testing.T) {
	miner, err := btcutil.NewAddressWitnessPubKeyHash(make([]byte, 20), &chaincfg.RegressionNetParams)
	if err != nil {
		t.Fatalf("NewAddressWitnessPubKeyHash: %v", err)
	}
	var mu sync.Mutex
	var methods []string
	rt := fakeRPC(t, func(method, _ string) (string, string) {
		mu.Lock()
		defer mu.Unlock()
		methods = append(methods, method)
		if method == "getblockchaininfo" {
			return fmt.Sprintf(`{"mediantime":%d}`, maxBlockTime-1), `null`
		}
		return `null`, `null`
	})
	if _, err := rt.WarpTime(time.Second, miner.EncodeAddress()); err == nil {
		t.Fatal("WarpTime accepted target == maxBlockTime")
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(methods, []string{"getblockchaininfo"}) {
		t.Errorf("called %v, want only getblockchaininfo", methods)
	}
}
