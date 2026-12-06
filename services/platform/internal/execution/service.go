package execution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/applicationdns"
	"github.com/astilbahq/astilba/services/platform/internal/awskeys"
	"github.com/astilbahq/astilba/services/platform/internal/stablejson"

	db "github.com/astilbahq/astilba/services/platform/db/generated"
	"github.com/astilbahq/astilba/services/platform/internal/agentidentity"
	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/auth"
	"github.com/astilbahq/astilba/services/platform/internal/domain"
	"github.com/astilbahq/astilba/services/platform/internal/githubapp"
	"github.com/astilbahq/astilba/services/platform/internal/pipeline"
	"github.com/astilbahq/astilba/services/platform/internal/randtoken"
	"github.com/astilbahq/astilba/services/platform/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
)

const TestImage = "busybox:1.38.0@sha256:a46257e06c82ad85242d0d38077d0a52d9896389ca60a1a59d3463db586e5fa4"
const PollDuration = 25 * time.Second
const OfflineAfter = 45 * time.Second
const RotationOverlap = 2 * time.Minute

type Service struct {
	DNS         *applicationdns.Cloudflare
	DNSResolver *net.Resolver
	GitHub      *githubapp.Client
	Policy      pipeline.Policy
	Store       *store.Store
	Queue       *river.Client[pgx.Tx]
	Releases    []api.AgentRelease
	// Troubleshooting declares that one instance serves this installation, which
	// terminal sessions require until a multi-instance relay exists.
	Troubleshooting bool
	// ResetMail shares this River client, since each client must know every job kind it may rescue.
	ResetMail *auth.ResetMailWorker
	// SecurityNotice emails account holders about changes to how their account signs in.
	SecurityNotice *auth.SecurityNoticeWorker
	// ForkFencing clears a server's credential when management sees proof that a second holder has
	// its key. Off, the proof only raises the owner's alert.
	ForkFencing bool
	// AWS mints and revokes managed backup storage keys. Tests point it at a fake.
	AWS   *awskeys.Client
	nonce nonceSecret
	// checkCooldown is how often one storage account may be checked (accountCheckCooldown).
	checkCooldown atomic.Int64
	// checkClaimsLapsed is whether the account check has given, since Start, the previous release's
	// claims their lease (LapseUnmarkedBackupStorageAccountClaims).
	checkClaimsLapsed atomic.Bool
}

// River stops a job at 10 seconds. A pass ends itself first so that running out of time
// is not a job failure, and no one item can take more than a share of it. Items keep
// their turn order, so the next pass carries on where this one stopped.
const (
	sweepPassBudget = 8 * time.Second
	sweepItemLimit  = 3 * time.Second
)

