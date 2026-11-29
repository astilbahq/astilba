package agent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/backup"
	"github.com/astilbahq/astilba/services/platform/internal/deployment"
	"github.com/google/uuid"
	"github.com/moby/moby/client"
)

// compromiseDocker is a Docker that has a container labelled with a run while left is set, which
// no removal takes away, and nothing else.
func compromiseDocker(t *testing.T, left *atomic.Bool) *client.Client {
	t.Helper()
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			if left.Load() {
				_, _ = w.Write([]byte(`[{"Id":"left","Names":["/left"],"State":"exited"}]`))
			} else {
				_, _ = w.Write([]byte(`[]`))
			}
			return
		}
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"message":"absent"}`))
	}))
	t.Cleanup(daemon.Close)
	docker, err := client.New(client.WithHost(daemon.URL), client.WithAPIVersion("1.54"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { docker.Close() })
	return docker
}

// restoreEnd is how a restore's contexts stood when its work returned its refusal.
type restoreEnd struct {
	name string
	// ctx and runCtx are the command's context and the run's own, and stopping says whether the
	// agent was asked to stop.
	contexts func() (ctx, runCtx context.Context, stopping bool)
}

func cancelled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func expired(ctx context.Context) context.Context {
	expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	_ = cancel
	return expired
}

// restoreEnds are what can end a restore just after it refuses its database.
var restoreEnds = []restoreEnd{
	{"nothing", func() (context.Context, context.Context, bool) {
		return context.Background(), context.Background(), false
	}},
	{"a cancel", func() (context.Context, context.Context, bool) { ctx := cancelled(); return ctx, ctx, false }},
	{"the run's time limit", func() (context.Context, context.Context, bool) {
		return context.Background(), expired(context.Background()), false
	}},
	{"its command's time limit", func() (context.Context, context.Context, bool) {
		ctx := expired(context.Background())
		return ctx, ctx, false
	}},
	{"the agent stopping", func() (context.Context, context.Context, bool) { ctx := cancelled(); return ctx, ctx, true }},
}

// stoppingEngine is e asked to stop when stopping is set, with a short stop budget.
func stoppingEngine(e *Engine, stopping bool) {
	asked := context.Background()
	if stopping {
		asked = cancelled()
	}
	e.Stop = NewStop(asked, 200*time.Millisecond)
}

// refusedRestoreRun is a schedule whose restore run began changing things.
func refusedRestoreRun(t *testing.T, e *Engine, plan deployment.Plan) (scheduleState, backup.Run) {
	t.Helper()
	p := backup.Policy{ID: uuid.New(), Name: "Database", WorkspaceID: uuid.New(), EnvironmentID: plan.EnvironmentID, ServerID: plan.ServerID, DestinationID: uuid.New(), ResourceID: uuid.New(), Generation: 1, Method: "postgres-logical", Schedule: backup.Schedule{Timezone: "UTC"}, Retain: 1, Enabled: true, Plan: plan}
	r := backup.Run{ID: uuid.New(), PolicyID: p.ID, Generation: 1, ScheduledAt: time.Now().UTC(), StartedAt: time.Now().UTC(), State: "running", TargetID: uuid.New(), Snapshot: strings.Repeat("b", 64)}
	s := scheduleState{Installation: backup.Installation{Policy: p, Next: time.Now().Add(time.Hour)}, Runs: []backup.Run{r}}
	if err := e.Journal.saveSchedule(s); err != nil {
		t.Fatal(err)
	}
	return s, r
}

// PLAT-653. A scheduled restore that refused its database, which may have been compromised, warns
// of it however its run ended just after the refusal: its run is failed with the warning, and its
// command fails with it rather than being cancelled.
func TestScheduledRestoreEndedJustAfterARefusalWarns(t *testing.T) {
	refusal := clusterRefusal("a database the backup doesn't hold")
	warning := runCompromise(refusal)
	for _, end := range restoreEnds {
		t.Run(end.name, func(t *testing.T) {
			j, plan := testVisualJournal(t)
			var left atomic.Bool
			e := &Engine{Journal: j, Docker: compromiseDocker(t, &left)}
			ctx, runCtx, stopping := end.contexts()
			stoppingEngine(e, stopping)
			s, r := refusedRestoreRun(t, e, plan)
			c := restoreCommand(t, e, s, r)
			err := e.endRun(ctx, runCtx, &s, 0, r, r.Snapshot, nil, refusal)
			if !errors.As(err, new(clusterRefusal)) {
				t.Fatal("the refused run ended with ", err)
			}
			stored, err2 := j.schedule(s.Installation.Policy.ID)
			if err2 != nil || stored.Runs[0].State != "failed" || stored.Runs[0].Note != warning || stored.Runs[0].Verified || stored.Runs[0].FinishedAt == nil {
				t.Fatalf("the refused run was settled as %+v %v", stored.Runs, err2)
			}
			// The restore's command fails with the warning too. One the agent stopped before it
			// finished is settled by its run at the next start, whether or not it was cancelled
			// since.
			parent := context.Background()
			if stopping {
				parent = ctx
			}
			if err = e.endBackup(parent, ctx, c.Id, "restore", err); stopping != errors.Is(err, context.Canceled) || !stopping && err != nil {
				t.Fatal("the refused restore's command ended with ", err)
			}
			if stopping {
				if err = j.Mutate(c.Id, func(r *Record) { r.Command.CancelRequested = true }); err != nil {
					t.Fatal(err)
				}
				e.Stop = NewStop(context.Background(), StopBudget)
				if err = e.Execute(context.Background(), c); err != nil {
					t.Fatal(err)
				}
			}
			if record, err := j.Record(c.Id); err != nil || record.Report.State != "failed" || record.Report.Note != warning {
				t.Fatalf("the refused restore's command ended %s: %s %v", record.Report.State, record.Report.Note, err)
			}
		})
	}
}

// restoreCommand is the accepted command of restore run r, s's, which began changing things.
func restoreCommand(t *testing.T, e *Engine, s scheduleState, r backup.Run) api.ExecutionCommand {
	t.Helper()
	c := scheduleCommand(s.Installation.Policy, backup.Command{Action: "restore", RunID: r.ID, Snapshot: r.Snapshot, TargetID: r.TargetID}, time.Now().Add(time.Minute))
	if _, err := e.Journal.Accept(c); err != nil {
		t.Fatal(err)
	}
	if err := e.checkpoint(c.Id, "backup-effect"); err != nil {
		t.Fatal(err)
	}
	return c
}

// PLAT-653. A refused restore whose containers the agent couldn't confirm gone keeps its warning
// however the run and its command are later settled: as needing attention, by the restore itself or
// by the agent's next start, and by a local operator's resolve-run.
func TestRefusedRestoreKeepsItsWarningThroughItsCleanup(t *testing.T) {
	refusal := clusterRefusal("a setting outside the database")
	warning := runCompromise(refusal)
	settled := func(t *testing.T, j *Journal, s scheduleState, state string, rest string) {
		t.Helper()
		stored, err := j.schedule(s.Installation.Policy.ID)
		if err != nil || stored.Unremoved != nil || stored.Runs[0].State != state || !strings.HasPrefix(stored.Runs[0].Note, warning+" ") || !strings.Contains(stored.Runs[0].Note, rest) || len(stored.Runs[0].Note) > backup.NoteLimit {
			t.Fatalf("the refused run was settled as %+v %+v %v", stored.Runs, stored.Unremoved, err)
		}
	}
	commandSettled := func(t *testing.T, j *Journal, c api.ExecutionCommand, state, rest string) {
		t.Helper()
		record, err := j.Record(c.Id)
		if err != nil || record.Report.State != api.ExecutionState(state) || !strings.HasPrefix(record.Report.Note, warning+" ") || !strings.HasSuffix(record.Report.Note, rest) {
			t.Fatalf("the refused restore's command was settled as %s: %s %v", record.Report.State, record.Report.Note, err)
		}
	}
	for _, stopped := range []bool{false, true} {
		name := "its cleanup unconfirmed"
		if stopped {
			name = "the agent stopping during its cleanup"
		}
		t.Run(name, func(t *testing.T) {
			j, plan := testVisualJournal(t)
			var left atomic.Bool
			left.Store(true)
			e := &Engine{Journal: j, Docker: compromiseDocker(t, &left)}
			stoppingEngine(e, stopped)
			s, r := refusedRestoreRun(t, e, plan)
			c := restoreCommand(t, e, s, r)
			ctx := context.Background()
			if stopped {
				ctx = cancelled()
			}
			err := e.endRun(ctx, ctx, &s, 0, r, r.Snapshot, nil, refusal)
			if !errors.As(err, new(clusterRefusal)) {
				t.Fatal("the refused run ended with ", err)
			}
			err = e.endBackup(ctx, ctx, c.Id, "restore", err)
			held := "An interrupted local schedule requires inspection and resolve-run before another host operation."
			if stopped {
				stored, err2 := j.schedule(s.Installation.Policy.ID)
				if !errors.Is(err, context.Canceled) || err2 != nil || stored.Runs[0].State != "running" || stored.Unremoved == nil || stored.Unremoved.Note != warning {
					t.Fatalf("the run the agent stopped during its cleanup was left as %+v %+v %v %v", stored.Runs, stored.Unremoved, err, err2)
				}
				// The next start still finds its container, and the run holds the host.
				e.Stop = NewStop(context.Background(), StopBudget)
				err = e.Execute(context.Background(), c)
			} else {
				held = interruptedBackupNote
			}
			if err != nil {
				t.Fatal(err)
			}
			settled(t, j, s, "needs_attention", "cleanup could not be confirmed")
			commandSettled(t, j, c, "needs_attention", held)
			// A local operator inspects the host and resolves the run.
			if err := e.ResolveScheduledRun(context.Background(), s.Installation.Policy.ID, r.ID); err != nil {
				t.Fatal(err)
			}
			settled(t, j, s, "failed", "Local operator resolved")
			commandSettled(t, j, c, "failed", resolvedRunNote)
		})
	}
	// A run the agent stopped during its cleanup that a local operator resolves before the agent
	// settles it keeps the warning its Unremoved record holds.
	t.Run("resolved before the next start settles it", func(t *testing.T) {
		j, plan := testVisualJournal(t)
		var left atomic.Bool
		e := &Engine{Journal: j, Docker: compromiseDocker(t, &left)}
		s, r := refusedRestoreRun(t, e, plan)
		s.Runs[0].Note, s.Unremoved = unremovedNote, &unremovedRun{Run: r.ID, State: "failed", Note: warning}
		if err := j.saveSchedule(s); err != nil {
			t.Fatal(err)
		}
		if err := e.ResolveScheduledRun(context.Background(), s.Installation.Policy.ID, r.ID); err != nil {
			t.Fatal(err)
		}
		settled(t, j, s, "failed", "Local operator resolved")
	})
}

// PLAT-653. A restore onto a new server that refused its database, which may have been
// compromised, fails with that warning however it ended just after the refusal, and keeps it when
// its cleanup can't be confirmed and a local operator resolves it.
func TestRecoveryRestoreEndedJustAfterARefusalWarns(t *testing.T) {
	refusal := clusterRefusal("a role or membership the restore didn't create")
	warning := recoveryCompromise(refusal)
	for _, end := range restoreEnds {
		for _, removed := range []bool{true, false} {
			name := end.name + ", its containers removed"
			if !removed {
				name = end.name + ", its cleanup unconfirmed"
			}
			if !removed && end.name != "a cancel" && end.name != "the agent stopping" {
				// Each unconfirmed cleanup takes seconds; the others end the same way.
				continue
			}
			t.Run(name, func(t *testing.T) {
				j, plan := testVisualJournal(t)
				var left atomic.Bool
				left.Store(!removed)
				e := &Engine{Journal: j, Docker: compromiseDocker(t, &left)}
				ctx, runCtx, stopping := end.contexts()
				stoppingEngine(e, stopping)
				parent := context.Background()
				if stopping {
					parent = ctx
				}
				c, v := recoveryCommand(t, plan, nil)
				if _, err := j.Accept(c); err != nil {
					t.Fatal(err)
				}
				if err := e.checkpoint(c.Id, recoveryEffect); err != nil {
					t.Fatal(err)
				}
				err := e.endRecovery(parent, ctx, runCtx, c.Id, v, true, refusal)
				if stopping && !removed {
					if !errors.Is(err, errStopping) {
						t.Fatal("a restore the agent stopped during its cleanup ended with ", err)
					}
					// Its next start finds its containers gone.
					left.Store(false)
					e.Stop = NewStop(context.Background(), StopBudget)
					err = e.Execute(context.Background(), c)
				}
				if err != nil {
					t.Fatal(err)
				}
				record, err := j.Record(c.Id)
				switch {
				case err != nil:
					t.Fatal(err)
				case removed || stopping:
					if record.Report.State != "failed" || !strings.HasPrefix(record.Report.Note, warning+" ") {
						t.Fatalf("the refused restore ended %s: %s", record.Report.State, record.Report.Note)
					}
					return
				case record.Report.State != "needs_attention" || !strings.HasPrefix(record.Report.Note, warning+" "):
					t.Fatalf("the refused restore left to inspect ended %s: %s", record.Report.State, record.Report.Note)
				}
				// A local operator's retry, which replaces its note, finds its container still there.
				if err = j.Retry(c.Id); err != nil {
					t.Fatal(err)
				}
				if err = e.Execute(context.Background(), c); err != nil {
					t.Fatal(err)
				}
				if record, err = j.Record(c.Id); err != nil || record.Report.State != "needs_attention" || !strings.HasPrefix(record.Report.Note, warning+" ") {
					t.Fatalf("the retried restore ended %s: %s %v", record.Report.State, record.Report.Note, err)
				}
				if err = e.ResolveScheduledRun(context.Background(), v.Installation.Policy.ID, v.RunID); err != nil {
					t.Fatal(err)
				}
				if record, err = j.Record(c.Id); err != nil || record.Report.State != "failed" || !strings.HasPrefix(record.Report.Note, warning+" ") || !strings.HasSuffix(record.Report.Note, resolvedRunNote) {
					t.Fatalf("the resolved restore ended %s: %s %v", record.Report.State, record.Report.Note, err)
				}
			})
		}
	}
}

// A note that settles a refused restore later keeps its warning whole, within the length
// management accepts.
func TestKeepCompromiseKeepsTheWarningWhole(t *testing.T) {
	warning := runCompromise(clusterRefusal("a database the backup doesn't hold"))
	if got := keepCompromise("Some note. "+warning+" More.", "Settled."); got != warning+" Settled." {
		t.Fatalf("kept %q", got)
	}
	if got := keepCompromise("No warning.", "Settled."); got != "Settled." {
		t.Fatalf("kept %q", got)
	}
	if got := keepCompromise(warning, strings.Repeat("é", backup.NoteLimit)); !strings.HasPrefix(got, warning+" ") || len(got) > backup.NoteLimit || !strings.HasSuffix(got, "é") {
		t.Fatalf("kept %d bytes: %q", len(got), got)
	}
	recovery := recoveryCompromise(clusterRefusal("an enabled subscription"))
	if got := keepCompromise(recovery+" Its cleanup could not be confirmed.", resolvedRunNote); got != recovery+" "+resolvedRunNote {
		t.Fatalf("kept %q", got)
	}
}
