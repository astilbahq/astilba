package agent

import (
	"context"
	"encoding/json/v2"
	"errors"
	"github.com/astilbahq/astilba/services/platform/internal/deployment"
	"github.com/astilbahq/astilba/services/platform/internal/pipeline"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/deadline"
	"github.com/astilbahq/astilba/services/platform/internal/execution"
	"github.com/containerd/errdefs"
	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const labelServer = "com.astilba.server"
const labelResource = "com.astilba.resource"
const labelEnvironment = "com.astilba.environment"
const labelKind = "com.astilba.kind"

type Engine struct {
	Journal               *Journal
	Docker                *client.Client
	Point                 func(string)
	Update                func(context.Context, api.AgentRelease) error
	VerifyInstalledUpdate func(api.AgentRelease) error
	FetchCheckpoint       func(context.Context, deployment.RecoveryDescriptor) ([]byte, error)
	DockerCLI             string
	ACMEEmail             string
	ResticCLI             string
	BackupRoots           []string
	// ImageLoadBytes and ImageLoadReserveBytes are the host owner's limits on loading a local
	// build's image or pulling a deployment's, see image_archive.go and image_pull.go; the
	// defaults when zero.
	ImageLoadBytes        int64
	ImageLoadReserveBytes int64
	TroubleshootingIdle   time.Duration
	// Stop is the agent's stop request, and the budget every cleanup shares from then; see
	// cleanupContext. Nil for an engine that is never stopped while it works.
	Stop *Stop
	// NetworkPool is the owner's container network pool, checked by ValidateNetworkPool;
	// DefaultNetworkPool when unset.
	NetworkPool netip.Prefix
	// mu is the host's execution lock: a command holds it from start to end, as do scheduled
	// backups and other work that must not run inside a command.
	mu sync.Mutex
	// lent is whether the command holding mu has lent the engine, while it puts images into
	// Docker, to work that may run beside it; see lend. lendMu guards it, and that work holds
	// lendMu while it runs.
	lendMu sync.Mutex
	lent   bool
	// measuredLayers are the layers whose unpacked size the agent has measured for pulls.
	layerCostsOnce sync.Once
	measuredLayers *layerCosts
	// checkedSiblings are index entries the agent found harmless for loads.
	checkedOnce     sync.Once
	checkedSiblings *checkedManifests
	// registryRetry is how often the agent reads an image again in tests, which can't wait as long
	// as defaultRegistryRetry, the policy when nil.
	registryRetry *registryRetry
	// registryProgress is how fast a registry must send an answer in tests, which can't wait as
	// long as defaultRegistryProgress, the policy when nil.
	registryProgress *registryProgress
	// pullLimit stands in for every limit on how long pulls take in tests, which can't wait as
	// long as dockerPullTime and the commands' own, the limits when zero.
	pullLimit time.Duration
	// resumeLimit stands in for writerResumeTimeout in tests, which can't wait as long. It is
	// the bound when zero.
	resumeLimit time.Duration
	// networkMu orders choosing a network's subnet with joining a managed network, so a
	// subnet is never chosen inside a prefix this host is about to hold.
	networkMu sync.Mutex
	// networkRefusals is whether management reads a refusal's reason, which it advertises
	// with Astilba-Agent-Network-Refusals v1. It is unknown until management first answers.
	networkRefusals atomic.Int32
	// keyStoreWait is when network commands may next try the key store, after they found it not
	// working. Until then they leave it alone, rather than call it again every second. It keeps the
	// monotonic clock reading, so a clock step early in boot doesn't stretch it.
	keyStoreWait atomic.Pointer[time.Time]
	// keyStoreLogged is when the agent last logged that the key store isn't working. It logs that at
	// most once an hour.
	keyStoreLogged atomic.Pointer[time.Time]
	// hostChangeReviews is whether management reviews the host changes a plan resolution reports,
	// which it advertises with Astilba-Agent-Host-Changes v1. It is unknown until management
	// first answers, using the refusal states.
	hostChangeReviews atomic.Int32
	// terminals ends shells in services a deployment makes elevated, see fenceTerminals.
	terminals terminalFence
	// managed stands in for the host's managed networking in tests, which only a prepared
	// Linux host has. Nil is the host itself.
	managed managedHost
	// builderCAs stands in for the builder image's certificate authorities in tests, which use
	// a registry with their own. It names a bundle on the host. Empty is the image's.
	builderCAs string
	// ingressImage stands in for the pinned proxy image in tests, which need one the host
	// can't pull. Empty is deployment.ProxyImage.
	ingressImage string
}

func (e *Engine) point(p string) {
	if e.Point != nil {
		e.Point(p)
	}
}

// reached reports whether any execution of the command recorded step. A command run again moves
// its checkpoint back through its earlier steps, but the steps it recorded are kept.
func (r Record) reached(step string) bool {
	return slices.ContainsFunc(r.Report.Steps, func(s api.ExecutionStep) bool { return s.Name == step })
}
func Name(c api.ExecutionCommand) string { return "astilba-probe-" + c.ResourceId.String() }
func (e *Engine) checkpoint(id uuid.UUID, name string) error {
	err := e.Journal.Mutate(id, func(r *Record) {
		r.Checkpoint = name
		found := false
		for i := range r.Report.Steps {
			if r.Report.Steps[i].Name == name {
				found = true
			} else {
				r.Report.Steps[i].State = "done"
			}
		}
		if !found {
			r.Report.Steps = append(r.Report.Steps, api.ExecutionStep{Name: name, State: "intent", Detail: ""})
		}
	})
	if err == nil {
		e.point(name)
	}
	return err
}
func (e *Engine) finish(id uuid.UUID, state api.ExecutionState, note string) error {
	return e.Journal.Mutate(id, func(r *Record) { settleReport(r, state, note) })
}
func settleReport(r *Record, state api.ExecutionState, note string) {
	r.Report.State = state
	r.Report.Note = reportNote(note)
	if state == "succeeded" {
		for i := range r.Report.Steps {
			r.Report.Steps[i].State = "done"
		}
	}
}

// finishPhase records a coordinated phase's outcome, unless the agent is stopping: it reruns
// the phase when it restarts, as it does after a crash, so what a cancelled context made of
// the phase is not its outcome. docs/cross-host-placement.md says why each is safe to rerun.
func (e *Engine) finishPhase(ctx context.Context, id uuid.UUID, state api.ExecutionState, note string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return e.finish(id, state, note)
}
func (e *Engine) cancelled(id uuid.UUID) bool {
	r, err := e.Journal.Record(id)
	return err == nil && r.Command.CancelRequested
}
func (e *Engine) Execute(ctx context.Context, c api.ExecutionCommand) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	cfg, err := e.Journal.Config()
	if err != nil {
		return err
	}
	if c.ServerId != cfg.ServerID || c.Id == uuid.Nil || c.Generation < 1 || len(c.PlanHash) != 64 || (cfg.Role == "build" && c.Kind != "update" && c.Kind != "pipeline") || (cfg.Role == "deployment" && c.Kind == "pipeline") {
		return errors.New("command identity or role rejected")
	}
	if !deadline.KnownKind(c.Kind) {
		return errors.New("unsupported command")
	}
	preview := false
	if c.Pipeline != nil {
		var p pipeline.Command
		if json.Unmarshal(*c.Pipeline, &p) == nil {
			preview = p.Preview != nil
		}
	}
	if c.Visual != nil {
		var p deployment.Payload
		if json.Unmarshal(*c.Visual, &p) == nil {
			preview = p.Plan.Preview != nil
		}
	}
	if c.Kind != "update" && cfg.PreviewOnly != preview {
		return errors.New("preview server reservation rejected this command")
	}
	if held, err := e.Journal.recoveryHeld(); err != nil {
		return err
	} else if held && !networkRestriction(c) && !recoveryOpen(c) {
		return nil
	}
	r, err := e.Journal.Accept(c)
	if err != nil {
		return err
	}
	e.point("accepted")
	if heldPreparationCancelled(r) {
		return e.finish(c.Id, "cancelled", "Cancelled while preparation was held; coordinated cleanup removes this host's candidates.")
	}
	if execution.Terminal(r.Report.State) || r.Report.State == "needs_attention" {
		return nil
	}
	if recoveryOpen(c) {
		return e.Journal.executeRecoveryOpen(c)
	}
	if recoveryClose(c) {
		return e.Journal.executeRecoveryClose(c)
	}
	if c.ParentId != nil && c.Kind != "crosshost" {
		state, err := e.Journal.crossHost()
		if err != nil {
			return err
		}
		unit, primary := state.Unit.Plan.UnitID, state.Unit.Plan.Local != nil && state.Unit.Plan.Local.Primary
		if state.ParentID == uuid.Nil && networkRestriction(c) {
			head, err := e.Journal.recoveryHead(*c.ParentId)
			if err != nil {
				return err
			}
			unit, primary = head.UnitID, head.Primary
		} else if state.ParentID != *c.ParentId {
			return e.finish(c.Id, "needs_attention", "The data effect has no matching reserved parent.")
		}
		if e.Journal.requireRecoveryCheckpoint(c, unit, primary) != nil {
			return e.finish(c.Id, "needs_attention", "The parent recovery checkpoint is not bound to this reserved host.")
		}
	}
	if err := e.distributedRuntimeAdmission(c); err != nil {
		return e.finish(c.Id, "failed", err.Error())
	}
	updateContinuation := c.Kind == "update" && e.Journal.startupUpdates[c.Id] && (r.AcceptedAt == nil || !r.AcceptedAt.After(c.Deadline)) && !e.cancelled(c.Id) && c.Release != nil && execution.Hash(c.Release) == c.PlanHash
	if deadline.Of(c) != deadline.OwnDeadline && !updateContinuation && r.Checkpoint == "accepted" && deadline.Passed(r.Command) {
		late, err := e.runsLate(c)
		if err != nil {
			return err
		}
		if !late {
			return e.finish(c.Id, "cancelled", lateNote(r.Command))
		}
	}
	upgrades, err := e.Journal.upgrades()
	if err != nil {
		return err
	}
	for _, u := range upgrades {
		if u.Status.Active() && (c.Kind != "upgrade" || c.ResourceId != u.Command.Plan.ID) {
			if networkRestriction(c) {
				continue
			}
			if c.Kind == "crosshost" && c.ParentId != nil {
				reservation, err := e.Journal.crossHost()
				if err != nil {
					return err
				}
				if reservation.ParentID == *c.ParentId && reservation.Maintenance != nil && reservation.Maintenance.Kind == "upgrade" && reservation.Maintenance.ResourceID == u.Command.Plan.ID {
					continue
				}
			}
			return e.finish(c.Id, "failed", "An active upgrade blocks other host operations until recovery or cutover completes.")
		}
	}
	schedules, err := e.Journal.scheduleStates()
	if err != nil {
		return err
	}
	// A command can arrive before a tick finishes what a stop of the agent left, and one parked
	// here holds the ticks, so it first does what a tick would, for every schedule, and is judged
	// on what is left. An upgrade judges that for itself.
	held := false
	for i := range schedules {
		// A network restriction runs whatever a schedule left, without waiting on Docker.
		if networkRestriction(c) {
			break
		}
		s := &schedules[i]
		if e.settleUnremoved(s) {
			if err = e.Journal.saveSchedule(*s); err != nil {
				return err
			}
		}
		// Writers it can't start, or whose settling it can't record, hold the host. A writer
		// removed or started by hand since holds nothing.
		unsettled := len(s.Writers) > 0 && e.settleWriters(ctx, s) != nil
		held = held || unsettled || len(s.Writers) > 0 || hasUncertainRun(*s)
	}
	if held && e.stopping() {
		// Judged at the agent's next start, which finishes what it can first.
		return errStopping
	}
	if c.Kind == "upgrade" {
		return e.executeUpgrade(ctx, c, r)
	}
	if held {
		// A restore whose own refused run holds the host keeps that run's warning that its
		// database may have been compromised.
		return e.finish(c.Id, "needs_attention", keepCompromise(ownRunWarning(schedules, c), "An interrupted local schedule requires inspection and resolve-run before another host operation."))
	}
	if c.Kind == "update" {
		if c.Release == nil || execution.Hash(c.Release) != c.PlanHash {
			return e.finish(c.Id, "failed", "Update manifest mismatch.")
		}
		if e.cancelled(c.Id) {
			return e.finish(c.Id, "cancelled", "Cancelled before replacing the agent.")
		}
		// A predecessor can replace the executable before recording success.
		// Only a startup-retained, timely accepted command (or its legacy
		// equivalent) may reconcile that exact signed artifact after expiry.
		if updateContinuation && e.VerifyInstalledUpdate != nil && e.VerifyInstalledUpdate(*c.Release) == nil {
			return e.finish(c.Id, "succeeded", "Agent artifact verified and installed.")
		}
		if deadline.Passed(r.Command) {
			return e.finish(c.Id, "cancelled", lateNote(r.Command))
		}
		if e.Update == nil {
			return e.finish(c.Id, "needs_attention", "This installation needs the documented local update procedure.")
		}
		if err = e.Update(ctx, *c.Release); err != nil {
			// A refused release left the host as it was, so nothing needs attention.
			var refused *Refused
			if errors.As(err, &refused) {
				return e.finish(c.Id, "failed", refused.Note())
			}
			return e.finish(c.Id, "needs_attention", "Agent update did not finish. Inspect the local update state and retry the local procedure.")
		}
		return e.finish(c.Id, "succeeded", "Agent artifact verified and installed.")
	}
	if c.Kind == "crosshost" {
		return e.executeCrossHost(ctx, c, r)
	}
	if c.Kind == "network" {
		return e.executeNetwork(ctx, c, r)
	}
	// Backups and restores run the journal's copy: values a retry asked for may have reached it
	// since c was read.
	if c.Kind == "backup" || c.Kind == "schedule" {
		return e.executeBackup(ctx, r.Command, r)
	}
	if c.Kind == "restore" {
		return e.executeRecovery(ctx, r.Command, r)
	}
	if c.Kind == "pipeline" {
		return e.executePipeline(ctx, c, r)
	}
	if c.Kind == "visual" {
		return e.executeVisual(ctx, c, r)
	}
	if c.Image != execution.TestImage || c.EnvironmentId == uuid.Nil || c.ResourceId != uuid.NewSHA1(c.ServerId, []byte(c.EnvironmentId.String()+":probe:v1")) {
		return e.finish(c.Id, "failed", "Unsupported test recipe.")
	}
	if e.Docker == nil {
		return e.finish(c.Id, "failed", "Docker is unavailable.")
	}
	if c.Action != "start" && c.Action != "inspect" && c.Action != "remove" {
		return e.finish(c.Id, "failed", "Unsupported action.")
	}
	if c.Action == "start" {
		return e.start(ctx, c, r)
	}
	return e.inspectOrRemove(ctx, c)
}

