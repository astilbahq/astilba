package execution

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"time"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/deployment"
	"github.com/astilbahq/astilba/services/platform/internal/domain"
	"github.com/astilbahq/astilba/services/platform/internal/portability"
	"github.com/astilbahq/astilba/services/platform/internal/secretbroker"
	"github.com/astilbahq/astilba/services/platform/internal/stablejson"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var errRecoverySize = errors.New("recovery checkpoint exceeds its envelope limit")

// Payloads are derived from the frozen root, while the compact original headers
// preserve IDs, deadlines and generation counters that cannot be regenerated.
type recoveryChild struct {
	Header api.ExecutionCommand `json:"header"`
	UnitID uuid.UUID            `json:"unitId"`
}

type recoveryContinuation struct {
	Phase           string            `json:"phase"`
	CancelRequested bool              `json:"cancelRequested"`
	Children        []recoveryChild   `json:"children"`
	Approvals       []portability.Row `json:"approvals"`
	UpgradeStatus   jsontext.Value    `json:"upgradeStatus,omitempty"`
}

// sealCheckpoint seals a recovery checkpoint's envelope with the coordinator's keys, which a
// pass asks for only when it reaches a checkpoint, in q, the transaction that stores it.
func sealCheckpoint(ctx context.Context, q secretbroker.Fence, keys *passKeys, d deployment.RecoveryDescriptor, raw []byte) ([]byte, error) {
	session, err := keys.get()
	if err != nil {
		return nil, err
	}
	sealed, err := session.Seal(ctx, q, secretbroker.Checkpoint(d), raw)
	if err == nil {
		keys.use()
	}
	return sealed, err
}

// openCheckpoint reads an envelope back, to prove it opens, with the keys that sealed it.
func openCheckpoint(keys *passKeys, d deployment.RecoveryDescriptor, envelope []byte) ([]byte, error) {
	session, err := keys.get()
	if err != nil {
		return nil, err
	}
	return session.Open(secretbroker.Checkpoint(d), envelope)
}

func (s *Service) createRecoveryBase(ctx context.Context, tx pgx.Tx, keys *passKeys, ws uuid.UUID, root api.ExecutionCommand, p deployment.Plan, units []deployment.DistributedUnit) (deployment.RecoveryDescriptor, error) {
	// Asked for before the capture, so a pass without keys rolls back after a few reads rather
	// than after capturing and compressing the whole workspace.
	if _, err := keys.get(); err != nil {
		return deployment.RecoveryDescriptor{}, err
	}
	id := uuid.New()
	d := deployment.RecoveryDescriptor{Version: deployment.RecoveryVersion, WorkspaceID: ws, ParentID: root.Id, RootHash: root.PlanHash, GroupID: p.ID, GroupHash: p.Hash, BaseID: id, CheckpointID: id, Participants: []uuid.UUID{}}
	for _, unit := range units {
		d.Participants = append(d.Participants, unit.Plan.ServerID)
	}
	capture, envelope, compressed, err := sealRecoveryBase(ctx, tx, keys, ws, root.Id, d)
	if err != nil {
		return d, err
	}
	defer clear(compressed)
	if short := capture.CapturedAt.Sub(capture.WindowStart); short < portability.RecoveryShortWindow {
		slog.WarnContext(ctx, "recovery checkpoint window is shorter than the suggested backup retention", "workspace", ws, "parent", root.Id, "days", int(short.Hours()/24))
	}
	// Admission checks the final serialized envelope, including base64 overhead,
	// against the actual recovery reader.
	verified, err := openCheckpoint(keys, d, envelope)
	if err != nil {
		return d, err
	}
	defer clear(verified)
	if !bytes.Equal(verified, compressed) {
		return d, errors.New("recovery envelope round trip differs")
	}
	d.Digest, d.Bytes = deployment.RecoveryDigest(envelope), len(envelope)
	if err := d.Validate(); err != nil {
		return d, err
	}
	descriptor, _ := stablejson.Marshal(d)
	q := db.New(tx)
	if err := q.InsertRecoveryBaseCheckpoint(ctx, db.InsertRecoveryBaseCheckpointParams{ID: id, WorkspaceID: ws, ParentID: root.Id, Descriptor: descriptor, Envelope: envelope}); err != nil {
		return d, err
	}
	// The base fits, so what earlier passes measured is no longer needed.
	if err := q.SetRecoveryFit(ctx, db.SetRecoveryFitParams{WorkspaceID: ws, ID: root.Id}); err != nil {
		return d, err
	}
	// The root's primary holds the base until it closes the root (recovery_bases).
	return d, q.RegisterRecoveryBase(ctx, db.RegisterRecoveryBaseParams{WorkspaceID: ws, ID: id, ParentID: root.Id, EnvironmentID: root.EnvironmentId, PrimaryServerID: root.ServerId, CapturedAt: capture.CapturedAt, WindowStart: &capture.WindowStart})
}

