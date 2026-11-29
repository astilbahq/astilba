package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/backup"
	"github.com/astilbahq/astilba/services/platform/internal/deployment"
	"github.com/astilbahq/astilba/services/platform/internal/stablejson"
	"github.com/google/uuid"
	"github.com/moby/moby/client"
)

// writerFixture is an engine whose Docker holds every volume and the stopped writers in plan p
// that inspect names, and answers anything else with handle, or with absence when handle is nil.
func writerFixture(t *testing.T, j *Journal, p deployment.Plan, handle func(w http.ResponseWriter, r *http.Request, id, action string) bool) *Engine {
	t.Helper()
	// The transport serves each request in the caller's goroutine.
	transport := scheduleTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		id, action := "", ""
		if i := strings.Index(r.URL.Path, "/containers/"); i >= 0 {
			id, action, _ = strings.Cut(r.URL.Path[i+len("/containers/"):], "/")
		}
		switch {
		case handle != nil && handle(w, r, id, action):
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/volumes/"):
			stablejson.Encode(w, map[string]any{"Name": r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]})
		case r.Method == http.MethodGet && action == "json" && strings.HasPrefix(id, "writer-"):
			stablejson.Encode(w, map[string]any{"Id": id, "Config": map[string]any{"Labels": visualLabels(p, uuid.New())}, "State": map[string]any{"Running": false}})
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"absent"}`)
		}
		// A request its caller gave up on ends as the caller's context did.
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		return w.Result(), nil
	})
	docker, err := client.New(client.WithHost("http://docker-fixture"), client.WithHTTPClient(&http.Client{Transport: transport}), client.WithAPIVersion("1.56"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { docker.Close() })
	return &Engine{Journal: j, Docker: docker}
}

// missedJob is a daily container job's schedule last due at, which a tick at least a minute later
// skips with a history record and nothing from Docker.
func missedJob(p deployment.Plan, at time.Time) scheduleState {
	policy := backup.Policy{ID: uuid.New(), ServerID: p.ServerID, EnvironmentID: p.EnvironmentID, ResourceID: uuid.New(), Generation: 1, Method: "container-job", Command: []string{"true"}, Schedule: backup.Schedule{Kind: "interval", IntervalMinutes: 24 * 60, Timezone: "UTC"}, TimeoutSeconds: 1, Retain: 1, Enabled: true, Plan: p}
	return scheduleState{Installation: backup.Installation{Policy: policy, Next: at}}
}

// ticked reports whether a tick skipped job's missed run and moved its schedule on.
func ticked(t *testing.T, j *Journal, job scheduleState) bool {
	t.Helper()
	s, err := j.schedule(job.Installation.Policy.ID)
	if err != nil {
		t.Fatal(err)
	}
	return len(s.Runs) == 1 && s.Runs[0].State == "skipped" && s.Installation.Next.After(job.Installation.Next)
}

// PLAT-631. A schedule whose stopped writers don't start, or whose Docker doesn't answer, is
// recorded as failing its turn, and the host's other schedules still tick. Its writers stay
// recorded, and it runs nothing until they start.
func TestScheduleWhoseWritersDoNotStartHoldsNoOther(t *testing.T) {
	j, p := testVisualJournal(t)
	refuse := true
	e := writerFixture(t, j, p, func(w http.ResponseWriter, r *http.Request, id, action string) bool {
		if r.Method != http.MethodPost || action != "start" {
			return false
		}
		if refuse {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"message":"the daemon did not answer"}`)
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
		return true
	})
	now := time.Now().UTC()
	stuck := missedJob(p, now.Add(-time.Hour))
	stuck.Writers = []string{"writer-stuck"}
	if err := j.saveSchedule(stuck); err != nil {
		t.Fatal(err)
	}
	// One schedule is due before the stuck one and one after, so a tick that stopped at the stuck
	// one, taking the schedules in either order, would leave one of them unticked.
	before, after := missedJob(p, now.Add(-2*time.Hour)), missedJob(p, now.Add(-30*time.Minute))
	for _, s := range []scheduleState{before, after} {
		if err := j.saveSchedule(s); err != nil {
			t.Fatal(err)
		}
	}
	err := e.tickSchedules(context.Background(), func() time.Time { return now })
	if !ticked(t, j, before) || !ticked(t, j, after) {
		t.Fatal("a schedule whose writer did not start kept the others from ticking")
	}
	if err == nil || !strings.Contains(err.Error(), "did not answer") || !strings.Contains(err.Error(), stuck.Installation.Policy.ID.String()) {
		t.Fatalf("the tick reported %v for the schedule whose writer did not start", err)
	}
	held, err := j.schedule(stuck.Installation.Policy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(held.Writers, stuck.Writers) || len(held.Runs) != 0 || !held.Installation.Next.Equal(stuck.Installation.Next) {
		t.Fatalf("the stuck schedule ran or lost its writers: %v, %+v", held.Writers, held.Runs)
	}
	// Once its writer starts, it ticks too.
	refuse = false
	if err = e.tickSchedules(context.Background(), func() time.Time { return now }); err != nil {
		t.Fatal(err)
	}
	if !ticked(t, j, stuck) {
		t.Fatal("the schedule did not tick once its writer started")
	}
	if held, err = j.schedule(stuck.Installation.Policy.ID); err != nil || len(held.Writers) != 0 {
		t.Fatalf("its writer stayed recorded: %v (%v)", held.Writers, err)
	}
}

