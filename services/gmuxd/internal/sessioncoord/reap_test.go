package sessioncoord

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/gmuxapp/gmux/services/gmuxd/internal/centralstore"
)

// multiClient serves per-endpoint metas; unknown endpoints fail Meta.
type multiClient struct {
	mu    sync.Mutex
	metas map[string]RunnerMeta
	// afterMeta runs once a Meta call has been answered, so a test can hand
	// the endpoint to a different runner in the window between a
	// classification and the action taken on it.
	afterMeta func(endpoint string)
}

func (c *multiClient) Subscribe(_ context.Context, endpoint string) (EventStream, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	stream := newFakeStream()
	stream.incarnation = c.metas[endpoint].Incarnation
	return stream, nil
}

func (c *multiClient) Meta(_ context.Context, endpoint string) (RunnerMeta, error) {
	c.mu.Lock()
	m, ok := c.metas[endpoint]
	after := c.afterMeta
	c.mu.Unlock()
	if !ok {
		return RunnerMeta{}, errors.New("unreachable")
	}
	if after != nil {
		after(endpoint)
	}
	return m, nil
}

func reapCoord(t *testing.T, client RunnerClient, control *fakeControl) *Coordinator {
	t.Helper()
	coord := New(nil, client, newFakeDurable(0), &fakeDirtySink{}, &fakeErrorSink{}, WithRunnerControl(control))
	closeBarrier(t, coord)
	return coord
}