// recoverySeals is how many times a root's base is sealed before it is refused. A seal that
// doesn't fit is followed by one with fewer changes and settled operations in its window, so a
// workspace whose history compresses worse than the capture's estimate still gets a base.
const recoverySeals = 3

// errRecoveryRefit says a checkpoint pass sealed a base that didn't fit and recorded what it
// measured. The pass commits that and ends, and the root's next pass seals a shorter window.
var errRecoveryRefit = errors.New("recovery base needs a shorter window")

// recoveryFit is what a root's earlier checkpoint passes measured of the bases they couldn't
// seal, oldest first (cross_host_operations.recovery_fit). It is kept with the root rather than in
// the pass: each pass that measures a base commits the measure, so a retry, on whichever
// management process runs it and after any restart, starts from it rather than from the whole
// window again.
type recoveryFit []recoverySize

// recoverySize is one base that didn't fit: how many changes its window held and how large its
// envelope was, or would have been.
type recoverySize struct {
	Changes int `json:"changes"`
	Bytes   int `json:"bytes"`
}

// recoveryFitBytes is more than any base's envelope can be: a capture holds at most
// portability.MaxArchiveBytes, and compressing and sealing it adds less than as much again.
const recoveryFitBytes = 2 * portability.MaxArchiveBytes

// valid says whether f is a fit sealRecoveryBase could have recorded: at least one base and fewer
// than recoverySeals, each with at least one change, no more than a capture can hold, and an
// envelope larger than the limit but no larger than any can be.
func (f recoveryFit) valid() bool {
	if len(f) == 0 || len(f) >= recoverySeals {
		return false
	}
	for _, s := range f {
		if s.Changes < 1 || s.Changes > portability.MaxArchiveBytes || s.Bytes <= deployment.RecoveryEnvelopeLimit || s.Bytes > recoveryFitBytes {
			return false
		}
	}
	return true
}

// readRecoveryFit is the fit stored for the root parent. Only sealRecoveryBase writes it, but it
// is read as any stored value is: one that isn't a fit sealRecoveryBase could have written is
// logged and ignored, and the pass captures the whole window as though nothing had been measured,
// which is where a root whose measures were lost starts anyway.
func readRecoveryFit(ctx context.Context, q *db.Queries, ws, parent uuid.UUID) (recoveryFit, error) {
	raw, err := q.RecoveryFit(ctx, db.RecoveryFitParams{WorkspaceID: ws, ID: parent})
	if err != nil || raw == nil {
		return nil, err
	}
	fit, err := decodeRecoveryFit(raw)
	if err != nil {
		slog.WarnContext(ctx, "ignoring a recovery fit that isn't one a checkpoint pass records", "workspace", ws, "parent", parent, "error", err)
		return nil, nil
	}
	return fit, nil
}

