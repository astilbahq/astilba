package integration

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys"
	"github.com/google/uuid"
)

// keyUserID is the IAM user ID a key's row records for its user, or "".
func (k *keysFixture) keyUserID(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var user *string
	if err := k.f.st.Pool.QueryRow(context.Background(), `SELECT iam_user_id FROM backup_storage_keys WHERE id=$1`, id).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if user == nil {
		return ""
	}
	return *user
}

// check asks for an account check and returns the account once it has reported.
func (k *keysFixture) check(t *testing.T) api.BackupStorageAccount {
	t.Helper()
	k.b.call("POST", k.base+"/backup-storage-accounts/"+k.account.Id.String()+"/check", nil, 204, nil)
	k.idle(t)
	return storageAccount(t, k.b, k.base)
}

// checkHeld asks for an account check and returns the account once it has reported, without
// waiting for the key sweep, which holdRevocations may be holding.
func (k *keysFixture) checkHeld(t *testing.T) api.BackupStorageAccount {
	t.Helper()
	k.b.call("POST", k.base+"/backup-storage-accounts/"+k.account.Id.String()+"/check", nil, 204, nil)
	return storageAccount(t, k.b, k.base)
}

// holdRevocations holds every revocation at its first call to AWS, which a check never makes,
// until the returned function is called, or the test ends, so a test can read what a check
// reported before the revocation it started changes it.
func (k *keysFixture) holdRevocations(t *testing.T) func() {
	t.Helper()
	release := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(release) }) }
	k.aws.Before(func(action string) {
		if action == "PutUserPolicy" {
			select {
			case <-release:
			case <-time.After(30 * time.Second):
			}
		}
	})
	t.Cleanup(func() {
		open()
		k.aws.Before(nil)
	})
	return open
}

// foundUser is the found user of that name the account shows, if any.
func foundUser(account api.BackupStorageAccount, name string) (api.BackupStorageFoundUser, bool) {
	i := slices.IndexFunc(account.FoundUsers, func(u api.BackupStorageFoundUser) bool { return u.UserName == name })
	if i < 0 {
		return api.BackupStorageFoundUser{}, false
	}
	return account.FoundUsers[i], true
}

// A mint records the IAM user ID of the user it made. Someone holding the admin key who makes a
// user again under the name of one management revoked, with a key of their own, is reported by
// the next check, which raises the alert and revokes it at once, rather than an hour after the
// revocation and silently. The key its revocation deletes is reported once a check confirms it
// gone.
func TestAUserMadeAgainUnderARevokedNameIsReported(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.idle(t)
	user, id := d.Keys[0].UserName, d.Keys[0].Id
	if got := k.keyUserID(t, id); got == "" || got != k.aws.UserID(user) {
		t.Fatalf("the key records IAM user ID %q, AWS has %q", got, k.aws.UserID(user))
	}
	k.b.call("POST", k.base+"/backup-destinations/"+d.Id.String()+"/keys/"+id.String()+"/revoke", nil, 204, nil)
	k.revoked(t, id)
	k.check(t)

	// The new user carries the old one's tags, which can't excuse it.
	made := k.aws.CreateUser(user, awskeys.Path(k.ws.String()), k.boundary, map[string]string{"astilba:installation": k.account.InstallationId.String(), "astilba:server": k.first.server.String()}, "")
	release := k.holdRevocations(t)
	got := k.checkHeld(t)
	found, ok := foundUser(got, user)
	if !ok || !found.Recreated || !found.Revoking || found.UserId != k.aws.UserID(user) || !slices.Equal(found.AccessKeyIds, []string{made.AccessKeyID}) {
		t.Fatalf("a user made again under a revoked name shows %+v (found %v) in %+v", found, ok, got)
	}
	alertSweep(t, k.f, k.ws)
	if !accountAlerting(t, k.b, k.base, k.account.Id) {
		t.Fatal("a user made again under a revoked name raised no alert")
	}
	if state, _ := k.keyState(t, id); state != "revoking" {
		t.Fatalf("the key of a user made again is %s, not being revoked again", state)
	}

	// Its revocation deletes the user and its key, which the next check reports once.
	release()
	k.revoked(t, id)
	if users := k.aws.Users(awskeys.Path(k.ws.String())); slices.Contains(users, user) {
		t.Fatal("the user made again is still at AWS")
	}
	// The revocation asked for the check that reports the key it deleted.
	k.idle(t)
	got = storageAccount(t, k.b, k.base)
	if _, ok := foundUser(got, user); ok || got.ExtraKeysDeleted != 1 || got.ExtraKeysPending != 0 {
		t.Fatalf("after its revocation the account shows %+v", got)
	}
	if got = k.check(t); got.ExtraKeysDeleted != 0 || got.ExtraKeysPending != 0 || len(got.FoundUsers) != 0 {
		t.Fatalf("the check after shows %+v", got)
	}
}

