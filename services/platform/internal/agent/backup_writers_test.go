package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/astilbahq/astilba/services/platform/internal/backup"
	"github.com/astilbahq/astilba/services/platform/internal/stablejson"
	"github.com/google/uuid"
	"github.com/moby/moby/client"
)

// PLAT-619. A writer a backup cannot start again keeps no other writer stopped, and every
// writer stays recorded until each runs, so resuming again starts the one left stopped.
func TestBackupWriterThatCannotStartKeepsNoOtherStopped(t *testing.T) {
	j, p := testVisualJournal(t)
	stuck, other := "stuck", "other"
	// The transport serves each request in the caller's goroutine.
	running, refuse, started := map[string]bool{}, true, []string{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path[strings.Index(r.URL.Path, "/containers/")+len("/containers/"):]
		id, action, _ := strings.Cut(path, "/")
		switch {
		case r.Method == http.MethodGet && action == "json":
			stablejson.Encode(w, map[string]any{"Id": id, "Config": map[string]any{"Labels": visualLabels(p, uuid.New())}, "State": map[string]any{"Running": running[id]}})
		case r.Method == http.MethodPost && action == "start":
			started = append(started, id)
			if id == stuck && refuse {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"message":"the daemon did not answer"}`)
				return
			}
			running[id] = true
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"absent"}`)
		}
	})
	transport := scheduleTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Result(), nil
	})
	docker, err := client.New(client.WithHost("http://docker-fixture"), client.WithHTTPClient(&http.Client{Transport: transport}), client.WithAPIVersion("1.56"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { docker.Close() })
	e := &Engine{Journal: j, Docker: docker}
	policy := backup.Policy{ID: uuid.New(), Plan: p}
	s := scheduleState{Installation: backup.Installation{Policy: policy}, Runs: []backup.Run{}, Writers: []string{stuck, other}}
	if err = j.saveSchedule(s); err != nil {
		t.Fatal(err)
	}
	if err = e.resumeBackupWriters(context.Background(), &s); err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("resuming past a writer that cannot start gave %v", err)
	}
	saved, err := j.schedule(policy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !running[other] || !slices.Equal(s.Writers, []string{stuck, other}) || !slices.Equal(saved.Writers, s.Writers) {
		t.Fatalf("the other writer runs %t, and %v stay recorded, %v saved", running[other], s.Writers, saved.Writers)
	}
	refuse = false
	if err = e.resumeBackupWriters(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
	if saved, err = j.schedule(policy.ID); err != nil || len(saved.Writers) != 0 || !running[stuck] {
		t.Fatalf("resuming again left %v recorded: %v", saved.Writers, err)
	}
	// The writer already running is not started again.
	if !slices.Equal(started, []string{stuck, other, stuck}) {
		t.Fatalf("started %v", started)
	}
}

// PLAT-633. A writer whose stop the backup sent without seeing it finish may still be stopping,
// so one found running is stopped again before it is started, and ends running whichever it
// was. A writer whose stop finished is started only if it is stopped, and one that resuming has
// started is never stopped again, even while another writer keeps them all recorded.
func TestResumeStopsAnUnsettledWriterBeforeStartingIt(t *testing.T) {
	j, p := testVisualJournal(t)
	stopping, settled, stopped, refused := "stopping", "settled", "stopped", "refused"
	running := map[string]bool{stopping: true, settled: true, refused: false}
	calls, refuse := []string{}, true
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path[strings.Index(r.URL.Path, "/containers/")+len("/containers/"):]
		id, action, _ := strings.Cut(path, "/")
		switch {
		case r.Method == http.MethodGet && action == "json":
			stablejson.Encode(w, map[string]any{"Id": id, "Config": map[string]any{"Labels": visualLabels(p, uuid.New())}, "State": map[string]any{"Running": running[id]}})
		case r.Method == http.MethodPost && (action == "stop" || action == "start"):
			calls = append(calls, action+" "+id)
			if action == "start" && id == refused && refuse {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"message":"the daemon did not answer"}`)
				return
			}
			running[id] = action == "start"
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"absent"}`)
		}
	})
	transport := scheduleTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Result(), nil
	})
	docker, err := client.New(client.WithHost("http://docker-fixture"), client.WithHTTPClient(&http.Client{Transport: transport}), client.WithAPIVersion("1.56"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { docker.Close() })
	e := &Engine{Journal: j, Docker: docker}
	policy := backup.Policy{ID: uuid.New(), Plan: p}
	s := scheduleState{Installation: backup.Installation{Policy: policy}, Runs: []backup.Run{}, Writers: []string{stopping, settled, stopped, refused}, Unsettled: []string{stopping, stopped, refused}}
	if err = j.saveSchedule(s); err != nil {
		t.Fatal(err)
	}
	if err = e.resumeBackupWriters(context.Background(), &s); err == nil {
		t.Fatal("a writer that could not start resumed")
	}
	want := []string{"stop stopping", "start stopping", "start stopped", "start refused"}
	if !slices.Equal(calls, want) {
		t.Fatalf("resuming called %v, not %v", calls, want)
	}
	saved, err := j.schedule(policy.ID)
	if err != nil || !slices.Equal(saved.Writers, s.Writers) || !slices.Equal(saved.Unsettled, []string{refused}) {
		t.Fatalf("resuming left %v recorded, %v unsettled (%v)", saved.Writers, saved.Unsettled, err)
	}
	calls, refuse = nil, false
	if err = e.resumeBackupWriters(context.Background(), &saved); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []string{"start refused"}) {
		t.Fatalf("resuming again called %v", calls)
	}
	if saved, err = j.schedule(policy.ID); err != nil || len(saved.Writers) != 0 || len(saved.Unsettled) != 0 {
		t.Fatalf("resuming again left %v recorded, %v unsettled (%v)", saved.Writers, saved.Unsettled, err)
	}
}