func decodeRecoveryFit(raw []byte) (recoveryFit, error) {
	var fit recoveryFit
	if err := json.Unmarshal(raw, &fit, json.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}
	if !fit.valid() {
		return nil, errors.New("recovery fit out of range")
	}
	return fit, nil
}

// limit is how many changes the next base's window may hold: all of them before any base has
// overflowed. The envelope grows about linearly with what the window holds. The first overflow
// scales them down by it; later ones fit a line through the sizes measured so far, which also
// finds the part of the base that doesn't shrink with the window.
func (f recoveryFit) limit() int {
	n := len(f)
	if n == 0 {
		return portability.AllChanges
	}
	budget := float64(deployment.RecoveryEnvelopeLimit) * 0.95
	last := f[n-1]
	next := float64(last.Changes) * budget / float64(last.Bytes)
	if n > 1 && f[n-2].Changes != last.Changes {
		if per := float64(f[n-2].Bytes-last.Bytes) / float64(f[n-2].Changes-last.Changes); per > 0 {
			next = (budget - (float64(last.Bytes) - per*float64(last.Changes))) / per
		}
	}
	// Every measure overflowed the budget, so the window always shrinks; a fixed part larger than
	// the budget leaves it no changes at all.
	return max(int(next), 0)
}

// sealRecoveryBase captures and seals a base for the root parent whose envelope fits, with a
// window no longer than the root's earlier passes measured would fit. It captures once: a base
// that doesn't fit is recorded on the root and errRecoveryRefit returned, so that no pass spends
// more than one capture of the workspace while it holds the workspace's lock, and the pass's
// commit keeps what it measured for the next. A base that doesn't compress and read back exactly is
// refused like one too large to seal, so the root fails before any host effect rather than
// retrying forever.
func sealRecoveryBase(ctx context.Context, tx pgx.Tx, keys *passKeys, ws, parent uuid.UUID, d deployment.RecoveryDescriptor) (portability.RecoveryCapture, []byte, []byte, error) {
	q := db.New(tx)
	fit, err := readRecoveryFit(ctx, q, ws, parent)
	if err != nil {
		return portability.RecoveryCapture{}, nil, nil, err
	}
	capture, err := portability.CaptureRecoveryBase(ctx, tx, ws, portability.RecoveryWindowTarget, fit.limit())
	if err != nil {
		return capture, nil, nil, err
	}
	compressed, err := portability.CompressRecovery(capture.Raw)
	clear(capture.Raw)
	capture.Raw = nil
	if err != nil {
		return capture, nil, nil, errors.Join(errRecoverySize, err)
	}
	envelope, err := sealCheckpoint(ctx, q, keys, d, compressed)
	size := len(envelope)
	if errors.Is(err, secretbroker.ErrTooLarge) {
		// The sealer refuses before writing anything: estimate its envelope from the input.
		size, err = len(compressed)*4/3+1024, nil
	}
	if err != nil {
		clear(compressed)
		return capture, nil, nil, err
	}
	if size <= deployment.RecoveryEnvelopeLimit {
		return capture, envelope, compressed, nil
	}
	clear(compressed)
	// A fit the next pass would ignore would start the root over, so one is refused instead: after
	// recoverySeals bases, or a base with no changes left to shorten.
	fit = append(fit, recoverySize{Changes: capture.Changes, Bytes: size})
	if !fit.valid() {
		return capture, nil, nil, errRecoverySize
	}
	raw, err := stablejson.Marshal(fit)
	if err != nil {
		return capture, nil, nil, err
	}
	if err = q.SetRecoveryFit(ctx, db.SetRecoveryFitParams{Fit: raw, WorkspaceID: ws, ID: parent}); err != nil {
		return capture, nil, nil, err
	}
	return capture, nil, nil, errRecoveryRefit
}

