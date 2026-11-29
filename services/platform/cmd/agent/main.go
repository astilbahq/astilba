package main

import (
	"context"
	"crypto/ed25519"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/mail"
	"net/netip"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/astilbahq/astilba/services/platform/internal/agent"
	"github.com/astilbahq/astilba/services/platform/internal/agentrelease"
	"github.com/astilbahq/astilba/services/platform/internal/api"
	"github.com/astilbahq/astilba/services/platform/internal/deployment"
	"github.com/astilbahq/astilba/services/platform/internal/hostnetwork"
	"github.com/astilbahq/astilba/services/platform/internal/stablejson"
	"github.com/google/uuid"
	"github.com/moby/moby/client"
)

// A release build sets the version and commit; see the release procedure in docs/agent.md.
var (
	version = "development"
	commit  = ""
)

// The minimum version bounds which releases this agent may update to. A build takes it from the
// reviewed file beside this one, so it is part of the source commit. Only test fixtures and the
// local development stack (scripts/platform-dev-agent.mjs) set minimumVersion instead, and
// release-sign refuses a release built that way.
var (
	//go:embed minimum-version
	sourceMinimumVersion string
	minimumVersion       string
)

func releaseMinimumVersion() string {
	if minimumVersion != "" {
		return minimumVersion
	}
	return strings.TrimSpace(sourceMinimumVersion)
}

