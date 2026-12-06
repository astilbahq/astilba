package execution

import (
	"cmp"
	"context"
	"testing"
	"time"

	"github.com/riverqueue/river/rivertype"
)

// River rescues a job left running after rescueStuckJobs, a few minutes, or its kind's Timeout if
// that is longer, rather than after its default hour.
func TestRiverRescuesJobsAfterAFewMinutes(t *testing.T) {
	config := riverConfig(registerWorkers(&Service{}))
	if config.RescueStuckJobsAfter != rescueStuckJobs || config.JobTimeout != jobTimeout {
		t.Fatalf("River rescues jobs after %s and stops them at %s", config.RescueStuckJobsAfter, config.JobTimeout)
	}
	if rescueStuckJobs > 5*time.Minute {
		t.Fatalf("a killed job holds its slot for %s", rescueStuckJobs)
	}
}

// Every kind ends before River may rescue it: one whose Timeout is short has jobFinishing after
// it to finish detached work before its hard deadline, and one that needs longer than that says
// so with a budget, which its hard deadline gives it. Each long kind's Timeout is a few minutes
// past what it needs, so a killed one's slot is freed within minutes too.
func TestEveryKindEndsBeforeRiverMayRescueIt(t *testing.T) {
	long := map[string]longJob{accountCheckArgs{}.Kind(): &accountCheckWorker{}, remintArgs{}.Kind(): &remintWorker{}}
	_, timeouts := registerWorkers(&Service{})
	if len(timeouts) < 20 {
		t.Fatalf("only %d kinds recorded their Timeout", len(timeouts))
	}
	m := &jobDeadline{timeouts: timeouts}
	began := time.Now()
	for kind, timeout := range timeouts {
		timeout = cmp.Or(timeout, jobTimeout)
		end, ok := m.deadline(&rivertype.JobRow{Kind: kind, AttemptedAt: &began})
		if !ok || timeout <= 0 {
			t.Errorf("%s has no hard deadline (Timeout %s), so River would never free its slot", kind, timeout)
			continue
		}
		if rescued := began.Add(max(rescueStuckJobs, timeout)); rescued.Sub(end) != rescueMargin {
			t.Errorf("%s ends %s before River may rescue it", kind, rescued.Sub(end))
		}
		if w, ok := long[kind]; ok {
			if timeout != rescuedAfter(w.budget()) || end.Sub(began) != w.budget() || timeout > 15*time.Minute {
				t.Errorf("%s has %s of its %s budget, and River rescues it after %s", kind, end.Sub(began), w.budget(), timeout)
			}
		} else if timeout+jobFinishing > end.Sub(began) {
			t.Errorf("%s may run for %s, leaving %s before its hard deadline; give it a budget (longJob)", kind, timeout, end.Sub(began)-timeout)
		}
	}
	for kind := range long {
		if _, ok := timeouts[kind]; !ok {
			t.Errorf("%s isn't registered", kind)
		}
	}
}

// A job's own context, and a context detached from it, end at its hard deadline, counted from
// when River fetched it as River's rescuer counts; a shorter limit still holds. Outside a job a
// detached context ends only at its own limit.
func TestDetachedWorkEndsAtTheJobsHardDeadline(t *testing.T) {
	m := &jobDeadline{timeouts: map[string]time.Duration{"short": 0, "long": rescuedAfter(9 * time.Minute), "forever": -1}}
	began := time.Now().Add(-30 * time.Second)
	for kind, want := range map[string]time.Duration{"short": rescueStuckJobs - rescueMargin, "long": 9 * time.Minute} {
		var own, work, record, brief time.Time
		err := m.Work(context.Background(), &rivertype.JobRow{Kind: kind, AttemptedAt: &began}, func(ctx context.Context) error {
			own, _ = ctx.Deadline()
			w, cancel := detached(ctx)
			defer cancel()
			work, _ = w.Deadline()
			r, cancel := detachedFor(w, time.Hour)
			defer cancel()
			record, _ = r.Deadline()
			b, cancel := detachedUntil(ctx, time.Now().Add(time.Second))
			defer cancel()
			brief, _ = b.Deadline()
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		end := began.Add(want)
		if !own.Equal(end) || !work.Equal(end) || !record.Equal(end) || !brief.Before(end) {
			t.Errorf("%s: the job ends at %s, work detached from it at %s, %s and %s, not by %s", kind, own, work, record, brief, end)
		}
	}
	err := m.Work(context.Background(), &rivertype.JobRow{Kind: "forever", AttemptedAt: &began}, func(ctx context.Context) error {
		if _, ok := ctx.Deadline(); ok {
			t.Error("a kind River never rescues has a hard deadline")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	w, cancel := detached(context.Background())
	defer cancel()
	if _, ok := w.Deadline(); ok {
		t.Error("work detached outside a job has a deadline")
	}
	short, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	r, cancel := detachedFor(short, time.Hour)
	defer cancel()
	if end, _ := r.Deadline(); time.Until(end) < 50*time.Minute {
		t.Errorf("work detached outside a job ends at its caller's deadline, %s", end)
	}
}
