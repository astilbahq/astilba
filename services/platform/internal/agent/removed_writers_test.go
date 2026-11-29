package agent

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/backup"
	"github.com/astilbahq/astilba/services/platform/internal/deployment"
	"github.com/astilbahq/astilba/services/platform/internal/domain"
	"github.com/astilbahq/astilba/services/platform/internal/execution"
	"github.com/astilbahq/astilba/services/platform/internal/stablejson"
	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

// goneWriter is the full ID of a writer a backup stopped, which Docker no longer has.
const goneWriter = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

const failedRunNote = "Run failed. Inspect storage access, supported source state and available capacity. Incomplete output is not a usable backup."

// stoppedBy is s with writers recorded as stopped by its last run, which ended in state.
func stoppedBy(s scheduleState, state string, writers ...string) scheduleState {
	end := time.Now().UTC()
	p := s.Installation.Policy
	s.Runs = []backup.Run{{ID: uuid.New(), PolicyID: p.ID, Generation: p.Generation, ScheduledAt: end, StartedAt: end, FinishedAt: &end, State: state, Note: failedRunNote}}
	s.Writers = writers
	return s
}

// removedRecord is the record a run keeps once Docker no longer has the writer it stopped.
// Its writers were recorded before agents kept the Docker that stopped them.
var removedRecord = "Docker no longer has the writer this run stopped (container " + goneWriter[:12] + "). " + volumeEvidence + ", so the agent started nothing in place of it."

