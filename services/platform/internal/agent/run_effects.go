package agent

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/backup"
	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	bolt "go.etcd.io/bbolt"
)

// hasUncertainRun reports a run whose outcome is unknown after it may have changed something.
// One the agent stopped before its first effect is not: it is settled as failed before another
// run starts.
func hasUncertainRun(s scheduleState) bool {
	for _, r := range s.Runs {
		if r.State == "needs_attention" || r.State == "running" && r.ID != s.BeforeEffects {
			return true
		}
	}
	return false
}

// interruptedRunOutcome settles an interrupted backup or restore command by what its run did:
// failed when it was never recorded, recorded as failed, or stopped before its first effect
// (which it now records as failed); succeeded when its run succeeded before the command could
// finish; and needs_attention otherwise. warning is the run's warning that the database its
// restore refused may have been compromised, if it gives one.
func (e *Engine) interruptedRunOutcome(b backup.Command) (state api.ExecutionState, warning string, err error) {
	if b.RunID == uuid.Nil {
		return "needs_attention", "", nil
	}
	s, err := e.Journal.schedule(b.Installation.Policy.ID)
	if errors.Is(err, os.ErrNotExist) {
		return "failed", "", nil
	}
	if err != nil {
		return "", "", err
	}
	for _, run := range s.Runs {
		if run.ID != b.RunID {
			continue
		}
		warning = keptCompromise(run.Note)
		if run.State == "failed" || run.State == "succeeded" {
			return api.ExecutionState(run.State), warning, nil
		}
		if run.State != "running" || s.BeforeEffects != b.RunID {
			return "needs_attention", warning, nil
		}
		settleUnstarted(&s, time.Now().UTC())
		return "failed", "", e.Journal.saveSchedule(s)
	}
	return "failed", "", nil
}

// settleUnstarted fails the run the agent stopped before its first effect. Only a caller that
// holds the engine's lock, with no run in progress, may call it.
func settleUnstarted(s *scheduleState, now time.Time) bool {
	if s.BeforeEffects == uuid.Nil {
		return false
	}
	for i := range s.Runs {
		if s.Runs[i].ID == s.BeforeEffects && s.Runs[i].State == "running" {
			s.Runs[i].State, s.Runs[i].FinishedAt = "failed", &now
			s.Runs[i].Note = "The agent stopped before this run changed anything. It will not be repeated automatically."
		}
	}
	s.BeforeEffects = uuid.Nil
	return true
}

// beginEffects records that run r may now change things outside the journal. Until it returns
// nil, nothing of the run has happened; a cancelled run begins nothing.
func (e *Engine) beginEffects(ctx context.Context, s *scheduleState, r *backup.Run) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.BeforeEffects != r.ID {
		return nil
	}
	s.BeforeEffects = uuid.Nil
	if err := e.Journal.saveSchedule(*s); err != nil {
		s.BeforeEffects = r.ID
		return err
	}
	e.point("backup-effects-begun")
	return nil
}

// unremovedRun is the outcome a run reached before the agent stopped while removing its
// containers: the outcome it is settled with once they are confirmed gone.
type unremovedRun struct {
	Run         uuid.UUID
	State, Note string
}

// unconfirmedCleanupNote is the note of a run whose cleanup left what removeRunContainers says.
func unconfirmedCleanupNote(left string) string {
	return "The run's cleanup could not be confirmed: " + left + ". Inspect containers with its com.astilba.run label and any target volume, then resolve the run."
}

const unremovedNote = "The agent stopped while removing this run's containers. It finishes that when it next starts, and settles the run then."

// settleUnremoved finishes removing the containers of the run the agent stopped while
// removing them, s.Unremoved, and settles the run: with the outcome it had reached once they
// are confirmed gone, and as needing attention otherwise, as it would have been settled had
// the agent not stopped. It says whether it changed s, which the caller saves. An agent asked
// to stop meanwhile leaves the run for its next start again. Only a caller that holds the
// engine's lock, with no run in progress, may call it.
func (e *Engine) settleUnremoved(s *scheduleState) bool {
	if s.Unremoved == nil {
		return false
	}
	u := *s.Unremoved
	left := e.removeRunContainers(s.Installation.Policy, u.Run)
	if left != "" && e.stopping() {
		return false
	}
	now := time.Now().UTC()
	for i := range s.Runs {
		if s.Runs[i].ID != u.Run || s.Runs[i].State != "running" {
			continue
		}
		s.Runs[i].State, s.Runs[i].Note, s.Runs[i].FinishedAt = u.State, u.Note, &now
		if left != "" {
			s.Runs[i].State = "needs_attention"
			s.Runs[i].Note = keepCompromise(u.Note, unconfirmedCleanupNote(left))
		}
	}
	s.Unremoved = nil
	return true
}