// sweepFailure drops the outcomes a workspace already shows its owner, leaving only
// failures of the sweep's own work.
func sweepFailure(err error) error {
	var problem *domain.Error
	if errors.As(err, &problem) || errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

func New(st *store.Store) (*Service, error) {
	s := &Service{Store: st, AWS: awskeys.New(), Policy: pipeline.Policy{Origins: strings.FieldsFunc(os.Getenv("ASTILBA_INTEGRATION_ORIGINS"), func(r rune) bool { return r == ',' })}}
	s.checkCooldown.Store(int64(accountCheckCooldown))
	q, err := river.NewClient(riverpgxv5.New(st.Pool), riverConfig(registerWorkers(s)))
	s.Queue = q
	return s, err
}

// registerWorkers registers every job's worker, recording each kind's Timeout (see jobDeadline).
func registerWorkers(s *Service) (*river.Workers, map[string]time.Duration) {
	workers, timeouts := river.NewWorkers(), map[string]time.Duration{}
	addWorker(workers, timeouts, &domainWorker{service: s})
	addWorker(workers, timeouts, &networkSweepWorker{service: s})
	addWorker(workers, timeouts, &coordinatedScheduleWorker{service: s})
	addWorker(workers, timeouts, &keySweepWorker{service: s})
	addWorker(workers, timeouts, &remintWorker{service: s})
	addWorker(workers, timeouts, &accountCheckWorker{service: s})
	addWorker(workers, timeouts, &previewWorker{service: s})
	addWorker(workers, timeouts, &previewSweepWorker{service: s})
	addWorker(workers, timeouts, &troubleshootingSweepWorker{service: s})
	addWorker(workers, timeouts, &secretAccessSweepWorker{service: s})
	addWorker(workers, timeouts, &secretAccessExpiryWorker{service: s})
	addWorker(workers, timeouts, &secretLengthsWorker{service: s})
	addWorker(workers, timeouts, &custodyKeysWorker{service: s})
	addWorker(workers, timeouts, &worker{service: s})
	addWorker(workers, timeouts, &refreshWorker{service: s})
	addWorker(workers, timeouts, &submissionWorker{service: s})
	addWorker(workers, timeouts, &automaticWorker{service: s})
	addWorker(workers, timeouts, &githubFanoutWorker{service: s})
	addWorker(workers, timeouts, &githubReconcileWorker{service: s})
	s.ResetMail = &auth.ResetMailWorker{}
	addWorker(workers, timeouts, s.ResetMail)
	s.SecurityNotice = &auth.SecurityNoticeWorker{}
	addWorker(workers, timeouts, s.SecurityNotice)
	return workers, timeouts
}

// riverConfig is the job client's configuration: its periodic jobs, its workers, and how long a
// job may run before it is stopped (JobTimeout) or taken from a process that died (see jobDeadline).
func riverConfig(workers *river.Workers, timeouts map[string]time.Duration) *river.Config {
	return &river.Config{PeriodicJobs: []*river.PeriodicJob{river.NewPeriodicJob(river.PeriodicInterval(5*time.Second), func() (river.JobArgs, *river.InsertOpts) { return networkSweepArgs{}, nil }, &river.PeriodicJobOpts{RunOnStart: true}), river.NewPeriodicJob(river.PeriodicInterval(30*time.Second), func() (river.JobArgs, *river.InsertOpts) { return coordinatedScheduleArgs{}, nil }, &river.PeriodicJobOpts{RunOnStart: true}), river.NewPeriodicJob(river.PeriodicInterval(time.Minute), func() (river.JobArgs, *river.InsertOpts) { return keySweepArgs{}, &keySweepNow }, &river.PeriodicJobOpts{RunOnStart: true}), river.NewPeriodicJob(river.PeriodicInterval(time.Minute), func() (river.JobArgs, *river.InsertOpts) { return accountCheckArgs{}, &accountCheckNow }, &river.PeriodicJobOpts{RunOnStart: true}), river.NewPeriodicJob(river.PeriodicInterval(30*time.Second), func() (river.JobArgs, *river.InsertOpts) { return previewSweepArgs{}, nil }, &river.PeriodicJobOpts{RunOnStart: true}), river.NewPeriodicJob(river.PeriodicInterval(30*time.Second), func() (river.JobArgs, *river.InsertOpts) { return troubleshootingSweepArgs{}, nil }, &river.PeriodicJobOpts{RunOnStart: true}), river.NewPeriodicJob(river.PeriodicInterval(time.Minute), func() (river.JobArgs, *river.InsertOpts) { return secretAccessSweepArgs{}, nil }, &river.PeriodicJobOpts{RunOnStart: true}), river.NewPeriodicJob(river.PeriodicInterval(time.Hour), func() (river.JobArgs, *river.InsertOpts) { return secretAccessExpiryArgs{}, nil }, &river.PeriodicJobOpts{RunOnStart: true}), river.NewPeriodicJob(river.PeriodicInterval(6*time.Hour), func() (river.JobArgs, *river.InsertOpts) { return secretLengthsArgs{}, nil }, &river.PeriodicJobOpts{RunOnStart: true}), river.NewPeriodicJob(river.PeriodicInterval(10*time.Minute), func() (river.JobArgs, *river.InsertOpts) { return custodyKeysArgs{}, nil }, &river.PeriodicJobOpts{RunOnStart: true})}, Workers: workers, Middleware: []rivertype.Middleware{&uniqueOrder{}, &jobDeadline{timeouts: timeouts}}, Queues: map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: 4}, gitQueue: {MaxWorkers: gitQueueWorkers}, auth.ResetMailQueue: {MaxWorkers: 4}, auth.SecurityMailQueue: {MaxWorkers: 2}}, JobTimeout: jobTimeout, RescueStuckJobsAfter: rescueStuckJobs}
}

