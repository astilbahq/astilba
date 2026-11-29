package execution

import (
	"bytes"
	"context"
	"slices"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// River inserts a unique job that is already there by locking that job's row, and a new one by
// taking its unique index entry, and holds either until the inserting transaction ends. A
// transaction that asks for two unique jobs, such as the key sweep and the account check, holds
// both, so two transactions that took them in opposite orders deadlock. River's periodic
// enqueuer inserts the jobs due in a tick in one batch, in no fixed order, so call sites agreeing
// on an order isn't enough.
//
// uniqueOrder has every batch inserted in its jobs' unique key order, so each transaction takes
// the slots it needs in the same order. A transaction asks for all the unique jobs it needs in
// one batch (see requestJobs): two inserts in a row are two batches, each ordered only within
// itself.
//
// River also locks several jobs in one statement in its own order in two places: its completer,
// updating a batch of finished jobs, and its scheduler, making due retryable and scheduled jobs
// available. So two unique jobs that fail in the same flush, or come due for a retry in the same
// tick, can still deadlock with a transaction asking for both. PostgreSQL ends one side: River
// retries its own, and the owner's action fails and can be made again.
type uniqueOrder struct {
	river.JobInsertMiddlewareDefaults
}

func (*uniqueOrder) InsertMany(ctx context.Context, batch []*rivertype.JobInsertParams, insert func(context.Context) ([]*rivertype.JobInsertResult, error)) ([]*rivertype.JobInsertResult, error) {
	// River's insert reads batch itself, so it is ordered in place and put back afterwards for
	// the caller, whose results follow its own order.
	given := slices.Clone(batch)
	slices.SortStableFunc(batch, func(a, b *rivertype.JobInsertParams) int { return bytes.Compare(a.UniqueKey, b.UniqueKey) })
	results, err := insert(ctx)
	sorted := slices.Clone(batch)
	copy(batch, given)
	if err != nil || len(results) != len(sorted) {
		return results, err
	}
	at := make(map[*rivertype.JobInsertParams]int, len(sorted))
	for i, p := range sorted {
		at[p] = i
	}
	ordered := make([]*rivertype.JobInsertResult, len(given))
	for i, p := range given {
		ordered[i] = results[at[p]]
	}
	return ordered, nil
}