// A user that replaced an active key's user, deleted and made again under its name, is reported
// as made again, and the key, which no longer works, is latched user_replaced, as any latched key
// is replaced, and revoked, which deletes the user made again.
func TestAUserMadeAgainUnderAnActiveKeysNameIsReported(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.idle(t)
	user, id := d.Keys[0].UserName, d.Keys[0].Id
	k.aws.DeleteUser(user)
	k.aws.CreateUser(user, awskeys.Path(k.ws.String()), k.boundary, nil, "")
	release := k.holdRevocations(t)
	got := k.checkHeld(t)
	// Why the key was latched isn't shown as a failed attempt to revoke the user.
	if found, ok := foundUser(got, user); !ok || !found.Recreated || !found.Revoking || found.LastError != nil {
		t.Fatalf("a user made again under an active key's name shows %+v in %+v", found, got)
	}
	if state, last := k.keyState(t, id); state == "active" || last != "user_replaced" {
		t.Fatalf("the key whose user was made again is %s (%s)", state, last)
	}
	release()
	k.revoked(t, id)
	if users := k.aws.Users(awskeys.Path(k.ws.String())); slices.Contains(users, user) {
		t.Fatal("the user made again under an active key's name is still at AWS")
	}
}

// Without the IAM user ID, as for a key an older release revoked, a user IAM still lists an hour
// after its revocation is reported as made again. One whose ID management recorded, still listed
// as that same user, is revoked again without an alert, as a user moved off the path and back.
// An active key without one learns it from the check that finds the key on its user.
func TestARevokedUserStillListedIsComparedByItsID(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.idle(t)
	user, id := d.Keys[0].UserName, d.Keys[0].Id

	k.exec(t, `UPDATE backup_storage_keys SET iam_user_id=NULL WHERE id=$1`, id)
	k.check(t)
	if got := k.keyUserID(t, id); got != k.aws.UserID(user) {
		t.Fatalf("the check recorded IAM user ID %q for the key, AWS has %q", got, k.aws.UserID(user))
	}

	// Recorded revoked without the ID, though IAM still has the same user, which can't be told
	// from one made again once its own key is gone, which would prove it management's. The
	// revocations the checks start are held, so the user stays.
	userID := k.aws.UserID(user)
	for _, own := range k.aws.Keys(user) {
		k.aws.DeleteKey(own)
	}
	k.exec(t, `UPDATE backup_storage_keys SET state='revoked',revoked_at=now(),iam_user_id=NULL WHERE id=$1`, id)
	if got := k.check(t); len(got.FoundUsers) != 0 {
		t.Fatalf("a user still listed within the hour of its revocation is reported: %+v", got)
	}
	k.holdRevocations(t)
	k.exec(t, `UPDATE backup_storage_keys SET revoked_at=now()-interval '2 hours' WHERE id=$1`, id)
	got := k.checkHeld(t)
	if found, ok := foundUser(got, user); !ok || !found.Recreated {
		t.Fatalf("a user without a recorded ID still listed an hour after its revocation shows %+v", got)
	}

	// With the ID, the same user is revoked again without being reported.
	k.exec(t, `UPDATE backup_storage_keys SET state='revoked',revoked_at=now()-interval '2 hours',iam_user_id=$2 WHERE id=$1`, id, userID)
	got = k.checkHeld(t)
	if _, ok := foundUser(got, user); ok || len(got.FoundUsers) != 0 {
		t.Fatalf("the same user still listed is reported: %+v", got)
	}
	if state, _ := k.keyState(t, id); state != "revoking" {
		t.Fatalf("the same user still listed an hour after its revocation is %s", state)
	}
}

