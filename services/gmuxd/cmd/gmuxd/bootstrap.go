package main

// This file contains the central-store bootstrap prepared for the S5 authority
// switch.  It is intentionally not referenced by serve: package tests drive it
// through the explicit seams below.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gmuxapp/gmux/packages/paths"

	"github.com/gmuxapp/gmux/services/gmuxd/internal/centralstore"
	"github.com/gmuxapp/gmux/services/gmuxd/internal/sessioncoord"
	central "github.com/gmuxapp/gmux/services/gmuxd/internal/snapshot/central"
	"github.com/gmuxapp/gmux/services/gmuxd/internal/snapshot/wire"
	"github.com/gmuxapp/gmux/services/gmuxd/internal/statetool"
)

const (
	bootstrapLockBudget       = 10 * time.Second
	bootstrapRunnerBudget     = 10 * time.Second
	bootstrapConvergeDeadline = 30 * time.Second
	bootstrapRetryInitial     = time.Second
	bootstrapRetryMaximum     = 10 * time.Second
	// runnerProbeWorkers bounds how many runners a discovery pass registers,
	// and then reaps, at once.
	runnerProbeWorkers = 8
)

// daemonStateLock is an advisory ownership claim. Close releases it; the file
// is deliberately never unlinked, so every daemon lifetime uses the same inode.
type daemonStateLock struct{ file *os.File }

func (l *daemonStateLock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	unlockErr := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	closeErr := l.file.Close()
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}

// acquireDaemonStateLock retries because the incumbent removes its socket
// before process exit releases flock.
func acquireDaemonStateLock(ctx context.Context, stateDir string, budget time.Duration) (*daemonStateLock, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(stateDir, statetool.LockFileName), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(budget)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return &daemonStateLock{file: f}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = f.Close()
			return nil, err
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("bootstrap: acquiring %s: %w", statetool.LockFileName, context.DeadlineExceeded)
		}
		t := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			_ = f.Close()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

// bootstrapOwnership performs phase 1 in its load-bearing order. takeover
// probes/shuts down the incumbent and waits for socket disappearance.
func bootstrapOwnership(ctx context.Context, stateDir string, precheck, takeover func(context.Context) error) (*centralstore.Store, *daemonStateLock, error) {
	// precheck runs before Verify touches the database: a candidate that is
	// going to yield to a healthy incumbent must do so without opening
	// SQLite at all (autostart candidates fire under load; their DB opens
	// would only add contention to the incumbent they're yielding to).
	if precheck != nil {
		if err := precheck(ctx); err != nil {
			return nil, nil, err
		}
	}
	if err := centralstore.Verify(ctx, stateDir); err != nil && !errors.Is(err, centralstore.ErrDatabaseMissing) {
		return nil, nil, fmt.Errorf("bootstrap verify: %w", err)
	}
	if takeover != nil {
		if err := takeover(ctx); err != nil {
			return nil, nil, fmt.Errorf("bootstrap takeover: %w", err)
		}
	}
	lock, err := acquireDaemonStateLock(ctx, stateDir, bootstrapLockBudget)
	if err != nil {
		return nil, nil, err
	}
	store, err := centralstore.Open(ctx, stateDir)
	if err != nil {
		_ = lock.Close()
		return nil, nil, fmt.Errorf("bootstrap open: %w", err)
	}
	return store, lock, nil
}

// EndpointSource is the socket-enumeration boundary. Implementations enumerate
// the primary and legacy runner directories and return point-in-time copies.
type EndpointSource interface {
	Endpoints(context.Context) ([]string, error)
}
type EndpointSourceFunc func(context.Context) ([]string, error)

func (f EndpointSourceFunc) Endpoints(ctx context.Context) ([]string, error) { return f(ctx) }

