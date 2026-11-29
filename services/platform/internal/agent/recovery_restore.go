package agent

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"

	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/backup"
	"github.com/astilbahq/astilba/services/platform/internal/deadline"
	"github.com/astilbahq/astilba/services/platform/internal/domain"
	"github.com/astilbahq/astilba/services/platform/internal/stablejson"
	"github.com/google/uuid"
)

// recoveryEffect is the checkpoint a restore records just before it creates its target volume. A
// restore stopped before it changed nothing; one stopped after it may have left its volume and
// containers.
const recoveryEffect = "restore-effect"

// executeRecovery restores a snapshot from a lost server's policy repository into a new volume on
// this server. Only the snapshot decides what is restored: its manifest is read out of it and
// checked against the policy before anything is downloaded or created, and the restored data is
// checked against that manifest. The volume is not used by anything until a reviewed cutover.
func (e *Engine) executeRecovery(ctx context.Context, c api.ExecutionCommand, r Record) error {
	var v backup.Recovery
	if c.Backup == nil || json.Unmarshal(*c.Backup, &v) != nil || v.Digest() != c.PlanHash || v.Installation.Policy.ID != c.ResourceId || v.Installation.Policy.ServerID != c.ServerId || v.Installation.Policy.EnvironmentID != c.EnvironmentId || v.Validate() != nil {
		return e.finish(c.Id, "failed", "Restore command identity or policy is invalid.")
	}
	p := v.Installation.Policy
	if r.Checkpoint == recoveryEffect {
		return e.settleRecovery(c.Id, p, v.RunID, cmp.Or(r.Cause, "The restore stopped after it began changing this server."))
	}
	if e.cancelled(c.Id) || deadline.Passed(c) {
		return e.finish(c.Id, "cancelled", "Cancelled before the restore changed anything.")
	}
	// A retried restore gave up the repository's access while it waited for attention.
	if wait, err := e.awaitValues(c, r, v.Installation.Access.Password != ""); wait || err != nil {
		return err
	}
	parent := ctx
	started, err := e.Journal.startWork(c.Id)
	if err != nil {
		return err
	}
	r.StartedAt = started
	ctx, stop := e.commandContext(ctx, c, r.workEnd(v.Lifetime()))
	defer stop()
	runCtx, cancel := context.WithTimeout(ctx, backup.RestoreTimeout)
	defer cancel()
	effects := false
	stored, release, note, err := e.recoverSnapshot(runCtx, v, func() error {
		if err := runCtx.Err(); err != nil {
			return err
		}
		if err := e.checkpoint(c.Id, recoveryEffect); err != nil {
			return err
		}
		effects = true
		return nil
	})
	if err != nil || parent.Err() != nil {
		return e.endRecovery(parent, ctx, runCtx, c.Id, v, effects, err)
	}
	stored.DumpSettings, stored.ServerSettings = nil, nil
	raw, err := stablejson.Marshal(backup.RecoveryResult{Snapshot: v.Snapshot, TargetID: v.TargetID, Manifest: stored, RestoreImage: release.Image, RestoreRoles: restoredRoles(release)})
	if err != nil {
		return err
	}
	return e.Journal.Mutate(c.Id, func(record *Record) {
		result := jsontext.Value(raw)
		record.Report.Restore = &result
		settleReport(record, "succeeded", recoveredNote+note)
	})
}