func (s *Service) Start(ctx context.Context) error {
	// Only one process runs, so a claim it finds unmarked is one whose check died with the last.
	s.checkClaimsLapsed.Store(false)
	if err := s.Queue.Start(ctx); err != nil {
		return err
	}
	go s.wakeCustodyKeys(ctx, s.Store.Broker.KeysWanted())
	return nil
}
func (s *Service) Stop(ctx context.Context) error { return s.Queue.Stop(ctx) }
func hash(s string) []byte                        { h := sha256.Sum256([]byte(s)); return h[:] }
func Hash(v any) string                           { return stablejson.Hash(v) }
func Terminal(s api.ExecutionState) bool {
	return s == "succeeded" || s == "failed" || s == "cancelled"
}

type workspaceAccess struct {
	Write, Owner, Recent, Credential, Recovery bool
	// Revocation admits an action that only takes access away in any entitlement state; see
	// store.InWorkspaceRevocation.
	Revocation bool
}

// ownerSettings is the access an owner's change to the workspace's integrations needs.
var ownerSettings = workspaceAccess{Write: true, Owner: true, Recent: true}

func (a workspaceAccess) admission() store.WorkspaceAccess {
	return store.WorkspaceAccess{Write: a.Write, Owner: a.Owner, Recent: a.Recent, Credential: a.Credential}
}

func (s *Service) scope(ctx context.Context, p store.Principal, ws uuid.UUID, access workspaceAccess, action string, id uuid.UUID, fn func(pgx.Tx) error) error {
	return s.scopeIn(ctx, p, ws, access, action, id, func(tx pgx.Tx, _ store.Workspace) error { return fn(tx) })
}

// scopeIn is scope for work that needs the admitted workspace, such as the caller's role in it.
func (s *Service) scopeIn(ctx context.Context, p store.Principal, ws uuid.UUID, access workspaceAccess, action string, id uuid.UUID, fn func(pgx.Tx, store.Workspace) error) error {
	fnScope := func(tx pgx.Tx, q *db.Queries, w store.Workspace) error {
		if err := fn(tx, w); err != nil {
			return err
		}
		if action != "" {
			return store.Audit(ctx, q, p, ws, action, id)
		}
		return nil
	}
	admission := access.admission()
	switch {
	case access.Recovery:
		return s.Store.InWorkspaceRecovery(ctx, p, ws, admission, fnScope)
	case access.Revocation:
		return s.Store.InWorkspaceRevocation(ctx, p, ws, admission, fnScope)
	}
	return s.Store.InWorkspaceTx(ctx, p, ws, admission, fnScope)
}

// serverView maps the server columns shared by ListServers, InsertServer and
// RenewServerEnrollment; their generated row types convert to ListServersRow.
func (s *Service) serverView(row db.ListServersRow) (api.Server, error) {
	v := api.Server{Id: row.ID, Name: row.Name, Role: api.ServerRole(row.Role), LastSeen: row.LastSeen, RotationRequested: row.RotationRequested, TransferRequired: &row.AwaitingTransfer, PreviewOnly: &row.PreviewOnly}
	if len(row.Capabilities) > 0 {
		if err := json.Unmarshal(row.Capabilities, &v.Capabilities); err != nil {
			return v, err
		}
	}
	// RequestUpdate takes an update only for a server it can reach with a protocol 1 agent, so
	// the view offers none to any other, such as one revoked or awaiting a transfer.
	if v.Capabilities != nil && row.Updatable && v.Capabilities.Protocol == 1 {
		updates := agentUpdates(s.Releases, *v.Capabilities)
		v.AgentUpdates = &updates
	}
	if len(row.Preflight) > 0 {
		if err := json.Unmarshal(row.Preflight, &v.Preflight); err != nil {
			return v, err
		}
	}
	switch {
	case row.Revoked:
		v.Status = "revoked"
		// A release without the column can leave a time behind on a server it renews.
		if row.RevokedAt != nil {
			at := row.RevokedAt.UTC()
			v.RevokedAt = &at
		}
	case v.LastSeen == nil:
		v.Status = "pending"
	case time.Since(*v.LastSeen) > OfflineAfter:
		v.Status = "offline"
	default:
		v.Status = "online"
	}
	return v, nil
}

