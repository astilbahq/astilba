package agent

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"slices"
	"sort"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/backup"
	"github.com/astilbahq/astilba/services/platform/internal/deadline"
	"github.com/astilbahq/astilba/services/platform/internal/execution"
	"github.com/astilbahq/astilba/services/platform/internal/stablejson"
	"github.com/google/uuid"
	bolt "go.etcd.io/bbolt"
)

type scheduleState struct {
	Installation backup.Installation
	Runs         []backup.Run
	Sequence     int64
	Writers      []string
	// Unsettled are the Writers whose stop the agent sent without seeing it finish, so that
	// Docker may still be stopping them; see resumeBackupWriters. Agents that don't know it
	// start only a writer they find stopped, as they always have.
	Unsettled []string `json:",omitzero"`
	// Unremoved is a run the agent stopped while removing its containers. The run stays
	// running, holding the outcome it reached, until a later start confirms its containers
	// are gone; see settleUnremoved. Agents that don't know it find the run uncertain.
	Unremoved *unremovedRun `json:",omitzero"`
	// BeforeEffects names the run recorded as running that has changed nothing outside the
	// journal yet. It is cleared, durably, just before the run's first external effect, so a
	// run that fails or stops while it is set is known to have done nothing. Agents that don't
	// know it treat such a run as uncertain, as they always have.
	BeforeEffects uuid.UUID `json:",omitzero"`
}

// scheduleBuckets are the buckets a schedule can be in, newest first. A schedule that earlier
// binaries would run wrongly is kept in the newest bucket they don't read, with a disabled mirror
// in "schedules" that keeps its runs and writers, so they leave it alone:
//   - schedules-v2 holds general and coordinated schedules.
//   - schedules-v3 holds backups to a destination with a prefix. Every binary that reads
//     schedules-v2 would drop the prefix, and back up to, prune and restore from the bucket's root.
var scheduleBuckets = []string{"schedules-v3", "schedules-v2", "schedules"}

// dropRetiredSchedules removes a schedule's record in a newer bucket once "schedules" no longer
// holds it. Every agent keeps a schedule in "schedules", or its mirror there, for as long as it
// keeps it at all, so a record left alone elsewhere was retired by an earlier agent, which knew
// only the buckets before it.
func dropRetiredSchedules(tx *bolt.Tx) error {
	legacy := tx.Bucket([]byte("schedules"))
	for _, bucket := range scheduleBuckets[:len(scheduleBuckets)-1] {
		b := tx.Bucket([]byte(bucket))
		retired := [][]byte{}
		if err := b.ForEach(func(k, _ []byte) error {
			if legacy.Get(k) == nil {
				retired = append(retired, slices.Clone(k))
			}
			return nil
		}); err != nil {
			return err
		}
		for _, k := range retired {
			if err := b.Delete(k); err != nil {
				return err
			}
		}
	}
	return nil
}