// endRecovery settles restore id, of v, whose work ended with err or whose parent context, the
// agent's, ended. Its command's context was ctx and its own runCtx, either of which may have ended
// since. A refused database fails the restore with the warning that its server may have been
// compromised, whatever else ended it: the refusal is its outcome even when a cancel, its time
// limit or the agent stopping lands just after it.
func (e *Engine) endRecovery(parent, ctx, runCtx context.Context, id uuid.UUID, v backup.Recovery, effects bool, err error) error {
	p := v.Installation.Policy
	if effects && errors.As(err, new(clusterRefusal)) {
		return e.settleRecovery(id, p, v.RunID, recoveryCompromise(err))
	}
	if parent.Err() != nil {
		// The agent is stopping. It settles the restore by its checkpoint when it starts again.
		return parent.Err()
	}
	var refused restoreRefusal
	switch {
	case effects && runCtx.Err() != nil:
		return e.settleRecovery(id, p, v.RunID, "The restore was cancelled or reached its time limit.")
	case effects:
		return e.settleRecovery(id, p, v.RunID, "The restore failed while restoring or verifying its data.")
	case ctx.Err() != nil:
		return e.finish(id, "cancelled", "The restore was cancelled or expired before it changed anything.")
	case runCtx.Err() != nil:
		return e.finish(id, "failed", "The restore reached its time limit before it changed anything.")
	case errors.As(err, &refused):
		return e.finish(id, "failed", "Restore refused before anything was created: "+refused.Error()+".")
	case errors.Is(err, errResticVersion):
		return e.finish(id, "failed", "Restore refused before anything was created: this server needs restic "+backup.ResticVersion+".")
	}
	return e.finish(id, "failed", "Restore failed before anything was created. Check the destination's access, that the snapshot still exists, and that this server runs the current deployment.")
}

// recoverSnapshot checks the restore against this server and the snapshot, then restores it, with
// a logical snapshot in this server's database's own release, which it returns with what the
// restore's note says about it.
func (e *Engine) recoverSnapshot(ctx context.Context, v backup.Recovery, begin func() error) (backup.Manifest, domain.PostgresRelease, string, error) {
	in := v.Installation
	if err := e.checkRestoreOwnership(ctx, in.Policy); err != nil {
		return backup.Manifest{}, domain.PostgresRelease{}, "", err
	}
	// The database user's credential is the one this server's own database has, never one
	// released with the command: the restored cluster replaces that database's volume at cutover.
	credential := ""
	if in.Policy.Method == "postgres-logical" {
		var err error
		if credential, err = e.databaseCredential(ctx, in.Policy); err != nil {
			return backup.Manifest{}, domain.PostgresRelease{}, "", restoreRefusal("this server's database is not running as the deployment describes")
		}
	}
	if err := e.prepareRepository(ctx, &in, false); err != nil {
		return backup.Manifest{}, domain.PostgresRelease{}, "", err
	}
	m, archive, err := e.snapshotManifest(ctx, in, v.Snapshot)
	if err != nil {
		return backup.Manifest{}, domain.PostgresRelease{}, "", err
	}
	if err = v.Admits(m); err != nil {
		return backup.Manifest{}, domain.PostgresRelease{}, "", restoreRefusal(err.Error())
	}
	note, release, err := e.restoreArchive(ctx, in, v.RunID, v.TargetID, v.Snapshot, archive, m, credential, begin)
	return m, release, note, err
}

// settleRecovery ends a restore that may have created its volume or containers. Once nothing it
// started can still be running it has failed, whatever its volume holds: nothing uses that volume,
// and only a succeeded restore's can be cut over to. Otherwise it is left to inspect, and holds
// this host until resolve-run or retry settles it. Neither uses the repository's access, which the
// journal removes from a parked restore.
func (e *Engine) settleRecovery(id uuid.UUID, p backup.Policy, run uuid.UUID, cause string) error {
	left := e.removeRunContainers(p, run)
	if left != "" && e.stopping() {
		// Its next start settles the restore by its checkpoint, with this cause.
		if err := e.Journal.Mutate(id, func(r *Record) { r.Cause = cause }); err != nil {
			return err
		}
		return errStopping
	}
	if left != "" {
		// A retry, which replaces its note, settles it by its checkpoint with this cause.
		return e.Journal.Mutate(id, func(r *Record) {
			r.Cause = cause
			settleReport(r, "needs_attention", cause+" Its cleanup could not be confirmed: "+left+". Inspect containers labelled com.astilba.run="+run.String()+", then run resolve-run for this policy and run.")
		})
	}
	return e.finish(id, "failed", cause+" Nothing it started is still running. Its target volume may hold partial data; nothing uses it.")
}

// recoveredNote is a successful recovery's note, before what the restore says the database lacks.
// It is the longest note a restore's ends.
const recoveredNote = "Snapshot restored into a new volume and matched against its manifest. A restored database's dump ran only as its own database user, never as PostgreSQL's superuser, and its cluster was checked and its settings files reset to this server's. Nothing uses the volume until a reviewed cutover."