// BootstrapConfig contains production adapters but is also the integration
// harness boundary. None may perform network I/O while holding cache/store
// locks; PeerSessionSource in particular must return a copy.
type BootstrapConfig struct {
	Store *centralstore.Store
	// Durable overrides Store only at the coordinator boundary. Production
	// leaves it nil; composition tests use it to count durable operations while
	// retaining the real central store for all other bootstrap components.
	Durable      sessioncoord.Durable
	Runners      sessioncoord.RunnerClient
	Control      sessioncoord.RunnerControl
	Spawner      sessioncoord.RunnerSpawner
	Resolver     sessioncoord.ConversationResolver
	Reconciler   sessioncoord.AdapterReconciler
	LocalPeers   sessioncoord.LocalPeerInputSource
	Peers        central.PeerSource
	PeerSessions wire.PeerSessionSource
	Converter    *wire.Converter
	Endpoints    EndpointSource
	Errors       sessioncoord.ErrorSink
	// Notices receives discovery events that are not errors but must be
	// visible exactly once: a stale socket reaped, an endpoint recovered.
	// Production leaves it nil, which logs; tests capture it.
	Notices                        func(context.Context, string)
	Frames                         func(context.Context, wire.Frames)
	Clock                          func() centralstore.UnixMillis
	MaxSubagentsByDepth            []int
	SubagentBudgetDisabled         bool
	SemanticAgent                  func(string) bool
	RunnerBudget, ConvergeDeadline time.Duration
	RetryInitial, RetryMaximum     time.Duration
	// ComposeMinInterval is the composer's minimum coalescing window
	// between composition passes. Zero means the production default
	// (central.DefaultMinComposeInterval); negative disables the window
	// entirely (integration fixtures that drive many sequential awaited
	// mutations keep pre-window immediacy).
	ComposeMinInterval time.Duration
}

// Bootstrap is the fully constructed, still-inert production graph. Store is
// exposed for statetool.Handler at the S5 route-wiring seam.
type Bootstrap struct {
	Store       *centralstore.Store
	Registry    *sessioncoord.Registry
	Coordinator *sessioncoord.Coordinator
	Composer    *central.Composer
	Cache       *wire.Cache
	Runtime     central.RuntimeSource
	Verdicts    central.VerdictSource
	cfg         BootstrapConfig
	firstPair   chan struct{}
	firstOnce   sync.Once
	lifetimeCtx context.Context
	cancel      context.CancelFunc
	workers     sync.WaitGroup
	closeOnce   sync.Once
	bridge      *composerDirtyBridge
	// diag remembers the last reported diagnosis per endpoint incarnation so
	// discovery reports transitions rather than steady states.
	diag *endpointDiag
}

type composerDirtyBridge struct {
	mu sync.RWMutex
	c  *central.Composer
}

func (b *composerDirtyBridge) Committed(_ context.Context, r centralstore.MutationResult) {
	b.mu.RLock()
	c := b.c
	b.mu.RUnlock()
	if c != nil {
		c.Invalidate(r)
	}
}