// errRunUncertain marks a run that ended needs_attention: it may have changed things that nothing
// confirmed, so it holds the host until it is resolved or, under a coordinated reservation,
// rejected.
var errRunUncertain = errors.New("the run's outcome needs local inspection")

const interruptedBackupNote = "An interrupted backup command needs local inspection. Scheduled run history records its outcome; it will not be repeated automatically."

// removeRunContainers says what a run that began changing things may have left running, or ""
// once nothing it started can be. Every container on this server labelled with the run, including
// one whose create failed as the run stopped, is force-removed and confirmed gone. That ends
// whatever ran in it, such as pg_dump in the run's helper, and the database ends that dump's
// connection within a second (postgresHelper). restic needs no check: the agent waits for it to
// exit, and kills it when the run stops.
//
// Once the agent is asked to stop, it shares the agent's stop budget.
func (e *Engine) removeRunContainers(p backup.Policy, run uuid.UUID) string {
	ctx, cancel := e.cleanupContext(context.Background(), 30*time.Second)
	defer cancel()
	// A container already being removed may take a moment to go.
	for attempt := 0; ; attempt++ {
		list, err := e.Docker.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: runContainers(p.ServerID, run)})
		if err != nil {
			return "Docker could not list the run's containers"
		}
		if len(list.Items) == 0 {
			return ""
		}
		if attempt == 5 || attempt > 0 && !wait(ctx, time.Second) {
			names := make([]string, 0, len(list.Items))
			for _, c := range list.Items {
				names = append(names, containerName(c))
			}
			return "container " + strings.Join(names, ", ") + " could not be removed"
		}
		for _, c := range list.Items {
			_, _ = e.Docker.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true})
		}
	}
}

const backupSucceededNote = "Backup action completed. Snapshot upload and restore verification are recorded separately. Cutover requires a new deployment review."

// commitSchedule writes the schedule an install or disable produces together with the command's
// success, so the agent never holds one without the other: a command stopped before it commits
// changed nothing and runs again, and one that committed is finished.
func (e *Engine) commitSchedule(id uuid.UUID, s scheduleState) error {
	return e.Journal.db.Update(func(tx *bolt.Tx) error {
		if err := e.Journal.putSchedule(tx, s); err != nil {
			return err
		}
		var r Record
		if err := e.Journal.get(tx, "operations", id.String(), &r); err != nil {
			return err
		}
		settleReport(&r, "succeeded", backupSucceededNote)
		r.Report.Sequence++
		return e.Journal.put(tx, "operations", id.String(), r)
	})
}

// ResolveScheduledRun is a local operator action after inspecting an uncertain
// run. It never declares success or removes retained data.
func (e *Engine) ResolveScheduledRun(ctx context.Context, policy, run uuid.UUID) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.Journal.RequireUnreservedHost(); err != nil {
		return err
	}
	s, err := e.Journal.schedule(policy)
	if errors.Is(err, os.ErrNotExist) {
		return e.resolveRecoveryRun(ctx, policy, run)
	}
	if err != nil {
		return err
	}
	if s.Installation.Policy.RequiresQuiescence() {
		active, err := e.Journal.unit(s.Installation.Policy.Plan.UnitID)
		if err != nil {
			return err
		}
		if active.Plan.Specification.HasRemotePlacement() {
			return errors.New("distributed writer recovery requires coordinated maintenance")
		}
	}
	// No run starts while writers are recorded, so those recorded are the last run's: only
	// resolving that run drops one on the operator's word.
	stopper := len(s.Writers) > 0 && len(s.Runs) > 0 && s.Runs[len(s.Runs)-1].ID == run
	if err = e.settleRemovedWriters(ctx, &s, stopper); err != nil {
		return err
	}
	if err = e.resumeBackupWriters(ctx, &s); err != nil {
		return err
	}
	list, err := e.Docker.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: runContainers(s.Installation.Policy.ServerID, run)})
	if err != nil {
		return err
	}
	for _, c := range list.Items {
		if c.State == "running" {
			return errors.New("run still has an active container; inspect and stop it before resolving")
		}
	}
	for i := range s.Runs {
		if s.Runs[i].ID == run && (s.Runs[i].State == "running" || s.Runs[i].State == "needs_attention") {
			// A refused restore keeps its warning that its database may have been compromised,
			// which a run the agent stopped while removing its containers holds in Unremoved.
			reached := s.Runs[i].Note
			if s.Unremoved != nil && s.Unremoved.Run == run {
				reached = s.Unremoved.Note
				s.Unremoved = nil
			}
			s.Runs[i].State = "failed"
			// The run keeps its record of writers Docker no longer had.
			s.Runs[i].Note = keepCompromise(reached, joinNote("Local operator resolved the interrupted run after inspection; no successful recovery was inferred.", keptRemovedWriters(s.Runs[i].Note)))
			if s.BeforeEffects == run {
				s.BeforeEffects = uuid.Nil
			}
			return e.Journal.db.Update(func(tx *bolt.Tx) error {
				if err := e.Journal.putSchedule(tx, s); err != nil {
					return err
				}
				_, err := e.Journal.failRunCommands(tx, policy, run, resolvedRunNote)
				return err
			})
		}
	}
	// A run that ended with its writers still stopped is resolved once they are settled.
	if err = e.settleRunCommands(policy, run); stopper && errors.Is(err, errRunNotAwaiting) {
		return nil
	}
	return err
}

