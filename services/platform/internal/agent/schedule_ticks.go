package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/backup"
	"github.com/astilbahq/astilba/services/platform/internal/execution"
	"github.com/google/uuid"
)

// TickSchedules is independent of management connectivity. It shares the host
// execution lock with deployments and persists each run before external effects.
func (e *Engine) TickSchedules(ctx context.Context) error { return e.tickSchedules(ctx, time.Now) }

// tickSchedules settles every schedule, resuming the writers a backup left stopped and marking
// the runs the agent stopped during, and then starts each due run, earliest first. It lists and
// settles the schedules in one turn of the host lock, and takes a turn of its own for each
// schedule's writers or due run, each bounded by its resume or run, so a schedule whose writers
// don't start or whose run is long holds neither the other schedules nor a command for longer.
// Once writers are settled it lists the schedules again, so those they held run in this tick.
// Each turn checks afresh what it acts on, since a command may have run in between. A schedule
// that fails its turn is recorded in the error returned, and the others carry on.
func (e *Engine) tickSchedules(ctx context.Context, clock func() time.Time) error {
	var failed error
	turn := func(id uuid.UUID, fn func() error) (bool, error) {
		err := e.scheduleTurn(fn)
		switch {
		case errors.Is(err, errScheduleWait) || errors.Is(err, errSchedulesHeld):
			return false, failed
		case ctx.Err() != nil:
			return false, errors.Join(failed, ctx.Err())
		case err != nil && id == uuid.Nil:
			return false, errors.Join(failed, err)
		case err != nil:
			failed = errors.Join(failed, fmt.Errorf("schedule %s: %w", id, err))
		}
		return true, nil
	}
	var stopped, due []uuid.UUID
	if more, err := turn(uuid.Nil, func() error {
		states, err := e.Journal.scheduleStates()
		if err != nil {
			return err
		}
		for i := range states {
			s := &states[i]
			if err := e.settleRuns(s, clock); err != nil {
				failed = errors.Join(failed, fmt.Errorf("schedule %s: %w", s.Installation.Policy.ID, err))
			}
			if len(s.Writers) > 0 {
				stopped = append(stopped, s.Installation.Policy.ID)
			}
		}
		// Schedules due once their writers are settled are listed after.
		if len(stopped) == 0 {
			due = dueSchedules(states, clock().UTC())
		}
		return nil
	}); !more {
		return err
	}
	for _, id := range stopped {
		if more, err := turn(id, func() error { return e.settleStoppedWriters(ctx, id) }); !more {
			return err
		}
	}
	if len(stopped) > 0 {
		if more, err := turn(uuid.Nil, func() error {
			states, err := e.Journal.scheduleStates()
			due = dueSchedules(states, clock().UTC())
			return err
		}); !more {
			return err
		}
	}
	for _, id := range due {
		if more, err := turn(id, func() error { return e.runDue(ctx, id, clock) }); !more {
			return err
		}
	}
	return failed
}

// errScheduleWait is a turn's report that the host isn't free for schedules, and errSchedulesHeld
// that a run left uncertain holds them all. Either way the rest of the tick waits for a later one.
var (
	errScheduleWait  = errors.New("the host is not free for schedules")
	errSchedulesHeld = errors.New("an uncertain run holds the host's schedules")
)

// scheduleTurn runs fn holding the host lock, once the host is free for schedules, and returns
// errScheduleWait otherwise. It checks that afresh on each turn, since a command may have run
// since the last. A schedule due while a command pulls its images runs on a later tick.
func (e *Engine) scheduleTurn(fn func() error) error {
	if !e.lockUnlessLent() {
		return errScheduleWait
	}
	defer e.mu.Unlock()
	if held, err := e.Journal.recoveryHeld(); err != nil || held {
		return cmp.Or(err, errScheduleWait)
	}
	if blocked, err := e.Journal.hasCrossHostBarrier(); err != nil || blocked {
		return cmp.Or(err, errScheduleWait)
	}
	upgrades, err := e.Journal.upgrades()
	if err != nil {
		return err
	}
	for _, u := range upgrades {
		if u.Status.Active() {
			return errScheduleWait
		}
	}
	pending, err := e.Journal.Pending()
	if err != nil {
		return err
	}
	for _, r := range pending {
		if !execution.Terminal(r.Report.State) {
			return errScheduleWait
		}
	}
	return fn()
}

