# Server and domain onboarding

The Servers page guides preparation, one-use enrollment and capability checks. Supported hosts are Ubuntu 24.04 LTS on amd64 or arm64, with rootful Docker. Workloads continue independently when management is unavailable. Enrollment grants the agent ongoing Docker authority; it does not adopt existing containers or publish an application.

## Prepare before creating an enrollment code

Choose the server role and architecture, then download `/onboarding/bootstrap.sh` from your management origin. Inspect the saved script before running it. `sudo bash astilba-bootstrap.sh --check` only inspects the host; it does not install packages or start services. The manual [agent installation guide](agent.md) remains available for existing or separately prepared hosts.

Apply requires an explicit release digest and independently trusted signing-key fingerprint. The installation operator must distribute that fingerprint through a trusted channel, such as their independently obtained release documentation. The key and fingerprint served by the same management endpoint are useful for comparison, but cannot establish their own authenticity. An operator can compute the SPKI DER fingerprint from their trusted key:

```sh
openssl pkey -pubin -in release-public.pem -outform DER | openssl dgst -sha256
```

An operator can also give `--minimum-version VERSION`, from the same trusted channel as the fingerprint. The bootstrap then refuses, before installing anything, a correctly signed release whose own minimum version is below it. Such a release would let the agent go back to versions the operator wants never to run again. An agent already enforces its own minimum version on every update; this sets one for the first install, which a compromised management could otherwise point at an old release. The dashboard adds the option to the command when you give a version.

The bootstrap checks the key algorithm and fingerprint, detached Ed25519 signature, canonical signed message, protocol, architecture, size and SHA-256 digest before executing the agent. It then compares the compiled identity, including its version, minimum version and source commit, with the signed release. It installs only the key whose fingerprint it checked, re-encoded as a single PEM block, never the served file, which could hold other blocks. Downloads have HTTPS, redirect, timeout and size limits, and each waits up to about five minutes for a host that is failing, printing each failed attempt. Every download happens before any host change, so if one still fails you can run the script again once the cause is resolved.

