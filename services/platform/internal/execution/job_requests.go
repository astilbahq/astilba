package execution

import (
	"context"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
)

// Some jobs run as one at a time, and work asks for them to run now rather than at their next
// periodic pass: the key sweep, the account check, a destination's re-mint and the key job.
// River's uniqueness must count running jobs, so a job asked for while the same job runs is taken
// for that one. A request that commits after the running job's last read would then wait for the
// next pass, and the owner's action would seem to do nothing.
//
// So work records a request, in its own transaction, as well as inserting the job. A job takes the
// requests for it as it starts, since the work it then does answers them. It completes in a
// transaction that first marks it completed, then asks for itself again if a request has come in
// since. River inserts a job that is already there by locking that job's row, and holds the lock
// until the request's transaction ends, so marking the job completed waits for any request taken
// for it: once it can, that request has committed and the read after it sees it. A request that
// comes after the job is marked completed finds no unique job to be taken for and inserts its own.
//
// A job that snoozes or fails isn't asked for again here: it either runs again, which answers the
// requests taken for it, or, as a re-mint does, leaves them to the next claim.

// requestedStates are the states in which a requested job takes a new request for itself. A job
// waiting out a retry's backoff doesn't, so a request then runs a new job now, rather than at the
// end of a backoff that can last hours. When the waiting job's backoff ends, River discards it if
// the new job is still waiting or running, and otherwise runs it once more, which does no harm to
// a job that only does what is due when it runs. Each run that fails and waits to retry is one
// that later requests don't join, so a job asked for this way retries soon or not at all.
var requestedStates = []rivertype.JobState{rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateScheduled}

// requestedJob is a job that work asks for. requestSubject names what one job of its kind is for,
// so that requests for one destination's re-mint don't keep another's asked for, or is "" for a
// kind that runs as one.
type requestedJob interface {
	river.JobArgs
	requestSubject() string
}

// requestJob asks for args' job to run now, in tx, inserting it with opts.
func (s *Service) requestJob(ctx context.Context, tx pgx.Tx, args requestedJob, opts *river.InsertOpts) error {
	return s.requestJobs(ctx, tx, jobRequest{args, opts})
}

// requestJobAlone asks for args' job to run now, in a transaction of its own, for work that has
// no transaction to ask in.
func (s *Service) requestJobAlone(ctx context.Context, args requestedJob, opts *river.InsertOpts) error {
	if s.Queue == nil {
		return nil
	}
	return pgx.BeginFunc(ctx, s.Store.Pool, func(tx pgx.Tx) error { return s.requestJob(ctx, tx, args, opts) })
}

// jobRequest is a job that work asks for, with the options it is inserted with. A requestedJob
// is recorded as asked for too; any other unique job, such as a DNS job, which its own arguments
// tell apart from the one running, is only inserted.
type jobRequest struct {
	args river.JobArgs
	opts *river.InsertOpts
}

// requestJobs asks for jobs to run now, in tx. A transaction asks for every unique job it needs in
// one call, so that River inserts them in one batch, which uniqueOrder orders; a job that isn't
// unique takes no slot, and may be inserted on its own. A batch names each job once.
func (s *Service) requestJobs(ctx context.Context, tx pgx.Tx, jobs ...jobRequest) error {
	if s.Queue == nil || len(jobs) == 0 {
		return nil
	}
	q, batch := db.New(tx), make([]river.InsertManyParams, 0, len(jobs))
	for _, j := range jobs {
		if r, ok := j.args.(requestedJob); ok {
			if err := q.InsertJobRequest(ctx, db.InsertJobRequestParams{Kind: r.Kind(), Subject: r.requestSubject()}); err != nil {
				return err
			}
		}
		batch = append(batch, river.InsertManyParams{Args: j.args, InsertOpts: j.opts})
	}
	_, err := s.Queue.InsertManyTx(ctx, tx, batch)
	return err
}

// runRequested runs work as job, which was inserted with opts, and completes it, asking for it
// again if it was asked for while work ran.
func runRequested[T requestedJob](ctx context.Context, s *Service, job *river.Job[T], opts *river.InsertOpts, work func(context.Context) error) error {
	request := db.TakeJobRequestsParams{Kind: job.Args.Kind(), Subject: job.Args.requestSubject()}
	if err := s.Store.Queries.TakeJobRequests(ctx, request); err != nil {
		return err
	}
	if err := work(ctx); err != nil {
		return err
	}
	// The work is done, so its outcome is kept even once the job's time is up, until its hard
	// deadline (see jobDeadline).
	done, finished := detached(ctx)
	defer finished()
	tx, err := s.Store.Pool.BeginTx(done, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback(done)
	// Marking the job completed comes first: it waits for any request taken for the job, and
	// each statement after it reads what has committed by then.
	if _, err = river.JobCompleteTx[*riverpgxv5.Driver](done, tx, job); err != nil {
		return err
	}
	asked, err := db.New(tx).JobRequested(done, db.JobRequestedParams(request))
	if err != nil {
		return err
	}
	if asked {
		if _, err = s.Queue.InsertTx(done, tx, job.Args, opts); err != nil {
			return err
		}
	}
	return tx.Commit(done)
}