func (s *Service) Servers(ctx context.Context, p store.Principal, ws uuid.UUID) ([]api.Server, error) {
	out := []api.Server{}
	err := s.scope(ctx, p, ws, workspaceAccess{}, "", uuid.Nil, func(tx pgx.Tx) error {
		q := db.New(tx)
		rows, err := q.ListServers(ctx, db.ListServersParams{WorkspaceID: ws, MaxServers: domain.MaxServers})
		if err != nil {
			return err
		}
		identities, err := identityViews(ctx, q, ws)
		if err != nil {
			return err
		}
		for _, row := range rows {
			v, e := s.serverView(row)
			if e != nil {
				return e
			}
			v.Identity = identities[row.ID]
			out = append(out, v)
		}
		return nil
	})
	return out, err
}
func (s *Service) CreateServer(ctx context.Context, p store.Principal, ws uuid.UUID, in api.CreateServer) (api.Enrollment, error) {
	out := api.Enrollment{ExpiresAt: time.Now().Add(10 * time.Minute)}
	name, err := domain.Name(in.Name)
	if err != nil {
		return out, err
	}
	if in.PreviewOnly != nil && *in.PreviewOnly && in.Role != "combined" {
		return out, domain.Invalid("preview.serverRole")
	}
	if in.Role != "deployment" && in.Role != "build" && in.Role != "combined" {
		return out, domain.Invalid("role")
	}
	out.Token, err = randtoken.New()
	if err != nil {
		return out, err
	}
	id := uuid.New()
	err = s.scope(ctx, p, ws, workspaceAccess{Write: true, Owner: true, Credential: true}, "server.create", id, func(tx pgx.Tx) error {
		q := db.New(tx)
		count, e := q.CountServers(ctx, ws)
		if e != nil {
			return e
		}
		if e := s.Store.ManagedServerAdmission(ctx, tx, ws, uuid.Nil); e != nil {
			return e
		}
		if count >= domain.MaxServers {
			return domain.ServerLimitReached
		}
		row, e := q.InsertServer(ctx, db.InsertServerParams{ID: id, WorkspaceID: ws, Name: name, Role: string(in.Role), EnrollmentHash: hash(out.Token), EnrollmentExpires: &out.ExpiresAt, EnrollmentIssuerID: p.Account.ID, EnrollmentIssuerAuthVersion: p.Account.AuthVersion, PreviewOnly: in.PreviewOnly != nil && *in.PreviewOnly})
		if e != nil {
			return e
		}
		out.Server, e = s.serverView(db.ListServersRow(row))
		return e
	})
	return out, err
}
func (s *Service) RenewEnrollment(ctx context.Context, p store.Principal, ws, id uuid.UUID) (api.Enrollment, error) {
	out := api.Enrollment{ExpiresAt: time.Now().Add(10 * time.Minute)}
	var err error
	out.Token, err = randtoken.New()
	if err != nil {
		return out, err
	}
	err = s.scope(ctx, p, ws, workspaceAccess{Write: true, Owner: true, Credential: true}, "server.enrollment", id, func(tx pgx.Tx) error {
		if e := s.Store.ManagedServerAdmission(ctx, tx, ws, id); e != nil {
			return e
		}
		if held, e := db.New(tx).RevokedServerInActiveRoot(ctx, db.RevokedServerInActiveRootParams{WorkspaceID: ws, ServerID: id}); e != nil {
			return e
		} else if held {
			return domain.Conflict
		}
		if e := invalidateNetworkMember(ctx, tx, ws, id, memberRenewedNote); e != nil {
			return e
		}
		row, e := db.New(tx).RenewServerEnrollment(ctx, db.RenewServerEnrollmentParams{WorkspaceID: ws, ID: id, EnrollmentHash: hash(out.Token), EnrollmentExpires: &out.ExpiresAt, EnrollmentIssuerID: p.Account.ID, EnrollmentIssuerAuthVersion: p.Account.AuthVersion})
		if e != nil {
			return e
		}
		out.Server, e = s.serverView(db.ListServersRow(row))
		return e
	})
	return out, err
}
func (s *Service) Control(ctx context.Context, p store.Principal, ws, id uuid.UUID, revoke bool) error {
	return s.control(ctx, p, ws, id, revoke, false)
}