`--apply` prepares the agent and canonical systemd unit. `--install-runtime` separately permits installing missing Docker Engine/CLI 29.9.2, Compose 5.6.1 and containerd.io 2.4.2 from checksum-pinned official Ubuntu packages. Apt resolves OS dependencies from the host's own package sources with package removal disabled. The Ubuntu packages the host scripts name, nftables here and WireGuard's tools for [cross-host networking](agent.md#optional-cross-host-networking), each have a version range rather than one exact version, because Ubuntu's updates pocket lists only the newest version of each package, so an exact version stops installing when Ubuntu publishes a fix. A version is accepted when it is at or above the oldest known to work and below the next upstream release, which hasn't been checked: nftables from `1.0.9-1ubuntu0.1` up to, but not including, `1.0.10~`, and wireguard-tools from `1.0.20210914-1ubuntu4` up to `1.0.20210915~`. The script takes the version apt itself would install from the package sources in use, so the host's apt pinning still applies and a suite Ubuntu holds back, such as `-proposed`, isn't used. It checks that version against the range with dpkg and installs exactly that version. If it is outside the range, the script stops and names the range it needed. The ranges are in `services/platform/host/ubuntu-packages.sh`, which the served scripts carry inline. All Ubuntu packages are downloaded, into a private directory, before anything is installed, so the host's own package lists are left as they were. Installing waits up to five minutes for dpkg's lock, which a fresh VM's unattended-upgrades often holds for its first minutes. The host's Ubuntu indexes must be current: each its suite and release as asked for, the newest updates and security indexes published in the last week, and the release pocket no older than Ubuntu 24.04. If the host's sources fail, or their Ubuntu indexes aren't current, as when Ubuntu's mirror names stopped resolving on 11 November 2026, the bootstrap tries a short pinned list of Ubuntu archives in turn: independent mirrors, then Canonical's own archive. Apt checks every index and package from them against Ubuntu's archive key, exactly as it checks the host's own sources, and the bootstrap holds them to the same currency rule. It also refuses an index that isn't the Ubuntu suite asked for. The bootstrap says which archive it used. A broken source that the packages don't need, such as a dead third-party repository, doesn't trigger the fallback. If the host's sources deliberately lag, as an internal or snapshot mirror can, `--use-host-package-sources` takes the Ubuntu packages only from them, as they are, with a warning: it skips the currency check and the fallback archives together, and apt checks signatures as the host's own apt configuration requires. Only the command line sets it. The currency check relies on Ubuntu publishing to 24.04's updates and security suites, which ends with its standard support in May 2029; by then the bootstrap needs a later release. Installing the runtime can start Docker and create its networks and firewall rules; see [Docker networking and firewalls](https://docs.docker.com/engine/network/packet-filtering-firewalls/). `--install-backups` adds checksum-pinned Restic 0.19.1. The customer bootstrap installs no compiler, build daemon or registry.

A deployment or combined server also needs `--certificate-contact ADDRESS`. The bootstrap prepares a systemd drop-in passing that address to the agent. Issuance still requires a separately reviewed host-permission plan. Build-only hosts do not require certificate contact. Existing manual overrides continue to work.

The bootstrap refuses existing agent state, incompatible/stopped runtimes and ambiguous partial installations. It does not upgrade or remove an existing runtime, edit SSH settings or replace ingress. A failure preserves installed state and identifies its stage; inspect that state using the manual guide before deciding how to recover. Do not delete the journal to retry.

Once preparation succeeds, create the ten-minute enrollment code. Paste it through the agent's stdin prompt, keeping it out of shell history. Explicitly enable the service afterward. An expired or lost code can be renewed without reinstalling the agent. A code counts only while the owner who created it is still an owner with the same credentials: removing or demoting them, or a password, two-factor or recovery-code change, voids it, and another owner renews it. A hosted workspace whose subscription has lapsed refuses codes until it is renewed; revoking a server still works. The dashboard hides codes on dismissal, workspace change or expiry.

Connection status, role capabilities, certificate contact and workload health are separate observations. Older agents may not report certificate-contact configuration. Resolve missing deployment, build or backup capabilities before using those features.

## Optional generated names

Set `ASTILBA_APPLICATION_DOMAIN` on the management installation to a dedicated application domain, such as `apps.example.net`. It must use a different registrable root from the dashboard/account origin. Leave it empty to disable generated names. Unless the base is on the Public Suffix List, all generated names share one browser site, and hosted installations refuse to start; see [generated application names](hosting.md#generated-application-names). Custom application routes continue to work.

An owner confirms each deployment server's public IPv4 and/or IPv6 address using recent authentication. Addresses are never inferred from the management connection. Each server uses one wildcard:

```text
*.s<SERVER_UUID_WITHOUT_DASHES>.apps.example.net
```

Create an A record for the supplied IPv4 address and/or an AAAA record for IPv6 in any DNS provider. Individual application names contain a stable hash of workspace, environment and application identities, followed by that server domain. They point directly to the customer's server; Astilba does not proxy traffic. Each managed HTTPS route uses an ordinary per-host certificate, without sharing a wildcard private key.

For automatic Cloudflare records, also configure `ASTILBA_DNS_CLOUDFLARE_ZONE` and the token, in a private file named by `ASTILBA_DNS_CLOUDFLARE_TOKEN_FILE` (or, self-hosted, in `ASTILBA_DNS_CLOUDFLARE_TOKEN`; see [secret settings](hosting.md#secret-settings)). Use a token scoped to DNS edit/read for that application zone. Neither setting is required for manual DNS. The adapter uses DNS-only A/AAAA records with a 300-second TTL and an installation/server ownership comment. Do not edit that comment or add competing A/AAAA/CNAME/NS records at the generated wildcard. Foreign records are reported for inspection and never overwritten.

Address approval and its queued reconciliation are transactional. Provider calls run outside database transactions under a per-server lock shared with configuration changes and recovery. Lost mutation responses are reconciled by exact name, type, record ID and ownership marker. A bounded sweep rechecks eligible profiles after fifteen minutes. Provider success is an observed snapshot, with a timestamp; it cannot guarantee future DNS state or propagation. An offline server keeps its records, so running apps are not stranded.

### When automatic records are removed

A record that points at an address nobody vouches for any more is a takeover risk: if the cloud provider gives that address to someone else, they can serve the server's generated names, and any custom domain CNAMEd to them, and get certificates for them. So Astilba removes its records when:

- **The server is revoked.** Revocation also ends the address approval. Renewing or transferring the server afterwards doesn't stop the removal. An owner approves its addresses again before anything is published.
- **Hosted management becomes inactive.** The approval is kept, and the records are published again within a few minutes of management resuming. See [hosting](hosting.md#removing-generated-records).
- **`ASTILBA_APPLICATION_DOMAIN` changes.** The previous domain's records are removed. Owners approve addresses under the new domain.

A server fenced by management recovery keeps its records until an owner reviews it. It is still the workspace's server, and its records are only frozen.

### When an approval is older than DNS

Before publishing, Astilba checks the server's records in the zone against the approval. It stops, and the approval ends, when DNS shows the records changed after the addresses were approved:

- **A record of ours holds another address and was changed more than two and a half minutes after the approval.** This happens when management is restored from a backup taken before the owner moved the server. Republishing the backup's addresses could point the server's names at an address someone else now holds. A change within the first two and a half minutes is a job's request landing late; Astilba puts the approved address back.
- **A record Astilba last saw is gone, and Astilba didn't delete it.** This happens when management is restored from a backup taken before the owner removed an address or revoked the server, as long as Astilba had published the record when the backup was taken. A backup taken before a server's records were first published, or published again after its approval ended or its base changed, or while hosted management was inactive, holds no record to miss. Restoring it publishes its approved addresses unless DNS shows a newer record at the name. It also happens when someone deletes the record by hand in Cloudflare: Astilba asks for a new approval rather than recreating it.

The server's DNS state becomes `review_required` with a note saying why, and Astilba publishes nothing for the server until an owner checks its addresses and approves them again. Within five minutes the zone comparison also removes the records changed after the approval, unless so many go at once that the removal is held for the operator. See [hosting](hosting.md#records-the-database-has-lost). A record still holding an approved address is left in place. Approving again starts afresh: Astilba then publishes the new approval's addresses, whether or not the records it last saw are still there.

The same check runs before a hosted workspace's records are removed because its management is inactive, since they are published again when management resumes.

The database can also lose track of records it made: a restore from an older backup forgets everything after it, and a crash or a request that lands late can leave a record behind. Every five minutes, and at startup, management lists the zone's records carrying this installation's ownership comment and removes those nothing in the database backs. See [hosting](hosting.md#records-the-database-has-lost).

Before Astilba asks the provider to create anything, it records the name in the database. Removal lists that exact name and deletes only A/AAAA records carrying this installation's and server's ownership comment. Records anyone else created at the name, including another installation's, are left alone. Each deletion is written to an audit table before it is sent and confirmed once the provider lists the record as gone. A failed or interrupted removal keeps its database row, and is retried within about a minute until it succeeds, including after a restart.

With manual DNS, Astilba creates nothing and so removes nothing: delete the server's A/AAAA records yourself when you revoke it.

After removal, generated names stop resolving. A revoked host keeps any certificates it already has until they expire, but it can't renew them, and nobody can get new ones for those names. Server IDs are never reused, so no later server is given the same names.

Management recovery retains addresses but invalidates external DNS authority and pending jobs. Completing agent transfer does not restore that authority. An owner must review and approve the addresses again. Workspace transfer excludes installation-local DNS profiles, provider ownership and credentials while preserving explicit route strings. Review/reconfigure generated names at the destination; names are not silently rewritten in source files.

## Attach a route or custom domain

In a visual environment, open “Generate an application domain”, choose a saved web service, deployment server and app port, then prepare the name. Inspect it and stage the route. Save the revision and use the normal plan/apply workflow. Requesting a name does not save a draft or grant ingress authority. Changing placement requires explicit regeneration; the API rejects a generated hostname belonging to another workspace, environment, app or server. Automation draft writes and deployment planning enforce the same namespace boundary.

For your own hostname, create an A/AAAA record pointing to the server, or a CNAME to an existing generated application hostname. Stage an HTTP route for that name and review deployment as usual. Compose environments keep their files authoritative: edit the route in the source and follow the existing save/merge workflow.

The Servers page can compare a hostname's DNS answers with approved server addresses. This is a bounded DNS lookup, without management-side HTTP fetching. A match is not ownership verification or a successful TLS/application probe. CDN/proxy answers are unverified. Use application health and the server's certificate/ingress diagnostics separately; managed HTTP certificates need publicly reachable ports 80 and 443.

## Acceptance checks

`make verify` covers namespace validation, real PostgreSQL/API and queue/recovery behavior, and Chromium/WebKit journeys. Provider tests use the actual HTTP boundary with a disposable DNS fixture, including lost creates, lost and failed deletions, and foreign records; they are not a live Cloudflare DNS pass.

The native host CI jobs additionally run `TestBootstrapOnDisposableHost` on amd64 and arm64 before the existing host suites. Its destructive preparation accepts only an explicitly owned fresh VM or a GitHub-hosted disposable runner whose runtime has no workloads, volumes or custom networks. It tests check-only behavior, invalid signed releases, fresh pinned installation, contact configuration, service startup remaining explicit and refusal to overwrite agent state. Its lanes divide the Ubuntu package paths between them: a fallback archive with the runner's archives blocked, the runner's own sources, and nothing to download; see [continuous integration](continuous-integration.md#ubuntu-archive). Never run that fixture on an existing deployment host.

For pull-request previews, reserve a fresh Deployment and build host as **Preview-only** when creating it. Reservation is immutable; initial enrollment refuses existing containers. Keep it off production private networks. Ordinary workloads and preview commands cannot cross this boundary. See [Pull-request previews](pull-request-previews.md).
