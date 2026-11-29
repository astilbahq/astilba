package execution

import (
	"context"
	"log/slog"
	"time"

	"github.com/riverqueue/river"
)

// custodyKeysArgs makes the keys that workspaces and the installation do not have yet: those of
// workspaces created before keys existed, or by an older release after a rollback. It runs at
// start and then periodically on every instance; instances running it at once each skip what
// another is making.
type custodyKeysArgs struct{}

func (custodyKeysArgs) Kind() string { return "platform_custody_keys_v1" }

func (custodyKeysArgs) requestSubject() string { return "" }

type custodyKeysWorker struct {
	river.WorkerDefaults[custodyKeysArgs]
	service *Service
}

// custodyKeysTime leaves a run room within the 10-second job timeout to finish the key it is
// making.
const custodyKeysTime = 6 * time.Second

// Work takes the requests for the job as it starts, so a workspace that wanted a key after the job
// last looked has the job run again, whether its request came while the job ran or after (see
// runRequested). A run that snoozes looks again when it wakes.
func (w *custodyKeysWorker) Work(ctx context.Context, job *river.Job[custodyKeysArgs]) error {
	return runRequested(ctx, w.service, job, &custodyKeysNow, func(ctx context.Context) error {
		deadline := time.Now().Add(custodyKeysTime)
		more, err := w.service.Store.Broker.InitKeys(ctx, func() bool { return time.Now().Before(deadline) })
		if err != nil {
			return err
		}
		if !more {
			return nil
		}
		if progress, err := w.service.Store.Queries.KeyProgress(ctx); err == nil {
			slog.Info("creating keys", "workspacesWithKeys", progress.WithKeys, "workspaces", progress.Workspaces, "installationKey", progress.Installation, "tokenKey", progress.Token)
		}
		return river.JobSnooze(time.Second)
	})
}

// NextRetry has a run that failed tried again within a minute, so a key a workspace asked for
// isn't left for the job's next turn by a passing failure.
func (w *custodyKeysWorker) NextRetry(job *river.Job[custodyKeysArgs]) time.Time {
	return time.Now().Add(min(time.Duration(1)<<min(job.Attempt, 6)*time.Second, time.Minute))
}

// custodyKeysNow runs the key job once more unless a run is already waiting or under way. A run it
// starts that keeps failing gives up after ten tries, about five minutes of waiting between them,
// rather than River's twenty-five: while it waits to retry, a later wake runs a job of its own
// (see requestedStates), so more tries would only add runs.
var custodyKeysNow = river.InsertOpts{MaxAttempts: 10, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: requestedStates}}

// wakeCustodyKeys runs the key job as soon as wanted says a value was refused for want of its key,
// rather than at the job's next turn, until ctx ends.
func (s *Service) wakeCustodyKeys(ctx context.Context, wanted <-chan struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-wanted:
		}
		if err := s.requestJobAlone(ctx, custodyKeysArgs{}, &custodyKeysNow); err != nil && ctx.Err() == nil {
			slog.Warn("key job not woken", "error", err.Error())
		}
	}
}