func reserveRecoveryGeneration(ctx context.Context, tx pgx.Tx, ws uuid.UUID, parent api.ExecutionCommand, phase string) (int64, error) {
	if parent.RecoveryCheckpoint == nil || phase == "checkpoint" || phase == "maintenance-checkpoint" {
		return 0, nil
	}
	var d deployment.RecoveryDescriptor
	if json.Unmarshal(*parent.RecoveryCheckpoint, &d) != nil || d.Validate() != nil {
		return 0, domain.Invalid("recovery.checkpoint")
	}
	q := db.New(tx)
	saved, err := q.RecoveryCheckpointPhase(ctx, db.RecoveryCheckpointPhaseParams{WorkspaceID: ws, ID: d.CheckpointID, ParentID: parent.Id})
	if err != nil {
		return 0, err
	}
	if saved == phase {
		return 0, nil
	}
	return q.AdvanceEnvironmentExecutionGeneration(ctx, db.AdvanceEnvironmentExecutionGenerationParams{WorkspaceID: ws, ID: parent.EnvironmentId})
}

func (s *Service) stageRecoveryPhase(ctx context.Context, tx pgx.Tx, keys *passKeys, ws uuid.UUID, parent api.ExecutionCommand, command coordinationCommand, phase string, ids []uuid.UUID, generation int64) error {
	if parent.RecoveryCheckpoint == nil || phase == "checkpoint" || phase == "maintenance-checkpoint" || command.Action == "resolve" || command.Action == "observe" || len(ids) == 0 {
		return nil
	}
	var previous deployment.RecoveryDescriptor
	if json.Unmarshal(*parent.RecoveryCheckpoint, &previous) != nil || previous.Validate() != nil {
		return domain.Invalid("recovery.checkpoint")
	}
	q := db.New(tx)
	existingPhase, err := q.RecoveryCheckpointPhase(ctx, db.RecoveryCheckpointPhaseParams{WorkspaceID: ws, ID: previous.CheckpointID, ParentID: parent.Id})
	if err != nil {
		return err
	}
	if existingPhase == phase {
		return nil
	}
	segment := recoveryContinuation{Phase: phase, Children: []recoveryChild{}, Approvals: []portability.Row{}}
	segment.CancelRequested, err = q.OperationCancelRequested(ctx, db.OperationCancelRequestedParams{WorkspaceID: ws, ID: parent.Id})
	if err != nil {
		return err
	}
	for _, id := range ids {
		var c api.ExecutionCommand
		raw, err := q.RecoveryChildCommand(ctx, db.RecoveryChildCommandParams{WorkspaceID: ws, ID: id, ParentID: parent.Id})
		if err != nil {
			return err
		}
		if json.Unmarshal(raw, &c) != nil {
			return domain.Invalid("recovery.child")
		}
		unit := c.ResourceId
		if c.Crosshost != nil {
			var body deployment.CrossHostCommand
			if json.Unmarshal(*c.Crosshost, &body) != nil {
				return domain.Invalid("recovery.child")
			}
			unit = body.Unit.Plan.UnitID
		}
		// Network restrictions are not derivable from the base; retain their
		// frozen payload. All other bodies are reconstructed from root+phase.
		c.Crosshost, c.Backup, c.Upgrade, c.RecoveryCheckpoint = nil, nil, nil, nil
		segment.Children = append(segment.Children, recoveryChild{Header: c, UnitID: unit})
	}
	approvals, err := q.RecoveryPhaseApprovals(ctx, db.RecoveryPhaseApprovalsParams{WorkspaceID: ws, ParentID: parent.Id, Phase: phase})
	if err != nil {
		return err
	}
	for _, raw := range approvals {
		var row portability.Row
		if err = json.Unmarshal(raw, &row); err != nil {
			return err
		}
		segment.Approvals = append(segment.Approvals, row)
	}
	if command.Maintenance != nil && command.Maintenance.Effect.Upgrade != nil {
		segment.UpgradeStatus, err = q.SupportedUpgradeStatus(ctx, db.SupportedUpgradeStatusParams{WorkspaceID: ws, ID: command.Maintenance.Effect.Upgrade.Plan.ID})
		if err != nil {
			return err
		}
	}
	raw, err := stablejson.Marshal(segment)
	if err != nil {
		return err
	}
	d := previous
	d.Sequence++
	d.CheckpointID, d.PreviousHash = uuid.New(), previous.Digest
	envelope, err := sealCheckpoint(ctx, q, keys, d, raw)
	clear(raw)
	if errors.Is(err, secretbroker.ErrTooLarge) {
		return errRecoverySize
	}
	if err != nil {
		return err
	}
	if len(envelope) > deployment.RecoveryEnvelopeLimit {
		return errRecoverySize
	}
	opened, err := openCheckpoint(keys, d, envelope)
	clear(opened)
	if err != nil {
		return err
	}
	d.Digest, d.Bytes = deployment.RecoveryDigest(envelope), len(envelope)
	descriptor, _ := stablejson.Marshal(d)
	if err = q.InsertRecoveryCheckpoint(ctx, db.InsertRecoveryCheckpointParams{ID: d.CheckpointID, WorkspaceID: ws, ParentID: parent.Id, Sequence: d.Sequence, Descriptor: descriptor, Envelope: envelope, Phase: phase}); err != nil {
		return err
	}
	if err = q.AttachRecoveryCheckpoint(ctx, db.AttachRecoveryCheckpointParams{Descriptor: descriptor, WorkspaceID: ws, ParentID: parent.Id, ChildIds: ids}); err != nil {
		return err
	}
	var primary deployment.DistributedUnit
	var intent *deployment.Maintenance
	if command.Maintenance != nil {
		for _, u := range command.Maintenance.Units {
			if u.Unit.Plan.Local.Primary {
				primary, intent = u.Unit, &u.Intent
			}
		}
	} else {
		for _, u := range command.Plan.Distributed.Units {
			if u.Plan.Local.Primary {
				primary = u
			}
		}
	}
	body := deployment.CrossHostCommand{ParentID: parent.Id, GroupHash: command.Plan.Hash, Phase: "checkpoint", Unit: primary, Maintenance: intent}
	if intent != nil {
		body.GroupHash = parent.PlanHash
	}
	payload, _ := stablejson.Marshal(body)
	if generation < 1 {
		return domain.Invalid("recovery.generation")
	}
	// Management keeps the segment either way. A revoked primary isn't given any more of it.
	if gone, err := serverRevoked(ctx, tx, ws, primary.Plan.ServerID); err != nil || gone {
		return err
	}
	c := api.ExecutionCommand{Id: uuid.NewSHA1(d.CheckpointID, []byte("recovery-delivery")), ParentId: &parent.Id, ServerId: primary.Plan.ServerID, EnvironmentId: parent.EnvironmentId, ResourceId: primary.Plan.UnitID, Kind: "crosshost", Action: "inspect", Generation: generation, Deadline: time.Now().Add(30 * time.Minute), PlanHash: body.Digest(), Crosshost: rawMessage(payload), RecoveryCheckpoint: rawMessage(descriptor)}
	_, err = s.insert(ctx, tx, ws, uuid.New(), nil, c)
	return err
}

// RecoveryCheckpoint returns opaque metadata only to the root's assigned
// primary. Authentication and controller-transfer fencing remain mandatory.
func (s *Service) RecoveryCheckpoint(ctx context.Context, a Identity, parent, checkpoint uuid.UUID) ([]byte, error) {
	body, err := s.Store.Queries.AgentRecoveryCheckpointEnvelope(ctx, db.AgentRecoveryCheckpointEnvelopeParams{WorkspaceID: a.Workspace, ParentID: parent, ID: checkpoint, ServerID: a.ID, CredentialHash: a.Credential, Lineage: a.lineage()})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.NotFound
	}
	return body, err
}