func newBootstrap(cfg BootstrapConfig) (*Bootstrap, error) {
	if cfg.Store == nil || cfg.Runners == nil || cfg.Converter == nil || cfg.Endpoints == nil {
		return nil, errors.New("bootstrap: missing required store, runner, converter, or endpoint seam")
	}
	if cfg.Clock == nil {
		cfg.Clock = func() centralstore.UnixMillis { return centralstore.UnixMillis(time.Now().UnixMilli()) }
	}
	registry := sessioncoord.NewRegistry()
	bridge := &composerDirtyBridge{}
	opts := []sessioncoord.Option{sessioncoord.WithClock(cfg.Clock), sessioncoord.WithRunnerControl(cfg.Control), sessioncoord.WithRunnerSpawner(cfg.Spawner), sessioncoord.WithConversationTakeover(cfg.Resolver), sessioncoord.WithAdapterReconciler(cfg.Reconciler)}
	if cfg.SemanticAgent != nil {
		opts = append(opts, sessioncoord.WithSemanticSessions(func(row centralstore.Session) bool {
			return cfg.SemanticAgent(row.Adapter)
		}))
	}
	if len(cfg.MaxSubagentsByDepth) > 0 || cfg.SubagentBudgetDisabled {
		rows, err := cfg.Store.ListSessions(context.Background())
		if err != nil {
			return nil, fmt.Errorf("bootstrap: initialize active-subagent ownership: %w", err)
		}
		opts = append(opts, sessioncoord.WithActiveSubagentBudget(cfg.MaxSubagentsByDepth, cfg.SubagentBudgetDisabled, cfg.SemanticAgent, rows))
	}
	if cfg.LocalPeers != nil {
		opts = append(opts, sessioncoord.WithLocalPeerMatchInputs(cfg.LocalPeers))
	}
	durable := cfg.Durable
	if durable == nil {
		durable = cfg.Store
	}
	coord := sessioncoord.New(registry, cfg.Runners, durable, bridge, cfg.Errors, opts...)
	cache := wire.NewCache(cfg.Converter, cfg.PeerSessions)
	lifetimeCtx, cancel := context.WithCancel(context.Background())
	b := &Bootstrap{Store: cfg.Store, Registry: registry, Coordinator: coord, Cache: cache, cfg: cfg, firstPair: make(chan struct{}), lifetimeCtx: lifetimeCtx, cancel: cancel, bridge: bridge, diag: newEndpointDiag()}
	sink := central.SinkFunc(func(ctx context.Context, batch central.Batch) {
		frames := cache.Apply(batch)
		if frames.Sessions != nil && frames.World != nil {
			b.firstOnce.Do(func() { close(b.firstPair) })
		}
		if cfg.Frames != nil {
			cfg.Frames(ctx, frames)
		}
	})
	runtimeSource := central.RuntimeSourceFunc(func() map[centralstore.SessionID]central.RuntimeFacts {
		out := make(map[centralstore.SessionID]central.RuntimeFacts)
		for _, r := range registry.Snapshot() {
			out[r.SessionID] = central.RuntimeFacts{PID: r.PID, Endpoint: r.Endpoint, RunnerVersion: r.RunnerVersion, BinaryHash: r.BinaryHash}
		}
		return out
	})
	verdictSource := central.VerdictSourceFunc(func() map[centralstore.SessionID]central.ResumeVerdict {
		in := coord.ResumeVerdicts()
		out := make(map[centralstore.SessionID]central.ResumeVerdict, len(in))
		for id, verdict := range in {
			out[id] = central.ResumeVerdict(verdict)
		}
		return out
	})
	minInterval := cfg.ComposeMinInterval
	if minInterval == 0 {
		minInterval = central.DefaultMinComposeInterval
	}
	composer := central.New(cfg.Store, runtimeSource, sink, central.WithVerdictSource(verdictSource), central.WithPeerSource(cfg.Peers), central.WithErrorSink(centralErrorAdapter{cfg.Errors}), central.WithMinComposeInterval(minInterval))
	b.Composer = composer
	b.Runtime = runtimeSource
	b.Verdicts = verdictSource
	bridge.mu.Lock()
	bridge.c = composer
	bridge.mu.Unlock()
	return b, nil
}

// Close is the idempotent joined daemon boundary. It first prevents new
// committed mutations from reaching the composer, cancels and joins trigger
// workers, joins coordinator drains, and finally closes/joins the composer.
// After it returns no bootstrap-owned worker can touch Store.
func (b *Bootstrap) Close() {
	b.closeOnce.Do(func() {
		b.bridge.mu.Lock()
		b.bridge.c = nil
		b.bridge.mu.Unlock()
		b.cancel()
		b.workers.Wait()
		b.Coordinator.Close()
		b.Composer.Close()
	})
}

type centralErrorAdapter struct{ sink sessioncoord.ErrorSink }

func (a centralErrorAdapter) Error(ctx context.Context, err error) {
	if a.sink != nil {
		a.sink.Error(ctx, err)
	}
}

