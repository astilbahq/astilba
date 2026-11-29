package agent

import (
	"context"
	"net/http"
	"net/http/httptrace"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/backup"
	"github.com/astilbahq/astilba/services/platform/internal/domain"
	"github.com/containerd/errdefs"
	"github.com/google/uuid"
	"github.com/moby/moby/client"
)

// PLAT-633. Docker finishes stopping a writer after the agent stops waiting for it, so a
// backup the agent is asked to stop while it stops a writer must not take the writer, still
// running for now, as one it need not start. Within the stop budget the agent waits the stop
// out and starts the writer again. A budget too short for that keeps the writer recorded, and
// the agent's next start starts it.
func TestNativeWriterStillStoppingWhenTheAgentStopsRunsAgain(t *testing.T) {
	for _, test := range []struct {
		name   string
		budget time.Duration
	}{
		{name: "within_the_budget", budget: StopBudget},
		{name: "budget_spent", budget: time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			volume := uuid.New()
			// As process 1 a plain sleep ignores the stop signal, so Docker takes its whole
			// stop timeout, ten seconds, to stop the writer.
			w := newUnreadyWriter(t, domain.Application{Command: []string{"sleep", "600"}, Mounts: []domain.VolumeMount{{VolumeID: volume, Target: "/data"}}}, nil)
			e := w.engine
			asked, stop := context.WithCancel(context.Background())
			defer stop()
			e.Stop = NewStop(asked, test.budget)
			policy := backup.Policy{ID: uuid.New(), ServerID: w.plan.ServerID, EnvironmentID: w.plan.EnvironmentID, ResourceID: volume, Method: backup.QuiescedFiles, Plan: w.plan}
			s := scheduleState{Installation: backup.Installation{Policy: policy}, Runs: []backup.Run{}}
			if err := w.journal.saveSchedule(s); err != nil {
				t.Fatal(err)
			}
			writer := w.containerID()
			// The agent is asked to stop once Docker has the backup's stop of the writer, which
			// Docker carries on with though the agent stops waiting for it.
			var sent atomic.Pointer[time.Time]
			e.Docker = proxiedDocker(t, func(daemon http.Handler) http.Handler {
				return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/containers/"+writer+"/stop") || sent.Load() != nil {
						daemon.ServeHTTP(rw, r)
						return
					}
					now := time.Now()
					sent.Store(&now)
					trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { stop() }}
					daemon.ServeHTTP(rw, r.WithContext(httptrace.WithClientTrace(context.WithoutCancel(r.Context()), trace)))
				})
			})
			if err := e.dumpFiles(asked, &s, t.TempDir(), &backup.Manifest{RunID: uuid.New()}); err == nil {
				t.Fatal("a dump the agent stopped succeeded")
			}
			if sent.Load() == nil {
				t.Fatal("the backup never stopped the writer")
			}
			saved, err := w.journal.schedule(policy.ID)
			if err != nil {
				t.Fatal(err)
			}
			if test.budget == StopBudget {
				// Past the stop Docker had under way, which would leave a writer found running
				// stopped.
				time.Sleep(time.Until(sent.Load().Add(12 * time.Second)))
				if !w.running() || len(saved.Writers) != 0 || len(saved.Unsettled) != 0 {
					t.Fatalf("the writer runs %t, with %v recorded and %v unsettled", w.running(), saved.Writers, saved.Unsettled)
				}
				return
			}
			if !slices.Equal(saved.Writers, []string{writer}) || !slices.Equal(saved.Unsettled, []string{writer}) {
				t.Fatalf("the writer whose stop was under way was left with %v recorded and %v unsettled", saved.Writers, saved.Unsettled)
			}
			// Docker finishes the stop, and the writer stays down until the agent starts again.
			for deadline := time.Now().Add(20 * time.Second); w.running(); time.Sleep(250 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("Docker never finished stopping the writer")
				}
			}
			e.Stop = NewStop(context.Background(), StopBudget)
			if err = e.TickSchedules(context.Background()); err != nil {
				t.Fatal(err)
			}
			if saved, err = w.journal.schedule(policy.ID); err != nil || !w.running() || len(saved.Writers) != 0 || len(saved.Unsettled) != 0 {
				t.Fatalf("after the next start the writer runs %t, with %v recorded and %v unsettled (%v)", w.running(), saved.Writers, saved.Unsettled, err)
			}
		})
	}
}