func (j *Journal) scheduleIn(tx *bolt.Tx, id string) (scheduleState, error) {
	var out scheduleState
	found := false
	for _, bucket := range scheduleBuckets {
		var v scheduleState
		err := j.get(tx, bucket, id, &v)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return v, err
		}
		// A schedule in an older bucket replaces one in a newer bucket only once an earlier binary
		// has changed it since: its mirror is otherwise exactly as new.
		if !found || v.Installation.Policy.Generation > out.Installation.Policy.Generation || v.Installation.Policy.Generation == out.Installation.Policy.Generation && v.Sequence > out.Sequence {
			out = v
		}
		found = true
	}
	protectRestoreSources(&out)
	if !found {
		return out, os.ErrNotExist
	}
	return out, nil
}
func (j *Journal) schedule(id uuid.UUID) (scheduleState, error) {
	var v scheduleState
	err := j.db.View(func(tx *bolt.Tx) error { var err error; v, err = j.scheduleIn(tx, id.String()); return err })
	return v, err
}
func (j *Journal) saveSchedule(v scheduleState) error {
	return j.db.Update(func(tx *bolt.Tx) error { return j.putSchedule(tx, v) })
}
func (j *Journal) putSchedule(tx *bolt.Tx, v scheduleState) error {
	if err := trimRunHistory(&v, 128); err != nil {
		return err
	}
	id := v.Installation.Policy.ID.String()
	old, err := j.scheduleIn(tx, id)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	v.Sequence = old.Sequence + 1
	bucket := "schedules"
	switch {
	case v.Installation.Destination.Prefix != "":
		bucket = "schedules-v3"
	case v.Installation.Policy.GeneralSchedule() || v.Installation.Policy.Coordinated:
		bucket = "schedules-v2"
	}
	for _, other := range scheduleBuckets[:len(scheduleBuckets)-1] {
		if other == bucket {
			if err = j.put(tx, bucket, id, v); err != nil {
				return err
			}
		} else if err = tx.Bucket([]byte(other)).Delete([]byte(id)); err != nil {
			return err
		}
	}
	if bucket != "schedules" {
		// Old binaries retain uncertainty/writer fences without executing the
		// advanced cadence. Newer legacy mutations still supersede this mirror.
		mirror := v
		mirror.Installation.Policy.Enabled = false
		mirror.Installation.Policy.Schedule = backup.Schedule{Timezone: "UTC"}
		mirror.Installation.Policy.TimeoutSeconds = 0
		mirror.Installation.Next = time.Time{}
		v = mirror
	}
	return j.put(tx, "schedules", id, v)
}
func (j *Journal) eachSchedule(tx *bolt.Tx, visit func(string, scheduleState) error) error {
	seen := map[string]bool{}
	for _, bucket := range scheduleBuckets {
		if err := tx.Bucket([]byte(bucket)).ForEach(func(k, v []byte) error {
			id := string(k)
			if seen[id] {
				return nil
			}
			seen[id] = true
			state, err := j.scheduleIn(tx, id)
			if err != nil {
				return err
			}
			return visit(id, state)
		}); err != nil {
			return err
		}
	}
	return nil
}
func (j *Journal) scheduleStates() (out []scheduleState, err error) {
	err = j.db.View(func(tx *bolt.Tx) error {
		return j.eachSchedule(tx, func(_ string, s scheduleState) error { out = append(out, s); return nil })
	})
	return
}
func (j *Journal) ScheduleReports() ([]api.ScheduleReport, error) {
	states, err := j.scheduleStates()
	if err != nil {
		return nil, err
	}
	out := []api.ScheduleReport{}
	for _, s := range states {
		status := backup.Status{Enabled: s.Installation.Policy.Enabled, PolicyID: s.Installation.Policy.ID, Generation: s.Installation.Policy.Generation, Next: s.Installation.Next, Runs: s.Runs}
		if status.Runs == nil {
			status.Runs = []backup.Run{}
		}
		raw, _ := stablejson.Marshal(status)
		var dto api.BackupStatus
		if err = json.Unmarshal(raw, &dto); err != nil {
			return nil, err
		}
		out = append(out, api.ScheduleReport{Sequence: s.Sequence, Status: dto})
	}
	return out, nil
}
func (e *Engine) executeBackup(ctx context.Context, c api.ExecutionCommand, r Record) error {
	var b backup.Command
	if c.Backup == nil || json.Unmarshal(*c.Backup, &b) != nil || b.Digest() != c.PlanHash || b.Installation.Policy.ID != c.ResourceId || b.Installation.Policy.ServerID != c.ServerId || b.Installation.Policy.EnvironmentID != c.EnvironmentId || b.Installation.Policy.Validate() != nil || (c.Kind == "schedule") != b.Installation.Policy.GeneralSchedule() {
		return e.finish(c.Id, "failed", "Backup command identity or policy is invalid.")
	}
	// An interrupted backup or restore is settled by what its run did, whether or not it was
	// cancelled since: the agent can stop after a run succeeds and before its command finishes.
	if r.Checkpoint != "accepted" && (b.Action == "backup" || b.Action == "restore") {
		outcome, warning, err := e.interruptedRunOutcome(b)
		switch {
		case err != nil:
			return err
		case outcome == "succeeded":
			return e.finish(c.Id, "succeeded", backupSucceededNote)
		case outcome == "failed" && warning != "":
			// Refused, whether or not it was cancelled since.
			return e.finish(c.Id, "failed", warning)
		case outcome == "failed" && e.cancelled(c.Id):
			return e.finish(c.Id, "cancelled", "Cancelled. The interrupted run failed or changed nothing; run history records which.")
		case outcome == "failed":
			return e.finish(c.Id, "failed", "The interrupted run failed or changed nothing; run history records which. It will not be repeated automatically.")
		}
		// A run still uncertain holds the host, so Execute has settled its command already.
		return e.finish(c.Id, "needs_attention", interruptedBackupNote)
	}
	// Any other command runs again from the start, whether or not it was stopped part way: an
	// install's repository steps are idempotent, and a schedule an install or disable writes is
	// committed with the command's success.
	if e.cancelled(c.Id) || r.Checkpoint == "accepted" && deadline.Passed(c) {
		if r.Checkpoint != "accepted" {
			return e.finish(c.Id, "cancelled", "Cancelled. No schedule was changed.")
		}
		return e.finish(c.Id, "cancelled", "Cancelled before backup host effects.")
	}
	// An install or a check of a repository reads the command's own repository access, which a
	// retried command gave up while it waited for attention. Every repository has a password, so
	// one without it waits for it. Scheduled backups and restores use the installed schedule's
	// access, and a disable or a container job's install none.
	if (b.Action == "install" || b.Action == "check") && b.Installation.Policy.Method != "container-job" {
		if wait, err := e.awaitValues(c, r, b.Installation.Access.Password != ""); wait || err != nil {
			return err
		}
	}
	parent := ctx
	started, err := e.Journal.startWork(c.Id)
	if err != nil {
		return err
	}
	r.StartedAt = started
	ctx, stop := e.commandContext(ctx, c, r.workEnd(b.Lifetime()))
	defer stop()
	// The checkpoint is written just before the first effect outside the journal: the repository
	// an install may create, or the run a backup or restore records. Until then a stopped backup
	// or restore changed nothing and runs again; after it, it is settled by what its run did.
	effect := func() error { return e.checkpoint(c.Id, "backup-effect") }
	switch b.Action {
	case "install":
		old, readErr := e.Journal.schedule(c.ResourceId)
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			err = readErr
			break
		}
		if readErr == nil && old.Installation.Policy.Generation > b.Installation.Policy.Generation {
			err = errors.New("stale policy")
			break
		}
		if readErr == nil && old.Installation.Policy.Generation == b.Installation.Policy.Generation {
			if backup.Hash(old.Installation.Policy) != backup.Hash(b.Installation.Policy) {
				err = errors.New("policy changed without generation")
			}
			break
		}
		if err = e.checkBackupSource(ctx, b.Installation.Policy); err != nil {
			break
		}
		if b.Installation.Policy.Method == "postgres-logical" {
			if err = e.recordDatabaseCredential(ctx, b.Installation.Policy); err != nil {
				break
			}
		}
		// A restore gives its database user the verifier the journal keeps for the database, so the
		// schedule keeps no password.
		b.Installation.Access.DatabasePassword = ""
		if b.Installation.Policy.Method != "container-job" {
			if err := effect(); err != nil {
				return err
			}
			err = e.prepareRepository(ctx, &b.Installation, true)
			if err != nil {
				break
			}
		}
		b.Installation.Next = b.Installation.Policy.Schedule.Next(time.Now())
		if b.Installation.Next.IsZero() {
			err = errors.New("schedule has no supported next occurrence")
			break
		}
		// The new state carries no mark, so a run stopped before its first effect is failed first.
		settleUnstarted(&old, time.Now().UTC())
		next := scheduleState{Installation: b.Installation, Runs: old.Runs, Sequence: old.Sequence}
		if len(old.Writers) > 0 || hasUncertainRun(old) {
			err = errors.New("resolve interrupted run before replacing schedule")
			break
		}
		if err = e.commitSchedule(c.Id, next); err == nil {
			return nil
		}
	case "disable":
		var s scheduleState
		s, err = e.Journal.schedule(c.ResourceId)
		if err == nil {
			s.Installation.Policy.Enabled = false
			if err = e.commitSchedule(c.Id, s); err == nil {
				return nil
			}
		}
	case "check":
		err = e.prepareRepository(ctx, &b.Installation, false)
	case "backup", "restore":
		var s scheduleState
		s, err = e.Journal.schedule(c.ResourceId)
		if err != nil {
			break
		}
		if s.Installation.Policy.Generation != b.Installation.Policy.Generation || s.Installation.Policy.GeneralSchedule() != b.Installation.Policy.GeneralSchedule() {
			err = errors.New("install current policy first")
			break
		}
		at := time.Now().UTC()
		if b.ScheduledAt != nil {
			if b.Action != "backup" || !b.Installation.Policy.Coordinated || b.RunID != backup.RunID(b.Installation.Policy, *b.ScheduledAt) || b.ScheduledAt.After(at) {
				err = errors.New("invalid coordinated schedule occurrence")
				break
			}
			at = b.ScheduledAt.UTC()
		}
		if err := effect(); err != nil {
			return err
		}
		err = e.runScheduled(ctx, &s, at, b.RunID, b.Snapshot, b.TargetID)
	default:
		err = errors.New("unsupported backup action")
	}
	return e.endBackup(parent, ctx, c.Id, b.Action, err)
}