// An extra access key on a user whose key management is revoking, as one whose revocation is
// stuck, is reported and deleted by the next check, as on an active key's user.
func TestAnExtraKeyOnARevokingKeysUserIsDeleted(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.idle(t)
	user, id := d.Keys[0].UserName, d.Keys[0].Id
	// A revocation that keeps failing, and isn't due again for a while.
	k.exec(t, `UPDATE backup_storage_keys SET state='revoking',last_error='moved_off_path',next_attempt_at=now()+interval '1 day' WHERE id=$1`, id)
	own := k.aws.Keys(user)
	extra := k.aws.IssueKey(user)
	got := k.check(t)
	if got.CheckError != nil || got.ExtraKeysDeleted != 1 || got.ExtraKeysPending != 0 || !slices.Equal(k.aws.Keys(user), own) {
		t.Fatalf("an extra key %s on a revoking key's user shows %+v, the user has %v", extra.AccessKeyID, got, k.aws.Keys(user))
	}
}

// A revocation counts every key on its user other than management's before deleting them, so a
// key no check ever saw is shown being deleted, then reported deleted once a check confirms it
// gone, once.
func TestARevocationReportsTheKeysItDeletes(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.idle(t)
	user, id := d.Keys[0].UserName, d.Keys[0].Id
	extra := k.aws.IssueKey(user)
	key := user + "/" + extra.AccessKeyID
	var mu sync.Mutex
	counted := map[string]bool{}
	k.aws.Before(func(action string) {
		if action != "DeleteAccessKey" {
			return
		}
		var keys []string
		if err := k.f.st.Pool.QueryRow(context.Background(), `SELECT deleting_keys FROM backup_storage_accounts WHERE id=$1`, k.account.Id).Scan(&keys); err != nil {
			t.Error(err)
		}
		mu.Lock()
		defer mu.Unlock()
		counted[action] = counted[action] || slices.Contains(keys, key)
	})
	k.b.call("POST", k.base+"/backup-destinations/"+d.Id.String()+"/keys/"+id.String()+"/revoke", nil, 204, nil)
	k.revoked(t, id)
	k.aws.Before(nil)
	mu.Lock()
	if !counted["DeleteAccessKey"] {
		t.Error("the revocation deleted the extra key before counting it")
	}
	mu.Unlock()
	// The revocation asked for the check that reports it.
	k.idle(t)
	got := storageAccount(t, k.b, k.base)
	if got.CheckError != nil || got.ExtraKeysDeleted != 1 || got.ExtraKeysPending != 0 {
		t.Fatalf("a key the revocation deleted shows %+v", got)
	}
	if got = k.check(t); got.ExtraKeysDeleted != 0 || got.ExtraKeysPending != 0 {
		t.Fatalf("the check after shows %+v", got)
	}
}

// AWS answers a check's deletion of an extra key with AccessDenied once the key's user is gone,
// as when a revocation deletes it meanwhile. That isn't a refusal: the key stays shown being
// deleted, the check doesn't fail for it, and once the revocation is recorded the check it asks
// for, its account having keys being deleted, reports it deleted, once.
func TestAKeyWhoseUserGoesWhileACheckDeletesItIsReported(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.idle(t)
	user, id := d.Keys[0].UserName, d.Keys[0].Id
	k.aws.IssueKey(user)
	var once sync.Once
	k.aws.Before(func(action string) {
		if action == "DeleteAccessKey" {
			once.Do(func() { k.aws.DeleteUser(user) })
		}
	})
	got := k.check(t)
	k.aws.Before(nil)
	if got.CheckError != nil || got.ExtraKeysDeleted != 0 || got.ExtraKeysPending != 1 {
		t.Fatalf("a key whose user went while the check deleted it shows %+v", got)
	}
	k.b.call("POST", k.base+"/backup-destinations/"+d.Id.String()+"/keys/"+id.String()+"/revoke", nil, 204, nil)
	k.revoked(t, id)
	k.idle(t)
	if got = storageAccount(t, k.b, k.base); got.CheckError != nil || got.ExtraKeysDeleted != 1 || got.ExtraKeysPending != 0 {
		t.Fatalf("once its user's revocation is recorded the account shows %+v", got)
	}
	if got = k.check(t); got.ExtraKeysDeleted != 0 || got.ExtraKeysPending != 0 {
		t.Fatalf("the check after shows %+v", got)
	}
}