func (e *Engine) inspect(ctx context.Context, c api.ExecutionCommand) (client.ContainerInspectResult, bool, error) {
	v, err := e.Docker.ContainerInspect(ctx, Name(c), client.ContainerInspectOptions{})
	if errdefs.IsNotFound(err) {
		return v, false, nil
	}
	if err != nil {
		return v, false, err
	}
	// A probe is ours by its name, which only the agent gives a container, and its four labels.
	// Labels alone prove nothing, since an image's own LABELs reach its containers. The image
	// is not part of it: a probe started before the test image moved stays managed after it.
	labels := v.Container.Config.Labels
	if labels[labelServer] != c.ServerId.String() || labels[labelResource] != c.ResourceId.String() || labels[labelEnvironment] != c.EnvironmentId.String() || labels[labelKind] != "probe-v1" {
		return v, true, errors.New("resource ownership mismatch")
	}
	return v, true, nil
}
func (e *Engine) start(ctx context.Context, c api.ExecutionCommand, r Record) error {
	if r.Checkpoint == "accepted" {
		if e.cancelled(c.Id) {
			return e.finish(c.Id, "cancelled", "Cancelled before host changes.")
		}
		if err := e.checkpoint(c.Id, "pull"); err != nil {
			return err
		}
	}
	// A timeout or process exit leaves the journal pending; no tool error proves absence.
	if r.Checkpoint == "accepted" || r.Checkpoint == "pull" {
		// The pull keeps the engine to the command, unlike a deployment's, see lend: the test image
		// is small and its time short, so lending would let nothing run that waits long.
		pulling, stop := e.pullContext(ctx, c, testPullTime)
		err := e.pullImage(pulling, c.Image)
		stop()
		switch {
		case err == nil:
		case ctx.Err() != nil:
			// The agent is stopping. The journal stays at the pull, which its next start makes again.
			return ctx.Err()
		case errors.Is(err, errPullCancelled):
			return e.finish(c.Id, "cancelled", "Cancelled while Docker pulled the test image. No container was created.")
		// A pull changes nothing the test runs, so one that fails fails the command, as it does a
		// deployment, see pullFailure, and leaves the host free.
		case errors.Is(err, errDockerPullStalled):
			return e.finish(c.Id, "failed", "Image pull stalled: the registry stopped sending the test image to Docker. No container was created. Check that this server can reach the registry, then start the test again.")
		case errors.Is(err, errPullTimedOut):
			return e.finish(c.Id, "failed", "Docker did not pull the test image within the 10 minutes the agent allows. No container was created. Check this server's link to the registry, then start the test again.")
		default:
			return e.finish(c.Id, "failed", "Image pull failed. No container was created. Check Docker connectivity and available disk, then start the test again.")
		}
		if err = e.checkpoint(c.Id, "create"); err != nil {
			return err
		}
	}
	inspected, exists, err := e.inspect(ctx, c)
	if err != nil {
		return e.finish(c.Id, "needs_attention", "Cannot reconcile the probe's identity. Inspect the named container; no resource was removed.")
	}
	if e.cancelled(c.Id) {
		return e.finish(c.Id, "cancelled", "Cancelled at a safe checkpoint. Any created probe is retained; use a reviewed remove operation.")
	}
	if !exists {
		if r.Checkpoint == "start" || r.Checkpoint == "observe" {
			return e.finish(c.Id, "needs_attention", "An accepted container disappeared. Inspect the host before retrying.")
		}
		if err = e.checkpoint(c.Id, "create"); err != nil {
			return err
		}
		_, err = e.Docker.ContainerCreate(ctx, client.ContainerCreateOptions{Name: Name(c), Config: &container.Config{Image: c.Image, Cmd: []string{"sleep", "86400"}, Labels: map[string]string{labelServer: c.ServerId.String(), labelResource: c.ResourceId.String(), labelEnvironment: c.EnvironmentId.String(), labelKind: "probe-v1"}}, HostConfig: &container.HostConfig{NetworkMode: "none", ReadonlyRootfs: true, CapDrop: []string{"ALL"}, SecurityOpt: []string{"no-new-privileges"}, Resources: container.Resources{Memory: 32 << 20, PidsLimit: ptr(int64(16))}, RestartPolicy: container.RestartPolicy{Name: "unless-stopped"}}})
		e.point("created-effect")
		if err != nil {
			return e.finish(c.Id, "needs_attention", "Container creation requires reconciliation; retry after checking Docker.")
		}
		inspected, exists, err = e.inspect(ctx, c)
		if err != nil || !exists {
			return e.finish(c.Id, "needs_attention", "Created container could not be inspected.")
		}
	}
	if !inspected.Container.State.Running {
		if err = e.checkpoint(c.Id, "start"); err != nil {
			return err
		}
		// Recheck cancellation after persisting intent; never stop a running container to cancel.
		if e.cancelled(c.Id) {
			return e.finish(c.Id, "cancelled", "Cancelled before start. Created probe is retained.")
		}
		_, err = e.Docker.ContainerStart(ctx, inspected.Container.ID, client.ContainerStartOptions{})
		e.point("started-effect")
		if err != nil {
			return e.finish(c.Id, "needs_attention", "Container start requires reconciliation.")
		}
	}
	if err = e.checkpoint(c.Id, "observe"); err != nil {
		return err
	}
	inspected, exists, err = e.inspect(ctx, c)
	if err != nil || !exists || !inspected.Container.State.Running {
		return e.finish(c.Id, "needs_attention", "Probe was not observed running. Inspect Docker before retrying.")
	}
	return e.finish(c.Id, "succeeded", "Probe is running. It stays running while management or the agent is offline; remove it explicitly when finished.")
}
func ptr[T any](v T) *T { return &v }
func (e *Engine) inspectOrRemove(ctx context.Context, c api.ExecutionCommand) error {
	v, exists, err := e.inspect(ctx, c)
	if err != nil {
		return e.finish(c.Id, "needs_attention", "Ownership could not be verified. No container was changed.")
	}
	if e.cancelled(c.Id) {
		return e.finish(c.Id, "cancelled", "Cancelled before host changes.")
	}
	if c.Action == "inspect" {
		if !exists {
			return e.finish(c.Id, "failed", "No managed probe exists.")
		}
		return e.finish(c.Id, "succeeded", "Managed probe inspected; no host changes.")
	}
	if !exists {
		return e.finish(c.Id, "succeeded", "Managed probe is absent.")
	}
	if err = e.checkpoint(c.Id, "remove"); err != nil {
		return err
	}
	// Delete by inspected immutable container ID, never by a mutable name. Volumes are retained.
	_, err = e.Docker.ContainerRemove(ctx, v.Container.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: false})
	e.point("removed-effect")
	if err != nil && !errdefs.IsNotFound(err) {
		return e.finish(c.Id, "needs_attention", "Removal outcome needs inspection; retry the same operation.")
	}
	return e.finish(c.Id, "succeeded", "Managed probe removed. No networks or volumes were removed.")
}