// endBackup finishes the command id of a backup action, which returned err. parent is the
// agent's context and ctx the command's, either of which may have ended since.
func (e *Engine) endBackup(parent, ctx context.Context, id uuid.UUID, action string, err error) error {
	if parent.Err() != nil {
		return parent.Err()
	}
	// A restore that refused its database gives its run's warning that the database may have
	// been compromised, whatever else ended its command.
	warning := ""
	if errors.As(err, new(clusterRefusal)) {
		warning = runCompromise(err)
	}
	// A run left uncertain holds the host, so its command is not settled either: a coordinated
	// leaf that needs attention can be rejected, and resolve-run settles a standalone one.
	if errors.Is(err, errRunUncertain) {
		return e.finish(id, "needs_attention", keepCompromise(warning, interruptedBackupNote))
	}
	if warning != "" {
		return e.finish(id, "failed", warning)
	}
	if err != nil && ctx.Err() != nil && (action == "backup" || action == "restore") {
		return e.finish(id, "cancelled", "Backup command cancelled or expired. Its run failed or changed nothing; run history records which.")
	}
	if err != nil && ctx.Err() != nil {
		return e.finish(id, "cancelled", "Backup command cancelled or expired before it completed. No schedule was changed.")
	}
	if err != nil {
		return e.finish(id, "failed", "Backup action failed. Check policy compatibility, storage access, available capacity and the run history. No existing data was replaced.")
	}
	return e.finish(id, "succeeded", backupSucceededNote)
}