func TestReapOrphansTerminatesSupersededDuplicate(t *testing.T) {
	id := sid(1)
	client := &multiClient{metas: map[string]RunnerMeta{
		"ep-orphan": {Registration: centralstore.RunnerRegistration{ID: id, Adapter: "pi", Alive: true}, Incarnation: "incarnation-" + string(id)},
	}}
	control := &fakeControl{}
	coord := reapCoord(t, client, control)
	installLive(coord, id, "ep-winner") // the resume winner, different endpoint

	reaped, _, err := coord.ReapOrphans(context.Background(), []string{"ep-orphan"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(reaped) != 1 || reaped[0] != "ep-orphan" {
		t.Fatalf("reaped=%v", reaped)
	}
	if control.count() != 1 {
		t.Fatalf("terminates=%d", control.count())
	}
	// The winner's generation is untouched.
	if e, live := coord.registry.current(id); !live || e.Endpoint != "ep-winner" {
		t.Fatalf("winner entry=%#v live=%v", e, live)
	}
	// The reap claim was released.
	coord.mu.Lock()
	_, busy := coord.ops[id]
	coord.mu.Unlock()
	if busy {
		t.Fatal("claim leaked")
	}
}

func TestReapOrphansNeverKillsTheRegisteredEndpointOrUnclaimedRunners(t *testing.T) {
	registered := sid(2)
	unclaimed := sid(3)
	client := &multiClient{metas: map[string]RunnerMeta{
		"ep-registered": {Registration: centralstore.RunnerRegistration{ID: registered, Adapter: "pi", Alive: true}, Incarnation: "incarnation-" + string(registered)},
		"ep-unclaimed":  {Registration: centralstore.RunnerRegistration{ID: unclaimed, Adapter: "pi", Alive: true}, Incarnation: "incarnation-" + string(unclaimed)},
		"ep-anonymous":  {},
	}}
	control := &fakeControl{}
	coord := reapCoord(t, client, control)
	installLive(coord, registered, "ep-registered")

	reaped, _, err := coord.ReapOrphans(context.Background(),
		[]string{"ep-registered", "ep-unclaimed", "ep-anonymous", "ep-unreachable"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(reaped) != 0 || control.count() != 0 {
		t.Fatalf("reaped=%v terminates=%d", reaped, control.count())
	}
}

func TestReapOrphansSkipsClaimedSession(t *testing.T) {
	id := sid(4)
	client := &multiClient{metas: map[string]RunnerMeta{
		"ep-orphan": {Registration: centralstore.RunnerRegistration{ID: id, Adapter: "pi", Alive: true}, Incarnation: "incarnation-" + string(id)},
	}}
	control := &fakeControl{}
	coord := reapCoord(t, client, control)
	installLive(coord, id, "ep-winner")
	coord.mu.Lock()
	coord.ops[id] = &LifecycleClaim{op: "restart"}
	coord.mu.Unlock()

	reaped, _, err := coord.ReapOrphans(context.Background(), []string{"ep-orphan"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(reaped) != 0 || control.count() != 0 {
		t.Fatal("a claimed session must never be reaped")
	}
}

func TestReapOrphansTerminateFailureIsReportedAndSkipped(t *testing.T) {
	id := sid(5)
	client := &multiClient{metas: map[string]RunnerMeta{
		"ep-orphan": {Registration: centralstore.RunnerRegistration{ID: id, Adapter: "pi", Alive: true}, Incarnation: "incarnation-" + string(id)},
	}}
	control := &fakeControl{err: errors.New("kill failed")}
	errs := &fakeErrorSink{}
	coord := New(nil, client, newFakeDurable(0), &fakeDirtySink{}, errs, WithRunnerControl(control))
	closeBarrier(t, coord)
	installLive(coord, id, "ep-winner")

	reaped, _, err := coord.ReapOrphans(context.Background(), []string{"ep-orphan"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(reaped) != 0 {
		t.Fatalf("reaped=%v", reaped)
	}
	if errs.count() != 1 {
		t.Fatalf("errors=%d", errs.count())
	}
	coord.mu.Lock()
	_, busy := coord.ops[id]
	coord.mu.Unlock()
	if busy {
		t.Fatal("claim leaked after failure")
	}
}

func TestReapOrphansPreconditions(t *testing.T) {
	coord := New(nil, &multiClient{}, newFakeDurable(0), nil, nil)
	if _, _, err := coord.ReapOrphans(context.Background(), nil, 0); !errors.Is(err, ErrNoRunnerControl) {
		t.Fatalf("no control: %v", err)
	}
	coord = New(nil, &multiClient{}, newFakeDurable(0), nil, nil, WithRunnerControl(&fakeControl{}))
	if _, _, err := coord.ReapOrphans(context.Background(), nil, 0); !errors.Is(err, ErrConvergencePending) {
		t.Fatalf("open barrier: %v", err)
	}
}

// A reap that runs out of time may have been delivered and acted on: its
// outcome is unknown. That is not an error, and the endpoint is not counted
// as reaped but returned as unanswered. The next pass re-probes and finds the
// runner gone or reaps it again. Every way of running out of time counts: the
// step budget, the caller's context, and the transport's own client timeout
// (which wraps context.DeadlineExceeded and fires while the step budget still
// has time left).
func TestReapOrphansTreatsAReapTimeoutAsAnUnknownOutcome(t *testing.T) {
	id := sid(1)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name    string
		control *fakeControl
		ctx     context.Context
		step    time.Duration
	}{
		{"transport client timeout", &fakeControl{reapErr: fmt.Errorf(`Post "http://unix/reap": %w (Client.Timeout exceeded while awaiting headers)`, context.DeadlineExceeded)}, context.Background(), time.Minute},
		// The transport's error does not say why: only the expired step
		// budget tells the outcome is unknown.
		{"step budget expires", &fakeControl{reapBlock: true}, context.Background(), 10 * time.Millisecond},
		{"caller cancelled", &fakeControl{reapBlock: true}, cancelled, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &multiClient{metas: map[string]RunnerMeta{
				"ep-orphan": {Registration: centralstore.RunnerRegistration{ID: id, Adapter: "pi", Alive: true}, Incarnation: "incarnation-" + string(id)},
			}}
			errSink := &fakeErrorSink{}
			coord := New(nil, client, newFakeDurable(0), &fakeDirtySink{}, errSink, WithRunnerControl(tc.control))
			closeBarrier(t, coord)
			installLive(coord, id, "ep-winner")

			reaped, unanswered, err := coord.ReapOrphans(tc.ctx, []string{"ep-orphan"}, tc.step)
			if err != nil {
				t.Fatal(err)
			}
			if len(reaped) != 0 {
				t.Fatalf("reaped=%v; an unknown outcome must not count as reaped", reaped)
			}
			if len(unanswered) != 1 || unanswered[0] != (UnansweredReap{Endpoint: "ep-orphan", SessionID: id}) {
				t.Fatalf("unanswered=%v; want the orphan", unanswered)
			}
			if errSink.count() != 0 {
				t.Fatalf("an unknown reap outcome was reported as an error: %v", errSink.last())
			}
			coord.mu.Lock()
			_, held := coord.ops[id]
			coord.mu.Unlock()
			if held {
				t.Fatal("the reap claim was not released")
			}
		})
	}
	// Any other failure is still an error, and is not "unanswered".
	client := &multiClient{metas: map[string]RunnerMeta{
		"ep-orphan": {Registration: centralstore.RunnerRegistration{ID: id, Adapter: "pi", Alive: true}, Incarnation: "incarnation-" + string(id)},
	}}
	errSink := &fakeErrorSink{}
	coord := New(nil, client, newFakeDurable(0), &fakeDirtySink{}, errSink, WithRunnerControl(&fakeControl{reapErr: errors.New("runner /reap: 500 Internal Server Error")}))
	closeBarrier(t, coord)
	installLive(coord, id, "ep-winner")
	_, unanswered, err := coord.ReapOrphans(context.Background(), []string{"ep-orphan"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if errSink.count() != 1 || len(unanswered) != 0 {
		t.Fatalf("a failed reap: errors=%d unanswered=%v; want 1 error, nothing unanswered", errSink.count(), unanswered)
	}
}

// gatedControl reaps immediately, except that the first reap of session
// `gate` waits for `open`.
type gatedControl struct {
	fakeControl
	gate    centralstore.SessionID
	entered chan string // receives the endpoint of the gated reap
	open    chan struct{}
	once    sync.Once
	byEP    map[string]centralstore.SessionID
}

func (g *gatedControl) Reap(ctx context.Context, endpoint, expect string) error {
	if g.byEP[endpoint] == g.gate {
		first := false
		g.once.Do(func() { first = true })
		if first {
			g.entered <- endpoint
			<-g.open
		}
	}
	return g.fakeControl.Reap(ctx, endpoint, expect)
}

// Concurrent passes over orphans of the same session race for its lifecycle
// claim. Exactly one wins and reaps; the other finds the claim busy and skips
// this pass. An orphan of another session is unaffected. Run under -race in
// CI, this also covers the claim map under concurrent ReapOrphans calls.
func TestReapOrphansConcurrentCallsShareTheSessionClaim(t *testing.T) {
	a, b := sid(1), sid(2)
	meta := func(id centralstore.SessionID) RunnerMeta {
		return RunnerMeta{Registration: centralstore.RunnerRegistration{ID: id, Adapter: "pi", Alive: true}, Incarnation: "incarnation-" + string(id)}
	}
	client := &multiClient{metas: map[string]RunnerMeta{"ep-a1": meta(a), "ep-a2": meta(a), "ep-b": meta(b)}}
	control := &gatedControl{gate: a, entered: make(chan string, 1), open: make(chan struct{}),
		byEP: map[string]centralstore.SessionID{"ep-a1": a, "ep-a2": a, "ep-b": b}}
	coord := New(nil, client, newFakeDurable(0), &fakeDirtySink{}, &fakeErrorSink{}, WithRunnerControl(control))
	closeBarrier(t, coord)
	installLive(coord, a, "ep-winner-a")
	installLive(coord, b, "ep-winner-b")

	type result struct {
		ep     string
		reaped []string
		err    error
	}
	results := make(chan result, 3)
	for _, ep := range []string{"ep-a1", "ep-a2", "ep-b"} {
		go func() {
			reaped, _, err := coord.ReapOrphans(context.Background(), []string{ep}, time.Minute)
			results <- result{ep, reaped, err}
		}()
	}
	// One of session a's orphans holds the claim, parked inside its reap.
	winner := <-control.entered
	loser := "ep-a1"
	if winner == "ep-a1" {
		loser = "ep-a2"
	}
	// While it is parked, the other orphan of a and the orphan of b finish:
	// the first skips (claim busy), the second reaps.
	got := map[string][]string{}
	for range 2 {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		got[r.ep] = r.reaped
	}
	close(control.open)
	r := <-results
	if r.err != nil {
		t.Fatal(r.err)
	}
	got[r.ep] = r.reaped
	if len(got[winner]) != 1 || len(got[loser]) != 0 || len(got["ep-b"]) != 1 {
		t.Fatalf("reaped per endpoint = %v; want %s reaped, %s skipped as busy, ep-b reaped", got, winner, loser)
	}
}
