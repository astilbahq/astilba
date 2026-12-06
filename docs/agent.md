# Host agent

The agent runs on a deployment server or build runner. It uses outbound HTTPS; it exposes no listener. Ubuntu 24.04 LTS on amd64 and arm64 is the initial supported host. The probe recipe starts, inspects or removes a small BusyBox container. The visual recipe deploys reviewed image services, named volumes and ingress; see [visual deployments](visual-deployments.md). The pipeline recipe runs Git imports and bounded Dockerfile/Railpack builds; see [Git and builds](git-builds.md).

The dashboard’s [guided server onboarding](server-onboarding.md) adds a reviewable, signed bootstrap for fresh supported hosts. The manual steps below remain available for existing installations and separately managed runtimes.

## Prepare verified artifacts

The management operator supplies a signed release catalog and a public key through a trusted channel. Pin that key independently of the download endpoint. A compromised download endpoint must not be able to substitute the key. A key file holds one PEM `PUBLIC KEY` block and nothing else; the agent and management refuse any other file.

### What a release signs

A release's Ed25519 signature covers this message, one field per line, each ending in a line feed:

```text
astilba-agent-release-signature-v2
VERSION
PROTOCOL
ARCH
SIZE
SHA256
COMMIT
MINIMUM_VERSION
```

- The first line separates release signatures from anything else the key might sign, and names the format.
- `VERSION` and `MINIMUM_VERSION` are semantic versions without build metadata, such as `0.3.0` or `0.4.0-rc.1`. `MINIMUM_VERSION` is no later than `VERSION`.
- `COMMIT` is the 40-character source commit the artifact was built from.
- Signatures don't expire.

The agent compiles its version, minimum version and commit in, and reports them with `astilba-agent describe`, together with the newest journal format it reads. The bootstrap and the agent's updater both compare that output with the signed message before they install a release.

### Minimum version