// PLAT-631. A tick whose Docker stalls while it resumes a schedule's writers gives up within
// its bound, and holds the host's lock no longer: it takes the lock for each schedule's turn,
// so a command waiting for the lock has it while the tick still has turns to take.
func TestStalledTickReleasesTheHostLockWithinItsBound(t *testing.T) {
	j, p := testVisualJournal(t)
	stalled := make(chan struct{}, 1)
	e := writerFixture(t, j, p, func(w http.ResponseWriter, r *http.Request, id, action string) bool {
		if !strings.HasPrefix(id, "writer-stalled") {
			return false
		}
		select {
		case stalled <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		w.WriteHeader(http.StatusGatewayTimeout)
		return true
	})
	const bound = 200 * time.Millisecond
	e.resumeLimit = bound
	now := time.Now().UTC()
	// Two schedules stall, so the tick has a turn after the first stalled one however the lock
	// passes between the tick and the command, and the run of a third is left after both.
	var stalls []scheduleState
	for _, writer := range []string{"writer-stalled-1", "writer-stalled-2"} {
		s := missedJob(p, now.Add(-time.Hour))
		s.Writers = []string{writer}
		stalls = append(stalls, s)
	}
	other := missedJob(p, now.Add(-time.Hour))
	for _, s := range append(slices.Clone(stalls), other) {
		if err := j.saveSchedule(s); err != nil {
			t.Fatal(err)
		}
	}
	tick := make(chan error, 1)
	start := time.Now()
	go func() { tick <- e.tickSchedules(context.Background(), func() time.Time { return now }) }()
	<-stalled
	// The command holds the lock a while once it has it. A tick that held the lock throughout
	// would have finished by then; one that takes it for each turn is still waiting for its next.
	type taken struct {
		after    time.Duration
		finished bool
	}
	command := make(chan taken, 1)
	go func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		after := time.Since(start)
		select {
		case err := <-tick:
			tick <- err
			command <- taken{after, true}
		case <-time.After(100 * time.Millisecond):
			command <- taken{after, false}
		}
	}()
	select {
	case c := <-command:
		if c.after < bound {
			t.Fatalf("the lock was free %v into a turn bounded by %v", c.after, bound)
		}
		if c.finished {
			t.Fatal("the tick held the host lock until it had finished")
		}
		if c.after > 2*bound+5*time.Second {
			t.Fatalf("the stalled turns held the lock for %v", c.after)
		}
	case <-time.After(2*bound + 10*time.Second):
		t.Fatal("a stalled tick kept the host lock past its bound")
	}
	err := <-tick
	for _, s := range stalls {
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), s.Installation.Policy.ID.String()) {
			t.Fatalf("the stalled tick reported %v", err)
		}
	}
	if !ticked(t, j, other) {
		t.Fatal("the schedule after the stalled ones did not tick")
	}
}

// PLAT-631. An agent asked to stop, perhaps while a tick waited for the host lock, starts no due
// run: one started then would fail before its first effect and lose its slot for good.
func TestDueRunWaitsForTheNextStartOnceTheAgentIsAskedToStop(t *testing.T) {
	j, p := testVisualJournal(t)
	e := writerFixture(t, j, p, nil)
	now := time.Now().UTC()
	due := missedJob(p, now)
	if err := j.saveSchedule(due); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	stop()
	if err := e.runDue(ctx, due.Installation.Policy.ID, func() time.Time { return now }); !errors.Is(err, context.Canceled) {
		t.Fatalf("a due run after the stop returned %v", err)
	}
	after, err := j.schedule(due.Installation.Policy.ID)
	if err != nil || len(after.Runs) != 0 || !after.Installation.Next.Equal(due.Installation.Next) {
		t.Fatalf("the stopped agent recorded %+v and moved the schedule to %v (%v)", after.Runs, after.Installation.Next, err)
	}
}
