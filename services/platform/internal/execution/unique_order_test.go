package execution

import (
	"context"
	"slices"
	"testing"

	"github.com/riverqueue/river/rivertype"
)

// A batch reaches River's insert in unique key order, jobs without a key first, and its results
// come back in the order the caller gave.
func TestUniqueOrderInsertsInKeyOrder(t *testing.T) {
	second := &rivertype.JobInsertParams{Kind: "second", UniqueKey: []byte{2}}
	none := &rivertype.JobInsertParams{Kind: "none"}
	first := &rivertype.JobInsertParams{Kind: "first", UniqueKey: []byte{1}}
	batch := []*rivertype.JobInsertParams{second, none, first}
	var seen []string
	results, err := (&uniqueOrder{}).InsertMany(context.Background(), batch, func(context.Context) ([]*rivertype.JobInsertResult, error) {
		out := []*rivertype.JobInsertResult{}
		for _, p := range batch {
			seen = append(seen, p.Kind)
			out = append(out, &rivertype.JobInsertResult{Job: &rivertype.JobRow{Kind: p.Kind}})
		}
		return out, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(seen, []string{"none", "first", "second"}) {
		t.Fatalf("River inserted %v", seen)
	}
	got := []string{}
	for _, r := range results {
		got = append(got, r.Job.Kind)
	}
	if !slices.Equal(got, []string{"second", "none", "first"}) {
		t.Fatalf("the results came back as %v", got)
	}
	if !slices.Equal(batch, []*rivertype.JobInsertParams{second, none, first}) {
		t.Fatal("the caller's batch was left reordered")
	}
}

// A claim lapses only once its check can no longer be running, so a slow check's result isn't
// taken for a dead one's. A pass ends at its hard deadline, its budget after it began (see
// jobDeadline), before any claim it made lapses.
func TestAnAccountCheckEndsWithinItsLease(t *testing.T) {
	if budget := (&accountCheckWorker{}).budget(); budget >= accountCheckLease {
		t.Fatalf("a check may run %s, longer than its %s lease", budget, accountCheckLease)
	}
}