func (b *Bootstrap) bounds() (time.Duration, time.Duration, time.Duration, time.Duration) {
	rb, gd, ri, rm := b.cfg.RunnerBudget, b.cfg.ConvergeDeadline, b.cfg.RetryInitial, b.cfg.RetryMaximum
	if rb <= 0 {
		rb = bootstrapRunnerBudget
	}
	if gd <= 0 {
		gd = bootstrapConvergeDeadline
	}
	if ri <= 0 {
		ri = bootstrapRetryInitial
	}
	if rm <= 0 {
		rm = bootstrapRetryMaximum
	}
	return rb, gd, ri, rm
}

// Converge is phase 5. Every candidate is classified by a bounded Register;
// the global deadline cancels stragglers. A failed durable finish retries
// until success or daemon shutdown, and readiness remains withheld.
func (b *Bootstrap) Converge(ctx context.Context) ([]string, error) {
	if err := b.Coordinator.BeginConvergence(ctx); err != nil {
		return nil, err
	}
	return b.convergeOpen(ctx)
}

// convergeOpen completes a window already opened by BeginConvergence. The
// production server uses this seam to guarantee the expected durable count is
// known before binding local health, then performs runner I/O concurrently
// with route construction.
func (b *Bootstrap) convergeOpen(ctx context.Context) ([]string, error) {
	endpoints, err := b.cfg.Endpoints.Endpoints(ctx)
	if err != nil {
		return nil, err
	}
	runnerBudget, globalBudget, retry, retryMax := b.bounds()
	global, cancel := context.WithTimeout(ctx, globalBudget)
	defer cancel()
	var wg sync.WaitGroup
	var transportViolatedDeadline atomic.Bool
	// abandoned collects the sessions this pass asked about and never got an
	// answer for. It is what separates a closed window's "recovery finished"
	// from "recovery complete": those runners may well still be alive and get
	// picked up by the next discovery pass, so readiness must report degraded
	// rather than an authoritative-looking ready with a short count.
	//
	// Membership is deliberately narrow (see abandonedRecoveryCandidate): only
	// a genuinely transient, retryable non-answer counts. A provably absent
	// runner, a permanent protocol verdict and a daemon-side bug (a store
	// error, a logic error) are all resolutions, not abandonment — the first
	// is honest deadness and the others would make an unrelated defect read as
	// "your sessions might still be there".
	var (
		abandonedMu sync.Mutex
		abandoned   []centralstore.SessionID
	)
	for _, ep := range endpoints {
		ep := ep
		wg.Add(1)
		go func() {
			defer wg.Done()
			probe, stop := context.WithTimeout(global, runnerBudget)
			defer stop()
			ident := endpointIdent(ep)
			rt, e := b.Coordinator.Register(probe, sessioncoord.RegisterRequest{Endpoint: ep})
			// A transport that returns success after its budget expired did not
			// honor cancellation. It may have committed a row, but it must not
			// release startup readiness: doing so would make the global deadline
			// advisory and allow an arbitrarily wedged transport to report ready.
			if e == nil && probe.Err() != nil {
				transportViolatedDeadline.Store(true)
				e = fmt.Errorf("runner transport ignored deadline: %w", probe.Err())
			}
			if errors.Is(e, sessioncoord.ErrRunnerTransportNoncompliant) {
				transportViolatedDeadline.Store(true)
			}
			if e != nil {
				class := "unreachable"
				if errors.Is(e, sessioncoord.ErrInvalidSessionID) || errors.Is(e, sessioncoord.ErrResumeIdentityMismatch) || errors.Is(e, sessioncoord.ErrReplaceWithoutClaim) {
					class = "permanent"
				}
				// Deliberately keyed on the error, not on `class`: the
				// classification above is a log label whose "unreachable"
				// bucket is a catch-all (it holds store errors and logic
				// errors too), while readiness needs the strictly narrower
				// question below. A permanent verdict can never satisfy it,
				// so the label is not consulted here.
				if id, ok := abandonedRecoveryCandidate(ep, e); ok {
					abandonedMu.Lock()
					abandoned = append(abandoned, id)
					abandonedMu.Unlock()
				}
				e = fmt.Errorf("(%s): %w", class, e)
			}
			b.classifyRegister(context.WithoutCancel(ctx), "bootstrap converge", ep, ident, rt, e)
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-global.Done():
		cancel()
		// FinishConvergence is a join point: no registration may still be
		// approaching its commit after the sweep closes the window.
		<-done
	}
	if transportViolatedDeadline.Load() {
		return nil, errors.New("bootstrap: runner transport ignored cancellation; readiness withheld")
	}
	// Recorded before the window closes: the close is what freezes readiness,
	// and it must never freeze as ready while this pass swept a session dead
	// it never got an answer about.
	abandonedMu.Lock()
	notes := append([]centralstore.SessionID(nil), abandoned...)
	abandonedMu.Unlock()
	b.Coordinator.NoteAbandonedRecovery(notes...)
	for {
		_, err = b.Coordinator.FinishConvergence(ctx, b.cfg.Clock())
		if err == nil {
			return endpoints, nil
		}
		if b.cfg.Errors != nil {
			b.cfg.Errors.Error(ctx, fmt.Errorf("bootstrap finish convergence: %w", err))
		}
		t := time.NewTimer(retry)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
		retry = min(retry*2, retryMax)
	}
}

// abandonedRecoveryCandidate decides whether one failed converge registration
// is a transient, retryable non-answer about a specific recovery candidate,
// and therefore whether it must withhold `ready`.
//
// Two narrow conditions, both required:
//
//  1. The failure is a deadline or cancellation. That is precisely "I asked
//     and never got an answer inside the budget", the case where the runner
//     is probably still alive. Everything else is a resolution: ECONNREFUSED
//     and ENOENT mean nothing is listening (honest deadness, the row is
//     rightly swept), a permanent protocol verdict is a verdict, and a store
//     or logic error is a daemon-side defect that must surface as an error in
//     the log rather than as "your sessions might still be there".
//  2. The endpoint names a plausible session id. The socket pathname is a
//     hint, never identity (a pathname can change hands, which is why
//     registration re-checks physical socket identity) — but it is the only
//     attribution available for a probe that timed out before /meta, and it
//     is enough for a diagnostic: the coordinator ignores ids that are not
//     recovery candidates, so a stale socket belonging to no candidate can no
//     longer make an unrelated shortfall look like abandonment.
func abandonedRecoveryCandidate(endpoint string, err error) (centralstore.SessionID, bool) {
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		return "", false
	}
	id := strings.TrimSuffix(filepath.Base(endpoint), ".sock")
	if !paths.IsValidSessionID(id) {
		return "", false
	}
	return centralstore.SessionID(id), true
}