// PLAT-632. A writer a backup stopped that has since been removed is nothing to resume: the
// tick drops it from the record, notes on the run that stopped it that nothing was started in
// its place, resumes the writers still there, and the schedule ticks again.
func TestTickSettlesARemovedWriterWithARecord(t *testing.T) {
	j, p := testVisualJournal(t)
	started := []string{}
	e := writerFixture(t, j, p, func(w http.ResponseWriter, r *http.Request, id, action string) bool {
		if r.Method != http.MethodPost || action != "start" {
			return false
		}
		started = append(started, id)
		w.WriteHeader(http.StatusNoContent)
		return true
	})
	now := time.Now().UTC()
	s := stoppedBy(missedJob(p, now.Add(-time.Hour)), "failed", goneWriter, "writer-kept")
	if err := j.saveSchedule(s); err != nil {
		t.Fatal(err)
	}
	before, err := j.schedule(s.Installation.Policy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.tickSchedules(context.Background(), func() time.Time { return now }); err != nil {
		t.Fatal(err)
	}
	after, err := j.schedule(s.Installation.Policy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Writers) != 0 || len(started) != 1 || started[0] != "writer-kept" {
		t.Fatalf("%v stay recorded after starting %v", after.Writers, started)
	}
	stopping := after.Runs[0]
	if stopping.State != "failed" || stopping.Note != failedRunNote+" "+removedRecord || after.Sequence <= before.Sequence {
		t.Fatalf("the run that stopped the removed writer reads %s: %q (sequence %d after %d)", stopping.State, stopping.Note, after.Sequence, before.Sequence)
	}
	if len(after.Runs) != 2 || after.Runs[1].State != "skipped" {
		t.Fatalf("the schedule did not tick once its writers were settled: %+v", after.Runs)
	}
}

// PLAT-632. A run the agent stopped during keeps its record of writers Docker no longer had
// when a tick leaves it to inspect.
func TestRunLeftToInspectKeepsItsRemovedWritersRecord(t *testing.T) {
	j, p := testVisualJournal(t)
	e := writerFixture(t, j, p, nil)
	now := time.Now().UTC()
	s := stoppedBy(missedJob(p, now.Add(time.Hour)), "running")
	s.Runs[0].FinishedAt, s.Runs[0].Note = nil, withRemovedWriters("", []string{goneWriter}, volumeEvidence)
	if err := j.saveSchedule(s); err != nil {
		t.Fatal(err)
	}
	if err := e.tickSchedules(context.Background(), func() time.Time { return now }); err != nil {
		t.Fatal(err)
	}
	after, err := j.schedule(s.Installation.Policy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := "The agent restarted during this run. Inspect its resources before authorizing another policy generation. " + removedRecord; after.Runs[0].State != "needs_attention" || after.Runs[0].Note != want {
		t.Fatalf("the run reads %s: %q", after.Runs[0].State, after.Runs[0].Note)
	}
}

// PLAT-632. A removed writer recorded before agents kept the Docker that stopped it, whose
// volume Docker doesn't have either, stays recorded: that Docker may not be the one that
// stopped it.
func TestRemovedWriterStaysRecordedWithoutItsVolume(t *testing.T) {
	j, p := testVisualJournal(t)
	e := writerFixture(t, j, p, func(w http.ResponseWriter, r *http.Request, id, action string) bool {
		if !strings.Contains(r.URL.Path, "/volumes/") {
			return false
		}
		w.WriteHeader(http.StatusNotFound)
		return true
	})
	now := time.Now().UTC()
	s := stoppedBy(missedJob(p, now.Add(-time.Hour)), "failed", goneWriter)
	if err := j.saveSchedule(s); err != nil {
		t.Fatal(err)
	}
	if err := e.tickSchedules(context.Background(), func() time.Time { return now }); err == nil || !strings.Contains(err.Error(), "removed") {
		t.Fatalf("the tick reported %v", err)
	}
	after, err := j.schedule(s.Installation.Policy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Writers) != 1 || after.Runs[0].Note != failedRunNote || len(after.Runs) != 1 {
		t.Fatalf("a writer removed with its volume was settled: %v, %+v", after.Writers, after.Runs)
	}
}

// PLAT-632. A host command that arrives before a tick settles a backup's stopped writers
// settles them itself, recording a removed one as the tick does, and runs: a command parked
// behind them would otherwise hold the ticks too, so a writer started by hand would hold the
// host for good. A writer that still exists but no longer belongs to the deployment is not
// settled, and still holds the host.
func TestCommandSettlesARemovedWriterButNotAChangedOne(t *testing.T) {
	for _, test := range []struct {
		name, state, note string
		writers           []string
	}{
		{"removed", "failed", "The agent refused release 0.2.0: test refusal. Nothing on the host changed.", []string{goneWriter}},
		{"started by hand", "failed", "The agent refused release 0.2.0: test refusal. Nothing on the host changed.", []string{goneWriter, "writer-running"}},
		{"changed", "needs_attention", "An interrupted local schedule requires inspection and resolve-run before another host operation.", []string{goneWriter, "changed"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			j, p := testVisualJournal(t)
			e := writerFixture(t, j, p, func(w http.ResponseWriter, r *http.Request, id, action string) bool {
				if id == "writer-running" && action == "json" {
					stablejson.Encode(w, map[string]any{"Id": id, "Config": map[string]any{"Labels": visualLabels(p, uuid.New())}, "State": map[string]any{"Running": true}})
					return true
				}
				if r.Method == http.MethodPost {
					t.Errorf("the command asked Docker to %s %s", action, id)
				}
				if id != "changed" || action != "json" {
					return false
				}
				other := deployment.Plan{ID: uuid.New(), ServerID: p.ServerID, EnvironmentID: p.EnvironmentID, UnitID: uuid.New()}
				stablejson.Encode(w, map[string]any{"Id": id, "Config": map[string]any{"Labels": visualLabels(other, uuid.New())}, "State": map[string]any{"Running": false}})
				return true
			})
			e.Update = func(context.Context, api.AgentRelease) error {
				return &Refused{Release: "0.2.0", Err: errors.New("test refusal")}
			}
			s := stoppedBy(missedJob(p, time.Now().UTC().Add(time.Hour)), "failed", test.writers...)
			if err := j.saveSchedule(s); err != nil {
				t.Fatal(err)
			}
			release := api.AgentRelease{Version: "0.2.0"}
			c := api.ExecutionCommand{Id: uuid.New(), ServerId: p.ServerID, Generation: 1, Kind: "update", Release: &release, PlanHash: execution.Hash(&release), Deadline: time.Now().Add(time.Hour)}
			if err := e.Execute(context.Background(), c); err != nil {
				t.Fatal(err)
			}
			r, err := j.Record(c.Id)
			if err != nil || r.Report.State != api.ExecutionState(test.state) || r.Report.Note != test.note {
				t.Fatalf("the command ended %q %q (%v)", r.Report.State, r.Report.Note, err)
			}
			after, err := j.schedule(s.Installation.Policy.ID)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{}
			if test.state == "needs_attention" {
				want = test.writers[1:]
			}
			if len(after.Writers) != len(want) || len(want) == 1 && after.Writers[0] != want[0] {
				t.Fatalf("%v stay recorded, want %v", after.Writers, want)
			}
			if after.Runs[0].Note != failedRunNote+" "+removedRecord {
				t.Fatalf("the run reads %q", after.Runs[0].Note)
			}
		})
	}
}

// PLAT-632. resolve-run settles a removed writer too, and the run it resolves keeps the record,
// whether the agent recorded it before or the operator's resolution does.
func TestResolveRunSettlesARemovedWriterAndKeepsItsRecord(t *testing.T) {
	for _, settled := range []bool{false, true} {
		j, p := testVisualJournal(t)
		e := writerFixture(t, j, p, func(w http.ResponseWriter, r *http.Request, id, action string) bool {
			if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/containers/json") {
				return false
			}
			stablejson.Encode(w, []any{})
			return true
		})
		s := stoppedBy(missedJob(p, time.Now().UTC().Add(time.Hour)), "needs_attention", goneWriter)
		if settled {
			s.Writers = nil
			s.Runs[0].Note = withRemovedWriters(s.Runs[0].Note, []string{goneWriter}, volumeEvidence)
		}
		if err := j.saveSchedule(s); err != nil {
			t.Fatal(err)
		}
		if err := e.ResolveScheduledRun(context.Background(), s.Installation.Policy.ID, s.Runs[0].ID); err != nil {
			t.Fatal(err)
		}
		after, err := j.schedule(s.Installation.Policy.ID)
		if err != nil {
			t.Fatal(err)
		}
		want := "Local operator resolved the interrupted run after inspection; no successful recovery was inferred. " + removedRecord
		if len(after.Writers) != 0 || after.Runs[0].State != "failed" || after.Runs[0].Note != want || hasUncertainRun(after) {
			t.Fatalf("settled before %t: %v recorded, run %s: %q", settled, after.Writers, after.Runs[0].State, after.Runs[0].Note)
		}
	}
}

// The record of removed writers always fits in a note management accepts, whatever the run's
// note and however many writers were removed.
func TestRemovedWritersRecordFitsANote(t *testing.T) {
	many := make([]string, 200)
	for i := range many {
		many[i] = goneWriter
	}
	long := strings.Repeat("é", backup.NoteLimit)
	for _, test := range []struct {
		note    string
		removed []string
		has     string
	}{
		{"", []string{goneWriter}, removedRecord},
		{long, []string{goneWriter}, removedRecord},
		{failedRunNote, []string{goneWriter, "writer-other"}, "the writers this run stopped (containers " + goneWriter[:12] + ", writer-other). " + volumeEvidence + ", so the agent started nothing in place of them."},
		{long, many, "Docker no longer has 200 writers this run stopped"},
	} {
		got := withRemovedWriters(test.note, test.removed, volumeEvidence)
		i := strings.Index(got, removedWritersPrefix)
		if len(got) > backup.NoteLimit || !strings.Contains(got, test.has) || i < 0 || !strings.HasPrefix(test.note, strings.TrimSpace(got[:i])) {
			t.Fatalf("note of %d bytes for %d writers reads %q", len(test.note), len(test.removed), got)
		}
		if strings.ToValidUTF8(got, "") != got {
			t.Fatal("the note was cut inside a character")
		}
		if kept := keptRemovedWriters(joinNote("Resolved.", keptRemovedWriters(got))); !strings.Contains(kept, test.has) {
			t.Fatalf("resolving the run lost its record: %q", kept)
		}
	}
}

// stoppingDaemon is the Docker that stopped the writers in the tests below.
var stoppingDaemon = dockerIdentity{ID: "daemon-a", Root: "/var/lib/docker"}

// dockerInfo answers Docker's info with d, or fails when d is zero.
func dockerInfo(w http.ResponseWriter, r *http.Request, d dockerIdentity) bool {
	if !strings.HasSuffix(r.URL.Path, "/info") {
		return false
	}
	if d == (dockerIdentity{}) {
		w.WriteHeader(http.StatusInternalServerError)
		return true
	}
	stablejson.Encode(w, map[string]any{"ID": d.ID, "DockerRootDir": d.Root})
	return true
}

// PLAT-632. A removed writer is settled once Docker's daemon ID and data root are those that
// stopped it, though its volume was removed too, and noted as settled on that evidence. On
// another daemon or data root, or without Docker's info, it stays recorded, though the volume
// is there.
func TestRemovedWriterSettlesOnlyOnTheDockerThatStoppedIt(t *testing.T) {
	for _, test := range []struct {
		name    string
		docker  dockerIdentity
		volume  bool
		settled bool
	}{
		{"same daemon, volume removed", stoppingDaemon, false, true},
		{"another daemon", dockerIdentity{ID: "daemon-b", Root: stoppingDaemon.Root}, true, false},
		{"another data root", dockerIdentity{ID: stoppingDaemon.ID, Root: "/srv/docker"}, true, false},
		{"no info", dockerIdentity{}, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			j, p := testVisualJournal(t)
			e := writerFixture(t, j, p, func(w http.ResponseWriter, r *http.Request, id, action string) bool {
				if !test.volume && strings.Contains(r.URL.Path, "/volumes/") {
					w.WriteHeader(http.StatusNotFound)
					return true
				}
				return dockerInfo(w, r, test.docker)
			})
			now := time.Now().UTC()
			s := stoppedBy(missedJob(p, now.Add(time.Hour)), "failed", goneWriter)
			s.WritersDocker = stoppingDaemon
			if err := j.saveSchedule(s); err != nil {
				t.Fatal(err)
			}
			err := e.tickSchedules(context.Background(), func() time.Time { return now })
			after, serr := j.schedule(s.Installation.Policy.ID)
			if serr != nil {
				t.Fatal(serr)
			}
			if !test.settled {
				if err == nil || len(after.Writers) != 1 || after.WritersDocker != stoppingDaemon || after.Runs[0].Note != failedRunNote {
					t.Fatalf("the writer was settled on another Docker (%v): %v, %q", err, after.Writers, after.Runs[0].Note)
				}
				return
			}
			want := failedRunNote + " Docker no longer has the writer this run stopped (container " + goneWriter[:12] + "). " + daemonEvidence + ", so the agent started nothing in place of it."
			if err != nil || len(after.Writers) != 0 || after.WritersDocker != (dockerIdentity{}) || after.Runs[0].Note != want {
				t.Fatalf("the writer stayed recorded (%v): %v %v, %q", err, after.Writers, after.WritersDocker, after.Runs[0].Note)
			}
		})
	}
}