const resolvedRunNote = "Local operator resolved the command's interrupted run after inspection; no success was inferred."

// resolveRecoveryRun settles a restore of another server's snapshot that was left to inspect. It
// has no schedule here: its command's record is all this host holds of it.
func (e *Engine) resolveRecoveryRun(ctx context.Context, policy, run uuid.UUID) error {
	cfg, err := e.Journal.Config()
	if err != nil {
		return err
	}
	list, err := e.Docker.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: runContainers(cfg.ServerID, run)})
	if err != nil {
		return err
	}
	for _, c := range list.Items {
		if c.State == "running" {
			return errors.New("run still has an active container; inspect and stop it before resolving")
		}
	}
	return e.settleRunCommands(policy, run)
}

var errRunNotAwaiting = errors.New("run is not awaiting local inspection")

// settleRunCommands fails the commands of a run with no schedule entry awaiting inspection, once
// nothing the run started is still running.
func (e *Engine) settleRunCommands(policy, run uuid.UUID) error {
	return e.Journal.db.Update(func(tx *bolt.Tx) error {
		settled, err := e.Journal.failRunCommands(tx, policy, run, resolvedRunNote)
		if err == nil && settled == 0 {
			err = errRunNotAwaiting
		}
		return err
	})
}

// failRunCommands records as failed each backup or restore command still awaiting inspection for
// a run now known to have failed, so its unsettled record no longer holds the host's schedules. It
// returns how many it settled.
func (j *Journal) failRunCommands(tx *bolt.Tx, policy, run uuid.UUID, note string) (int, error) {
	var settle []Record
	if err := tx.Bucket([]byte("operations")).ForEach(func(k, _ []byte) error {
		if j.isCrossHostSentinel(tx, string(k)) || j.isDistributedFence(tx, string(k)) || j.isRecoverySentinel(tx, string(k)) {
			return nil
		}
		var r Record
		if err := j.get(tx, "operations", string(k), &r); err != nil {
			return err
		}
		if r.Report.State != "needs_attention" || r.Command.Backup == nil {
			return nil
		}
		switch r.Command.Kind {
		case "backup", "schedule":
			var b backup.Command
			if json.Unmarshal(*r.Command.Backup, &b) == nil && (b.Action == "backup" || b.Action == "restore") && b.RunID == run && b.Installation.Policy.ID == policy {
				settle = append(settle, r)
			}
		case "restore":
			var v backup.Recovery
			if json.Unmarshal(*r.Command.Backup, &v) == nil && v.RunID == run && v.Installation.Policy.ID == policy {
				settle = append(settle, r)
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	for _, r := range settle {
		// A refused restore keeps its warning that its database may have been compromised.
		settleReport(&r, "failed", keepCompromise(r.Report.Note, note))
		r.Report.Sequence++
		if err := j.put(tx, "operations", r.Command.Id.String(), r); err != nil {
			return 0, err
		}
	}
	return len(settle), nil
}

// runContainers selects the containers a run made on this server, which carry its run label.
func runContainers(server, run uuid.UUID) client.Filters {
	return make(client.Filters).Add("label", labelServer+"="+server.String(), "com.astilba.run="+run.String())
}

// containerName is a listed container's name, or its short ID when it has none.
func containerName(c container.Summary) string {
	if len(c.Names) > 0 {
		return strings.TrimPrefix(c.Names[0], "/")
	}
	return c.ID[:min(12, len(c.ID))]
}
