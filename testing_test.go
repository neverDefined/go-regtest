package regtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// requireBitcoind skips (or, under CI, fails) a parent test up front, so
// skipped StartT subtests don't leave the parent asserting on nothing.
func requireBitcoind(t *testing.T) {
	t.Helper()
	if _, err := resolveBitcoind(""); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal(err)
		}
		t.Skip(err)
	}
}

func Test_StartT(t *testing.T) {
	t.Parallel()
	rt := StartT(t, nil)
	if err := rt.HealthCheck(); err != nil {
		t.Fatalf("HealthCheck: %v", err)
	}
	if got := rt.Config().Host; got == DefaultConfig().Host {
		t.Errorf("StartT should pick its own ports, got the default %s", got)
	}
}

// Test_StartT_ParallelNodes starts several nodes at once and checks they all
// come up on distinct ports.
func Test_StartT_ParallelNodes(t *testing.T) {
	t.Parallel()
	requireBitcoind(t)
	const n = 4
	hosts := make(chan string, n)
	t.Run("group", func(t *testing.T) {
		for i := 0; i < n; i++ {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				rt := StartT(t, nil)
				if err := rt.HealthCheck(); err != nil {
					t.Fatalf("HealthCheck: %v", err)
				}
				hosts <- rt.Config().Host
			})
		}
	})
	close(hosts)
	seen := map[string]bool{}
	for h := range hosts {
		if seen[h] {
			t.Errorf("two nodes got the same host %s", h)
		}
		seen[h] = true
	}
	if len(seen) != n {
		t.Errorf("expected %d running nodes, got %d", n, len(seen))
	}
}

// Test_StartT_StopsAtCleanup checks the node is gone once its test finishes.
func Test_StartT_StopsAtCleanup(t *testing.T) {
	t.Parallel()
	requireBitcoind(t)
	var host string
	t.Run("inner", func(t *testing.T) {
		host = StartT(t, nil).Config().Host
	})
	probe, err := New(&Config{Host: host})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	running, err := probe.IsRunning()
	if err != nil {
		t.Fatalf("IsRunning: %v", err)
	}
	if running {
		t.Errorf("node at %s still running after its test finished", host)
	}
}

// Test_StartT_UsesConfig checks that fields other than Host and DataDir are
// passed through.
func Test_StartT_UsesConfig(t *testing.T) {
	t.Parallel()
	rt := StartT(t, &Config{ExtraArgs: []string{"-debug=mempool"}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw, err := rt.rawRPC(ctx, "logging")
	if err != nil {
		t.Fatalf("logging: %v", err)
	}
	var categories map[string]bool
	if err := json.Unmarshal(raw, &categories); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !categories["mempool"] {
		t.Errorf("ExtraArgs not applied: mempool logging is off")
	}
}

// fakeTB records Skipf/Fatalf instead of ending the test.
type fakeTB struct {
	testing.TB
	ctx            context.Context
	skipped, fatal bool
	fatalMsg       string
}

func (f *fakeTB) Helper()              {}
func (f *fakeTB) Skipf(string, ...any) { f.skipped = true }
func (f *fakeTB) Fatalf(format string, args ...any) {
	f.fatal = true
	f.fatalMsg = fmt.Sprintf(format, args...)
}
func (f *fakeTB) Context() context.Context {
	if f.ctx != nil {
		return f.ctx
	}
	return f.TB.Context()
}

// Test_StartT_MissingBinary checks StartT skips without bitcoind, but fails
// when the CI environment variable is set.
func Test_StartT_MissingBinary(t *testing.T) {
	cfg := &Config{BinaryPath: "/nonexistent/go-regtest/bitcoind"}

	t.Setenv("CI", "")
	local := &fakeTB{TB: t}
	if rt := StartT(local, cfg); rt != nil || !local.skipped || local.fatal {
		t.Errorf("without CI: want skip, got rt=%v skipped=%v fatal=%v", rt, local.skipped, local.fatal)
	}

	t.Setenv("CI", "true")
	ci := &fakeTB{TB: t}
	if rt := StartT(ci, cfg); rt != nil || ci.skipped || !ci.fatal {
		t.Errorf("with CI: want fatal, got rt=%v skipped=%v fatal=%v", rt, ci.skipped, ci.fatal)
	}
}

func Test_ReservePorts(t *testing.T) {
	a, err := reservePorts()
	if err != nil {
		t.Fatal(err)
	}
	b, err := reservePorts()
	if err != nil {
		t.Fatal(err)
	}
	if d := a - b; d > -2 && d < 2 {
		t.Errorf("ranges overlap: %d and %d", a, b)
	}
}

// Test_StartT_CancelledContext checks StartT passes tb.Context() to
// StartContext so a cancelled test aborts startup promptly.
func Test_StartT_CancelledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ftb := &fakeTB{TB: t, ctx: ctx}
	cfg := &Config{BinaryPath: os.Args[0]}
	if rt := StartT(ftb, cfg); rt != nil || !ftb.fatal || ftb.skipped {
		t.Errorf("cancelled ctx: want fatal, got rt=%v skipped=%v fatal=%v", rt, ftb.skipped, ftb.fatal)
	}
	if !strings.Contains(ftb.fatalMsg, context.Canceled.Error()) {
		t.Errorf("fatal message = %q, want it to contain %q", ftb.fatalMsg, context.Canceled.Error())
	}
}

func Test_IsPortConflict(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err  error
		want bool
	}{
		{errors.New("RPC port 18443 is already in use"), true},
		{errors.New("Error: Unable to bind to 127.0.0.1:18444"), true},
		{errors.New("bitcoind exited during startup: exit status 1"), false},
		{errors.New(""), false},
	}
	for _, tc := range cases {
		if got := isPortConflict(tc.err); got != tc.want {
			t.Errorf("isPortConflict(%q) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func Test_RecentOutput(t *testing.T) {
	t.Parallel()
	rt := unstarted(t)
	if got := rt.recentOutput(10); got != "" {
		t.Errorf("stopped node: recentOutput = %q, want empty", got)
	}

	buf := newTailBuffer(1024)
	_, _ = buf.Write([]byte("line1\nline2\nline3\nline4\n"))
	rt.proc = &process{output: buf}
	if got := rt.recentOutput(2); got != "line3\nline4" {
		t.Errorf("recentOutput(2) = %q, want %q", got, "line3\nline4")
	}
	if got := rt.recentOutput(10); got != "line1\nline2\nline3\nline4" {
		t.Errorf("recentOutput(10) = %q, want %q", got, "line1\nline2\nline3\nline4")
	}
}

func Test_OverlapsHandedOut(t *testing.T) {
	t.Parallel()
	// Synthetic port outside the valid TCP range so it cannot collide with
	// concurrent reservePorts calls.
	const synthetic = 90000
	handedOutMu.Lock()
	handedOut[synthetic] = true
	defer func() {
		delete(handedOut, synthetic)
		handedOutMu.Unlock()
	}()

	for _, p := range []int{synthetic - 1, synthetic, synthetic + 1} {
		if !overlapsHandedOut(p) {
			t.Errorf("overlapsHandedOut(%d) = false, want true", p)
		}
	}
	for _, p := range []int{synthetic - 2, synthetic + 2} {
		if overlapsHandedOut(p) {
			t.Errorf("overlapsHandedOut(%d) = true, want false", p)
		}
	}
}
