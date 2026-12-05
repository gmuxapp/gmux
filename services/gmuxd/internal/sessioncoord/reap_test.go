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

	reaped, err := coord.ReapOrphans(context.Background(), []string{"ep-orphan"}, 0)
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

	reaped, err := coord.ReapOrphans(context.Background(),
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

	reaped, err := coord.ReapOrphans(context.Background(), []string{"ep-orphan"}, 0)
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

	reaped, err := coord.ReapOrphans(context.Background(), []string{"ep-orphan"}, 0)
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
	if _, err := coord.ReapOrphans(context.Background(), nil, 0); !errors.Is(err, ErrNoRunnerControl) {
		t.Fatalf("no control: %v", err)
	}
	coord = New(nil, &multiClient{}, newFakeDurable(0), nil, nil, WithRunnerControl(&fakeControl{}))
	if _, err := coord.ReapOrphans(context.Background(), nil, 0); !errors.Is(err, ErrConvergencePending) {
		t.Fatalf("open barrier: %v", err)
	}
}

// A reap that runs out of time may have been delivered and acted on: its
// outcome is unknown. That is not an error, and the endpoint is not counted
// as reaped. The next pass re-probes and finds the runner gone or reaps it
// again. Both ways of running out of time count: the step budget, and the
// transport's own client timeout (which wraps context.DeadlineExceeded and
// fires while the step budget still has time left).
func TestReapOrphansTreatsAReapTimeoutAsAnUnknownOutcome(t *testing.T) {
	id := sid(1)
	for _, tc := range []struct {
		name    string
		reapErr error
	}{
		{"transport client timeout", fmt.Errorf(`Post "http://unix/reap": %w (Client.Timeout exceeded while awaiting headers)`, context.DeadlineExceeded)},
		{"caller deadline", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &multiClient{metas: map[string]RunnerMeta{
				"ep-orphan": {Registration: centralstore.RunnerRegistration{ID: id, Adapter: "pi", Alive: true}, Incarnation: "incarnation-" + string(id)},
			}}
			control := &fakeControl{reapErr: tc.reapErr}
			errSink := &fakeErrorSink{}
			coord := New(nil, client, newFakeDurable(0), &fakeDirtySink{}, errSink, WithRunnerControl(control))
			closeBarrier(t, coord)
			installLive(coord, id, "ep-winner")

			reaped, err := coord.ReapOrphans(context.Background(), []string{"ep-orphan"}, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if len(reaped) != 0 {
				t.Fatalf("reaped=%v; an unknown outcome must not count as reaped", reaped)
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
	// Any other failure is still an error.
	client := &multiClient{metas: map[string]RunnerMeta{
		"ep-orphan": {Registration: centralstore.RunnerRegistration{ID: id, Adapter: "pi", Alive: true}, Incarnation: "incarnation-" + string(id)},
	}}
	errSink := &fakeErrorSink{}
	coord := New(nil, client, newFakeDurable(0), &fakeDirtySink{}, errSink, WithRunnerControl(&fakeControl{reapErr: errors.New("runner /reap: 500 Internal Server Error")}))
	closeBarrier(t, coord)
	installLive(coord, id, "ep-winner")
	if _, err := coord.ReapOrphans(context.Background(), []string{"ep-orphan"}, time.Minute); err != nil {
		t.Fatal(err)
	}
	if errSink.count() != 1 {
		t.Fatalf("a failed reap was not reported (errors=%d)", errSink.count())
	}
}