An agent only installs a release whose minimum version is at least that of the release it runs, whether the update comes from the dashboard or from `update-local` (which applies the minimum version of the agent binary that runs it). A release's minimum version is never later than its version, so this also refuses any older release. An agent's minimum version therefore only ever rises, however many updates it takes. Rolling back among releases that share a minimum version stays possible; see [rollback and downgrade](#rollback-and-downgrade). A compromised management can't move an agent below its minimum version, even one release at a time, to an older, genuinely signed release with a known flaw.

Management reads an agent's floor from the catalog entry for the version and architecture the agent reports. It offers and sends only releases whose minimum version is at least that floor, and refuses any other before it reaches the host; the Servers page lists those disabled, with the reason, beside the releases it offers, or says why it offers none. Keep the manifest of every release your agents run in the catalog. When an agent's release isn't there, management can't read its floor, so it sends only releases whose minimum version is at least the agent's own version: no floor is later than that, so the agent installs them whatever its floor, though it might also accept some that management won't send. An agent that reports no valid version is sent nothing; update it with `update-local`. If an agent refuses a release anyway, the update fails with the reason, and nothing on the host has changed.

A fresh host has no floor until its first install. Give the bootstrap `--minimum-version` from your trusted channel to set one; see [server onboarding](server-onboarding.md).

The minimum version is the reviewed file `services/platform/cmd/agent/minimum-version`, which every build embeds, so it is part of the release's commit. Raise it in a pull request when releases below it must not run again, for example after a security fix, or after a change that earlier agents can't read. An agent is bound by the new value only once it runs a release that carries it; from then on it only installs releases that carry that value or a higher one. Update every agent to such a release promptly.

Raises so far, and why releases below each must not run again:

- `0.1.0`: from this release, a PostgreSQL backup's snapshot manifest records the dump's settings. An earlier agent drops them when it reads the manifest, so the manifest no longer matches the hash its record holds, and that agent refuses local restores of any backup made since. The floor doesn't stop an earlier agent restored by hand, which refuses those restores too. The first release must be tagged `0.1.0` or later.
- `0.2.0`: from this release, a PostgreSQL backup's snapshot manifest also records the server's locale and time zone settings (`serverSettings`). An earlier agent drops them in the same way and refuses local restores of any backup made since. The first release must be tagged `0.2.0` or later.

### Release procedure

Releases are built by `.github/workflows/agent-release.yml`, never on a workstation, and signed offline by the holder of the release key.

1. Merge everything for the release to `main`, including any change to the minimum version.
2. Tag the commit on `main` and push the tag:
   ```sh
   git tag agent-v0.3.0 <commit> && git push origin agent-v0.3.0
   ```
   For each architecture, the workflow:
   - checks that the tagged commit is on `main`;
   - builds the agent on a native runner from that commit, with `-trimpath`, `CGO_ENABLED=0`, the version from the tag and the commit compiled in;
   - runs `release-manifest`, which checks that Go recorded that commit, unmodified, and writes an unsigned manifest from the agent's own `describe` output;
   - attests the binary and manifest with GitHub's build provenance, which records the repository, workflow, tag and commit.
3. On the machine that holds the release key, in a checkout of `main`, download each architecture's artifacts into its own directory:
   ```sh
   gh run download <run-id> --repo astilbahq/astilba -n agent-release-amd64 -D amd64
   gh run download <run-id> --repo astilbahq/astilba -n agent-release-arm64 -D arm64
   ```
4. Verify and sign both architectures. This needs `git`, `gh`, `jq` and Go:
   ```sh
   scripts/agent-release-sign.sh agent-v0.3.0 /secure/release.pem ./releases
   ```
   The script stops at the first check that fails, and adds nothing to the catalog unless both architectures were signed. It:
   - fetches the tag as it is on GitHub, and checks that its commit is on `main`;
   - checks that each manifest names that commit, the tag's version and its own architecture, prints each manifest, and asks before it uses the key;
   - verifies, with `gh attestation verify`, that the release workflow built each binary and manifest for this tag at this commit. An attestation proves which workflow file at which commit built a file, so the commit check is what ties the workflow's own checks to reviewed code;
   - builds the signing tool from that commit in a separate worktree, with the release workflow's Go settings, never from an artifact under review, which would then run with the key readable;
   - signs. `release-sign` refuses an artifact whose size or digest differs from its manifest, or whose Go build information names another architecture, records no Git checkout, or names another commit or a modified checkout. It also refuses unless it was itself built from the release's commit, unmodified, and the manifest's minimum version is the one that commit embeds.
5. Publish the catalog with the matching corresponding source and licence notices.

Generate the protected signing key once, with `go run ./cmd/agent release-keygen --key /secure/release.pem` from `services/platform`. Keep the private key outside the repository, CI and the management container. Publish the fingerprint of `release.pem.pub` through your own trusted channel.

Configure management with `ASTILBA_AGENT_RELEASES` pointing to the read-only catalog, and `ASTILBA_AGENT_RELEASE_KEY` pointing to the public PEM. Startup verifies every manifest and artifact, and refuses a catalog with two entries for one version and architecture, or with more than 100 releases, the most the release list carries. Management lists the catalog newest release first, by version rather than by file name. The catalog names each artifact by its SHA-256, and the dashboard only offers catalog entries. Both management deployments use this same catalog configuration. Mount it into the container if you distribute your own builds.

### Verify a downloaded release by hand

The enrollment panel links each configured agent binary and its signed JSON manifest. Download the matching pair (`/agent-artifacts/SHA256` and `/agent-artifacts/SHA256/manifest.json`). Before running any downloaded binary, verify the manifest with the independently pinned public key. These commands need `jq`, OpenSSL and standard Ubuntu tools:

```sh
jq -r '"astilba-agent-release-signature-v2\n\(.version)\n\(.protocol)\n\(.arch)\n\(.size)\n\(.sha256)\n\(.commit)\n\(.minimumVersion)"' release.json > release.message
jq -r .signature release.json | base64 -d > release.signature
openssl pkeyutl -verify -pubin -inkey release-public.pem \
  -rawin -in release.message -sigfile release.signature
# Check these values before selecting the artifact:
jq '{version, minimumVersion, commit, protocol, arch, size, sha256}' release.json
printf '%s  %s\n' "$(jq -r .sha256 release.json)" ./astilba-agent | sha256sum -c -
test "$(wc -c < ./astilba-agent | tr -d ' ')" = "$(jq -r .size release.json)"
```

The signed architecture must match `uname -m` (`x86_64` → `amd64`, `aarch64` → `arm64`) and protocol must be 1. Review the version, minimum version, commit and digest. The signature covers every field, including size and digest. Only then make the artifact executable. Keep the matching corresponding source archive and licence notices alongside distributed artifacts.

## Install and enroll

Inspect `services/platform/host/install.sh` and `astilba-agent.service`, then run:

```sh
sudo bash install.sh ./astilba-agent ./release-public.pem ./astilba-agent.service
```

The installer prepares files and prints the read-only preflight. It does not install Docker, change ingress, adopt existing workloads or start the service. A deployment target requires a working local Docker socket and at least 256 MiB available disk. Visual deployment additionally requires Docker Compose 5.6.1. Review existing containers and occupied ingress ports; only owner-approved visual plans may publish the owned proxy. Rootful Docker access gives the agent authority over the host, so use only trusted workloads. Builds also need nftables 1.0.9, which Ubuntu installs by default, because the agent fences each build off the host and private networks with an nftables policy; its systemd unit allows netlink sockets for that. They also need AppArmor, Ubuntu's `apparmor` package and user namespaces, which confine the [unprivileged builder](git-builds.md#builder-host-requirements). The preflight says when a server can't build for either reason. If the host's metadata service answers, which it does on most cloud instances, the preflight also warns that deployed services and host processes can reach it.

Create a server in the dashboard with its deployment, build or combined role. Paste the one-use, ten-minute code into stdin; never put it in process arguments or shell history:

```sh
sudo astilba-agent enroll --management https://platform.example.com \
  --server SERVER_UUID --release-key /etc/astilba/release-public.pem
# Paste the enrollment code, then press Ctrl-D.
sudo systemctl enable --now astilba-agent
```

Enrollment and run use the same protected `/var/lib/astilba-agent` directory. It holds a bbolt journal and its keyring, `keyring.json`, both required for recovery, and the server's private-link keys in `network/`. Where the host can seal, the keyring and those keys are sealed to the machine, so the directory opens only on the machine that wrote it; see [the journal's keyring](#the-journals-keyring) and [private-link keys](#private-link-keys). Only one process may open the directory. Preserve it during upgrades; do not clone it to a different machine. A lost enrollment response can be retried with the same directory and code: the agent sends whatever it first sent with that code. A new code preserves the original machine binding and allows that host to reconnect after revocation.

### The agent's key

The agent authenticates with an ECDSA P-256 key it generates at enrollment. Management keeps only the public key. For each request the agent uses a 15-minute access token, which it gets by signing a one-time challenge and keeps only in memory. The key never leaves the host.

The agent renews its token with a signed refresh secret. Through an outage it keeps trying the same secret rather than starting a new session, which would end its terminal sessions. Management accepts a secret until an hour after its token expired: long enough for ordinary deploys and restarts, and short enough that a secret copied from the agent's memory and left unused stops working. After that, the agent starts a new session with a signed challenge.

How well the key is protected depends on the host, and the Servers page says which applies:

- **TPM:** the key is sealed with `systemd-creds` to the host's TPM, without binding it to firmware measurements, so firmware and Secure Boot updates don't lock the agent out. A copy of the disk can't use the key.
- **Host key:** without a TPM, the key is sealed with systemd's host key, `/var/lib/systemd/credential.secret`, which lives outside the state directory. A copy of the state directory alone can't use the key. **A copy of the whole disk can**, because it includes the host key.
- **Setup required:** the host has no systemd host key yet, and the agent service's sandbox can't create one. Run `sudo systemd-creds setup` once, then restart the agent service; it registers a key when it starts. `astilba-agent enroll` and `transfer` do this themselves.
- **Sealing failed:** `systemd-creds` is missing or couldn't read back what it sealed. The Servers page shows the reason the agent reports.

The agent registers a key only after it has sealed a value and read it back. Until then it keeps authenticating with its bearer credential. While its key store is unavailable, the agent opens it again every minute and keeps running local work, such as scheduled backups. An agent that already holds a key can't authenticate until its store opens, so the server shows as offline; `journalctl -u astilba-agent` shows why.

A copy of the state directory holds no private-link key that the agent has sealed; see [private-link keys](#private-link-keys). While the journal's keyring isn't sealed, a copy opens every journal record, and the private-link keys are still in the clear; see [the journal's keyring](#the-journals-keyring).

### The journal's keyring

The journal encrypts every record with keys from `keyring.json`. The agent seals that file with the same key store as its key: `systemd-creds` with the TPM where the host has one, and systemd's host key otherwise. Each sealed value carries the name it was sealed for, so the keyring and the agent key can't stand in for each other.

- **A copied state directory opens nothing elsewhere.** On another machine, or with a TPM or host key the directory wasn't sealed with, the journal doesn't open and no record can be read. As for the agent key, a copy of the whole disk of a host without a TPM includes the host key, so it can.
- **The agent rekeys the journal.** The journal file never clears the space a replaced record leaves. Until the file reuses that space, it keeps the earlier encrypted version, including values the agent has since removed from finished records. The agent re-encrypts every record under a new key and destroys the old key: when the service starts, as soon as a journal not yet sealed can be sealed, and every hour in which the journal changed. A rekey cut short, by a crash or a power cut, leaves keys that open every record, and the next one finishes it. Restarting the service rekeys at once.
- **The filesystem can keep earlier copies of `keyring.json`** in space it has freed: sealed as the file was, or in the clear before the keyring was first sealed. A copy of the whole disk can read them, with the host key on a host without a TPM, and so open the earlier versions too. A copy of the state directory doesn't include freed space. Full-disk encryption covers that.
- **Back up the state directory with the agent service stopped, or from an atomic filesystem snapshot.** A rekey replaces `keyring.json` and every record together, so a copy taken file by file while the service runs can pair keys and records that don't match, and then opens nothing.

A host whose key store isn't available yet, such as one that needs `sudo systemd-creds setup`, keeps its keyring in the clear, and the agent service seals it once the store opens. While it is in the clear, a copy of the state directory opens the whole journal, as before. Once sealed, the journal opens only with the store:

- **While the store is unavailable,** as early in boot, the agent service waits for it, tries again every minute and runs no local work, scheduled backups included. It can't authenticate either, since its key is in the journal, so the Servers page shows the server as offline. `journalctl -u astilba-agent` logs the reason at every attempt, `sudo astilba-agent preflight` lists it among its notes, and commands such as `astilba-agent inspect-upgrades` fail with it.
- **If the store is lost for good,** the journal can't be opened again, and the agent's error says so. That happens when the TPM is cleared or the host's hardware replaced, `/var/lib/systemd/credential.secret` is deleted, or the operating system is reinstalled around the old state directory. Revoke the server, enroll the host as a new server with a fresh state directory, and [move the work off the revoked one](cross-host-placement.md#moving-off-a-revoked-server).

The agent replaces its key every 30 days, or when an owner asks with **Rotate key now**, proving that it holds both the old and the new key. Rotation waits while a terminal session is open, because a new key ends it.

### Private-link keys

A server in a [private network](cross-host-placement.md) holds a WireGuard private key for each membership, in `network/<membership>.key`. The agent seals each key with the same key store as the journal's keyring. The name it is sealed under includes the membership, so one membership's key can't stand in for another's.

- **A copied state directory joins no private network elsewhere.** On another machine, or with a TPM or host key the key wasn't sealed with, the key doesn't open. The agent then leaves the file as it is rather than make a new one, which would change the server's identity on the network. As for the agent key, a copy of the whole disk of a host without a TPM includes the host key, so it can open the key.
- **WireGuard gets the key through a pipe.** Applying a network never writes the key to disk in the clear. The agent also removes the configuration files that earlier agents left behind when an apply was cut short, which held the key in the clear.
- **`astilba-network.service` opens the keys at boot** with the same store, to restore the server's private links before the agent starts. It opens the store only when it finds a sealed key. If the store isn't working yet, as can happen early in boot, that link isn't restored and `journalctl -u astilba-network` shows why. The other links are still restored. A link stays down rather than come up with peers it no longer has: every restriction is saved before it takes effect, so whatever brings a link back brings it back with the last restriction the server admitted. The agent service restores every link that isn't in place when it starts, and checks again each minute.
- **The server's public key is beside the sealed key, in the clear,** since it isn't secret. So the agent reports its identity on a network without opening the key. The agent opens the sealed key only to bring a link up, before it changes anything. If the key store isn't working then, the network command waits and tries again each minute, and `journalctl -u astilba-agent` says why. A call to the store that times out counts as the store not working.
- **Removing access from a link the server holds never calls the key store.** A link that is up already holds its key in the kernel, so removing a revoked peer, or the server from the network, uses that. Without it, the removal still takes effect: the firewall drops what it removes, the reduced network is saved, and any interface of that network goes down. The agent service checks each minute for links that aren't in place, and brings this one back, reduced, with its key. It opens and seals keys before it takes the host's network lock, so no network command waits behind a key store call it makes.

Agents from before sealing made these keys in the clear. Once the agent service has sealed the journal's keyring, it seals the keys too. It first moves the journal to a format that earlier agents refuse, so an earlier agent restored by hand stops before it acts rather than meeting a key it can't read. Then it seals each key and reads it back before it replaces the key in the clear. Sealing keeps the keys as they were, so the server's identity on its networks doesn't change and its peers need nothing. A host whose key store isn't available keeps its keys in the clear until the store opens, as it does its keyring. Commands run by hand, and the boot-time restore, never seal a key that is in the clear.

Sealing doesn't replace the keys. **A copy of the state directory taken before the upgrade still holds the server's key in the clear, and that key keeps working on its networks until the server is removed and added back.** The filesystem's freed space can hold it too, as for `keyring.json`. If such a copy may have leaked, give the server new keys: **Remove from private networks**, then add it back to each network. Adding it back gives it a new membership and a new key, sealed when it is made. Its peers then hold only the new key, so the old one joins nothing.

A copied state directory on another machine doesn't get that far: its journal doesn't open either. If the journal opens but a key doesn't, for example because the key file was copied from another machine, the server stays off that network. The agent checks that its key store works before it blames the key. A network command that needs the key then needs attention, with a note saying why. The agent service tries to restore that link once an hour rather than each minute, and logs why at most hourly. The agent never makes a new key in its place, which would change the server's identity on the network without its owner knowing.

### Identity conflicts

Management looks for proof that a second copy of an agent is using the server's key:

- session starts whose counters don't rise in the order management issued their challenges;
- a key the agent replaced, used after its replacement;
- the credential a key replaced, used again from two minutes after the key's first use until a day after the agent replaced it. Outside that window, it is only refused;
- a consumed enrollment code presented with another key.

Management then raises an **identity conflict** alert and shows it on the Servers page. A running agent never produces these, whatever its retries, restarts or lost answers. **Restoring the state directory from a backup or snapshot does**, because the restored agent repeats what the live one already sent: re-key the host after a restore. Anything ambiguous, such as a late or duplicated request, is refused without raising one. A key that a new enrollment code replaced is refused and recorded once, without an alert. Nothing that someone who knows only the server's ID can send raises a conflict or stops the server.

Only a new enrollment code clears a conflict; an agent replacing its bearer with a key doesn't. Management keeps the keys a code replaced for 30 days after it replaced them, so a copy that presents one is recorded.

**Remove from private networks** cuts the server's network key at once, without re-keying, for example while you investigate. Workloads on it lose their private connections to other servers until you add it back.

By default a conflict only alerts, and both copies can keep authenticating until you act. Set `ASTILBA_AGENT_FORK_FENCING=true` on management to also clear the server's credential when a conflict is proven, which stops both copies until the host is re-keyed.

If you see a conflict, or suspect the state directory leaked:

1. Stop the agent service (`sudo systemctl stop astilba-agent`), since `enroll` can't open the state directory while the service has it.
2. Create a **New enrollment code**, enroll this host again with its existing state directory, and start the service. The agent registers a new key, and every copy of the old one stops working. A new code also takes the server out of its private networks, since a copy can hold its network key: one taken before the agent sealed it, or a whole-disk copy of a host without a TPM. Add it back to give it a new one.
3. If the host itself may be compromised, revoke the connection instead and enroll a rebuilt host as a new server; then [move the work off the revoked server](cross-host-placement.md#moving-off-a-revoked-server). Renewal accepts only the machine that enrolled. After a whole-disk copy of a host without a TPM, the systemd host key leaked too: rebuild the host, or regenerate that key before re-keying.

Revoking still ends unfinished work, and the host keeps the secrets, registry access and TLS keys it was given, so rotate those at their source.

### Agents that still use a bearer credential

Agents released before keys authenticate with a 256-bit bearer credential, which a copy of the state directory can use from anywhere. After an update, the agent registers a key at its next start and deletes the bearer; that bearer then stops working. Management can't safely rotate a bearer, so it refuses **Rotate key now** until the agent is updated and has registered a key. An older agent that was part way through rotating its bearer when management was upgraded can't finish, and shows as offline although it still receives commands; update it.

Until a host is updated, the response to a suspected leak is to revoke it and enroll a rebuilt host or a fresh state directory as a new server: renewing it with the same state directory sends the leaked bearer again.

### Rollback and downgrade

An agent refuses any release whose minimum version is below that of the release it runs; see [minimum version](#minimum-version). Once an agent holds a key, it also refuses to install a release that can't authenticate with one, and its journal is marked so that an earlier agent, restored by hand, refuses to start rather than presenting a retired credential. An agent service that can seal its journal's keyring refuses to install a release that can't read a sealed keyring and sealed private-link keys, even before it has sealed them, since it may seal them at any moment. A dashboard update that the agent refuses for any of these reasons fails with the reason and leaves the host as it was. `update-local`, run with the service stopped, checks the journal's format as it is, so a host that hasn't sealed its keyring can still go back to an earlier release that way. An earlier agent restored by hand refuses a sealed journal before it does anything; restore a release that reads it. That includes an agent that seals its keyring but not its private-link keys, once the journal is in the format that seals them. Don't replace the agent with an earlier release while an enrollment is waiting for its answer: it can't send what the newer agent sent with that code, so you'd need a new code. Running `enroll` again with a code already used fails and leaves the agent's key as it was.

Upgrade every management replica before updating agents: a replica from before keys refuses the access tokens an updated agent presents.

Downgrading management below this release clears the credential of every key-bound server, because earlier releases can only check bearers. Those servers then need a new enrollment code each.

## Observe and recover

The dashboard shows connectivity, the last reported preflight and operation state separately. Heartbeats run every 15 seconds, polls last at most 25 seconds and 45 seconds without contact is offline. Configure reverse proxies for at least a 30-second upstream-header timeout and a 35-second response timeout. Do not cache agent responses. Browser closure or a lost poll never cancels accepted work.

Start a reviewed probe from the Servers page, inspect it, then review a separate remove operation. The probe is named `astilba-probe-<resource>`, a name only the agent gives a container, and has the `com.astilba.server`, `resource`, `environment` and `kind` labels. Inspection, start and removal check the name and all four labels, not the image, so a probe started before an upgrade moved the probe image is still managed. Removal then targets the inspected container ID; it never deletes a volume or network. A probe keeps running while management or the agent is stopped. Cancellation retains any created probe at a safe checkpoint; remove it through a new reviewed plan.

The agent logs to standard error, which journald keeps for `journalctl -u astilba-agent`, as `key=value` lines. A few events the Go standard library logs go there too. A server that sends an answer the agent didn't ask for is logged without what it sent, and anything else is cut to 300 bytes and then escaped, so a registry or proxy can't write its own text into the log.

A `needs_attention` result blocks conflicting work. Inspect the named resource and Docker state before retrying the same command:

```sh
sudo systemctl stop astilba-agent
sudo astilba-agent retry --operation OPERATION_UUID
sudo systemctl start astilba-agent
```

A backup, schedule or restore command that needs attention keeps no repository access in the journal: the agent removes it as soon as the command is parked, and on every start removes any an earlier agent left. When a retried install or check of a repository, or a retried restore that had not begun changing the server, reaches the point where it reads that access, it waits, with a note saying so, and asks management to release it again, as it does for a command its journal lost. Management checks again whether it may go, and releases the destination's and policy's current access through its secret broker. Like any unfinished command, a waiting one holds the host's local schedules. It is cancelled at its deadline, with management reachable or not, and the owner starts it again.

Every command has an admission deadline: the agent may start it until then, and work it has started runs on for its own lifetime. Management's clock decides whether the deadline has passed. A command management delivers after its deadline is marked expired, and the agent then treats the deadline as passed whatever its own clock reads, so a host whose clock lags doesn't start work that reached it late. Such a command ends cancelled, or a database upgrade action failed, with a note that the host's clock is behind management's. A command the agent took up before its deadline but starts only after a restart, before management has delivered it again, is still judged by the host's own clock. A late command that would only start something, and a late database upgrade action, come without their secrets, registry or repository access. Commands that finish work the host already holds, such as a retirement, a network removal or the end of a coordinated deployment, still run late and come with what they need. Management marks a late command expired only for an agent that says it reads the mark, after `Astilba-Agent-Expired-Commands`; an earlier agent, which would refuse the mark, decides by its own clock as before, and still gets no values for a late command that would only start something.

A writer that does not come back after coordinated maintenance can instead be accepted as it is, so that the maintenance can finish and release its reservation. See [maintenance and compatibility](cross-host-placement.md#maintenance-and-compatibility).

The journal retains one unresolved command and up to 128 acknowledged outcomes, with generation fencing after eviction. A record keeps the values released for its command, such as secrets, registry and Git access, build secrets, and backup and upgrade credentials, only until management acknowledges its outcome. The agent then removes them, and on every start it removes any that an earlier agent left in finished records. A database upgrade keeps its values while another action can still run on it, for an earlier agent restored onto the journal; each action of a current agent uses the values delivered with it. Installed backup schedules keep their destination credentials, because the agent runs them without management. A backup, schedule or restore command's repository access also goes while the command needs attention, see [Observe and recover](#observe-and-recover). The journal file can still hold earlier encrypted copies of a record until it reuses their space. The agent rekeys the journal, which leaves no key that opens them; see [the journal's keyring](#the-journals-keyring). A command at or below the generation the journal already holds for its scope never runs. When the journal can tell it never ran here, it ends it as failed, or cancelled if cancellation was requested, so management stops delivering it and anything waiting on it can finish. One at or below a command the journal has since forgotten may have run, so it is refused and its outcome stays unknown; cancelling it ends it unrun, with a note that an earlier delivery may have run it. Only this agent records what it forgets, and only a clean stop vouches that nothing else wrote to the journal. After an earlier agent has opened the journal, or after an unclean stop, every command up to the journal's counters is treated as possibly run. So restoring the previous agent, and upgrading again, keeps working. A network removal is always taken, whatever its generation. Probe records are limited to 32 KiB; visual/pipeline records to 512 KiB. The host route registry keeps each environment's routes in a record of their own, at most 256 KiB, which no reviewed specification reaches. A host routes at most 50 environments; there is no host-wide route count. Reports retain at most 16 steps, 1 KiB of diagnostic text and a bounded 24 KiB observation. Agent report bodies are limited to 192 KiB for bounded source results; other agent requests remain limited to 16 KiB; visual command responses have a 256 KiB bound. Visual logs are bounded and known environment values are redacted. Slow or disconnected management does not block local execution. Revocation rejects subsequent agent requests but does not stop containers or undo accepted effects. Re-enroll the same state directory to report and reconcile outstanding work.

## Terminal session consent

[Interactive troubleshooting](interactive-troubleshooting.md) is off on every host. The host owner opts in with the agent stopped, which also ends any open session when opting out:

```sh
sudo systemctl stop astilba-agent
sudo astilba-agent troubleshooting-enable
sudo systemctl start astilba-agent
```

`troubleshooting-disable` withdraws consent the same way. Consent names the current controller, so transfer, recovery handover and re-enrolling with a new release key withdraw it. Sessions need runc 1.3.3 or later on the 1.3 branch, or a final 1.x release from 1.4 onwards; other hosts report that the container runtime needs updating. The agent writes a journald record of each session's start and end, with the session, the actor as supplied by management, the container and the reason, and no terminal content. A crash leaves no end record: the restarted agent ends what is left of the session and records the cleanup, with the session and the container. If Docker has already forgotten a shell that exited during the outage, the agent warns that any background jobs cannot be identified, and they run until the container restarts. If you run a reverse proxy, it must also forward these stream upgrades and allow them to last 60 minutes; see [Hosting](hosting.md#terminal-sessions-behind-a-reverse-proxy). Dashboard sessions are not available yet.

## Explicit updates

An owner with recent authentication selects a catalog release on the Servers page. The page offers an update only to a server that holds an agent credential, so not to one that is revoked or awaiting a transfer or a new enrollment. It starts on the newest release management sends when that is newer than the one the agent runs; when only older releases are sent, or the page can't tell, it starts on none, so a rollback is always chosen. Updates are serialized with all other host mutations. The agent verifies protocol, architecture, Ed25519 signature, size, hash, that the release's minimum version is at least that of the release it runs, and the binary's compiled identity, including its commit and minimum version, then fsyncs and atomically replaces only its own executable. Systemd restarts it; the durable operation reports on reconnect. `/usr/local/bin/astilba-agent.previous` retains the previous binary. Workloads stay running. No automatic update policy is enabled.

For a disconnected host, stop the service, inspect its operation state, download and verify the same signed artifacts, then use:

```sh
sudo astilba-agent update-local --manifest release.json --artifact ./astilba-agent
sudo systemctl start astilba-agent
```

Local updates refuse unresolved workload operations. If an update was interrupted, restart first to reconcile the same update, or inspect and retry it locally. The successor verifies the exact signed installed artifact when reconciling an unfinished update; migration alone never completes an update. A durably recorded terminal report remains reportable if a later permitted local update installs another signed release before acknowledgment. An expired update can only reconcile a matching artifact already installed for a command retained at startup. New update records retain their first local acceptance time, so an expired first delivery cannot gain this permission across a crash. Cancellation and current controller authority still apply. An unavailable artifact, an invalid signature, or a binary that can't run here or doesn't match its manifest yields `needs_attention`, never a workload restart. A release the agent refuses, for its minimum version, architecture, key authentication or journal format, fails with the reason and changes nothing. Remove retained temporary files only after confirming their ownership and that no updater is active.

The agent-local keyring now has an explicit versioned envelope. First startup migrates an idle legacy journal atomically, preserving every key and encrypted record. Finish active cross-host maintenance or controller recovery, database upgrades, paused or uncertain scheduled runs, and unacknowledged workload commands with the previous agent before upgrading. Pending signed agent updates remain eligible for migration, including replacement before success recording and success awaiting acknowledgment. Idle distributed-runtime compatibility fences are retained and do not count as pending workload commands.

An agent service that can seal its journal's keyring does so when it starts, as it rekeys the journal; see [the journal's keyring](#the-journals-keyring). Other agent commands open a sealed keyring but never seal an existing one; they seal only a new journal's keyring, as `enroll` does. So running a newer `astilba-agent` by hand doesn't change the format under the installed service. Unlike the envelope migration above, sealing doesn't need the work in progress finished with the previous agent first, because this agent reads every record it wrote. Agents from before sealing refuse it before journal initialization, pruning, command replay or maintenance effects. A host that can't seal yet keeps its keyring as it was. Once the keyring is sealed, the service also seals the server's private-link keys; see [private-link keys](#private-link-keys).

A refused migration leaves the legacy journal and keyring unchanged. Once migrated, use a format-compatible agent for executable recovery: previous agents refuse the key envelope before journal initialization, pruning, command replay or maintenance effects. There is no automatic format downgrade. Keep the journal, keys and retained recovery capsules together; offline recovery exports keep their existing format. Previously stranded legacy terminal resumptions require separate inspected recovery and are not made successful by migration.

Executable rollback does not imply persisted-format compatibility. An upgraded agent rewrites a host's route file so that the proxy resolves each backend only on its own unit's network. Routes keep serving if a preceding agent is restored afterwards, but it reports ingress drift and refuses deployments on that host until a reconciliation plan is applied. After a host has recipe-3 replica routes, preceding agents refuse host route publication, including changes for unrelated units. Keep workloads, journal and key intact and restore a replica-capable agent to resume those operations. Scaling back to one instance does not remove this fence. See [application scaling](application-scaling.md#compatibility-export-and-recovery). Once an upgraded agent records routes, it keeps each environment's routes in a journal record of its own. From then on, preceding agents refuse route publication and observation on that host, for every environment. A command that acts before publishing routes, such as a release or a database upgrade, stops at that point and needs attention. To resume, restore a compatible agent with the journal and keys intact. A backup schedule whose destination has a prefix is kept in a journal record of its own, beside a disabled copy where preceding agents read schedules. A preceding agent keeps that copy's runs and writers, so it still refuses work over an unsettled run, but never runs the schedule, which would back up to the bucket's root. If it retires the environment, the upgraded agent removes the record it left when it starts; see [storage keys per server](backups.md#storage-keys-per-server).

## Certificate contact

For managed HTTP TLS, the host operator sets `--acme-email operator@example.com` on the agent's `run` command (for systemd, use an inspected `ExecStart` override retaining the existing arguments). The next plan reports the new contact as a host change, which an owner approves when applying it. On an agent from before host-change reporting, every plan that lets it change its host needs that approval instead, so update the agent first. The agent persists that reviewed contact in the host route registry. Changing the flag alone does not change running ingress. Public DNS must point at this host and TCP ports 80/443 must be reachable for HTTP-01 validation. The agent waits only for the certificates of the environment being deployed. It reports an unready or untrusted certificate as that deployment's failure and restores the previous routes.

A failed route publication restores the previous route file in place, so other environments on the host keep their connections. The agent recreates the shared proxy only when restoring needs it: when the failed publication changed the proxy's ports, certificate contact or egress setting, when the proxy can't load the previous file, or when a publication that was interrupted, or that accepted drift, left a proxy that differs from the one the agent recorded. A proxy moved onto the dedicated gateway for a coordinated primary keeps running when the host routes nothing, because the primary's private links reach the secondaries through it. An agent from before that change, restored afterwards, removes such a proxy at its next route change, and the primary's private links then refuse until a new plan prepares it again. Recovering a release or preview never recreates the proxy: if it finds a proxy that differs from the recorded one, the publication needs attention and the host keeps reporting drift until a visual reconciliation plan is applied. Route values are written so that the proxy reads exactly the reviewed value, including control characters, and one environment's value can't make the proxy reject the file. A host whose routes hold U+0085 in a header, path prefix or health path, which earlier agents let the proxy read as a space, reports ingress drift once after the upgrade. Apply a reconciliation plan to publish the reviewed value.

The agent pins the proxy's image, so an update that pins a newer one replaces the proxy at the host's next route publication, which drops every environment's connections through it for a moment. The agent pulls the new image before it changes the proxy or the route file. If the host can't pull it, for example because the registry is rate limiting it, the publication fails and leaves the running proxy, and the routes it serves, as they were. The operation's note names the image and the pull error. A release whose candidate couldn't be routed fails without republishing the previous routes, which still serve. Deploy again once the host can pull the image.

## Backup support

Backup recipes, operator filesystem roots, the pinned restic prerequisite, daily/cron/interval schedules, bounded job timeouts and local interruption recovery are documented in [Backups and restoration](backups.md). Use those instructions before enabling backup policies on an enrolled server.

## Container networks

The agent gives every network it creates its own /25 from a container network pool, 10.252.0.0/14 unless you set another. That covers each environment's network, any Compose networks, the ingress network and, on a server that builds, the [build network](git-builds.md#build-network). The default pool holds 2,048 networks, enough for 50 routed environments that each use the most networks a Compose project can declare. The agent doesn't use Docker's `default-address-pools`, whose built-in pools run out after about 30 networks, so the host's own containers keep those pools.

Before creating a network, the agent skips any range that overlaps:

- another Docker network on the host, Astilba's or not
- an IPv4 route in any routing table, including gateway, VPN and `unreachable` routes; routes shorter than /8, such as a VPN's replacement for the default route, are ignored
- a nameserver in `/etc/resolv.conf` or systemd-resolved's upstream list
- the prefix of a managed private network the host holds

A deployment that needs networks the pool can't supply is refused before it changes anything. The refusal names the pool. It says either that the host's routes or managed network prefixes cover all of it, naming the prefixes, which only a different pool or prefix resolves, or how many networks the deployment needs, how many ranges are free and how many networks use the pool.

### Choosing another pool

Set `--network-pool 10.100.0.0/16` on the agent's `run` command when the default overlaps a network the host must reach, for example a VPN or cloud network that routes all of 10.0.0.0/8, a peered network reached only through the default gateway, or a range used on the host's LAN. Use an inspected `ExecStart` override that keeps the existing arguments, as for [certificate contact](#certificate-contact). The pool must be a private IPv4 range of /18 or larger, written as the range itself. Otherwise the agent refuses to start and says why. The pool may contain managed network prefixes, as the default can: the agent places networks around every prefix the host holds.

Changing the pool never moves an existing network. Running environments keep their addresses, including networks created before agents chose them and networks outside the new pool. New networks come only from the new pool, and the old range stays in use until the networks in it are removed. Restart the agent after changing the setting.

The agent checks routes only when it creates a network. If a route appears later, for example when a VPN connects, any container network inside it takes precedence on the host: traffic from the host and its containers to those addresses goes to the containers, not through the VPN. Give the host a persistent route for networks it must reach, or set a pool outside them, before deploying. When choosing a managed network prefix, avoid ranges the workspace's hosts already use for container networks. A host won't join a managed network whose prefix overlaps any of its routes, or any of its local bridge, macvlan or ipvlan L2 networks, routed or not. It changes nothing and the member's note names the conflict. Remove the overlapping network or route on that host, then save the network again. Until then the host still receives removals, and the network's next change tries the whole configuration again. A host reserved for a cross-host placement keeps every network created on it out of that placement's prefix until it joins.

### Container ranges

With each heartbeat the agent's `run` process reports every range a container on the host can send traffic from: the network pool, Docker's default bridge, the daemon's `default-address-pools` (Docker's built-in pools when `daemon.json` sets none), the subnet of every other Docker network on the host and the prefixes of the managed networks it holds. Docker derives an IPv6 pool from its host ID when none is configured, and doesn't report it, so the agent reports `fd00::/8` for it. A range inside another is left out, and a host with more than 64 ranges reports none. Management refuses a [catalog entry's first-account allowlist](service-catalog.md) that overlaps any of them. The agent reports the ranges only while its controller advertises `Astilba-Agent-Container-Ranges: v1`. The `enroll` command doesn't report them, because it can't know the pool that `run` uses, so management treats them as unknown until the service's first heartbeat. If the agent can't read them, for example while Docker is unavailable, its preflight notes it.

## Image loads and pulls

A local build, one that does not push to a registry, is loaded into the host's Docker. A deployment's image is pulled from its registry. Either can unpack to far more than its archive or its registry size, so the agent bounds what one load or pull may write. Two settings on the agent's `run` command control the bound for both. Only the host's owner can set them; management can't.

- `--image-load-gib` is the most one load or pull may write to Docker's storage, in GiB. The default is 8. A load or pull may also create at most 1,048,576 files and directories, whatever this setting is.
- `--image-load-reserve-gib` is the free space a load or pull must leave on Docker's data-root and on `/var/lib/containerd`, in GiB. The default is 4. It must also leave 262,144 inodes free. A build still needs 4 GiB free on the data-root to start, whatever this setting is.

Both take whole numbers from 1 to 1024. Set them with an inspected `ExecStart` override that keeps the existing arguments, as for [certificate contact](#certificate-contact), and restart the agent. A refused build's or deployment's note names the limit it hit and the setting that changes it. [Git builds](git-builds.md#budgets-and-recovery) describes what a load counts, and [pulling deployment images](git-builds.md#pulling-deployment-images) what a pull counts.

The agent reads a deployment's image from its registry itself; see [pulling deployment images](git-builds.md#pulling-deployment-images). So the host must reach the registry as Docker does. The agent uses what Docker uses for it:

- the system's certificate authorities;
- those in `/etc/docker/certs.d/<registry>/`, with any client certificate there;
- the daemon's insecure registries, over plain HTTP only if the registry has given no answer over HTTPS during the pull;
- Docker Hub's mirrors from the daemon's configuration, which builds also use, as [Docker Hub mirrors](git-builds.md#docker-hub-mirrors) describes;
- the daemon's proxy, as `docker info` shows it.

Docker's info hides a proxy's password. If the daemon's proxy has one, set the same proxy in the agent's environment with `HTTPS_PROXY` and `NO_PROXY`, or the agent can't read registries and refuses pulls. A daemon without a proxy leaves the agent to its environment's.

With Docker's classic image store, preflight notes that the agent can only watch a pull there. Switch Docker to the containerd image store for exact bounds. With the containerd store, Docker 28 or later is needed; preflight notes an older one.

The agent reads a deployment's images from Docker Hub anonymously unless the deployment gives it credentials, and Docker Hub limits anonymous pulls by IP address. On a busy host, give deployments that use Docker Hub images Docker Hub credentials.

## Optional cross-host networking

Install a signed cross-host-capable agent before preparing private links. In
Servers, expand **Prepare a deployment server** and download the rendered
`astilba-network-prepare.sh` script from `/onboarding/network-prepare.sh`. Inspect
that downloaded script, run `sudo bash astilba-network-prepare.sh --check`, then
apply it with `sudo bash astilba-network-prepare.sh --apply` on a supported Ubuntu
24.04 host. The repository's `network-tools.sh` is a source template, so use the
rendered download. The preparation installs Ubuntu's WireGuard/nft tools, each within a [checked version range](server-onboarding.md),
an `astilba-network` boot-restore service and an agent systemd drop-in allowing
AF_NETLINK. It preserves the other service restrictions and refuses to overwrite
an existing network installation. Restart the agent at an idle point after
preparation; the dashboard still requires separate owner approval of membership,
UDP endpoints, capacity budgets and application grants.

Allow the selected UDP listener through the server's upstream firewall. Servers
need direct UDP reachability; this release has no rendezvous or traffic relay.
Private keys stay in the protected host state directory, sealed to the machine; see [private-link keys](#private-link-keys). Approved private links
survive management outages and are restored on host boot, or by the agent service when it starts if the boot restore couldn't; revocation remains
pending until the affected peers acknowledge it.

Recipe-4 plans require the negotiated `crossHost` capability. A coordinated local
reservation blocks ordinary mutations, updates, local schedules that conflict
with maintenance, and ordinary controller transfer until its exact operation is
completed or reconciled. Inspect it with `astilba-agent inspect-cross-host` while
the service is stopped. Keep the journal and keys intact; no elapsed timeout
releases this reservation. See [cross-host placement and management
recovery](cross-host-placement.md) before transferring an interrupted group.

Coordinated maintenance additionally requires `maintenanceContinuation` from every
participant before creating its parent or reserving a host. Update the controller
and all idle participants before starting maintenance. Agents advertise support
only after opening their local state and negotiating
`Astilba-Agent-Maintenance-Continuation: v1`. An older or restored older controller
cannot introduce a new maintenance command on these agents. Exact commands
already accepted still reconcile locally while management is unavailable.

When an agent resolves a deployment plan, it reports what applying it would change on the
host beyond the environment's own unit: newly published ports, the certificate contact email
and turning on managed egress. It reports them as kinds, not text, so a host cannot word its
own review. It does so only while its controller advertises `Astilba-Agent-Host-Changes: v1`.
Older controllers reject observation members they don't know, so they get the resolution
older agents send. After the agent starts, a report naming host changes waits until
management has answered. The report says it worked out the host changes even when there are
none. A plan that lets an agent change its host needs an owner's review whenever the resolving
report does not say so, because an older agent would apply those changes unreported.
Whether a plan needs an owner's review is kept beside the plan, not
in it, so the plan an agent verifies is unchanged and restoring the previous agent keeps
working.

A host that refuses a managed network change over a range it already uses says why
in its receipt only while its controller advertises `Astilba-Agent-Network-Refusals:
v1`. Older controllers reject receipt members they don't know, so for them the
command ends needing attention, as it did with older agents. After the agent starts,
such a command waits until management has answered. A refusal recorded just before
a controller downgrade reaches the older controller as a plain failure.

Writer resumptions and maintenance completions retain their original commands and
deadlines. Queued consumer resumptions wait for the matching primary resumption to
succeed; cancellation does not discard them. A delayed first delivery passes through
the existing frozen reservation, retained recovery root, selected target, writer
ownership and readiness checks. An uncertain primary holds consumers and reservations
for reconciliation.

## Protected application releases

Agents advertise `safeReleases` only after a controller response includes `Astilba-Agent-Safe-Releases: v1`. Instance-bearing visual plans require that capability at preparation, apply and dispatch; older payloads retain their original names and hashes. [Application releases](application-releases.md) documents eligibility, command uncertainty, cancellation, retention and recovery. The encrypted `releases` journal bucket records switch and drain state alongside the active `units` mapping; existing observations and metrics keep one logical resource per application.

Named output references use the separately negotiated `serviceOutputs` capability (`Astilba-Agent-Service-Outputs: v1`). Update the agent before deploying a specification with custom outputs or named bindings. Existing PostgreSQL bindings remain compatible; see [service connections and catalog](service-catalog.md).

Agents list the PostgreSQL releases they know in `postgresReleases`, negotiated with `Astilba-Agent-Postgres-Releases: v1`, and only then report each restore's `restoreImage`. Management checks a managed database's release against that list when it prepares, applies or sends a plan, a backup or an upgrade; an agent without the list knows only 17.10 and 18.4. Update the agent before running a later release. See [PostgreSQL releases](supported-upgrades.md#postgresql-releases).

Preview-capable agents advertise `previews` after feature negotiation, persist the immutable server reservation and reject commands crossing that boundary. Preview builds use `build-preview` and visual plans use recipe 2, which older agents reject. Cleanup receipts survive controller transfer until acknowledged or consumed by authenticated recovery enrollment. See [Pull-request previews](pull-request-previews.md).

Agents advertise `retirement` after feature negotiation. Its visual `retire` action withdraws one unit's routes without any other ingress change, and removes its containers, networks and schedules, keeping named volumes. It deletes the unit's applied plan and release records; the environment's finished command records are left to the journal's bound, already without their released values. It checks the ownership labels of everything it lists before the first removal and ends in `needs_attention` on any mismatch. It is idempotent. An agent that reconnects after its admission deadline still runs it while its journal holds the unit for that environment: its applied plan, a release, its route set or a deployment it ran, even a failed one. Otherwise it is cancelled unrun, and the owner retries. See [Retiring an environment](environment-retirement.md).

Agents advertise `purge` after feature negotiation. Its visual `purge` action deletes exactly the retained volumes it names for one retired unit. It checks every volume's ownership labels and upgrade retention before deleting any, and ends in `needs_attention` with nothing deleted on a mismatch. It never forces the removal of a volume a container still uses. A volume that is already absent counts as deleted, so it is idempotent. It runs only before its admission deadline; a late purge fails, and the owner purges again. See [Purge](environment-retirement.md#purge).