// PLAT-630. An agent asked to stop while Docker is stalled, part way through a files backup with
// its writer stopped and its data helper created, stops within its stop budget, though removing
// the helper, starting the writer and removing the run's containers have from ten seconds to five
// minutes each. Each interrupted cleanup is recorded, and the agent's next start finishes them: the
// writer runs again, the helper is gone and the run fails as it would have, needing no one.
func TestNativeAgentStopsWithinItsBudgetOnAStalledDocker(t *testing.T) {
	const budget = 3 * time.Second
	volume := uuid.New()
	w := newUnreadyWriter(t, domain.Application{Command: []string{"sh", "-c", sleepWriter}, Mounts: []domain.VolumeMount{{VolumeID: volume, Target: "/data"}}}, nil)
	e := w.engine
	e.ResticCLI = "/opt/astilba-platform-tools/restic"
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	e.BackupRoots = []string{root}
	policy := backup.Policy{ID: uuid.New(), Name: "Files", WorkspaceID: uuid.New(), EnvironmentID: w.plan.EnvironmentID, ServerID: w.plan.ServerID, DestinationID: uuid.New(), ResourceID: volume, Generation: 1, Method: backup.QuiescedFiles, Schedule: backup.Schedule{Timezone: "UTC"}, Retain: 7, Enabled: true, Plan: w.plan}
	if err := policy.Validate(); err != nil {
		t.Fatal(err)
	}
	in := backup.Installation{Policy: policy, Destination: backup.Destination{ID: policy.DestinationID, Name: "Fixture", Kind: "filesystem", Root: root}, Access: backup.Access{Password: "disposable-repository-canary"}}
	if err := e.prepareRepository(context.Background(), &in, true); err != nil {
		t.Fatal(err)
	}
	s := scheduleState{Installation: in, Runs: []backup.Run{}}
	if err := w.journal.saveSchedule(s); err != nil {
		t.Fatal(err)
	}
	writer := w.containerID()

	// Docker stalls once it has created the run's data helper, and the agent is asked to stop.
	asked, stop := context.WithCancel(context.Background())
	defer stop()
	var stalled atomic.Bool
	var stoppedAt atomic.Pointer[time.Time]
	e.Docker = proxiedDocker(t, func(daemon http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if stalled.Load() {
				<-r.Context().Done()
				return
			}
			helper := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create") && strings.HasPrefix(r.URL.Query().Get("name"), "astilba-data-")
			if helper {
				stalled.Store(true)
			}
			daemon.ServeHTTP(rw, r)
			if helper {
				now := time.Now()
				stoppedAt.Store(&now)
				stop()
			}
		})
	})
	e.Stop = NewStop(asked, budget)
	run := uuid.New()
	if err := e.runScheduled(asked, &s, time.Now().UTC(), run, "", uuid.Nil); err == nil {
		t.Fatal("a run the agent stopped succeeded")
	}
	if stoppedAt.Load() == nil {
		t.Fatal("the run never created its data helper")
	}
	if took := time.Since(*stoppedAt.Load()); took > budget+2*time.Second {
		t.Fatalf("the agent took %s to stop with a %s budget", took, budget)
	}
	helper := "astilba-data-" + run.String()
	if _, err := w.docker.ContainerInspect(context.Background(), helper, client.ContainerInspectOptions{}); err != nil {
		t.Fatal("the stalled Docker didn't keep the run's helper: ", err)
	}
	stored, err := w.journal.schedule(policy.ID)
	if err != nil || w.running() || !slices.Equal(stored.Writers, []string{writer}) || len(stored.Unsettled) != 0 {
		t.Fatalf("the stopped run left the writer running %t, with %v recorded and %v unsettled (%v)", w.running(), stored.Writers, stored.Unsettled, err)
	}
	if len(stored.Runs) != 1 || stored.Runs[0].State != "running" || stored.Unremoved == nil || stored.Unremoved.Run != run || stored.Unremoved.State != "failed" {
		t.Fatalf("the stopped run was left as %+v, with %+v to remove", stored.Runs, stored.Unremoved)
	}

	// The next start, with Docker answering again.
	stalled.Store(false)
	e.Docker, e.Stop = w.docker, NewStop(context.Background(), StopBudget)
	if err = e.TickSchedules(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err = w.docker.ContainerInspect(context.Background(), helper, client.ContainerInspectOptions{}); !errdefs.IsNotFound(err) {
		t.Fatal("the next start left the run's helper: ", err)
	}
	stored, err = w.journal.schedule(policy.ID)
	if err != nil || !w.running() || len(stored.Writers) != 0 || stored.Unremoved != nil || len(stored.Runs) != 1 || stored.Runs[0].State != "failed" || !strings.Contains(stored.Runs[0].Note, "agent stopping") || hasUncertainRun(stored) {
		t.Fatalf("after the next start the writer runs %t, with %v recorded, and the run is %+v (%v)", w.running(), stored.Writers, stored.Runs, err)
	}
}