// RevokeServer revokes server id. With handOver, its managed backup destinations' keys are bound
// to this revocation rather than revoked, for a workspace transfer whose new installation keeps
// using them; a later renewal and revocation revokes them. See docs/hosting.md.
func (s *Service) RevokeServer(ctx context.Context, p store.Principal, ws, id uuid.UUID, handOver bool) error {
	return s.control(ctx, p, ws, id, true, handOver)
}

func (s *Service) control(ctx context.Context, p store.Principal, ws, id uuid.UUID, revoke, handOver bool) error {
	action := "server.rotate"
	if revoke {
		action = "server.revoke"
	}
	// Both only take authority away from the server, so a lapsed workspace can still use them.
	return s.scope(ctx, p, ws, workspaceAccess{Write: true, Owner: true, Recent: true, Revocation: true}, action, id, func(tx pgx.Tx) error {
		if revoke {
			if e := invalidateNetworkMember(ctx, tx, ws, id, memberRevokedNote); e != nil {
				return e
			}
			if e := store.LockServerDNS(ctx, tx, id); e != nil {
				return e
			}
		}
		q := db.New(tx)
		if !revoke {
			// An owner's rotation replaces the agent's key. A server still on a bearer can't rotate it
			// safely, so it is told to update its agent, which then registers a key.
			bound, err := q.RequestKeyRotation(ctx, db.RequestKeyRotationParams{WorkspaceID: ws, ID: id})
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NotFound
			} else if err != nil {
				return err
			} else if !bound {
				return keyRotationNeedsUpdate
			}
			return nil
		}
		n, e := q.RevokeServer(ctx, db.RevokeServerParams{WorkspaceID: ws, ID: id})
		if e != nil {
			return e
		}
		if n != 1 {
			return domain.NotFound
		}
		if handOver {
			// Recorded before the revocation's work settles, which revokes every key not handed over.
			if _, e = q.HandOverServerBackupStorageKeys(ctx, db.HandOverServerBackupStorageKeysParams{WorkspaceID: ws, ServerID: &id}); e != nil {
				return e
			}
			if e = store.Audit(ctx, q, p, ws, "backup.key.handover", id); e != nil {
				return e
			}
		}
		var jobs revokedJobs
		if e = s.settleRevokedWork(ctx, tx, ws, id, &jobs); e != nil {
			return e
		}
		return s.requestJobs(ctx, tx, jobs.requests()...)
	})
}

// lockAgentCredential locks the agent's server row and reports whether its
// credential is still valid and the server is not awaiting controller transfer.
func lockAgentCredential(ctx context.Context, tx pgx.Tx, a Identity) (bool, error) {
	return db.New(tx).LockAgentCredential(ctx, db.LockAgentCredentialParams{WorkspaceID: a.Workspace, ServerID: a.ID, CredentialHash: a.Credential, Lineage: a.lineage()})
}

const (
	identityBearer = "bearer"
	identityToken  = "token"
)

// Agent identity is bound by a server ID plus a credential, never a tenant selector: a legacy
// 256-bit bearer, or an access token issued to a session of the server's key.
type Identity struct {
	ID, Workspace uuid.UUID
	Role          api.ServerRole
	Previous      bool
	// Token is what the agent presented, so a long request can check it again.
	Token string
	Kind  string
	// Credential is the server's identity this request authenticated as: the bearer's hash, or the
	// hash of the key the token was issued for.
	Credential []byte
	Lineage    uuid.UUID
	// AcknowledgesReleases is an agent that acknowledges the secret releases it holds, and so may
	// receive them.
	AcknowledgesReleases bool
	// ReadsExpiry is an agent that reads a command's expired mark: management's verdict that its
	// deadline has passed, which the agent applies whatever its own clock says.
	ReadsExpiry bool
}

// instance names what holds a release: the agent's key, whose journal outlives its token
// sessions, or its bearer credential.
func (a Identity) instance() string {
	if a.Kind == identityToken {
		return "key:" + hex.EncodeToString(a.Credential)
	}
	return "credential:" + hex.EncodeToString(a.Credential)
}