// A key without a recorded IAM user ID learns it only from a listing of the user's keys made after
// the user listing: a user deleted and made again under the name since an earlier listing of its
// keys, as the check makes of a user with keys being deleted, isn't taken for management's.
func TestAUserMadeAgainSinceItsKeysWereListedIsNotTakenForManagements(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.idle(t)
	user, id := d.Keys[0].UserName, d.Keys[0].Id
	k.exec(t, `UPDATE backup_storage_keys SET iam_user_id=NULL WHERE id=$1`, id)
	extra := k.aws.IssueKey(user)
	k.exec(t, `UPDATE backup_storage_accounts SET deleting_keys=ARRAY[$2] WHERE id=$1`, k.account.Id, user+"/"+extra.AccessKeyID)
	var once sync.Once
	k.aws.Before(func(action string) {
		if action == "ListUsers" {
			once.Do(func() {
				k.aws.DeleteUser(user)
				k.aws.CreateUser(user, awskeys.Path(k.ws.String()), k.boundary, nil, "")
			})
		}
	})
	t.Cleanup(func() { k.aws.Before(nil) })
	if got := k.check(t); got.CheckError != nil {
		t.Fatalf("the check failed: %+v", got)
	}
	if got := k.keyUserID(t, id); got != "" {
		t.Fatalf("the key took IAM user ID %q of a user made again since its keys were listed", got)
	}
}

// A key a check reported deleted isn't counted again, as by a revocation that listed it before the
// check deleted it, or by a listing IAM hasn't caught up with, so it is reported once.
func TestAKeyReportedDeletedIsNotCountedAgain(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.idle(t)
	user := d.Keys[0].UserName
	extra := k.aws.IssueKey(user)
	if got := k.check(t); got.ExtraKeysDeleted != 1 || got.ExtraKeysPending != 0 {
		t.Fatalf("an extra key shows %+v", got)
	}
	if err := db.New(k.f.st.Pool).CountBackupStorageAccountDeletedKeys(context.Background(), db.CountBackupStorageAccountDeletedKeysParams{WorkspaceID: k.ws, ID: k.account.Id, Keys: []string{user + "/" + extra.AccessKeyID}}); err != nil {
		t.Fatal(err)
	}
	if got := storageAccount(t, k.b, k.base); got.ExtraKeysPending != 0 {
		t.Fatalf("a key reported deleted was counted again: %+v", got)
	}
	if got := k.check(t); got.ExtraKeysDeleted != 0 || got.ExtraKeysPending != 0 {
		t.Fatalf("the check after shows %+v", got)
	}
}

// A user made again under one of management's names is never a peer's, whatever its tags say: it
// raises backup_account rather than backup_peer_user, and can't be acknowledged.
func TestAUserMadeAgainWithAPeersTagIsNotThePeers(t *testing.T) {
	p := newPeerUsers(t)
	var d api.BackupDestination
	p.b.call("POST", p.base+"/backup-destinations", p.managed("Managed", p.first.server), 201, &d)
	p.idle(t)
	user := d.Keys[0].UserName
	p.aws.DeleteUser(user)
	p.aws.CreateUser(user, p.path, p.boundary, map[string]string{"astilba:installation": p.peer.String(), "astilba:server": uuid.NewString()}, "")
	p.holdRevocations(t)
	got := found(t, p.check(t), user)
	if !got.Recreated || got.Peer || !got.Revoking {
		t.Fatalf("a user made again with a peer's tag shows %+v", got)
	}
	if p.firing(t, got.Id) {
		t.Fatal("a user made again with a peer's tag raised backup_peer_user")
	}
	if len(p.alerts(t, api.BackupAccount)) == 0 {
		t.Fatal("a user made again with a peer's tag raised no backup_account")
	}
	p.acknowledge(t, got, 409)
}

// A user made again without the boundary can't be revoked with the admin key: its entry shows why
// the revocation of the key whose name it took keeps failing.
func TestAUserMadeAgainWithoutTheBoundaryShowsWhyItsRevocationFails(t *testing.T) {
	k := newKeysFixture(t)
	var d api.BackupDestination
	k.b.call("POST", k.base+"/backup-destinations", k.managed("Managed", k.first.server), 201, &d)
	k.idle(t)
	user, id := d.Keys[0].UserName, d.Keys[0].Id
	k.aws.DeleteUser(user)
	k.aws.CreateUser(user, awskeys.Path(k.ws.String()), "", nil, "")
	k.check(t)
	if state, last := k.keyState(t, id); state != "revoking" || last == "" || last == "user_replaced" {
		t.Fatalf("the key whose name an unbounded user took is %s (%s)", state, last)
	}
	got, ok := foundUser(storageAccount(t, k.b, k.base), user)
	if !ok || !got.Recreated || got.Bounded || !got.Revoking || got.LastError == nil {
		t.Fatalf("a user made again without the boundary shows %+v", got)
	}
}