func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
func run() error {
	// What the standard library logs, such as net/http's notes on a peer's connection, goes
	// through the agent's log without what the peer sent.
	agent.SetLogger(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if len(os.Args) < 2 {
		return errors.New("usage: astilba-agent describe|network-support|network-restore|preflight|enroll|transfer|troubleshooting-enable|troubleshooting-disable|run|retry|resolve-run|reject-cross-host-effect|accept-unready-writers|inspect-upgrades|inspect-cross-host|inspect-controller|export-recovery|update-local|release-keygen|release-manifest|release-sign")
	}
	command := os.Args[1]
	if command == "describe" {
		return stablejson.Encode(os.Stdout, agentrelease.Identity{Version: version, MinimumVersion: releaseMinimumVersion(), Commit: commit, Protocol: 1, Arch: runtime.GOARCH, KeyAuth: 1, StateVersion: agent.StateVersion})
	}
	if command == "release-keygen" || command == "release-manifest" || command == "release-sign" {
		return releaseCommand(command, os.Args[2:])
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	dir := flags.String("state", "/var/lib/astilba-agent", "protected state directory")
	origin := flags.String("management", "", "exact HTTPS management origin")
	transferGeneration := flags.Int64("transfer-generation", 0, "confirmed target controller generation")
	recoveryFile := flags.String("recovery-handover", "", "private exact-root handover produced by offline management recovery")
	exportDirectory := flags.String("recovery-export", "", "new private directory for host recovery evidence")
	server := flags.String("server", "", "server UUID from the dashboard")
	tokenFile := flags.String("token-file", "-", "private enrollment token file or stdin")
	publicFile := flags.String("release-key", "", "trusted Ed25519 public key PEM")
	host := flags.String("docker", "unix:///var/run/docker.sock", "local Docker Unix socket")
	dockerCLI := flags.String("docker-cli", "docker", "Docker CLI with the supported Compose plugin")
	acmeEmail := flags.String("acme-email", "", "certificate contact email, applied only by owner-reviewed host changes")
	networkPool := flags.String("network-pool", "", "private IPv4 range for the networks the agent creates, instead of "+agent.DefaultNetworkPool.String())
	imageLoadGiB := flags.Int64("image-load-gib", agent.DefaultImageLoadBytes>>30, "most GiB loading a local build's image, or pulling a deployment's, may write to Docker's storage")
	imageReserveGiB := flags.Int64("image-load-reserve-gib", agent.DefaultImageLoadReserveBytes>>30, "GiB of Docker's storage that loading a local build's image, or pulling a deployment's, must leave free")
	resticCLI := flags.String("restic-cli", "restic", "pinned restic executable")
	backupRoots := flags.String("backup-roots", "", "comma-separated operator-approved filesystem roots")
	policyID := flags.String("policy", "", "backup policy UUID for local reconciliation")
	runID := flags.String("run", "", "scheduled run UUID after local inspection")
	operation := flags.String("operation", "", "operation UUID to resume after local inspection")
	manifest := flags.String("manifest", "", "signed release manifest")
	artifact := flags.String("artifact", "", "local agent artifact")
	executable := flags.String("executable", "/usr/local/bin/astilba-agent", "installed executable")
	if e := flags.Parse(os.Args[2:]); e != nil {
		return e
	}
	if *imageLoadGiB < 1 || *imageLoadGiB > 1024 || *imageReserveGiB < 1 || *imageReserveGiB > 1024 {
		return errors.New("--image-load-gib and --image-load-reserve-gib must be whole GiB from 1 to 1024")
	}
	if !strings.HasPrefix(*host, "unix:///") {
		return errors.New("Docker must be an explicitly selected local Unix socket")
	}
	if *acmeEmail != "" {
		addr, err := mail.ParseAddress(*acmeEmail)
		if err != nil || addr.Address != *acmeEmail {
			return errors.New("invalid certificate contact email")
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if command == "network-support" {
		return stablejson.Encode(os.Stdout, map[string]bool{"supported": (hostnetwork.Host{Dir: *dir}).Supported(ctx)})
	}
	if command == "network-restore" {
		// Restore opens the sealed keys it finds and never seals one: the agent service decides
		// when the state directory's format changes.
		return (hostnetwork.Host{Dir: *dir, Keys: agent.OnDemandKeyStore(agent.SystemKeyStore)}).Restore(ctx)
	}
	docker, e := client.New(client.WithHost(*host))
	if e != nil {
		return e
	}
	defer docker.Close()
	var j *agent.Journal
	preflight := func(ctx context.Context) api.AgentHeartbeat {
		var h api.AgentHeartbeat
		if j == nil {
			h = agent.Preflight(ctx, docker, version, *dir, *dockerCLI, *resticCLI)
			if note := agent.SealedJournalNote(ctx, *dir, agent.SystemKeyStore); note != "" {
				h.Preflight.Notes = append(h.Preflight.Notes, note)
			}
		} else {
			h = j.Preflight(ctx, docker, version, *dir, *dockerCLI, *resticCLI)
		}
		configured := *acmeEmail != ""
		h.Preflight.CertificateContactConfigured = &configured
		return h
	}
	if command == "preflight" {
		return stablejson.Encode(os.Stdout, preflight(ctx))
	}
	if command == "enroll" || command == "transfer" {
		// The service's sandbox can't create systemd's host key, so enrollment does, outside it,
		// before the journal opens, so that a new journal's keyring is sealed from the start.
		if err := agent.SetupSystemKeyStore(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "Could not set up systemd credentials, so the agent can't seal a key here:", err)
		}
	}
	// A journal sealed to this machine opens only once its key store does, which can take a while
	// early in boot. The service waits for it rather than failing; a command run by hand reports why.
	for {
		j, e = agent.OpenSealed(ctx, *dir, agent.SystemKeyStore)
		if command != "run" || !errors.Is(e, agent.ErrSealedJournal) {
			break
		}
		slog.Warn("the agent is waiting for its key store to open its journal", "error", e)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Minute):
		}
	}
	if e != nil {
		return e
	}
	defer j.Close()
	if command == "export-recovery" {
		if *exportDirectory == "" {
			return errors.New("a new --recovery-export directory is required")
		}
		return j.ExportRecovery(*exportDirectory)
	}
	if command == "inspect-cross-host" {
		view, err := j.CrossHostView()
		if err != nil {
			return err
		}
		return stablejson.Encode(os.Stdout, view)
	}
	if command == "inspect-controller" {
		cfg, err := j.Config()
		if err != nil {
			return err
		}
		inventory, err := j.Inventory()
		if err != nil {
			return err
		}
		return stablejson.Encode(os.Stdout, struct {
			Origin     string                  `json:"origin"`
			ServerID   uuid.UUID               `json:"serverId"`
			Generation int64                   `json:"controllerGeneration"`
			Enrolled   bool                    `json:"enrolled"`
			Inventory  api.ControllerInventory `json:"inventory"`
		}{cfg.Origin, cfg.ServerID, cfg.ControllerGeneration, cfg.Enrolled, inventory})
	}
	if command == "inspect-upgrades" {
		views, err := j.UpgradeViews()
		if err != nil {
			return err
		}
		return stablejson.EncodeIndent(os.Stdout, views, "", "  ")
	}
	if command == "enroll" || command == "transfer" {
		if e = agent.ValidateOrigin(*origin); e != nil {
			return e
		}
		id, e := uuid.Parse(*server)
		if e != nil {
			return errors.New("server UUID required")
		}
		cfg, e := j.Config()
		if errors.Is(e, os.ErrNotExist) {
			cfg = agent.Config{Origin: *origin, ServerID: id, MachineID: uuid.New()}
		} else if e != nil {
			return e
		}
		var in io.Reader = os.Stdin
		if *tokenFile != "-" {
			f, e := privateFile(*tokenFile)
			if e != nil {
				return e
			}
			defer f.Close()
			in = f
		}
		token, e := io.ReadAll(io.LimitReader(in, 128))
		if e != nil {
			return e
		}
		if command == "transfer" {
			if cfg.ServerID != id || *publicFile == "" {
				return errors.New("transfer preserves server identity and requires the target release key")
			}
			raw, e := os.ReadFile(*publicFile)
			if e != nil {
				return e
			}
			key, e := agentrelease.PublicKey(raw)
			if e != nil {
				return e
			}
			if *recoveryFile != "" {
				file, err := privateFile(*recoveryFile)
				if err != nil {
					return err
				}
				defer file.Close()
				var handover deployment.RecoveryHandover
				if json.UnmarshalRead(io.LimitReader(file, 524289), &handover, json.RejectUnknownMembers(true)) != nil || handover.Authority.Controller != *transferGeneration {
					return errors.New("invalid recovery handover")
				}
				e = j.TransferRecovery(*origin, key, string(token), handover)
			} else {
				e = j.Transfer(*origin, key, *transferGeneration, string(token))
			}
			if e != nil {
				return e
			}
			cfg, e = j.Config()
			if e != nil {
				return e
			}
		}
		if cfg.ServerID != id || cfg.Origin != *origin {
			return errors.New("state belongs to another management origin or server")
		}
		if *publicFile != "" {
			b, e := os.ReadFile(*publicFile)
			if e != nil {
				return e
			}
			key, e := agentrelease.PublicKey(b)
			if e != nil {
				return e
			}
			cfg.PublicKey = key
		}
		if len(cfg.PublicKey) != ed25519.PublicKeySize {
			return errors.New("a pinned --release-key is required")
		}
		if e = j.SetConfig(cfg); e != nil {
			return e
		}
		if command == "transfer" && cfg.Enrolled {
			fmt.Println("Agent already enrolled with this recovery authority.")
			return nil
		}

		c := agent.NewClient(j, nil)
		c.Observe = func(ctx context.Context) api.AgentHeartbeat {
			return preflight(ctx)
		}
		c.Keys, c.OpenKeys = j.KeyStore(), agent.SystemKeyStore
		c.OpenKeyStore(ctx)
		if e = c.Enroll(ctx, string(token)); e != nil {
			return e
		}
		fmt.Println("Agent enrolled.")
		return nil
	}
	if command == "troubleshooting-enable" || command == "troubleshooting-disable" {
		return j.SetTroubleshooting(command == "troubleshooting-enable")
	}
	if command == "retry" {
		id, e := uuid.Parse(*operation)
		if e != nil {
			return e
		}
		return j.Retry(id)
	}
	if command == "reject-cross-host-effect" {
		id, err := uuid.Parse(*operation)
		if err != nil {
			return err
		}
		return (&agent.Engine{Journal: j, Docker: docker}).RejectCrossHostEffect(ctx, id)
	}
	if command == "accept-unready-writers" {
		id, err := uuid.Parse(*operation)
		if err != nil {
			return err
		}
		return (&agent.Engine{Journal: j, Docker: docker}).AcceptUnreadyWriters(ctx, id)
	}
	if command == "update-local" {
		if err := j.RequireUnreservedHost(); err != nil {
			return err
		}
		upgrades, err := j.UpgradeViews()
		if err != nil {
			return err
		}
		for _, u := range upgrades {
			if u.Status.Active() {
				return errors.New("complete or recover the active database upgrade before replacing the agent")
			}
		}

		cfg, e := j.Config()
		if e != nil {
			return e
		}
		pending, e := j.Pending()
		if e != nil {
			return e
		}
		for _, r := range pending {
			if r.Command.Kind != "update" {
				return errors.New("resolve the active operation before updating")
			}
		}
		b, e := os.ReadFile(*manifest)
		if e != nil {
			return e
		}
		var release api.AgentRelease
		if json.Unmarshal(b, &release) != nil {
			return errors.New("invalid manifest")
		}
		f, e := os.Open(*artifact)
		if e != nil {
			return e
		}
		defer f.Close()
		return agent.Install(ctx, release, cfg.PublicKey, f, *executable, agent.Running{Keyed: j.HoldsKey(cfg), MinimumVersion: releaseMinimumVersion(), StateVersion: j.StateVersion()})
	}
	if command == "resolve-run" {
		policy, err := uuid.Parse(*policyID)
		if err != nil {
			return err
		}
		run, err := uuid.Parse(*runID)
		if err != nil {
			return err
		}
		engine := &agent.Engine{Journal: j, Docker: docker, DockerCLI: *dockerCLI, ResticCLI: *resticCLI, BackupRoots: strings.Split(*backupRoots, ",")}
		return engine.ResolveScheduledRun(ctx, policy, run)
	}
	if command != "run" {
		return errors.New("unknown command")
	}
	engine := &agent.Engine{Journal: j, Docker: docker, DockerCLI: *dockerCLI, ACMEEmail: *acmeEmail, ResticCLI: *resticCLI, BackupRoots: strings.Split(*backupRoots, ","), ImageLoadBytes: *imageLoadGiB << 30, ImageLoadReserveBytes: *imageReserveGiB << 30, Stop: agent.NewStop(ctx, agent.StopBudget)}
	// A pool that can't work is refused at start, not at the first deployment.
	if *networkPool != "" {
		// An unparsable value is the zero prefix, which validation refuses.
		pool, _ := netip.ParsePrefix(*networkPool)
		if err := agent.ValidateNetworkPool(pool); err != nil {
			return err
		}
		engine.NetworkPool = pool
	}
	c := agent.NewClient(j, engine)
	// Run opens the key store in the background, and again while it is unavailable, so a store
	// that isn't ready never stops the agent's local work.
	c.Keys, c.OpenKeys = j.KeyStore(), agent.SystemKeyStore
	collector := &agent.MetricCollector{Journal: j}
	c.Metrics = func(ctx context.Context) api.MetricReport {
		cfg, err := j.Config()
		if err != nil {
			return api.MetricReport{Partial: true}
		}
		return collector.Collect(ctx, docker, cfg.ServerID, *dir)
	}
	c.Observe = func(ctx context.Context) api.AgentHeartbeat {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		h := preflight(ctx)
		engine.ReportContainerRanges(ctx, &h)
		return h
	}
	var updated atomic.Bool
	engine.VerifyInstalledUpdate = func(r api.AgentRelease) error {
		cfg, err := j.Config()
		if err != nil {
			return err
		}
		return agent.VerifyInstalledUpdate(r, ed25519.PublicKey(cfg.PublicKey), *executable)
	}
	engine.Update = func(ctx context.Context, r api.AgentRelease) error {
		e := agent.RemoteUpdate(ctx, c, r, *executable, releaseMinimumVersion())
		if e == nil {
			updated.Store(true)
			stop()
		}
		return e
	}
	e = c.Run(ctx)
	if updated.Load() {
		return nil
	}
	if errors.Is(e, context.Canceled) {
		return nil
	}
	return e
}
func privateFile(path string) (*os.File, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	info, e := f.Stat()
	if e != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		f.Close()
		return nil, errors.New("file must be private and regular")
	}
	return f, nil
}
