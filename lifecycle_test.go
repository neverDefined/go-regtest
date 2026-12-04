package regtest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Test_CheckDataDir pins the directories Start refuses to delete. Nothing is
// deleted here.
func Test_CheckDataDir(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	refused := []string{"/", ".", "..", "./", wd, filepath.Dir(wd)}
	if home, err := os.UserHomeDir(); err == nil {
		refused = append(refused, home)
	}
	for _, d := range refused {
		if _, err := checkDataDir(d); err == nil {
			t.Errorf("checkDataDir(%q) should refuse", d)
		}
	}
	allowed := []string{"./bitcoind_regtest", "sub/dir", filepath.Join(t.TempDir(), "node")}
	for _, d := range allowed {
		abs, err := checkDataDir(d)
		if err != nil {
			t.Errorf("checkDataDir(%q): %v", d, err)
		}
		if !filepath.IsAbs(abs) {
			t.Errorf("checkDataDir(%q) = %q, want an absolute path", d, abs)
		}
	}
	if _, err := New(&Config{DataDir: "."}); err == nil {
		t.Error(`New should reject DataDir "."`)
	}
}

// Test_Stop_NeverStarted_KeepsDataDir checks Stop on an instance that never
// started leaves an existing directory alone.
func Test_Stop_NeverStarted_KeepsDataDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	keep := filepath.Join(dir, "keep")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	rt, err := New(&Config{BinaryPath: os.Args[0], Host: "127.0.0.1:19840", DataDir: dir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("Stop deleted a directory it did not create: %v", err)
	}
}