// PLAT-632. A file volume backup records the Docker that stops its writers with them, and
// forgets it once they run again. Without Docker's identity it stops nothing.
func TestBackupRecordsTheDockerThatStopsItsWriters(t *testing.T) {
	for _, docker := range []dockerIdentity{stoppingDaemon, {}, {ID: stoppingDaemon.ID}} {
		j, p := testVisualJournal(t)
		app, volume := uuid.New(), uuid.New()
		p.Specification.Applications = []domain.Application{{ID: app, Mounts: []domain.VolumeMount{{VolumeID: volume, Target: "/data"}}}}
		writer := container.Summary{ID: "writer-app", State: "running", Labels: visualLabels(p, app), Mounts: []container.MountPoint{{Type: mount.TypeVolume, Name: deployment.VolumeName(volume)}}}
		stopped := false
		e := writerFixture(t, j, p, func(w http.ResponseWriter, r *http.Request, id, action string) bool {
			switch {
			case strings.HasSuffix(r.URL.Path, "/containers/json"):
				if stopped {
					stablejson.Encode(w, []any{})
				} else {
					stablejson.Encode(w, []container.Summary{writer})
				}
			case action == "stop" || action == "start":
				stopped = action == "stop"
				w.WriteHeader(http.StatusNoContent)
			case strings.HasSuffix(r.URL.Path, "/info") && docker.ID != "":
				stablejson.Encode(w, map[string]any{"ID": docker.ID, "DockerRootDir": docker.Root})
			default:
				return dockerInfo(w, r, docker)
			}
			return true
		})
		s := missedJob(p, time.Now().UTC())
		s.Installation.Policy.ResourceID = volume
		if err := j.saveSchedule(s); err != nil {
			t.Fatal(err)
		}
		err := e.quiesceFiles(context.Background(), &s)
		recorded, serr := j.schedule(s.Installation.Policy.ID)
		if serr != nil {
			t.Fatal(serr)
		}
		if docker != stoppingDaemon {
			// Nor does the run's resume of them find any to start, or record any.
			if err == nil || stopped || len(recorded.Writers) != 0 || len(s.Writers) != 0 {
				t.Fatalf("a backup without Docker's identity %+v stopped %v (%v)", docker, recorded.Writers, err)
			}
			continue
		}
		if err != nil || !slices.Equal(recorded.Writers, []string{writer.ID}) || recorded.WritersDocker != docker {
			t.Fatalf("the backup recorded %v stopped by %+v (%v)", recorded.Writers, recorded.WritersDocker, err)
		}
		if err = e.resumeBackupWriters(context.Background(), &s); err != nil {
			t.Fatal(err)
		}
		if resumed, err := j.schedule(s.Installation.Policy.ID); err != nil || len(resumed.Writers) != 0 || resumed.WritersDocker != (dockerIdentity{}) {
			t.Fatalf("resumed writers stay recorded: %v %+v (%v)", resumed.Writers, resumed.WritersDocker, err)
		}
	}
}

