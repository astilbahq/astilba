package agent

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/astilbahq/astilba/services/platform/internal/backup"
	"github.com/astilbahq/astilba/services/platform/internal/deployment"
	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

// settleRemovedWriters drops from s's record each writer its backup stopped that Docker no longer
// has, and adds to the note of the run that stopped it that nothing was started in its place. The
// record holds each writer's container ID, which Docker never gives another container, so one it
// doesn't find by that ID was removed and has nothing to resume. That holds only of the Docker that
// stopped it: another daemon, or another data root, may still have it stopped. So the daemon
// and data root recorded with the writers must still be Docker's. A record made before agents kept
// them has only the volume the backup stopped the writers to copy, which must still be there.
// Without that evidence, only a local operator, who resolves the run after inspecting the host,
// can drop it, on their word; byOperator is that resolution. Without either, a removed writer
// would hold the host's commands until someone edited the journal. Writers that still exist are
// left to resumeBackupWriters, as is any error inspecting one.
//
// Only a caller that holds the engine's lock, with no run in progress, may call it. While writers
// are recorded, the schedule's last run is the one that stopped them: no other starts until they
// are settled.
func (e *Engine) settleRemovedWriters(ctx context.Context, s *scheduleState, byOperator bool) error {
	var removed []string
	for _, id := range s.Writers {
		if _, err := e.Docker.ContainerInspect(ctx, id, client.ContainerInspectOptions{}); errdefs.IsNotFound(err) {
			removed = append(removed, id)
		}
	}
	if len(removed) == 0 {
		return nil
	}
	evidence, same := e.stoppingDocker(ctx, *s)
	switch {
	case !same && !byOperator:
		return nil
	case !same:
		evidence = operatorEvidence
	}
	gone := func(id string) bool { return slices.Contains(removed, id) }
	s.Writers, s.Unsettled = slices.DeleteFunc(slices.Clone(s.Writers), gone), slices.DeleteFunc(slices.Clone(s.Unsettled), gone)
	if len(s.Unsettled) == 0 {
		s.Unsettled = nil
	}
	if len(s.Writers) == 0 {
		s.Writers, s.WritersDocker = nil, dockerIdentity{}
	}
	if n := len(s.Runs); n > 0 {
		s.Runs[n-1].Note = withRemovedWriters(s.Runs[n-1].Note, removed, evidence)
	}
	return e.Journal.saveSchedule(*s)
}

// dockerIdentity is a Docker daemon and its data root, as its info reports them. The daemon keeps
// its ID in its data root, so a daemon set up afresh reports another.
type dockerIdentity struct{ ID, Root string }

// dockerIdentity is Docker's identity. A backup stops no writer without it, so only a record made
// before agents kept it has none.
func (e *Engine) dockerIdentity(ctx context.Context) (dockerIdentity, error) {
	info, err := e.Docker.Info(ctx, client.InfoOptions{})
	if err != nil {
		return dockerIdentity{}, err
	}
	if info.Info.ID == "" || info.Info.DockerRootDir == "" {
		return dockerIdentity{}, errors.New("Docker reports no daemon ID or data root")
	}
	return dockerIdentity{ID: info.Info.ID, Root: info.Info.DockerRootDir}, nil
}

// stoppingDocker reports whether Docker is the one that stopped s's writers, and the evidence
// for the run's note.
func (e *Engine) stoppingDocker(ctx context.Context, s scheduleState) (string, bool) {
	if s.WritersDocker != (dockerIdentity{}) {
		now, err := e.dockerIdentity(ctx)
		return daemonEvidence, err == nil && now == s.WritersDocker
	}
	_, err := e.Docker.VolumeInspect(ctx, deployment.VolumeName(s.Installation.Policy.ResourceID), client.VolumeInspectOptions{})
	return volumeEvidence, err == nil
}

// The evidence a run's note gives that Docker is the one that stopped its writers.
const (
	daemonEvidence   = "Docker's daemon ID and data root are those recorded when the run stopped its writers"
	volumeEvidence   = "Docker still has the volume the run copied"
	operatorEvidence = "The record was dropped on the local operator's word, by resolve-run"
)

// removedWritersPrefix begins what withRemovedWriters adds to a run's note, so resolving the run
// keeps it; see keptRemovedWriters.
const removedWritersPrefix = "Docker no longer has "

// withRemovedWriters is note with the record that Docker no longer has the writers removed, which
// the run stopped, and the evidence that it is the Docker that stopped them, within the length
// management accepts.
func withRemovedWriters(note string, removed []string, evidence string) string {
	short := make([]string, len(removed))
	for i, id := range removed {
		short[i] = id[:min(len(id), 12)]
	}
	what, them := "the writer this run stopped (container "+short[0]+")", "it"
	if len(removed) > 1 {
		what, them = "the writers this run stopped (containers "+strings.Join(short, ", ")+")", "them"
	}
	tail := ". " + evidence + ", so the agent started nothing in place of " + them + "."
	add := removedWritersPrefix + what + tail
	if len(add) > backup.NoteLimit/2 {
		add = removedWritersPrefix + strconv.Itoa(len(removed)) + " writers this run stopped" + tail
	}
	return joinNote(note, add)
}

// joinNote is note followed by add, keeping add whole and as much of note as fits in the length
// management accepts.
func joinNote(note, add string) string {
	add = strings.ToValidUTF8(add[:min(len(add), backup.NoteLimit)], "")
	if len(note)+1+len(add) > backup.NoteLimit {
		note = strings.ToValidUTF8(note[:max(0, backup.NoteLimit-1-len(add))], "")
	}
	return strings.TrimSpace(note + " " + add)
}

// keptRemovedWriters is the record withRemovedWriters added to note, or "".
func keptRemovedWriters(note string) string {
	if i := strings.Index(note, removedWritersPrefix); i >= 0 {
		return note[i:]
	}
	return ""
}