// StartPostConvergence repairs runtime state before publishing the first
// subscriber-visible matched pair. Callers create listeners only after return.
func (b *Bootstrap) StartPostConvergence(ctx context.Context, endpoints []string) error {
	if err := b.reapOrphans(ctx, "bootstrap initial reap", endpoints); err != nil {
		return fmt.Errorf("bootstrap initial reap: %w", err)
	}
	if err := b.Reconcile(ctx); err != nil {
		return err
	}
	b.workers.Add(1)
	go func() {
		defer b.workers.Done()
		b.Composer.Run(b.lifetimeCtx)
	}()
	b.Composer.MarkDirty(true, true)
	select {
	case <-b.firstPair:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// reapOrphans runs the orphan reaper over endpoints, up to
// runnerProbeWorkers at a time, one endpoint per call, with every runner call
// bounded by the runner budget.
//
// The reaper's /meta probe goes over a transport with no deadline of its own
// (/reap carries a 3 s client timeout). Without a bound, one runner that
// accepts a connection and never answers (a SIGSTOPped gmux, say) holds the
// caller forever. At startup that means no first view, no TCP listener and no
// triggers, and in the periodic scan no further discovery. The bound is per
// runner call (see ReapOrphans), so a stuck runner costs one budget per call
// it stalls, and the worker pool keeps up to runnerProbeWorkers stuck runners
// from adding up. An endpoint that runs out of budget is not reaped this pass,
// the same as an unreachable one: the next discovery pass looks at it again.
//
// An orphan whose reap runs out of time is retried every pass, and each
// attempt holds its session's lifecycle claim, so a stop or restart of that
// session can meanwhile be refused as a reap in flight. That is reported once
// when it starts and once when the orphan is finally reaped (see
// noteUnansweredReap), never on every pass.
//
// Concurrent calls are safe. ReapOrphans keeps no state between endpoints,
// and the per-session lifecycle claim it takes makes a second caller for the
// same session skip it this pass rather than race it.
func (b *Bootstrap) reapOrphans(ctx context.Context, phase string, endpoints []string) error {
	runnerBudget, _, _, _ := b.bounds()
	sem := make(chan struct{}, runnerProbeWorkers)
	var wg sync.WaitGroup
	var errOnce sync.Once
	var firstErr error
dispatch:
	for _, ep := range endpoints {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break dispatch // shutting down: nothing left to decide this pass
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			reaped, unanswered, err := b.Coordinator.ReapOrphans(ctx, []string{ep}, runnerBudget)
			if err != nil {
				errOnce.Do(func() { firstErr = err })
				return
			}
			b.noteReapOutcome(ctx, phase, ep, len(reaped) > 0, unanswered)
		}()
	}
	wg.Wait()
	return firstErr
}

// Reconcile is the common startup/death/deletion/periodic trigger seam.
func (b *Bootstrap) Reconcile(ctx context.Context) error {
	for {
		_, changed, err := b.Coordinator.Reconcile(ctx)
		if changed {
			b.Composer.MarkDirty(true, false)
		}
		if !errors.Is(err, sessioncoord.ErrReconcileInFlight) {
			return err
		}
		// An overlapping trigger is level-triggered, never lost. Wait for the
		// current pass to release single-flight and perform the promised pass.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Scan is the periodic discovery trigger: register candidates, then piggyback
// orphan reaping and reconciliation. Registration itself deduplicates active
// generations safely.
//
// An endpoint whose socket is exactly the one an installed generation is
// subscribed to is skipped outright. That is the whole steady state of a
// healthy machine, and it must cost nothing: no Subscribe, no Meta, no log.
// Skipping is keyed on the socket's physical identity, never its pathname, so
// a pathname rebound by a new runner is still probed and a second endpoint
// claiming an installed session id is still visible as a collision.
func (b *Bootstrap) Scan(ctx context.Context) error {
	eps, err := b.cfg.Endpoints.Endpoints(ctx)
	if err != nil {
		return err
	}
	rb, globalBudget, _, _ := b.bounds()
	scanCtx, stop := context.WithTimeout(ctx, globalBudget)
	defer stop()
	installed := b.installedSockets()
	sem := make(chan struct{}, runnerProbeWorkers)
	var wg sync.WaitGroup
	for _, ep := range eps {
		ep := ep
		ident := endpointIdent(ep)
		if _, skip := installed[ident]; skip && ident.Known() {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-scanCtx.Done():
				return
			}
			defer func() { <-sem }()
			p, cancel := context.WithTimeout(scanCtx, rb)
			rt, e := b.Coordinator.Register(p, sessioncoord.RegisterRequest{Endpoint: ep})
			cancel()
			b.classifyRegister(ctx, "bootstrap periodic", ep, ident, rt, e)
		}()
	}
	wg.Wait()
	// Endpoints that vanished (reaped, or unlinked by their runner) will never
	// clear their own diagnostic state, so drop it here.
	b.diag.retain(eps)
	if err := b.reapOrphans(ctx, "bootstrap periodic", eps); err != nil {
		if b.cfg.Errors != nil {
			b.cfg.Errors.Error(ctx, fmt.Errorf("bootstrap periodic reap: %w", err))
		}
		return err
	}
	return b.Reconcile(ctx)
}

// TriggerConfig is the inert production trigger graph. Tick is supplied by
// the discovery scheduler; conversation deletions come from WatchSources.
type TriggerConfig struct {
	Tick                <-chan time.Time
	ConversationDeleted <-chan struct{}
	PeerSessionsChanged <-chan struct{}
	PeerWorldChanged    <-chan struct{}
	// Activity forwards transient runner activity to the concrete SSE/cache
	// fan-out. It is deliberately not folded into durable dirty state.
	Activity func(sessioncoord.Outcome)
}

// StartTriggers wires every asynchronous post-convergence path. All workers
// are joined before return. Production should use StartOwnedTriggers so Close
// owns cancellation and joining.
func (b *Bootstrap) StartTriggers(ctx context.Context, cfg TriggerConfig) error {
	seed, outcomes, unsubscribe, err := b.SubscribeOutcomes(ctx)
	if err != nil {
		return err
	}
	defer unsubscribe()
	var wg sync.WaitGroup
	run := func(ch <-chan struct{}, fn func()) {
		if ch == nil {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case _, ok := <-ch:
					if !ok {
						return
					}
					fn()
				}
			}
		}()
	}
	run(cfg.ConversationDeleted, func() {
		if e := b.Reconcile(ctx); e != nil && b.cfg.Errors != nil {
			b.cfg.Errors.Error(ctx, e)
		}
	})
	run(cfg.PeerSessionsChanged, func() { b.Composer.MarkDirty(true, false) })
	run(cfg.PeerWorldChanged, func() { b.Composer.MarkDirty(false, true) })
	// Reconciliation can perform adapter I/O. Keep the outcome subscriber
	// bounded and non-blocking by coalescing death into one level-triggered
	// slot; this prevents a slow adapter from backpressuring coordinator
	// commits. Seed is processed through the same path, closing the
	// snapshot/subscribe race.
	death := make(chan struct{}, 1)
	noteDeath := func(o sessioncoord.Outcome) {
		if o.Type == sessioncoord.OutcomeUpserted && o.Session != nil && !o.Alive {
			select {
			case death <- struct{}{}:
			default:
			}
		}
	}
	for _, o := range seed {
		noteDeath(o)
	}
	run(death, func() {
		if e := b.Reconcile(ctx); e != nil && b.cfg.Errors != nil {
			b.cfg.Errors.Error(ctx, e)
		}
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case o, ok := <-outcomes:
				if !ok {
					return
				}
				noteDeath(o)
				if o.Type == sessioncoord.OutcomeActivity && cfg.Activity != nil {
					cfg.Activity(o)
				}
			}
		}
	}()
	if cfg.Tick != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case _, ok := <-cfg.Tick:
					if !ok {
						return
					}
					if e := b.Scan(ctx); e != nil && b.cfg.Errors != nil {
						b.cfg.Errors.Error(ctx, e)
					}
				}
			}
		}()
	}
	<-ctx.Done()
	wg.Wait()
	return ctx.Err()
}

// StartOwnedTriggers starts the production trigger graph under Bootstrap's
// lifetime. Close cancels and joins it before coordinator/composer shutdown.
func (b *Bootstrap) StartOwnedTriggers(cfg TriggerConfig) {
	b.workers.Add(1)
	go func() {
		defer b.workers.Done()
		_ = b.StartTriggers(b.lifetimeCtx, cfg)
	}()
}

// SubscribeOutcomes atomically establishes the post-barrier consumer fence.
func (b *Bootstrap) SubscribeOutcomes(ctx context.Context) ([]sessioncoord.Outcome, <-chan sessioncoord.Outcome, func(), error) {
	return b.Coordinator.SubscribeOutcomesSeed(ctx)
}