// PLAT-632. A local operator who resolves the run that stopped a removed writer drops it on their
// word, though Docker is no longer the daemon or data root that stopped it, and the run's note
// says so. That run may have ended already, failed, or be left to inspect. Resolving another run
// gives no word on it, and a writer that still exists but no longer belongs to the deployment
// still refuses the resolution.
func TestResolveRunDropsARemovedWriterOnTheOperatorsWord(t *testing.T) {
	record := "Docker no longer has the writer this run stopped (container " + goneWriter[:12] + "). " + operatorEvidence + ", so the agent started nothing in place of it."
	resolved := "Local operator resolved the interrupted run after inspection; no successful recovery was inferred. "
	for _, test := range []struct {
		name, state string
		writers     []string
		another     bool
		err, note   string
	}{
		{"left to inspect", "needs_attention", []string{goneWriter}, false, "", resolved + record},
		{"failed", "failed", []string{goneWriter}, false, "", failedRunNote + " " + record},
		{"another run", "failed", []string{goneWriter}, true, "writer was removed", failedRunNote},
		{"changed writer", "needs_attention", []string{goneWriter, "changed"}, false, "identity changed", failedRunNote + " " + record},
	} {
		t.Run(test.name, func(t *testing.T) {
			j, p := testVisualJournal(t)
			e := writerFixture(t, j, p, func(w http.ResponseWriter, r *http.Request, id, action string) bool {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
					stablejson.Encode(w, []any{})
				case id == "changed" && action == "json":
					other := deployment.Plan{ID: uuid.New(), ServerID: p.ServerID, EnvironmentID: p.EnvironmentID, UnitID: uuid.New()}
					stablejson.Encode(w, map[string]any{"Id": id, "Config": map[string]any{"Labels": visualLabels(other, uuid.New())}, "State": map[string]any{"Running": false}})
				case r.Method == http.MethodPost:
					t.Errorf("resolve-run asked Docker to %s %s", action, id)
				default:
					return dockerInfo(w, r, dockerIdentity{ID: "daemon-b", Root: stoppingDaemon.Root})
				}
				return true
			})
			s := stoppedBy(missedJob(p, time.Now().UTC().Add(time.Hour)), test.state, test.writers...)
			s.WritersDocker = stoppingDaemon
			if err := j.saveSchedule(s); err != nil {
				t.Fatal(err)
			}
			run := s.Runs[0].ID
			if test.another {
				run = uuid.New()
			}
			err := e.ResolveScheduledRun(context.Background(), s.Installation.Policy.ID, run)
			if test.err == "" && err != nil || test.err != "" && (err == nil || !strings.Contains(err.Error(), test.err)) {
				t.Fatalf("resolve-run returned %v, want %q", err, test.err)
			}
			after, err := j.schedule(s.Installation.Policy.ID)
			if err != nil {
				t.Fatal(err)
			}
			kept := test.writers[1:]
			if test.another {
				kept = test.writers
			}
			if !slices.Equal(after.Writers, kept) || len(kept) == 0 && after.WritersDocker != (dockerIdentity{}) || after.Runs[0].Note != test.note {
				t.Fatalf("resolve-run left %v %+v, run %s: %q", after.Writers, after.WritersDocker, after.Runs[0].State, after.Runs[0].Note)
			}
		})
	}
}