// Test_ExtraArgs_DaemonOverridden checks -daemon in ExtraArgs can't detach
// bitcoind from the process that Stop manages.
func Test_ExtraArgs_DaemonOverridden(t *testing.T) {
	t.Parallel()
	requireBitcoind(t)
	rt, err := New(&Config{
		Host:      "127.0.0.1:19850",
		DataDir:   filepath.Join(t.TempDir(), "d"),
		ExtraArgs: []string{"-daemon=1", "-daemonwait=1"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = rt.Stop() })
	if err := rt.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if running, _ := rt.IsRunning(); running {
		t.Error("bitcoind still running after Stop: -daemon escaped process management")
	}
}

// Test_Stop_OutputHolderDoesNotBlock checks Stop returns promptly even when a
// command bitcoind spawned keeps its stdout open after bitcoind exits. The
// sleep runs in the background: bitcoind waits for -shutdownnotify commands
// themselves, but not for what they leave running.
func Test_Stop_OutputHolderDoesNotBlock(t *testing.T) {
	t.Parallel()
	requireBitcoind(t)
	rt, err := New(&Config{
		Host:      "127.0.0.1:19860",
		DataDir:   filepath.Join(t.TempDir(), "d"),
		ExtraArgs: []string{"-shutdownnotify=sleep 60 &"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := rt.Start(); err != nil {
		if strings.Contains(err.Error(), "shutdownnotify") {
			t.Skipf("bitcoind lacks -shutdownnotify: %v", err)
		}
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = rt.Stop() })

	start := time.Now()
	if err := rt.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("Stop took %s; it waited for the -shutdownnotify child", d)
	}
}

// Test_StartContext_ExpiresWhileWaitingForLock checks a StartContext whose
// context is cancelled while another lifecycle call holds the lock does not
// touch the data dir or launch bitcoind. The sentinel file would be deleted
// by Start's data-dir reset if the post-lock check were missing.
func Test_StartContext_ExpiresWhileWaitingForLock(t *testing.T) {
	t.Parallel()
	requireBitcoind(t)
	dataDir := filepath.Join(t.TempDir(), "d")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(dataDir, "sentinel")
	if err := os.WriteFile(sentinel, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rt, err := New(&Config{Host: "127.0.0.1:19870", DataDir: dataDir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Stop() })

	waiting := make(chan struct{})
	rt.hookBeforeStartLock = func() { close(waiting) }

	rt.mu.Lock()
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- rt.StartContext(ctx) }()
	<-waiting // past the entry check, about to wait for the lock
	cancel()
	rt.mu.Unlock()

	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("want Canceled, got %v", err)
	}
	if rt.proc != nil {
		t.Error("bitcoind was launched after the context was cancelled")
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Errorf("data dir was reset after the context was cancelled: %v", err)
	}
}

// Test_ListenDisabled pins bitcoind-compatible parsing of -listen/-nolisten.
func Test_ListenDisabled(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{nil, false},
		{[]string{"-listen=0"}, true},
		{[]string{"-listen=false"}, true},
		{[]string{"-listen=no"}, true},
		{[]string{"--listen=0"}, true},
		{[]string{"-nolisten"}, true},
		{[]string{"-nolisten=1"}, true},
		{[]string{"-nolisten=0"}, false},
		{[]string{"-listen"}, false},
		{[]string{"-listen=1"}, false},
		{[]string{"-listen=2"}, false},
		{[]string{"-listen=0", "-listen=2"}, false},
		{[]string{"-listen=1", "-nolisten"}, true},
		{[]string{"-listenonion=0"}, false},
		{[]string{"-listen= 1"}, false},
		{[]string{"-nolisten= 1"}, true},
		{[]string{"-listen=999999999999999999999999"}, false},
		{[]string{"-listen=00"}, true},
	}
	for _, tc := range cases {
		if got := listenDisabled(tc.args); got != tc.want {
			t.Errorf("listenDisabled(%q) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

// Test_RPCDefaultDeny pins when bitcoind denies users without a whitelist
// entry, which decides whether Start adds one for its probe.
func Test_RPCDefaultDeny(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{nil, false},
		{[]string{"-rpcwhitelist=user:getblockcount"}, true},
		{[]string{"-rpcwhitelist=user:getblockcount", "-rpcwhitelistdefault=0"}, false},
		{[]string{"-rpcwhitelistdefault=1"}, true},
		{[]string{"-norpcwhitelistdefault=0"}, true},
		{[]string{"-rpcwhitelist=user:getblockcount", "-norpcwhitelist"}, false},
		{[]string{"-norpcwhitelist", "-rpcwhitelist=user:getblockcount"}, true},
	}
	for _, tc := range cases {
		if got := rpcDefaultDeny(tc.args); got != tc.want {
			t.Errorf("rpcDefaultDeny(%q) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

// Test_Start_RPCOptionsKeepProbeWorking checks ExtraArgs that restrict RPC
// auth or methods don't break readiness.
func Test_Start_RPCOptionsKeepProbeWorking(t *testing.T) {
	t.Parallel()
	requireBitcoind(t)
	cases := []struct {
		name  string
		extra []string
		// userAllowed: whether the caller's config lets Config.User call
		// getblockcount. Start must not change that either way.
		userAllowed bool
	}{
		{"whitelist", []string{"-rpcwhitelist=user:getblockcount,getblockchaininfo"}, true},
		{"whitelist default", []string{"-rpcwhitelistdefault=1"}, false},
		{"negated default", []string{"-norpcwhitelistdefault=0"}, false},
		{"cleared whitelist", []string{"-rpcwhitelist=user:getblockcount", "-norpcwhitelist"}, true},
		{"norpcauth", []string{"-norpcauth"}, true},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt, err := New(&Config{
				Host:      fmt.Sprintf("127.0.0.1:%d", 19942+2*i),
				DataDir:   filepath.Join(t.TempDir(), "d"),
				ExtraArgs: tc.extra,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := rt.StartContext(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			t.Cleanup(func() { _ = rt.Stop() })
			if err := rt.HealthCheckContext(ctx); (err == nil) != tc.userAllowed {
				t.Errorf("Config user getblockcount: err=%v, want allowed=%v", err, tc.userAllowed)
			}
		})
	}
}

// Test_CheckDataDir_SymlinkedParent checks a path that reaches the working
// directory through a symlinked parent is refused. Nothing is deleted.
func Test_CheckDataDir_SymlinkedParent(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "work")
	repo := filepath.Join(work, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(work, alias); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repo); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })

	for _, d := range []string{filepath.Join(alias, "repo"), alias} {
		if _, err := checkDataDir(d); err == nil {
			t.Errorf("checkDataDir(%q) should refuse: it resolves to the working directory or a parent", d)
		}
	}
	if _, err := checkDataDir(filepath.Join(alias, "repo", "node")); err != nil {
		t.Errorf("a child of the working directory should be allowed: %v", err)
	}
}

// Test_BitcoindArgs pins flags that process management depends on.
func Test_BitcoindArgs(t *testing.T) {
	rt, err := New(&Config{BinaryPath: os.Args[0], Host: "127.0.0.1:19890", ExtraArgs: []string{"-daemon=1"}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	probe, err := newStartProbe()
	if err != nil {
		t.Fatal(err)
	}
	args := rt.bitcoindArgs("/data", probe)
	n := len(args)
	if n < 2 || args[n-2] != "-daemon=0" || args[n-1] != "-daemonwait=0" {
		t.Errorf("args must end with -daemon=0 -daemonwait=0 so they override ExtraArgs, got %v", args[n-2:])
	}
	want := []string{"-rpcport=19890", "-bind=127.0.0.1:19891", "-listenonion=0", "-datadir=/data", probe.rpcauthArg()}
	for _, a := range args {
		if strings.HasSuffix(a, "=onion") {
			t.Errorf("unexpected Tor listener bind %s", a)
		}
	}
	for _, w := range want {
		found := false
		for _, a := range args {
			found = found || a == w
		}
		if !found {
			t.Errorf("missing %s in %v", w, args)
		}
	}

	// bitcoind refuses -bind together with -listen=0.
	noListen, err := New(&Config{BinaryPath: os.Args[0], Host: "127.0.0.1:19890", ExtraArgs: []string{"-listen=0"}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, a := range noListen.bitcoindArgs("/data", probe) {
		if strings.HasPrefix(a, "-bind=") {
			t.Errorf("-bind must be omitted with -listen=0, got %s", a)
		}
	}
}

// Test_StartProbe_IdentifiesNode checks the readiness probe accepts only the
// node launched with that probe's credential, even when another instance
// shares the same port and Config.User/Pass.
func Test_StartProbe_IdentifiesNode(t *testing.T) {
	t.Parallel()
	requireBitcoind(t)
	rt, err := New(&Config{Host: "127.0.0.1:19900", DataDir: filepath.Join(t.TempDir(), "a")})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ours, err := newStartProbe()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(rt.dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	p, err := startProcess(rt.bitcoindPath, rt.bitcoindArgs(rt.dataDir, ours))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.kill)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := rt.waitReady(ctx, p, ours); err != nil {
		t.Fatalf("waitReady with the launch probe: %v", err)
	}

	other, err := newStartProbe()
	if err != nil {
		t.Fatal(err)
	}
	client, err := rt.probeClient(other)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown()
	if rt.rpcReady(ctx, client) {
		t.Error("a node must reject another Start's probe credential")
	}
}

// Test_Start_LoggingAndListenOptions checks ExtraArgs that change logging or
// turn off listening still start: readiness must not depend on either.
func Test_Start_LoggingAndListenOptions(t *testing.T) {
	t.Parallel()
	requireBitcoind(t)
	cases := []struct {
		name  string
		port  int
		extra []string
	}{
		{"nodebuglogfile", 19922, []string{"-nodebuglogfile"}},
		{"external log", 19924, []string{"-debuglogfile=" + filepath.Join(t.TempDir(), "node.log")}},
		{"listen disabled", 19926, []string{"-listen=0"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt, err := New(&Config{
				Host:      fmt.Sprintf("127.0.0.1:%d", tc.port),
				DataDir:   filepath.Join(t.TempDir(), "d"),
				ExtraArgs: tc.extra,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if err := rt.Start(); err != nil {
				t.Fatalf("Start: %v", err)
			}
			t.Cleanup(func() { _ = rt.Stop() })
			if err := rt.HealthCheck(); err != nil {
				t.Errorf("HealthCheck: %v", err)
			}
		})
	}
}

func Test_IsConnRefusedErr(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("dial tcp 127.0.0.1:18443: connect: connection refused"), true},
		{errors.New("dial tcp 127.0.0.1:18443: connect: connection reset by peer"), true},
		{errors.New("lookup nope.invalid: no such host"), true},
		{errors.New("unexpected EOF"), true},
		{errors.New("401 Unauthorized"), false},
	}
	for _, tc := range cases {
		if got := isConnRefusedErr(tc.err); got != tc.want {
			t.Errorf("isConnRefusedErr(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// Test_IsRunningContext covers IsRunningContext's error, timeout,
// cancellation and connection-drop paths without launching bitcoind.
func Test_IsRunningContext(t *testing.T) {
	t.Parallel()

	newTarget := func(t *testing.T, host string) *Regtest {
		t.Helper()
		rt, err := New(&Config{
			BinaryPath: os.Args[0],
			Host:       host,
			DataDir:    filepath.Join(t.TempDir(), "d"),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return rt
	}

	t.Run("cancelled closed port", func(t *testing.T) {
		t.Parallel()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		host := ln.Addr().String()
		_ = ln.Close()

		rt := newTarget(t, host)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		running, err := rt.IsRunningContext(ctx)
		if running || !errors.Is(err, context.Canceled) {
			t.Errorf("got (%v, %v), want (false, context.Canceled)", running, err)
		}
	})

	t.Run("cancelled in flight", func(t *testing.T) {
		t.Parallel()
		hit := make(chan struct{}, 1)
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case hit <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(func() {
			close(release)
			srv.Close()
		})

		rt := newTarget(t, srv.Listener.Addr().String())
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-hit
			cancel()
		}()
		running, err := rt.IsRunningContext(ctx)
		if running || !errors.Is(err, context.Canceled) {
			t.Errorf("got (%v, %v), want (false, context.Canceled)", running, err)
		}
	})

	t.Run("deadline exceeded", func(t *testing.T) {
		t.Parallel()
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(func() {
			close(release)
			srv.Close()
		})

		rt := newTarget(t, srv.Listener.Addr().String())
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		running, err := rt.IsRunningContext(ctx)
		if running || err != nil {
			t.Errorf("got (%v, %v), want (false, nil)", running, err)
		}
	})

	t.Run("auth error", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
		}))
		t.Cleanup(srv.Close)

		rt := newTarget(t, srv.Listener.Addr().String())
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		running, err := rt.IsRunningContext(ctx)
		if running || err == nil {
			t.Errorf("got (%v, %v), want (false, non-nil error)", running, err)
		}
	})

	t.Run("eof on body", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if h, ok := w.(http.Hijacker); ok {
				if conn, _, err := h.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		}))
		t.Cleanup(srv.Close)

		rt := newTarget(t, srv.Listener.Addr().String())
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		running, err := rt.IsRunningContext(ctx)
		if running || err != nil {
			t.Errorf("got (%v, %v), want (false, nil)", running, err)
		}
	})

	t.Run("running", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"result":0,"error":null,"id":1}`))
		}))
		t.Cleanup(srv.Close)

		rt := newTarget(t, srv.Listener.Addr().String())
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		running, err := rt.IsRunningContext(ctx)
		if !running || err != nil {
			t.Errorf("got (%v, %v), want (true, nil)", running, err)
		}
	})
}

// Test_ShutdownProcess_KillsOnExpiredContext checks shutdownProcess kills a
// child that ignores SIGTERM once ctx expires, and is a no-op once exited.
func Test_ShutdownProcess_KillsOnExpiredContext(t *testing.T) {
	t.Parallel()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	// SIG_IGN is preserved across exec, so sleep replaces sh with no
	// grandchild holding stdout open.
	p, err := startProcess(sh, []string{"-c", "trap '' TERM; echo ready; exec sleep 60"})
	if err != nil {
		t.Fatalf("startProcess: %v", err)
	}
	t.Cleanup(p.kill)

	deadline := time.Now().Add(5 * time.Second)
	for p.output.lastLines(1) != "ready" {
		if p.exited() {
			t.Fatalf("child exited early: %v (%s)", p.err, p.output.lastLines(10))
		}
		if time.Now().After(deadline) {
			t.Fatalf("child did not become ready; output: %q", p.output.lastLines(10))
		}
		time.Sleep(5 * time.Millisecond)
	}

	rt := &Regtest{}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	rt.shutdownProcess(ctx, p)

	if !p.exited() {
		t.Fatal("process still running after shutdownProcess timed out")
	}
	if p.err == nil {
		t.Error("expected non-nil exit error from SIGKILL")
	}

	// Calling shutdownProcess on an already-exited process is a no-op.
	rt.shutdownProcess(context.Background(), p)
}