// lineage scopes credential checks to a token's session; a bearer has none.
func (a Identity) lineage() *uuid.UUID {
	if a.Kind != identityToken {
		return nil
	}
	return &a.Lineage
}

func (s *Service) Authenticate(ctx context.Context, id uuid.UUID, token string) (Identity, error) {
	var v Identity
	v.ID = id
	v.Token = token
	if strings.HasPrefix(token, agentidentity.TokenPrefix) {
		if len(token) != len(agentidentity.TokenPrefix)+43 {
			return v, domain.Unauthenticated
		}
		row, err := s.Store.Queries.AuthenticateAgentToken(ctx, db.AuthenticateAgentTokenParams{ServerID: id, TokenHash: hash(token)})
		if errors.Is(err, pgx.ErrNoRows) {
			return v, keyNotCurrent
		}
		v.Kind, v.Workspace, v.Role, v.Credential, v.Lineage, v.AcknowledgesReleases, v.ReadsExpiry = identityToken, row.WorkspaceID, api.ServerRole(row.Role), row.KeyHash, row.Lineage, row.AcknowledgesReleases, row.ReadsExpiry
		return v, err
	}
	if len(token) != 43 {
		return v, domain.Unauthenticated
	}
	row, err := s.Store.Queries.AuthenticateAgent(ctx, db.AuthenticateAgentParams{ServerID: id, CredentialHash: hash(token)})
	v.Kind, v.Credential = identityBearer, hash(token)
	v.Workspace, v.Role, v.Previous, v.AcknowledgesReleases, v.ReadsExpiry = row.WorkspaceID, api.ServerRole(row.Role), row.Previous, row.AcknowledgesReleases, row.ReadsExpiry
	if errors.Is(err, pgx.ErrNoRows) {
		err = domain.Unauthenticated
	}
	return v, err
}
func (s *Service) Enroll(ctx context.Context, in api.AgentEnrollment, source string) (api.AgentStatus, error) {
	var out api.AgentStatus
	keyed := in.PublicKey != nil || in.Proof != nil
	legacy := in.Credential != nil
	if in.MachineId == uuid.Nil || keyed == legacy || (legacy && len(*in.Credential) != 43) || (keyed && (in.PublicKey == nil || in.Proof == nil)) {
		return out, domain.Invalid("credential")
	}
	return s.enroll(ctx, in, source)
}

func (s *Service) Heartbeat(ctx context.Context, a Identity, in api.AgentHeartbeat) (api.AgentStatus, error) {
	var out api.AgentStatus
	caps, _ := stablejson.Marshal(in.Capabilities)
	pre, _ := stablejson.Marshal(in.Preflight)
	row, err := s.Store.Queries.RecordAgentHeartbeat(ctx, db.RecordAgentHeartbeatParams{WorkspaceID: a.Workspace, ServerID: a.ID, CredentialHash: a.Credential, Capabilities: caps, Preflight: pre, Lineage: a.lineage()})
	out.Role, out.RotationRequested = api.ServerRole(row.Role), row.RotationRequested
	if row.PreviewOnly {
		out.PreviewOnly = &row.PreviewOnly
	}
	if errors.Is(err, pgx.ErrNoRows) {
		err = domain.Unauthenticated
	}
	return out, err
}

// Rotate exchanges the agent's credential for a candidate it chose. The caller must also name the
// machine that enrolled. That stops someone holding only a leaked credential, but the machine ID
// isn't secret, so this is routine upkeep: after a suspected leak an owner revokes the server and
// enrolls a new one.
func (s *Service) Rotate(ctx context.Context, a Identity, in api.AgentRotation) error {
	// A key-bound server rotates only through RotateKey, which needs both keys.
	if a.Kind != identityBearer {
		return domain.Forbidden
	}
	if len(in.Credential) != 43 {
		return domain.Invalid("credential")
	}
	n, err := s.Store.Queries.RotateAgentCredential(ctx, db.RotateAgentCredentialParams{WorkspaceID: a.Workspace, ServerID: a.ID, CredentialHash: a.Credential, CandidateHash: hash(in.Credential), MachineID: &in.MachineId})
	if err == nil && n != 1 {
		return domain.Unauthenticated
	}
	return err
}
