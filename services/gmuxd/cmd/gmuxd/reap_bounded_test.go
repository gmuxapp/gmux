package main

// reap_bounded_test.go: a runner that accepts a connection and never answers
// must not wedge the daemon. The orphan reaper runs at startup (before the
// first view, the TCP listener and the triggers) and on every discovery pass,
// over a transport with no deadline of its own.

import (
	"context"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gmuxapp/gmux/services/gmuxd/internal/centralstore"
	"github.com/gmuxapp/gmux/services/gmuxd/internal/sessioncoord"
	"github.com/gmuxapp/gmux/services/gmuxd/internal/snapshot/wire"
)

// startWedgedRunner listens at path, accepts every connection and never
// answers, the way a SIGSTOPped or deadlocked runner looks from outside.
func startWedgedRunner(t *testing.T, path string) string {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen %s: %v", path, err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return path
}

func TestOrphanReapingIsBoundedPerRunner(t *testing.T) {
	const (
		session = centralstore.SessionID("172idosy")
		budget  = 500 * time.Millisecond
		// Generous next to the budget: the fixed code finishes in roughly
		// one budget per wedged endpoint. The unbounded code never finishes
		// and fails here instead of hanging the test binary.
		guard = 10 * time.Second
	)
	dir := reapSocketDir(t)
	store, err := centralstore.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	installed := startProtocolRunner(t, dir, "1r6zxosb.sock", session, false)
	// Sorted before the orphans below, so an unbounded probe of it would
	// also starve them.
	wedged := startWedgedRunner(t, filepath.Join(dir, "10000000.sock"))

	var epMu sync.Mutex
	endpoints := []string{installed.ep, wedged}
	setEndpoints := func(eps ...string) { epMu.Lock(); endpoints = eps; epMu.Unlock() }
	var reported []string
	var repMu sync.Mutex
	boot, err := newBootstrap(BootstrapConfig{ComposeMinInterval: -1,
		Store: store, Runners: productionRunnerClient{}, Control: productionRunnerControl{},
		Spawner: bootstrapSpawner{}, Reconciler: bootstrapReconciler{}, Converter: &wire.Converter{},
		Endpoints: EndpointSourceFunc(func(context.Context) ([]string, error) {
			epMu.Lock()
			defer epMu.Unlock()
			return append([]string(nil), endpoints...), nil
		}),
		Errors: sessioncoord.ErrorSinkFunc(func(_ context.Context, err error) {
			repMu.Lock()
			reported = append(reported, err.Error())
			repMu.Unlock()
		}),
		Clock:        func() centralstore.UnixMillis { return 100 },
		RunnerBudget: budget, ConvergeDeadline: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(boot.Close)

	// Convergence already bounds each registration: the wedged endpoint is
	// abandoned and the protocol runner is installed.
	eps, err := boot.Converge(context.Background())
	if err != nil {
		t.Fatalf("Converge: %v", err)
	}
	if snap := boot.Registry.Snapshot(); len(snap) != 1 || snap[0].SessionID != session {
		t.Fatalf("expected one installed generation for %s, got %+v", session, snap)
	}

	// A slow but valid orphan: a second runner claiming the installed
	// session, whose /meta answer is held for well under the budget. It must
	// still be classified and reaped, after the wedged endpoint.
	slowOrphan := func(name string) *protocolRunner {
		r := startProtocolRunner(t, dir, name, session, false)
		// afterMeta is one-shot; re-arm it so every /meta (registration
		// and reap probe alike) is slow.
		var slow func()
		slow = func() { time.Sleep(budget / 5); r.afterMeta = slow }
		r.afterMeta = slow
		return r
	}

	t.Run("startup", func(t *testing.T) {
		orphan := slowOrphan("1si1fsnc.sock")
		ctx, cancel := context.WithTimeout(context.Background(), guard)
		defer cancel()
		started := time.Now()
		if err := boot.StartPostConvergence(ctx, append(eps, orphan.ep)); err != nil {
			t.Fatalf("StartPostConvergence with a wedged runner after %v: %v", time.Since(started), err)
		}
		select {
		case <-boot.firstPair:
		default:
			t.Fatal("startup finished without publishing the first view")
		}
		if !orphan.reaped.Load() {
			t.Fatal("the slow orphan behind the wedged runner was not reaped")
		}
	})

	t.Run("periodic scan", func(t *testing.T) {
		orphan := slowOrphan("1si1fsnd.sock")
		setEndpoints(installed.ep, wedged, orphan.ep)
		ctx, cancel := context.WithTimeout(context.Background(), guard)
		defer cancel()
		started := time.Now()
		if err := boot.Scan(ctx); err != nil {
			t.Fatalf("Scan with a wedged runner after %v: %v", time.Since(started), err)
		}
		if ctx.Err() != nil {
			t.Fatalf("Scan ran into the %v guard: an unbounded runner call held it", guard)
		}
		if !orphan.reaped.Load() {
			t.Fatal("the slow orphan behind the wedged runner was not reaped")
		}
	})

	// The installed runner was never disturbed.
	if installed.reaped.Load() || installed.killCalls.Load() != 0 {
		t.Fatal("the installed runner was addressed by the reaper")
	}
}
