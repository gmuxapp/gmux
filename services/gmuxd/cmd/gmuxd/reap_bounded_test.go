package main

// reap_bounded_test.go: a runner that accepts a connection and never answers
// must not wedge the daemon. The orphan reaper runs at startup (before the
// first view, the TCP listener and the triggers) and on every discovery pass,
// over a transport with no deadline of its own.

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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
		budget  = time.Second
		// Generous next to the budget: the fixed code finishes every pass in
		// at most two budgets (one stalled registration, one stalled reap
		// step). The unbounded code never finishes and fails here instead of
		// hanging the test binary.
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
	var reported, notices []string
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
		Notices: func(_ context.Context, msg string) {
			repMu.Lock()
			notices = append(notices, msg)
			repMu.Unlock()
		},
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

	// An orphan is a second runner claiming the installed session. metaDelay
	// holds every /meta answer (registration and reap probe alike).
	orphanWith := func(name string, metaDelay time.Duration) *protocolRunner {
		r := startProtocolRunner(t, dir, name, session, false)
		var slow func()
		slow = func() { time.Sleep(metaDelay); r.afterMeta = slow } // afterMeta is one-shot: re-arm
		r.afterMeta = slow
		return r
	}
	// A slow orphan answers well inside the budget. It must still be
	// classified and reaped, after the wedged endpoint.
	slowOrphan := func(name string) *protocolRunner { return orphanWith(name, budget/10) }
	noticesFor := func(ep, about string) int {
		repMu.Lock()
		defer repMu.Unlock()
		n := 0
		for _, m := range notices {
			if strings.Contains(m, ep) && strings.Contains(m, about) {
				n++
			}
		}
		return n
	}
	reapErrorsFor := func(ep string) []string {
		repMu.Lock()
		defer repMu.Unlock()
		var out []string
		for _, r := range reported {
			if strings.Contains(r, "reap of "+ep) {
				out = append(out, r)
			}
		}
		return out
	}
	scan := func(t *testing.T) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), guard)
		defer cancel()
		started := time.Now()
		if err := boot.Scan(ctx); err != nil {
			t.Fatalf("Scan after %v: %v", time.Since(started), err)
		}
		if ctx.Err() != nil {
			t.Fatalf("Scan ran into the %v guard: an unbounded runner call held it", guard)
		}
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
		scan(t)
		if !orphan.reaped.Load() {
			t.Fatal("the slow orphan behind the wedged runner was not reaped")
		}
	})

	// A runner that answers /meta but never answers /reap. The reap is
	// bounded too, and running out of time on it is an unknown outcome, not
	// an error. It is made visible once when it starts and once when the
	// orphan finally answers, never on every pass.
	t.Run("orphan hangs on its reap", func(t *testing.T) {
		hanging := orphanWith("1si1fsne.sock", 0)
		var hang atomic.Bool
		hang.Store(true)
		hanging.onReap = func(req *http.Request) {
			if hang.Load() {
				<-req.Context().Done()
			}
		}
		setEndpoints(installed.ep, hanging.ep)
		scan(t)
		scan(t)
		if got := hanging.reapCalls.Load(); got != 2 {
			t.Fatalf("the hanging orphan was asked to reap %d times, want once per pass", got)
		}
		if hanging.reaped.Load() {
			t.Fatal("an unanswered reap was counted as done")
		}
		if errs := reapErrorsFor(hanging.ep); len(errs) != 0 {
			t.Fatalf("a reap that ran out of time was reported as an error: %v", errs)
		}
		if got := noticesFor(hanging.ep, "did not answer its reap"); got != 1 {
			t.Fatalf("unanswered-reap notices = %d over two passes, want exactly 1: %v", got, notices)
		}
		hang.Store(false)
		scan(t)
		if !hanging.reaped.Load() {
			t.Fatal("the orphan was not reaped once it answered")
		}
		if got := noticesFor(hanging.ep, "answered its reap"); got != 1 {
			t.Fatalf("recovery notices = %d, want exactly 1: %v", got, notices)
		}
	})

	// The probe and the reap each take most of a budget. With one budget
	// shared between them the reap ran out of time although the runner did
	// reap itself, and the daemon reported a failure.
	t.Run("slow probe then slow reap", func(t *testing.T) {
		orphan := orphanWith("1si1fsnf.sock", budget*6/10)
		orphan.onReap = func(*http.Request) { time.Sleep(budget * 6 / 10) }
		setEndpoints(installed.ep, orphan.ep)
		scan(t)
		if !orphan.reaped.Load() {
			t.Fatal("the orphan was not reaped")
		}
		if errs := reapErrorsFor(orphan.ep); len(errs) != 0 {
			t.Fatalf("a reap that completed inside its own budget was reported as an error: %v", errs)
		}
	})

	// The installed runner was never disturbed.
	if installed.reaped.Load() || installed.killCalls.Load() != 0 {
		t.Fatal("the installed runner was addressed by the reaper")
	}
}

// barrierRunners answers Meta only once `want` probes are in flight at the
// same time, and otherwise holds each until its context ends.
type barrierRunners struct {
	bootstrapRunners
	want     int64
	inFlight atomic.Int64
	peak     atomic.Int64
	open     sync.Once
	all      chan struct{}
}

func (r *barrierRunners) Meta(ctx context.Context, ep string) (sessioncoord.RunnerMeta, error) {
	n := r.inFlight.Add(1)
	defer r.inFlight.Add(-1)
	for p := r.peak.Load(); n > p && !r.peak.CompareAndSwap(p, n); p = r.peak.Load() {
	}
	if n == r.want {
		r.open.Do(func() { close(r.all) })
	}
	select {
	case <-r.all:
		return sessioncoord.RunnerMeta{}, errors.New("barrier probe: not an orphan")
	case <-ctx.Done():
		return sessioncoord.RunnerMeta{}, ctx.Err()
	}
}

// Stuck runners must not add up: the reap pass probes them concurrently, as
// registration does, so k of them cost about one budget rather than k.
// Deterministic: the barrier opens only if all probes overlap, which a
// sequential pass never does.
func TestOrphanReapingProbesRunnersConcurrently(t *testing.T) {
	store, err := centralstore.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	eps := []string{"ep-1", "ep-2", "ep-3"}
	runners := &barrierRunners{want: int64(len(eps)), all: make(chan struct{})}
	boot, err := newBootstrap(BootstrapConfig{ComposeMinInterval: -1,
		Store: store, Runners: runners, Control: bootstrapControl{},
		Spawner: bootstrapSpawner{}, Reconciler: bootstrapReconciler{}, Converter: &wire.Converter{},
		Endpoints: EndpointSourceFunc(func(context.Context) ([]string, error) { return nil, nil }),
		Clock:     func() centralstore.UnixMillis { return 100 },
		// Long enough that the probes overlap however slowly the workers
		// start; a sequential pass then takes 3x this and still fails.
		RunnerBudget: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(boot.Close)
	if _, err := boot.Converge(context.Background()); err != nil {
		t.Fatalf("Converge: %v", err)
	}
	if err := boot.reapOrphans(context.Background(), "test", eps); err != nil {
		t.Fatalf("reapOrphans: %v", err)
	}
	select {
	case <-runners.all:
	default:
		t.Fatalf("at most %d of %d probes were in flight together; the pass did not run them concurrently", runners.peak.Load(), len(eps))
	}
}
