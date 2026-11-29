package agent

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/backup"
	"github.com/google/uuid"
)

// PLAT-630. Every cleanup keeps its own bound until the agent is asked to stop, however the
// work before it ended, and from then they all end with one stop budget, however many follow
// one another and whenever each began.
func TestCleanupsShareTheStopBudget(t *testing.T) {
	const bound, budget = time.Minute, 300 * time.Millisecond
	// ended is how long after start ctx ended, or -1 if it did not within a few seconds.
	ended := func(start time.Time, ctx context.Context) time.Duration {
		select {
		case <-ctx.Done():
			return time.Since(start)
		case <-time.After(5 * time.Second):
			return -1
		}
	}
	asked, stop := context.WithCancel(context.Background())
	defer stop()
	e := &Engine{Stop: NewStop(asked, budget)}
	// The work before the cleanup ended, at its time limit, before the agent was asked to stop.
	work, endWork := context.WithTimeout(context.Background(), time.Nanosecond)
	defer endWork()
	<-work.Done()
	before, cancelBefore := e.cleanupContext(work, bound)
	defer cancelBefore()
	time.Sleep(budget)
	if before.Err() != nil {
		t.Fatal("a cleanup ended with the work it follows, before the agent was asked to stop")
	}
	start := time.Now()
	stop()
	time.Sleep(budget / 2)
	// A cleanup that begins once the agent is stopping has only what is left of the budget.
	after, cancelAfter := e.cleanupContext(context.Background(), bound)
	defer cancelAfter()
	for name, ctx := range map[string]context.Context{"begun before the stop": before, "begun after it": after} {
		if took := ended(start, ctx); took < budget || took > budget+time.Second {
			t.Fatalf("the cleanup %s ended %s after the agent was asked to stop", name, took)
		}
	}
	spent, cancelSpent := e.cleanupContext(context.Background(), bound)
	defer cancelSpent()
	if spent.Err() == nil {
		t.Fatal("a cleanup begun once the budget was spent had time left")
	}

	never := &Engine{}
	cleanup, cancel := never.cleanupContext(work, budget)
	if took := ended(time.Now(), cleanup); took < budget || took > budget+time.Second {
		t.Fatalf("an engine never stopped ended its cleanup after %s", took)
	}
	cancel()
}

// PLAT-630. An agent asked to stop while Docker is stalled stops within its budget, though the
// run's own cleanup, and then the removal of its containers, have thirty seconds each. Nothing is
// judged meanwhile: the run and its command are left running, recorded for the next start, which
// removes the run's containers and settles both as they would have been settled.
func TestAgentStoppedOnAStalledDockerLeavesTheRunToItsNextStart(t *testing.T) {
	const budget = 500 * time.Millisecond
	var stalled atomic.Bool
	asked, stop := context.WithCancel(context.Background())
	defer stop()
	var stoppedAt atomic.Pointer[time.Time]
	e, p, created := stallingJobFixture(t, "running", &stalled, func() {
		now := time.Now()
		stoppedAt.Store(&now)
		stop()
	})
	e.Stop = NewStop(asked, budget)
	p.TimeoutSeconds = 60
	if err := e.Journal.saveSchedule(scheduleState{Installation: backup.Installation{Policy: p, Next: time.Now().Add(time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	c := scheduleCommand(p, backup.Command{Action: "backup", RunID: uuid.New()}, time.Now().Add(time.Minute))
	if err := e.Execute(asked, c); err == nil {
		t.Fatal("the stopped command reported no error")
	}
	if took := time.Since(*stoppedAt.Load()); took > budget+time.Second {
		t.Fatalf("the agent took %s to stop with a %s budget", took, budget)
	}
	record, err := e.Journal.Record(c.Id)
	if err != nil || record.Report.State != "running" {
		t.Fatal("the stopped command was settled as", record.Report.State, record.Report.Note, err)
	}
	stored, err := e.Journal.schedule(p.ID)
	if err != nil || *created != 1 || len(stored.Runs) != 1 || stored.Runs[0].State != "running" || stored.Runs[0].Note != unremovedNote {
		t.Fatal("the stopped run was left as", stored.Runs, err)
	}
	if u := stored.Unremoved; u == nil || u.Run != stored.Runs[0].ID || u.State != "failed" || !strings.Contains(u.Note, "agent stopping") {
		t.Fatalf("the run's unfinished removal was recorded as %+v", u)
	}
	if !hasUncertainRun(stored) {
		t.Fatal("the run's containers may still be running, but it holds nothing")
	}
	// The writers a backup's resume left stopped, had the budget cut that too, stay recorded.
	stored.Writers = []string{"source"}
	if err = e.Journal.saveSchedule(stored); err != nil {
		t.Fatal(err)
	}
	// A command replayed while the agent stops is not judged either.
	if err = e.Execute(asked, c); !errors.Is(err, errStopping) {
		t.Fatal("a command replayed while the agent stops ended with ", err)
	}
	if record, err = e.Journal.Record(c.Id); err != nil || record.Report.State != "running" {
		t.Fatal("the command replayed while the agent stops was settled as", record.Report.State, record.Report.Note, err)
	}

	// The next start, with Docker answering again, replays the command, which holds the ticks
	// until it ends, so it first finishes what the stop left, as a tick would.
	stalled.Store(false)
	e.Stop = NewStop(context.Background(), budget)
	if err = e.Execute(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if record, err = e.Journal.Record(c.Id); err != nil || record.Report.State != "failed" {
		t.Fatal("the next start settled the command as", record.Report.State, record.Report.Note, err)
	}
	if stored, err = e.Journal.schedule(p.ID); err != nil || stored.Unremoved != nil || len(stored.Writers) != 0 || len(stored.Runs) != 1 || stored.Runs[0].State != "failed" || !strings.Contains(stored.Runs[0].Note, "agent stopping") || stored.Runs[0].FinishedAt == nil || hasUncertainRun(stored) {
		t.Fatal("the next start settled the run as", stored.Runs, stored.Unremoved, err)
	}
}

// PLAT-630. An upgrade the agent's next start takes up before any tick, which it holds, finds
// what the stop left of a schedule finished, as any other command does, rather than refusing
// the host for a run nothing settled.
func TestUpgradeAfterAStopFindsTheStoppedRunSettled(t *testing.T) {
	e, p, _ := scheduledJobFixture(t, "")
	run := uuid.New()
	started := time.Now().UTC()
	s := scheduleState{Installation: backup.Installation{Policy: p, Next: started.Add(time.Hour)}, Runs: []backup.Run{{ID: run, PolicyID: p.ID, State: "running", Note: unremovedNote, StartedAt: started}}, Unremoved: &unremovedRun{Run: run, State: "failed", Note: "Run stopped by the agent stopping."}}
	if err := e.Journal.saveSchedule(s); err != nil {
		t.Fatal(err)
	}
	c := api.ExecutionCommand{Id: uuid.New(), ServerId: p.ServerID, EnvironmentId: p.EnvironmentID, ResourceId: uuid.New(), Kind: "upgrade", Action: "inspect", PlanHash: strings.Repeat("a", 64), Generation: 1, Deadline: time.Now().Add(time.Minute)}
	if err := e.Execute(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	stored, err := e.Journal.schedule(p.ID)
	if err != nil || stored.Unremoved != nil || len(stored.Runs) != 1 || stored.Runs[0].State != "failed" || hasUncertainRun(stored) {
		t.Fatal("the upgrade found the stopped run as", stored.Runs, stored.Unremoved, err)
	}
}
