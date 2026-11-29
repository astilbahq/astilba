package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys"
	"github.com/astilbahq/astilba/services/platform/internal/secretbroker"
	"github.com/google/uuid"
)

// holdRows holds the rows query selects FOR UPDATE until release, so that work that writes them,
// or a row that refers to them, waits for the hold.
func holdRows(t *testing.T, f *fixture, query string, args ...any) *jobHold {
	t.Helper()
	ctx := context.Background()
	tx, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback(ctx) })
	h := &jobHold{tx: tx}
	if err = tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&h.pid); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		t.Fatal(err)
	}
	held := 0
	for rows.Next() {
		held++
	}
	if rows.Close(); rows.Err() != nil || held == 0 {
		t.Fatalf("held %d rows: %v", held, rows.Err())
	}
	return h
}

// An account check the previous release queued, which may make more than one attempt, waits to
// retry. A check the owner asks for meanwhile runs now, rather than being taken for the one
// waiting.
func TestACheckAskedForWhileOneWaitsToRetryRunsNow(t *testing.T) {
	k := newKeysFixture(t)
	ctx := context.Background()
	account := k.base + "/backup-storage-accounts/" + k.account.Id.String()
	k.b.call("POST", account+"/check", nil, 204, nil)
	if got := storageAccount(t, k.b, k.base); len(got.FoundUsers) != 0 {
		t.Fatalf("the check found %+v", got.FoundUsers)
	}
	k.idle(t)
	waiting, err := k.f.st.Pool.Exec(ctx, `UPDATE river_job SET state='retryable',attempt=1,scheduled_at=now()+interval '1 hour',finalized_at=NULL
		WHERE id=(SELECT max(id) FROM river_job WHERE kind='platform_backup_account_check_v1')`)
	if err != nil || waiting.RowsAffected() != 1 {
		t.Fatalf("no check to wait out its retry: %v", err)
	}
	k.aws.CreateUser("astilba-"+uuid.NewString(), awskeys.Path(k.ws.String()), k.boundary, map[string]string{"astilba:installation": uuid.NewString()}, "")
	k.b.call("POST", account+"/check", nil, 204, nil)
	if got := storageAccount(t, k.b, k.base); len(got.FoundUsers) != 1 {
		t.Fatalf("the check found %+v", got.FoundUsers)
	}
}

// A workspace an older release creates as the key job ends, after its last look, gets its key as
// soon as a value is refused for it, rather than at the job's next turn ten minutes on.
func TestAKeyWantedAsTheKeyJobEndsIsMade(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	keysJobDone(t, f)
	refuse := func(ws uuid.UUID) {
		t.Helper()
		item := secretbroker.Item{Kind: secretbroker.BuildSecret, ID: uuid.New()}
		s, err := f.st.Broker.Begin(ctx, secretbroker.Request{Workspace: ws, Purpose: secretbroker.Seal, Principal: secretbroker.Account(f.owner), Items: []secretbroker.Item{item}})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close(ctx, secretbroker.Used)
		err = f.st.Transaction(ctx, func(q *db.Queries) error {
			_, err := s.Seal(ctx, q, item, []byte("v"))
			return err
		})
		if !errors.Is(err, secretbroker.ErrKeyPending) {
			t.Fatalf("seal before keys: %v", err)
		}
	}
	// The installation was upgraded, so the job records the stages its keys complete once they
	// all exist, after its last look. Holding the stage keeps it there while it runs.
	if _, err := f.st.Pool.Exec(ctx, `UPDATE custody_stage SET stage=1`); err != nil {
		t.Fatal(err)
	}
	stage := holdRows(t, f, `SELECT 1 FROM custody_stage FOR UPDATE`)
	refuse(insertWorkspace(t, f, "First made by an older release"))
	stage.waiting(t, f, 1, "the key job didn't record the stage")

	second := insertWorkspace(t, f, "Second made by an older release")
	refuse(second)
	waitFor(t, "the refused value didn't ask for the key job", 15*time.Second, func() bool {
		var asked bool
		if err := f.st.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM job_requests WHERE kind='platform_custody_keys_v1')`).Scan(&asked); err != nil {
			t.Fatal(err)
		}
		return asked
	})
	stage.release(t)
	waitFor(t, "the second workspace's key wasn't made", 15*time.Second, func() bool {
		has, err := f.st.Queries.WorkspaceHasKeys(ctx, second)
		if err != nil {
			t.Fatal(err)
		}
		return has
	})
}
