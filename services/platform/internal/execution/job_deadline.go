package execution

import (
	"cmp"
	"context"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// A job left running by a process that was killed holds its row, and a unique job's slot, until
// River's rescuer frees it. River v0.50 rescues a running job once it has run for the client's
// RescueStuckJobsAfter and for its kind's Timeout, whichever is longer, and has no per-kind
// setting other than that Timeout. So the client rescues after rescueStuckJobs, a few minutes, and
// a kind that runs longer says so in its Timeout.
//
// A job still running when River rescues it would run beside the job that takes its place, so
// every job ends rescueMargin before River may rescue it: jobDeadline gives each job that hard
// deadline, and detached bounds by it the work that a job finishes after its own context has
// ended, such as recording what a provider did. Nothing in this package detaches a context
// otherwise (the jobdetach analyzer).
const (
	// rescueStuckJobs is how long a job may run before River's rescuer takes it, unless its kind's
	// Timeout is longer.
	rescueStuckJobs = 3 * time.Minute
	// rescueMargin is how long before River may rescue a job it is made to end: time for River to
	// record how it ended, and for the clocks of the process running it and of the one rescuing it
	// to differ. Both count from the job's attempted_at, which the database's clock sets, so a
	// database clock behind theirs takes the difference from every job's time rather than from
	// this margin (docs/hosting.md#operational-bounds-and-retention).
	rescueMargin = time.Minute
	// jobFinishing is what a kind whose Timeout is shorter than rescueStuckJobs has, after its
	// Timeout, to finish detached work.
	jobFinishing = time.Minute
	// jobTimeout is the Timeout of a kind that doesn't set its own.
	jobTimeout = 10 * time.Second
)

// longJob is a kind whose run needs longer than rescueStuckJobs leaves it. Its Timeout is its
// budget plus rescueMargin, so River rescues it only after the hard deadline that ends it.
type longJob interface {
	budget() time.Duration
}

// rescuedAfter is the Timeout of a kind that implements longJob.
func rescuedAfter(budget time.Duration) time.Duration { return budget + rescueMargin }

// jobDeadline is worker middleware that ends each job rescueMargin before River may rescue it,
// counting, as River's rescuer does, from when the job was fetched, and records that deadline for
// detached. A kind with no Timeout, which River never rescues, has none.
type jobDeadline struct {
	river.MiddlewareDefaults
	// timeouts are each kind's Timeout (see addWorker).
	timeouts map[string]time.Duration
}

type hardDeadline struct{}

func (m *jobDeadline) Work(ctx context.Context, job *rivertype.JobRow, doInner func(context.Context) error) error {
	end, ok := m.deadline(job)
	if !ok {
		return doInner(ctx)
	}
	ctx, cancel := context.WithDeadline(context.WithValue(ctx, hardDeadline{}, end), end)
	defer cancel()
	return doInner(ctx)
}

// deadline is when job must have ended, as River's rescuer may take it rescueMargin later.
func (m *jobDeadline) deadline(job *rivertype.JobRow) (time.Time, bool) {
	timeout := cmp.Or(m.timeouts[job.Kind], jobTimeout)
	if timeout < 0 || job.AttemptedAt == nil {
		return time.Time{}, false
	}
	return job.AttemptedAt.Add(max(rescueStuckJobs, timeout) - rescueMargin), true
}

// addWorker registers w and records its kind's Timeout for jobDeadline. A kind's Timeout doesn't
// depend on the job.
func addWorker[T river.JobArgs](workers *river.Workers, timeouts map[string]time.Duration, w river.Worker[T]) {
	river.AddWorker(workers, w)
	var args T
	timeouts[args.Kind()] = w.Timeout(&river.Job[T]{JobRow: &rivertype.JobRow{Kind: args.Kind()}, Args: args})
}

// detached is a context for work that must finish however ctx ends: neither ctx's cancellation
// nor its deadline ends it. In a job it still ends at the job's hard deadline (jobDeadline), as a
// process killed then would have left it, so the job can't still be running once River may rescue
// it. Elsewhere it ends only when cancelled.
func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	work := context.WithoutCancel(ctx)
	if end, ok := ctx.Value(hardDeadline{}).(time.Time); ok {
		return context.WithDeadline(work, end)
	}
	return context.WithCancel(work)
}

// detachedFor is detached ending after d at most.
func detachedFor(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return detachedUntil(ctx, time.Now().Add(d))
}

// detachedUntil is detached ending at end at the latest.
func detachedUntil(ctx context.Context, end time.Time) (context.Context, context.CancelFunc) {
	work, cancelWork := detached(ctx)
	bounded, cancel := context.WithDeadline(work, end)
	return bounded, func() { cancel(); cancelWork() }
}