// settleRuns settles the runs of s the agent stopped during: one stopped while removing its
// containers takes the outcome it reached once they are gone, one stopped before its first effect
// failed, and any other is left to inspect.
func (e *Engine) settleRuns(s *scheduleState, clock func() time.Time) error {
	changed := e.settleUnremoved(s)
	changed = settleUnstarted(s, clock().UTC()) || changed
	for i := range s.Runs {
		if s.Runs[i].State == "running" && (s.Unremoved == nil || s.Runs[i].ID != s.Unremoved.Run) {
			s.Runs[i].State = "needs_attention"
			// The run keeps its record of writers Docker no longer had.
			s.Runs[i].Note = joinNote("The agent restarted during this run. Inspect its resources before authorizing another policy generation.", keptRemovedWriters(s.Runs[i].Note))
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return e.Journal.saveSchedule(*s)
}

// settleStoppedWriters settles the writers schedule id's last backup left stopped. Those that
// don't start stay recorded, and the schedule runs nothing until a later tick starts them.
func (e *Engine) settleStoppedWriters(ctx context.Context, id uuid.UUID) error {
	s, err := e.Journal.schedule(id)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return e.settleWriters(ctx, &s)
}

// settleWriters settles, within writerResumeTimeout and the agent's stop budget, the writers s's last backup left stopped:
// those Docker no longer has are recorded as removed, and the rest are started again. Only a
// caller that holds the engine's lock, with no run in progress, may call it.
func (e *Engine) settleWriters(ctx context.Context, s *scheduleState) error {
	if len(s.Writers) == 0 {
		return nil
	}
	resume, cancel := e.cleanupContext(ctx, e.resumeTimeout())
	defer cancel()
	if err := e.settleRemovedWriters(resume, s, false); err != nil || len(s.Writers) == 0 {
		return err
	}
	return e.resumeBackupWriters(resume, s)
}

// dueSchedules lists the schedules among states whose run is due at now, earliest first, or none
// while a run left uncertain holds them all. A schedule whose writers are still stopped runs
// nothing until settleWriters starts them.
func dueSchedules(states []scheduleState, now time.Time) []uuid.UUID {
	if slices.ContainsFunc(states, hasUncertainRun) {
		return nil
	}
	sort.Slice(states, func(i, j int) bool { return states[i].Installation.Next.Before(states[j].Installation.Next) })
	var due []uuid.UUID
	for _, s := range states {
		if dueAt(s, now) {
			due = append(due, s.Installation.Policy.ID)
		}
	}
	return due
}

func dueAt(s scheduleState, now time.Time) bool {
	p := s.Installation.Policy
	return !p.Coordinated && len(s.Writers) == 0 && p.Enabled && !s.Installation.Next.IsZero() && !now.Before(s.Installation.Next)
}

// runDue starts schedule id's run if it is still due, unless a run left uncertain since holds the
// host's schedules. An agent asked to stop, perhaps while this turn waited for the lock, starts
// nothing: the run would fail before its first effect and lose its slot, which the agent's next
// start takes up under the catch-up rules.
func (e *Engine) runDue(ctx context.Context, id uuid.UUID, clock func() time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	states, err := e.Journal.scheduleStates()
	if err != nil {
		return err
	}
	if slices.ContainsFunc(states, hasUncertainRun) {
		return errSchedulesHeld
	}
	i := slices.IndexFunc(states, func(s scheduleState) bool { return s.Installation.Policy.ID == id })
	s, now := scheduleState{}, clock().UTC()
	if i >= 0 {
		s = states[i]
	}
	if i < 0 || !dueAt(s, now) {
		return nil
	}
	p := s.Installation.Policy
	if p.RequiresQuiescence() {
		active, err := e.Journal.unit(p.Plan.UnitID)
		if err != nil {
			return err
		}
		if active.Plan.Specification.HasRemotePlacement() {
			return nil
		}
	}
	at, future, err := p.Schedule.Due(s.Installation.Next, now)
	if err != nil {
		return err
	}
	s.Installation.Next = future
	if p.Method == "container-job" && now.Sub(at) > time.Minute {
		end := now
		if err = trimRunHistory(&s, 127); err != nil {
			return err
		}
		s.Runs = append(s.Runs, backup.Run{ID: backup.RunID(p, at), PolicyID: p.ID, Generation: p.Generation, ScheduledAt: at, StartedAt: now, FinishedAt: &end, State: "skipped", Note: "Missed container job skipped; no external effects were replayed."})
		return e.Journal.saveSchedule(s)
	}
	// A run that fails records why in its history.
	if err = e.runScheduled(ctx, &s, at, backup.RunID(p, at), "", uuid.Nil); err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}