// TickSchedules is independent of management connectivity. It shares the host
// execution lock with deployments and persists each run before external effects.
func (e *Engine) TickSchedules(ctx context.Context) error { return e.tickSchedules(ctx, time.Now) }
func (e *Engine) tickSchedules(ctx context.Context, clock func() time.Time) error {
	// A schedule due while a command pulls its images runs on a later tick.
	if !e.lockUnlessLent() {
		return nil
	}
	defer e.mu.Unlock()
	if held, err := e.Journal.recoveryHeld(); err != nil {
		return err
	} else if held {
		return nil
	}
	if blocked, err := e.Journal.hasCrossHostBarrier(); err != nil {
		return err
	} else if blocked {
		return nil
	}
	upgrades, err := e.Journal.upgrades()
	if err != nil {
		return err
	}
	for _, u := range upgrades {
		if u.Status.Active() {
			return nil
		}
	}

	states, err := e.Journal.scheduleStates()
	if err != nil {
		return err
	}
	pending, err := e.Journal.Pending()
	if err != nil {
		return err
	}
	for _, r := range pending {
		if !execution.Terminal(r.Report.State) {
			return nil
		}
	}
	blocked := false
	for i := range states {
		s := &states[i]
		if e.settleUnremoved(s) {
			if err = e.Journal.saveSchedule(*s); err != nil {
				return err
			}
		}
		if len(s.Writers) > 0 {
			if err = e.resumeBackupWriters(ctx, s); err != nil {
				return err
			}
		}
		changed := settleUnstarted(s, clock().UTC())
		for i := range s.Runs {
			if s.Runs[i].State == "running" && (s.Unremoved == nil || s.Runs[i].ID != s.Unremoved.Run) {
				s.Runs[i].State = "needs_attention"
				s.Runs[i].Note = "The agent restarted during this run. Inspect its resources before authorizing another policy generation."
				changed = true
			}
		}
		if changed {
			if err = e.Journal.saveSchedule(*s); err != nil {
				return err
			}
		}
		blocked = blocked || hasUncertainRun(*s)
	}
	if blocked {
		return nil
	}
	sort.Slice(states, func(i, j int) bool { return states[i].Installation.Next.Before(states[j].Installation.Next) })
	for _, s := range states {
		now := clock().UTC()
		p := s.Installation.Policy
		if p.Coordinated {
			continue
		}
		if p.RequiresQuiescence() {
			active, err := e.Journal.unit(p.Plan.UnitID)
			if err != nil {
				return err
			}
			if active.Plan.Specification.HasRemotePlacement() {
				continue
			}
		}
		if !p.Enabled || hasUncertainRun(s) || s.Installation.Next.IsZero() || now.Before(s.Installation.Next) {
			continue
		}
		at, future, dueErr := p.Schedule.Due(s.Installation.Next, now)
		if dueErr != nil {
			return dueErr
		}
		s.Installation.Next = future
		if p.Method == "container-job" && now.Sub(at) > time.Minute {
			end := now
			if err = trimRunHistory(&s, 127); err != nil {
				return err
			}
			s.Runs = append(s.Runs, backup.Run{ID: backup.RunID(p, at), PolicyID: p.ID, Generation: p.Generation, ScheduledAt: at, StartedAt: now, FinishedAt: &end, State: "skipped", Note: "Missed container job skipped; no external effects were replayed."})
			if err = e.Journal.saveSchedule(s); err != nil {
				return err
			}
			continue
		}
		if err = e.runScheduled(ctx, &s, at, backup.RunID(p, at), "", uuid.Nil); err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if hasUncertainRun(s) {
			return nil
		}
	}
	return nil
}
func (e *Engine) runScheduled(ctx context.Context, s *scheduleState, at time.Time, id uuid.UUID, snapshot string, target uuid.UUID) error {
	// A run the agent stopped before its first effect is failed before another can take its mark.
	settleUnstarted(s, time.Now().UTC())
	if hasUncertainRun(*s) {
		return errors.New("inspect interrupted run first")
	}
	for _, r := range s.Runs {
		if r.ID == id {
			return nil
		}
	}
	if err := trimRunHistory(s, 127); err != nil {
		return err
	}
	if snapshot == "" {
		target = uuid.Nil
	}

	r := backup.Run{ID: id, PolicyID: s.Installation.Policy.ID, Generation: s.Installation.Policy.Generation, ScheduledAt: at, StartedAt: time.Now().UTC(), State: "running", TargetID: target, Snapshot: snapshot}
	s.Runs = append(s.Runs, r)
	s.BeforeEffects = r.ID
	if err := e.Journal.saveSchedule(*s); err != nil {
		return err
	}
	e.point("backup-run-recorded")
	index := len(s.Runs) - 1
	timeout := s.Installation.Policy.RunTimeout()
	if snapshot != "" {
		timeout = backup.RestoreTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var err error
	var cleared []clusterSetting
	if snapshot != "" {
		// The run recorded above protects its snapshot: see protectRestoreSources.
		cleared, err = e.restoreSnapshot(runCtx, s, &r)
	} else if s.Installation.Policy.Method == "container-job" {
		err = e.runContainerJob(runCtx, s, &r)
	} else {
		err = e.backupSnapshot(runCtx, s, &r)
	}
	return e.endRun(ctx, runCtx, s, index, r, snapshot, cleared, err)
}

// endRun settles run r, s.Runs[index], whose work ended with err, and whose command's context was
// ctx and its own runCtx, either of which may have ended since. A restore's run restored
// snapshot. A restore that refused its database warns that the database may have been
// compromised, whatever else ended its run: the refusal is the run's outcome even when a cancel,
// the run's time limit or the agent stopping lands just after it.
func (e *Engine) endRun(ctx, runCtx context.Context, s *scheduleState, index int, r backup.Run, snapshot string, cleared []clusterSetting, err error) error {
	compromised := errors.As(err, new(clusterRefusal))
	if err != nil && ctx.Err() != nil && settleUnstarted(s, time.Now().UTC()) {
		// A run stopped before its first effect changed nothing.
		return errors.Join(ctx.Err(), e.Journal.saveSchedule(*s))
	}
	end := time.Now().UTC()
	r.FinishedAt = &end
	r.State = "succeeded"
	r.Note = "Snapshot uploaded; a restore test is still required."
	if s.Installation.Policy.Method == "container-job" {
		r.Note = "Container job finished; exit result recorded."
	}
	if r.Verified {
		r.Note = "Fresh restore matched its manifest. A restored database's dump ran only as its own database user, and its cluster was checked. Existing services and data remain in use until a separate reviewed deployment." + clearedNote(cleared)
	}
	// A run that failed before its first effect changed nothing, whatever the method.
	effects := s.BeforeEffects != r.ID
	s.BeforeEffects = uuid.Nil
	if err != nil {
		r.State = "failed"
		job := s.Installation.Policy.Method == "container-job" && r.ExitCode != nil
		var refused restoreRefusal
		switch timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded); {
		case compromised:
			r.Note = runCompromise(err)
		case ctx.Err() != nil && job:
			r.Note = "Container job stopped because its command was cancelled or reached its time limit; its owned container was stopped and the exit result recorded."
		case ctx.Err() != nil:
			r.Note = "Run stopped by a cancel, its command's time limit or the agent stopping, and nothing it started is still running. Incomplete output is not a usable backup."
		case timedOut && job:
			r.Note = "Container job exceeded its timeout; its owned container was stopped and the exit result recorded."
		case timedOut:
			r.Note = "Run exceeded its configured timeout. Inspect the outcome before retrying."
		case errors.As(err, &refused):
			r.Note = "Restore refused: " + refused.Error() + "."
		case errors.Is(err, errUnsupportedPostgresImage):
			r.Note = "The database's PostgreSQL image is no longer one Astilba supports, so it was not dumped. Redeploy the database on a supported image, then refresh the policy."
		default:
			r.Note = "Run failed. Inspect storage access, supported source state and available capacity. Incomplete output is not a usable backup."
		}
		// However a run that began changing things ended, something it started may still be
		// running, so it fails only once its cleanup is confirmed. Otherwise it is left to
		// inspect, never to stay running: nothing settles a running run on a reserved host.
		if effects {
			switch left := e.removeRunContainers(s.Installation.Policy, r.ID); {
			case left != "" && e.stopping():
				// The agent's next start finishes the removal and settles the run as it would
				// have been settled here; see settleUnremoved.
				s.Unremoved = &unremovedRun{Run: r.ID, State: r.State, Note: r.Note}
				if errors.Is(err, errJobCleanup) {
					s.Unremoved.State, s.Unremoved.Note = "succeeded", "Container job finished; exit result recorded."
				}
				r.State, r.Note, r.FinishedAt = "running", unremovedNote, nil
			case left != "":
				r.State = "needs_attention"
				r.Note = keepCompromise(r.Note, unconfirmedCleanupNote(left))
			case errors.Is(err, errJobCleanup):
				// The job exited 0 and only its own cleanup failed, which removing its container
				// has now finished.
				r.State, r.Note, err = "succeeded", "Container job finished; exit result recorded.", nil
			}
		}
	}
	compactManifest(&r)
	s.Runs[index] = r
	if snapshot != "" && err == nil {
		for i := range s.Runs {
			if s.Runs[i].Snapshot == snapshot {
				s.Runs[i].Verified = true
			}
		}
	}
	if saveErr := e.Journal.saveSchedule(*s); saveErr != nil {
		return saveErr
	}
	if r.State == "needs_attention" {
		return errors.Join(err, errRunUncertain)
	}
	return err
}