// lend runs put, a command's putting of images into Docker, with the engine lent to work that may
// run beside a command, see betweenCommands. Reading an image from its registry can take minutes,
// or as long as the registry keeps sending it, and changes nothing on the host that such work
// reads or changes. The command goes on once that work has finished. Other work, such as
// scheduled backups, skips its turn, see lockUnlessLent.
func (e *Engine) lend(put func() error) error {
	e.lendMu.Lock()
	e.lent = true
	e.lendMu.Unlock()
	defer func() {
		e.lendMu.Lock()
		e.lent = false
		e.lendMu.Unlock()
	}()
	return put()
}

// lockUnlessLent takes mu for work that must not run inside a command, such as a schedule tick,
// and reports true. While a command has lent the engine it reports false without taking mu, so
// that work skips its turn rather than waits behind a registry. Work already waiting on mu when a
// command lends the engine waits for the command to end, as it always has.
func (e *Engine) lockUnlessLent() bool {
	if e.mu.TryLock() {
		return true
	}
	e.lendMu.Lock()
	lent := e.lent
	e.lendMu.Unlock()
	if lent {
		return false
	}
	e.mu.Lock()
	return true
}

// commandContext ends at end, or once the command's owner cancels it.
func (e *Engine) commandContext(parent context.Context, c api.ExecutionCommand, end time.Time) (context.Context, func()) {
	ctx, cancel := context.WithDeadline(parent, end)
	cancellable, stop := untilCancelled(ctx, func() bool { return e.cancelled(c.Id) }, nil)
	return cancellable, func() { stop(); cancel() }
}

// untilCancelled is parent until cancelled, which it asks five times a second, returns true. It
// then ends with cause, or context.Canceled when cause is nil.
func untilCancelled(parent context.Context, cancelled func() bool, cause error) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	done := make(chan struct{})
	go func() {
		tick := time.NewTicker(200 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-tick.C:
				if cancelled() {
					cancel(cause)
					return
				}
			}
		}
	}()
	return ctx, func() { close(done); cancel(nil) }
}

// reportNote keeps a note within the 1024 characters a report may carry, which the controller
// checks before reading it: a longer one would be refused on every retry.
func reportNote(note string) string {
	const limit = 1024
	if utf8.RuneCountInString(note) <= limit {
		return note
	}
	return string([]rune(note)[:limit-1]) + "…"
}
