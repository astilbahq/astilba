package agent

import (
	"context"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/deployment"
	"github.com/moby/moby/client"
)

// abandonedStop is the journey whose prepare is cancelled once Docker has its stop of a writer,
// which Docker carries on with.
const abandonedStop = "abandoned-stop"

// abandonedWriterStop is a prepare's stop of one of the source's writers, which the prepare stops
// waiting for once Docker has it. Docker carries on with it, and takes its whole timeout: as process
// 1 the writer's httpd doesn't act on the stop signal.
type abandonedWriterStop struct {
	e      *Engine
	direct *client.Client
	// sendCtx is the context commands are sent with, which was send before the prepare.
	sendCtx *context.Context
	send    context.Context
	// web is the writers' application.
	web    string
	writer *atomic.Pointer[string]
	sent   *atomic.Pointer[time.Time]
}

// abandonedStopTimeout is how long Docker takes over the abandoned stop: long enough that the
// return the test sends next starts the writer before it would end.
const abandonedStopTimeout = 30 * time.Second

// abandonWriterStop has e's prepare of p's upgrade, sent with *sendCtx, cancelled once Docker has
// its stop of one of p's web writers.
func abandonWriterStop(t *testing.T, e *Engine, p deployment.Plan, sendCtx *context.Context) abandonedWriterStop {
	t.Helper()
	web := p.Specification.Applications[0].ID.String()
	list, err := e.Docker.ContainerList(context.Background(), client.ContainerListOptions{Filters: make(client.Filters).Add("label", labelResource+"="+web)})
	if err != nil || len(list.Items) == 0 {
		t.Fatal("the source has no web writer", err)
	}
	writers := []string{}
	for _, c := range list.Items {
		writers = append(writers, c.ID)
	}
	a := abandonedWriterStop{e: e, direct: e.Docker, sendCtx: sendCtx, send: *sendCtx, web: web, writer: new(atomic.Pointer[string]), sent: new(atomic.Pointer[time.Time])}
	prepare, cancel := context.WithCancel(*sendCtx)
	t.Cleanup(cancel)
	*sendCtx = prepare
	t.Cleanup(func() { e.Docker, *sendCtx = a.direct, a.send })
	e.Docker = proxiedDockerSocket(t, func(daemon http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			_, rest, _ := strings.Cut(r.URL.Path, "/containers/")
			id, stop := strings.CutSuffix(rest, "/stop")
			if r.Method != http.MethodPost || !stop || !slices.Contains(writers, id) || a.sent.Load() != nil {
				daemon.ServeHTTP(rw, r)
				return
			}
			now := time.Now()
			a.writer.Store(&id)
			a.sent.Store(&now)
			query := r.URL.Query()
			query.Set("t", strconv.Itoa(int(abandonedStopTimeout.Seconds())))
			r.URL.RawQuery = query.Encode()
			trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { cancel() }}
			daemon.ServeHTTP(rw, r.WithContext(httptrace.WithClientTrace(context.WithoutCancel(r.Context()), trace)))
		})
	})
	return a
}

// inFlight checks the prepare stopped waiting for its stop of the writer while Docker was still
// stopping it, and recorded it, and puts back the agent's Docker and the context commands are
// sent with.
func (a abandonedWriterStop) inFlight(t *testing.T, s upgradeState) {
	t.Helper()
	a.e.Docker, *a.sendCtx = a.direct, a.send
	if a.sent.Load() == nil {
		t.Fatalf("the prepare never stopped a web writer: %+v", s.Status)
	}
	writer := *a.writer.Load()
	if !slices.Equal(s.Unsettled, []string{writer}) {
		t.Fatalf("the writer whose stop was under way was recorded as %v unsettled", s.Unsettled)
	}
	if v, err := a.e.Docker.ContainerInspect(context.Background(), writer, client.ContainerInspectOptions{}); err != nil || !v.Container.State.Running {
		t.Fatal("Docker had finished the abandoned stop before the prepare returned", err)
	}
}

// running checks the web writers run once the abandoned stop would have ended, though the return
// that started them found them running before.
func (a abandonedWriterStop) running(t *testing.T, s upgradeState) {
	t.Helper()
	time.Sleep(time.Until(a.sent.Load().Add(abandonedStopTimeout + 5*time.Second)))
	list, err := a.e.Docker.ContainerList(context.Background(), client.ContainerListOptions{All: true, Filters: make(client.Filters).Add("label", labelResource+"="+a.web)})
	if err != nil || len(list.Items) == 0 {
		t.Fatal("the source has no web writer after its return", err)
	}
	for _, c := range list.Items {
		if c.State != "running" {
			t.Fatalf("after the abandoned stop, the web writer %s the return started is %s", containerName(c), c.State)
		}
	}
	if len(s.Unsettled) != 0 {
		t.Fatalf("the return left %v unsettled", s.Unsettled)
	}
}
