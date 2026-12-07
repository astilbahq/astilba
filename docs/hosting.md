# Hosted beta and self-hosted installations

The hosted service and a self-hosted installation run the same Go executable,
dashboard and agent protocol. Billing only controls admission to the hosted
management service. It does not unlock application features on self-hosted
installations. Customer hosts keep running their containers and installed backup
schedules when management is unavailable.

The beta is invitation-only. Before admitting customers, the operator must set a
monthly workspace price, a server allowance, a cohort limit and asynchronous
support hours. The repository does not supply a live price or promise service
availability. Support covers the management service; customers operate their
servers, application code and backup destinations.

## Portable installation

Build the exact revision you intend to run, with its corresponding source and
licence notices:

```sh
docker build --build-arg SOURCE_REVISION="$(git rev-parse HEAD)" -t astilba:local .
```

The image runs as UID/GID 65532, includes its dashboard and source notice, and
contains no Node runtime. It needs a PostgreSQL database, a stable wrapping keyring,
and an HTTPS origin. It does not need access to a Docker socket. Application
builds and deployments run on enrolled agents.

Use [the Compose example](../services/platform/compose.example.yaml), or run the
same image under your preferred container supervisor. Supply each credential as a
private file, as [secret settings](#secret-settings) describes, and the rest of the
configuration through an owner-only environment file outside source control:

| Setting | Meaning |
| --- | --- |
| `ASTILBA_DATABASE_URL_FILE` | File holding the PostgreSQL connection URL; use verified TLS for a remote database. Self-hosted installations can set the URL itself in `ASTILBA_DATABASE_URL` instead. |
| `ASTILBA_KEYRING` | Path to a mounted owner-only keyring, readable by UID 65532. |
| `ASTILBA_INSTALLATION_ID` | The installation's ID, which `astilba custody status` shows after `astilba migrate`. Required when hosted, and recommended everywhere: a database that belongs to another installation is then refused. See [key custody](#key-custody). |
| `ASTILBA_KEY_BACKEND` | Optional. The key service keys are read from: `file`, the keyring file, is the default; `transit` is OpenBao or Vault Transit, set up as [key custody with Transit](key-custody-transit.md) describes. |
| `ASTILBA_ORIGIN` | Exact public HTTPS origin, without a path or trailing slash. |
| `ASTILBA_LISTEN` | Listener, normally `0.0.0.0:8080` inside the container. |
| `ASTILBA_DATABASE_POOL_SIZE` | Optional. Connections each process may hold, 4 to 1000. Defaults to 12. See [database connections](#database-connections). |
| `ASTILBA_TROUBLESHOOTING` | Optional. `single-instance` declares that one instance serves this installation, which [interactive troubleshooting](interactive-troubleshooting.md) requires. Off by default. |
| `ASTILBA_AGENT_FORK_FENCING` | Optional `true` or `false` (default). With `true`, proof that a second copy of an agent uses a server's key also clears that server's credential, stopping both copies until it is enrolled again. Either way it raises an identity conflict alert. See [the agent's key](agent.md#identity-conflicts). |
| `ASTILBA_APPLICATION_DOMAIN` | Optional. Base domain for generated application names; empty turns them off. Hosted installations need it on the Public Suffix List. See [generated application names](#generated-application-names). |
| `ASTILBA_TRUSTED_PROXIES` | Optional comma-separated proxy IP CIDRs, for example `192.0.2.10/32,2001:db8::10/128`. Empty by default; forwarding headers are then ignored. |
| `ASTILBA_SMTP_ADDRESS`, `ASTILBA_SMTP_MODE`, `ASTILBA_SMTP_FROM` | SMTP delivery settings. Use `tls` or `starttls` outside local development. |
| `ASTILBA_SMTP_USERNAME`, `ASTILBA_SMTP_PASSWORD_FILE` | Optional SMTP credentials: the username, and a file holding the password. Set both or neither. |

Generate the keyring once with `astilba keygen --out /private/keyring.json` in a
private writable directory, then mount it read-only for normal operation. Preserve
that keyring across container replacement. Creating a new one does not recover
previously encrypted data.

1. Provision an empty PostgreSQL database and the keyring. Do not expose the database publicly.
2. With the same image and configuration as the server, run `astilba migrate`.
   Migrations are explicit; normal startup refuses an incompatible schema. Then run
   `astilba custody status` and set `ASTILBA_INSTALLATION_ID` to the installation ID it shows.
3. Run `astilba bootstrap --email owner@example.com --name Owner --workspace Personal`.
   Provide the password on stdin or with `--password-file` pointing to an owner-only file.
4. Configure an HTTPS reverse proxy for the public origin, forwarding to the
   loopback-bound management port. Forward request bodies and streaming responses;
   permit at least 35 seconds for agent long polls. Use a certificate trusted by
   browsers and enrolled agents. Keep the upstream port private, and set
   [per-address limits](#per-address-limits-at-the-reverse-proxy).
5. Start `astilba serve` and sign in. The workspace starts requiring two-factor
   authentication, as every new workspace does, so the dashboard guides you through
   setting it up and saving recovery codes; until then you can look around but not
   change anything, including the requirement itself. Configure SMTP before inviting
   other users or relying on password recovery.
6. Follow [agent installation](agent.md), then exercise a deployment and restore
   on disposable infrastructure before admitting customer workloads.

To move to a newer version later, follow [upgrading management](management-upgrades.md).

### Secret settings

These settings hold credentials. Each can be set in its variable or in a file that its `_FILE`
variable names. Prefer the file: anything that can read management's environment, such as a
process listing, a crash report or `docker inspect`, then finds no credential.

| Setting | File form | Holds |
| --- | --- | --- |
| `ASTILBA_DATABASE_URL` | `ASTILBA_DATABASE_URL_FILE` | The PostgreSQL connection URL, with its password. |
| `ASTILBA_DNS_CLOUDFLARE_TOKEN` | `ASTILBA_DNS_CLOUDFLARE_TOKEN_FILE` | The Cloudflare token for [generated application names](#generated-application-names). |
| `ASTILBA_SMTP_PASSWORD` | `ASTILBA_SMTP_PASSWORD_FILE` | The SMTP password. |
| `ASTILBA_STRIPE_SECRET` | `ASTILBA_STRIPE_SECRET_FILE` | The Stripe secret key, read only when hosted. See [hosted admission and billing](#hosted-admission-and-billing). |
| `ASTILBA_STRIPE_WEBHOOK_SECRET` | `ASTILBA_STRIPE_WEBHOOK_SECRET_FILE` | The Stripe webhook signing secret, read only when hosted. |
| `ASTILBA_GITHUB_APP_CLIENT_SECRET` | `ASTILBA_GITHUB_APP_CLIENT_SECRET_FILE` | The [GitHub App](git-builds.md)'s client secret. |
| `ASTILBA_GITHUB_APP_WEBHOOK_SECRET` | `ASTILBA_GITHUB_APP_WEBHOOK_SECRET_FILE` | The GitHub App's webhook secret. |
| `ASTILBA_GITHUB_APP_PRIVATE_KEY` | `ASTILBA_GITHUB_APP_PRIVATE_KEY_FILE` | The GitHub App's private key, as PEM. |

Setting both forms of one setting stops management from starting. With `ASTILBA_HOSTED=true`,
management reads only the files: a credential in the environment stops it from starting, and the
error names the setting and its file form. Hosting also refuses `PGPASSWORD` and `PGSSLPASSWORD`,
which the PostgreSQL driver reads by itself; put the password in the URL in
`ASTILBA_DATABASE_URL_FILE` instead. Every command checks this, not only `astilba serve`, so give
`astilba migrate` and the other commands the same files.

A file must be:

- a regular file, or a symbolic link to one;
- readable and writable only by its owner, mode `0400` or `0600`. A file that its group or
  anyone else can read is refused, as the keyring is, so a secret volume that grants access by
  group, as Kubernetes does with `fsGroup`, is refused too. Management checks the mode, not the
  owner: make the owner the user management runs as, UID 65532 in the image, or it cannot read
  the file;
- at most 64 KiB, and not empty.

One trailing newline, `\n` or `\r\n`, is removed, so a file written by an editor or by `echo`
works. Nothing else is trimmed. Apart from the PEM key, a value must be one line, so a second
line or a stray newline is refused, not sent to the provider. Errors name the setting, never the
value or the file's contents.

The [Compose example](../services/platform/compose.example.yaml) mounts each credential as a
Compose secret. Compose mounts a file secret as the file itself, so its owner and mode on the
host are what management checks.

### Key custody

Workspace keys are wrapped by the keyring file, or by OpenBao or Vault Transit keys that never
leave the key service, which records each use in its own audit log. See [key custody with
Transit](key-custody-transit.md) for the second.

The keyring is a file. Management doesn't read a keyring from its environment, where anything
that can read the environment would find it beside the database URL. `ASTILBA_KEYRING_JSON` was
removed, and setting it stops management from starting.

Each installation has an ID, made by `astilba migrate`, which every key wrapping is bound to.
`astilba custody status` shows it. Set `ASTILBA_INSTALLATION_ID` to it: then a database that
belongs to another installation is refused, such as a copy restored for testing. A restore of the
same installation keeps its ID.

Every command that uses keys checks them before it starts:

- the first start registers its key backend, and wraps a canary under each key class. If the
  database already holds values sealed under the keyring, as after upgrading or restoring a backup
  from before canaries, it first opens one of each kind, recorded once for the installation as a
  rewrap is, and refuses a keyring that cannot;
- later starts open the canaries, so a keyring other than the installation's is refused, as is a
  database whose installation ID was changed;
- a refused start is recorded, with its cause.

`astilba custody` reports on and changes the installation's keys. Each change it makes is
recorded in the installation's key history. The history holds the operator's name and reason. The
[secret access record](#operational-bounds-and-retention) of a run is one for the whole
installation and names only the run.
`--operator` can be a role, such as `on-call`, rather than a person. Every event is kept, but its
operator and reason are blanked once it is older than the secret access retention period, 400
days by default. A database trigger refuses any other change to an event, and its removal. That
is defence in depth against mistakes, not proof against whoever owns the database, who can
remove the trigger.

| Command | What it does |
| --- | --- |
| `astilba custody status [--as-operator]` | Shows the installation ID and whether it is pinned, the key backend, each canary, the custody stage, how many workspaces have keys, how many values are still sealed under the keyring, how many values recording stage 4 reads, and any pending work. It changes nothing. With a [Transit](key-custody-transit.md) backend, add `--as-operator` when it runs with the operator's credentials. |
| `astilba custody history [--limit 50]` | Lists the installation's key events, the most recently recorded first. |
| `astilba custody rewrap --operator <name or role> [--reason <text>]` | Wraps every stored value's key, the canaries, and every workspace, installation and token key under the newest key: the keyring's active key, or with [Transit](key-custody-transit.md) each class's newest key version, rewrapped inside the key service. It records its start and finish. See [rotating the keyring](../services/platform/README.md#rotating-the-keyring). |
| `astilba custody init-transit --dev --address <URL> --token-file <file> --out <dir>` | Sets up a local OpenBao dev server for the local stack's `--custody openbao` profile. It refuses anything but `--dev`, a loopback address, and a server whose cluster is named `astilba-dev`, as the local stack's is; set up a real key service as [key custody with Transit](key-custody-transit.md) describes. |
| `astilba custody init-keys` | Creates the keys that workspaces and the installation don't have yet, as `serve` does in the background, and waits until none are missing. It is safe to run beside running instances. |
| `astilba custody convert --operator <name or role> [--reason <text>]` | Moves every value still sealed under the keyring onto its workspace's key, or a second factor onto the installation key, and records custody stage 4 once none is left. See [converting values](#converting-values). |

With Transit, `rewrap` and `convert` run with the operator's credentials, and `init-keys` with serving's; started with the other identity's, they are refused.

`custody status` lists a command that recorded a start and no finish, unless a run of it that
started since has succeeded: it stopped part way, or is running. The custody stage counts how far the installation
has moved through key custody changes. `astilba migrate`, and every other command, refuses a
release more than one stage ahead of the installation, so a release that starts a stage says so
in its notes.

#### Workspace keys

Each workspace has a key of its own. The installation has an installation key, for second
factors, and token keys, for the device and password reset tokens management issues to itself.
Each key is random and is stored only wrapped: once for each purpose it serves, such as sealing
or delivering, under the backend's key for that purpose's class. A key check value stored beside
it shows whether a wrapping opens to the right key before any value is opened with it.

By custody stage 2 every key exists, and values sealed under them open; a new installation makes
its keys when it first starts. From stage 3, every new value is sealed under its workspace's key,
or a second factor under the installation key, and tokens are issued under a token key. Values
stored before then stay under the keyring until [converted](#converting-values), which completes
stage 4. From stage 5, a release also opens values sealed under an environment's own key, which
that key's workspace key wraps, and a stage 5 release records stage 5 when it starts. This
release seals each environment's secret values under the environment's key, made when its first
value is saved, so that purging the environment destroys the key and every copy of them with it.
Backup policy credentials stay under the workspace's key, so the environment's backups that
purging keeps can still be restored. It seals under environment keys only while every instance
seen in the last five minutes runs a stage 5 release or later; beside an older one, values stay
under their workspace's key until converted. Converting them completes stage 6. This release needs stage 5:
`migrate`, `serve` and every other command refuse it on an installation that hasn't completed
stage 5, so run the stage 5 release until `custody status` shows stage 5 first. Going back to a
stage 5 release is a redeploy: it opens everything this one seals. Going back further needs the
backup taken before upgrading to this release, since an earlier release cannot open values under
environment keys, so never run one beside this one.

- **New workspaces** get their key in the transaction that creates them.
- **Existing workspaces** without a key, such as one created by an earlier release after a
  rollback, get theirs from `serve`, in the background, which also creates any missing
  installation and token keys. Its log shows progress, and so does `custody status`; `custody
  init-keys` does the same work in the foreground. Until a workspace has its key, saving a value
  in it is refused as temporarily busy, and the refusal starts the job at once; everything else
  works, and other workspaces save as usual. The job's log and `custody status` show how many
  workspaces have keys.
- **Saving a value** holds the key it is sealed under until the value is stored, so the key stays
  the one new values are sealed under in the meantime.
- **Recovery** moves each value it restores onto the workspace's current key, keeping the value
  itself.
- **Rewrap** wraps every key again, and leaves values sealed under them as they are.
- **Recovery checkpoints** taken before a value's key moved still merge: recovery compares a
  stored value by its data, which moving its key keeps. A release before this one compares the
  stored bytes instead, so after rolling back to one, a checkpoint older than the latest rewrap or
  key move no longer merges.
- **Deleting a workspace** deletes its keys, so nothing sealed under them opens again.
- **Token keys** stay in each instance's memory. Instances look for new ones every minute, and
  record which they hold. Tokens are issued under a token key only once every instance seen in the
  last five minutes holds it, and under the keyring until then. An instance that starts loads
  every token key before it serves.

Database triggers let a key's state move only forward, keep the seal wrapping only for the key
new values are sealed under, and refuse to delete a key except with its workspace. As with key
events, that guards against mistakes, not against whoever owns the database.

The served `/source/NOTICE.txt` identifies the corresponding source. Keep the
matching source archive available with every distributed or hosted version.

#### Converting values

Once every instance runs this release, and five minutes after the last older one stopped, run
`custody convert` once, at a quiet time:

```sh
docker compose run --rm --no-deps platform custody convert --operator "$(whoami)"
```

With Transit, give the command the operator's credentials rather than serving's, as for
`custody rewrap`.

- It moves each value still sealed under the keyring onto its workspace's key, each secret value
  onto its environment's key, and a second factor onto the installation key. Only the value's key is wrapped again; the value itself is kept, so recovery
  data captured before still matches it.
- It works in batches, one workspace at a time, and is safe to stop, run again, or run beside
  running instances. A value saved while it runs is kept, and the next run converts it if it needs
  to be. A workspace another run is converting, or that has no key to move onto yet, is skipped
  and named.
- Recovery checkpoints are never converted, since hosts hold them bound to their exact bytes.
  They keep opening with the keyring, as do tokens issued before stage 3 until they expire, so
  keep the keyring.
- It records custody stage 6 once no value is sealed under the keyring, every environment's
  values are under its own key, and every instance seen in the last five minutes runs a stage 6
  release or later. Stage 6 can stop being true: an instance of a stage 5 release, such as after
  rolling back and forward again, stores environment values under their workspace's key. An
  instance of this release that sees one running since stage 6 was recorded, or finds such values
  when it starts, records stage 5 again and logs it; run `custody convert` again to move them. An instance counts as seen until five
  minutes after it stops, so a run sooner than that finishes the values and says to run it again.
  For the last check it waits for a running rewrap, then holds the tables that store values
  against writes while it reads every stored value; `custody status` shows how many there are.
  Saving a value, signing in with a second factor and changing an integration wait meanwhile: in
  testing, the check read 100,000 values in about 15 ms and a million in about 60 ms with the
  tables in memory, and reading them from disk takes longer. It takes the tables one at a time and
  waits at most two seconds for each, while writers to the tables it already holds wait too. If a
  wait runs out, it lets go of every table, tries twice more, then stops without recording the
  stage; run it again at a quieter time.
- It exits non-zero unless nothing is left to convert and stage 6 is recorded, and says what is
  left.
- Rolling back after it, to a stage 5 release, needs no restore: that release opens converted
  values.
- An instance of a release before stage 3 that starts afterwards can still store a value under
  the keyring. `custody status` counts such values by kind; run `custody convert` again to move
  them. A later release that stops reading the keyring checks again first.

The key history records each run, with the operator and reason, and each batch it stored. Each
workspace with a value to convert gets an access record, which names the run, not the operator.

### Database connections

Each `astilba serve` process holds up to `ASTILBA_DATABASE_POOL_SIZE` connections,
plus one for the job listener. The default of 12 suits a database about a millisecond
away and most self-hosted installations need not change it.

**Size it from the round trip.** Every query holds a connection for at least one round
trip between the service and PostgreSQL, so a pool carries about pool size ÷ round
trip queries a second. An idle server's agent makes about 3.4. To keep about a third
of the pool spare:

```text
pool size = servers x round trip in milliseconds / 200
```

So the default suits about 800 servers at 3 ms and 480 at 5 ms. Use 130 in place of 200
if servers deploy about hourly. Measure the round trip from where the service runs.
The [capacity measurement](../experiments/fleet-capacity/RESULTS.md#a-configurable-pool)
tested this up to a pool of 24 at about 3.5 ms and up to 2,000 servers, on a local VM
with a simulated network rather than a managed database.

**Stay within PostgreSQL's limit.** Budget the whole pool: at 100 servers a pool of 12
had already opened nearly all its connections. Count every process that can run at once, including the overlap
during a rolling replacement, and leave room for migrations, one-off commands and
your own monitoring:

```text
processes x (pool size + 1) + other clients <= max_connections - superuser_reserved_connections - reserved_connections
```

A `CONNECTION LIMIT` on the role or database also applies, and is the lower bound if it
is smaller. `astilba serve` refuses to start if one process alone could never fit within
any of these, but it cannot see other processes or clients. PostgreSQL's `max_connections` is usually 100 and changing it requires a restart; a
small managed instance may set it lower, so check yours.

**JIT compilation is off.** Each process sets `jit = off` on every connection in its
pool. Its queries are short and transactional, and PostgreSQL's JIT, on by default where
it is built in, spends hundreds of milliseconds compiling any query whose estimate passes
`jit_above_cost`, against a few milliseconds of work. It is an ordinary `SET` once a
connection opens, so a session pooler needs no setting for it.

**Do not make it larger than you need.** When the pool is too small, work queues in the
service, which is bounded and visible. When the total passes a limit, new connections
fail outright. Measured under idle polling, each connection had added about 4 to 6 MiB
of PostgreSQL private memory after ten minutes, still rising slowly on larger pools. A
pool of 48 also appeared to use more database CPU than a pool of 4 for the same queries,
though one pair of runs on a shared host cannot say how much. Past the point where PostgreSQL's CPUs are busy,
more active connections reduce throughput rather than add to it
([PostgreSQL wiki](https://wiki.postgresql.org/wiki/Number_Of_Database_Connections)).
The minimum of 4 leaves no room to spare: the four background job workers can hold all
of them while an application DNS provider is slow.

**Connections must keep their session.** Job notifications use `LISTEN`, and offline
recovery relies on a session advisory lock on each connection. Connect directly or
through session pooling, not transaction pooling. Set the size with this setting, not
`pool_max_conns` in `ASTILBA_DATABASE_URL`, which the startup schema check sends to
PostgreSQL as an unknown setting and fails.

**Reading the log.** Each process logs one line a minute, with counts for that minute:

```text
INFO database pool size=12 open=12 inUse=7 acquires=117621 waited=4366 waitSeconds=3.08 canceled=0
```

Divide `waitSeconds` by `acquires` for the mean wait for a connection. With a third of
the pool spare it was usually under 3 ms, near the limit 2 to 12 ms, and past it over
400 ms with `waited` equal to `acquires`. The share that `waited` alone is a poor signal,
since a pool of 4 waited half the time with a third spare. `canceled` alone is too,
because it also counts queries started after their client disconnected, however idle the
pool. The line becomes a warning when the mean wait passes 50 ms, or when `canceled`
exceeds `acquires`, as it does when the pool is too stuck to complete work. If warnings
persist, raise the pool size or check that PostgreSQL itself has not slowed down, because
a slower database fills a pool of any size.

**Upgrading.** Earlier versions used the larger of 4 and the host's CPU count. A host with
fewer than 12 CPUs now opens more connections, so recheck the budget above. A host with
more than 12 opens fewer, so set the size if it carries many servers.

### Client addresses behind a reverse proxy

Set `ASTILBA_TRUSTED_PROXIES` to the source addresses of your proxies **as seen by
the Go listener**, including each trusted hop when proxies are chained. Use the
narrowest CIDRs available. Do not trust all addresses or a shared container subnet
that includes untrusted workloads. Keep the upstream port reachable only by your
proxy; NAT or a published container port can make unrelated connections appear
to come from one trusted gateway.

The public edge must overwrite `X-Forwarded-For` with its client's address, or
append the actual connecting address to any existing value. Every subsequent
trusted proxy must append its own incoming peer. Astilba walks this list from
right to left, starting at the TCP peer, and stops at the first untrusted address.
User-supplied entries further left cannot select a different authentication
budget. A missing or malformed trusted chain falls back to the TCP peer. Invalid
CIDR configuration stops startup. `Forwarded`, `X-Real-IP` and `CF-Connecting-IP`
are not alternative sources at the Go listener.

For example, a proxy connecting directly from IPv4 loopback uses
`ASTILBA_TRUSTED_PROXIES=127.0.0.1/32`. A containerized proxy will usually have a
different source address; do not copy this example without checking the network.
With no configured proxies, direct-host requests continue to use their TCP peer.
Clients sharing a real public IP still share an IP budget. See
[sign-in under attack](#sign-in-under-attack) for how the budgets work together.

### Sign-in under attack

Astilba applies these limits itself, in PostgreSQL, so they hold across replicas. Each is
per 15 minutes and counts only attempts that reach a password check. A refused attempt costs
nothing.

| Who | Limit |
| --- | --- |
| Each IPv4 address or IPv6 /64 | 50 sign-in attempts |
| Each IPv6 /48 | 200 sign-in attempts |
| One account from one address | 5 attempts |
| One account from all addresses | 10 attempts |
| A browser that has signed in to the account before | 5 attempts, on its own budget |
| One account from all such browsers | 20 attempts, correct or not |

A successful sign-in from a new browser clears that account's shared limit and the one for its
own address. A browser that completes sign-in, including any second factor, holds a cookie sent
only to the sign-in path. The cookie names no account and lasts 90 days from its last sign-in. It
stops counting when anything ends the account's sessions, such as a password change, turning
two-factor authentication on or off, or using or regenerating recovery codes. A browser holds
one, for the account it signed in to last. The cookie skips no check, and
an attacker without it cannot spend its budget, so guessing at an account does not lock its owner
out of the browser they last used for it.

Someone on another browser is refused while the account's limit of 10 is spent, which takes two
addresses and the email address. Password reset keeps working during an attack: anyone can make
Astilba send the link, up to 3 times per 15 minutes per email, and a request beyond that is
answered as usual and sends nothing. A delivery that fails does not count, and a request for an
email with no account counts for nothing. Each link replaces the one before, so use the newest.
Completing a reset clears the shared limit and makes that browser a known one.

With two-factor authentication, an account takes 5 codes in 5 minutes at sign-in. Wrong
authenticator codes also spend a daily allowance of 20, which confirming identity in a signed-in
session shares. Signing in again does not restart it. Once it is spent, authenticator codes are
refused on every browser until the day's window ends, even a right one. Recovery codes are still
accepted, so the holder can sign in with one, which also ends every other session. Turning
two-factor authentication off with a recovery code and enrolling again, or the operator's
`astilba reset-mfa` followed by enrolling, starts a new allowance. Someone spending the allowance
at sign-in knows the password, so the holder should reset it. Someone spending it by confirming
identity holds one of the account's sessions, which the recovery code ends.

There is no installation-wide limit, because anyone could spend it to refuse everyone. Trying a
password across many accounts is bounded by each account's limit, each address's limit and how
fast a replica can hash.

Each replica runs two password hashes at once, and one IPv4 address or IPv6 /48 runs one at a
time. It can have four requests in progress, and more are refused at once. Others wait up to 5
seconds, with up to 32 waiting. Browsers with the cookie, valid links and signed-in users have
their own queue, which goes first. A request that cannot be served gets a 503 with
`Retry-After: 5` and spends no attempts.

Your proxy needs to do three things for this to hold:

- **Limit requests per address.** The [general limits](#per-address-limits-at-the-reverse-proxy)
  are enough: an address that has spent its limits is refused after one database read and never
  waits for a hash. Those reads are what the proxy's limit bounds.
- **Group IPv6 clients.** Traefik counts each IPv6 address separately unless you set
  `sourceCriterion.ipStrategy.ipv6Subnet: 64`. nginx's `$binary_remote_addr` also counts each
  address and has no such setting, so a client with a /64 is not limited by it; if that matters,
  group addresses at a firewall or CDN in front of nginx, or do not publish an IPv6 address.
  Astilba's own limits group IPv6 at /64 either way, and sign-in and reset requests also at /48.
- **Pass on the client's address**, as [described above](#client-addresses-behind-a-reverse-proxy).
  Without it every client shares one address's limits, so one guesser refuses everyone, and only
  one hash runs at a time for people without the cookie.

No per-address limit stops a flood from hundreds of addresses, each staying within its limits.
That delays or refuses sign-in on browsers without the cookie, with a 503, for as long as it
runs, while live sessions and known browsers keep working. Stop it upstream, with a CDN or
firewall that can challenge or block that traffic.

An account holder locked out by a lost authenticator, or by one someone else enrolled, needs the
operator's `astilba reset-mfa`. See [account takeover or lost authenticator](incident-response.md#account-takeover-or-lost-authenticator).

### When password reset mail fails

A reset request answers the same way for every email and sends its mail afterwards, in a
background job, so its response cannot show whether an account exists. That also means the
person asking is never told about a failed send. They see "a password reset link will arrive
shortly", and then no mail arrives.

Astilba retries for about 15 minutes, starting after 15 seconds and at most 5 minutes apart. A
request waiting in the queue or being retried survives a restart. Any earlier link keeps working
until a new one has been accepted by the relay, and a send the relay refuses or that never reached
it does not count towards the limit of 3. A send the relay read but never answered does count,
because that mail may still arrive. No mail goes out for a request more than 15 minutes old, so
mail never arrives hours later, and the person has to ask again. A retry is also dropped if a
newer link has gone out by then, so it cannot replace a link someone is using. Should the account's
password have changed in the meantime, though, a retry still sends a link, as a new request would.

Only you can see the failure, in the server log, and no log line names the email:

| Log message | Level | Meaning |
| --- | --- | --- |
| `password reset mail could not be sent` | warning | One attempt failed and will be retried. |
| `password reset mail could not be prepared` | warning | The database stopped one attempt before sending, and it will be retried. |
| `password reset mail abandoned` | error | The request ran out of time, so whoever asked got no mail. It appears at the next attempt, normally within 20 minutes of the request. |
| `password reset link could not be saved after sending` | error | Mail went out with a link that does not work. A retry sends another, unless the limit of 3 is spent. |
| `password reset charge could not be refunded` | error | That email can send fewer links until its 15 minutes end. |
| `password reset request could not be opened` | error | The request cannot be read, for example because its key was removed, so it was dropped. |
| `password reset request could not be queued` | warning | The request was lost before it was queued, though it was answered as usual. |

Without SMTP, every request for an account ends in `password reset mail abandoned`. A request for
an email with no account logs nothing, so test with a real account. If the server is killed during
a send rather than stopped, Astilba finds that request a few minutes later and tries it again, as
after a failed attempt, and the attempt that was cut off counts towards the limit until its 15
minutes end. Asking again works straight away, because each request is its own job. A flood of requests from thousands of addresses can
delay this mail, and requests that wait over 15 minutes are dropped. Deployments and other
background work have their own queue and are not delayed by it.

### Per-address limits at the reverse proxy

Limit connections and requests per client address at your proxy, on every path. Astilba
has its own budgets for sign-in, password reset, invitation, signup and enrollment attempts
and for a few signed-in actions, which proxy settings do not change: for example, 30
enrollments per address every 2 minutes. Nothing else limits general requests, before or
after sign-in.

Give `/agent/` its own, larger limits. A host holds a long poll while idle and makes about 4
requests a second while running an operation, and refusing an agent can delay or cancel its
work. Enrollment stays on the general limits, because each attempt writes to the database
before its credential is checked. So do downloads under `/agent-artifacts/`, which serve
large files without a credential. A refused download leaves that update waiting for you to
retry it on the host, so update hosts that share an address a few at a time.

These values are starting points, not measurements. Requests over them get a 429, so raise
them if many people, or more than about 20 hosts, share a public address. The request limits
count arrivals. The connection limits count requests in progress: a WebSocket counts for as
long as it stays open, and over HTTP/2 each concurrent request of a dashboard page counts
separately. They do not count connections that have not finished their headers, so also keep
nginx's `worker_connections` above the total you expect, allowing two for each proxied
request.

nginx, where a location's limits replace the server block's:

```nginx
limit_conn_zone $binary_remote_addr zone=astilba_connections:10m;
limit_conn_zone $binary_remote_addr zone=astilba_agent_connections:10m;
limit_req_zone $binary_remote_addr zone=astilba_requests:10m rate=20r/s;
limit_req_zone $binary_remote_addr zone=astilba_agent_requests:10m rate=100r/s;

server {
    # Add these to your existing server block.
    limit_conn_status 429;
    limit_req_status 429;
    limit_conn astilba_connections 64;
    limit_req zone=astilba_requests burst=100 nodelay;

    location /agent/ {
        # Repeat the proxy settings of your main location here.
        limit_conn astilba_agent_connections 256;
        limit_req zone=astilba_agent_requests burst=200 nodelay;
    }

    # Keeps the server block's limits.
    location = /agent/v1/enroll {
        # Repeat the proxy settings of your main location here.
    }
}
```

Traefik, with three routers that share a service, entry points and TLS:

- your main router, with `astilba-connections` and `astilba-requests`;
- ``Host(`platform.example.com`) && Path(`/agent/v1/enroll`)``, with the same two;
- ``Host(`platform.example.com`) && PathPrefix(`/agent/`)``, with the `astilba-agent-` pair.

Keep `Host` in both rules: Traefik prefers the longest rule, so without it your main router
takes these requests.

```yaml
http:
  middlewares:
    astilba-connections:
      inFlightReq:
        amount: 64
        sourceCriterion:
          ipStrategy:
            depth: 0
    astilba-requests:
      rateLimit:
        average: 20
        period: 1s
        burst: 100
    astilba-agent-connections:
      inFlightReq:
        amount: 256
        sourceCriterion:
          ipStrategy:
            depth: 0
    astilba-agent-requests:
      rateLimit:
        average: 100
        period: 1s
        burst: 200
```

Caddy has no per-address limit without a plugin, so use one, or set the limits at a
firewall or load balancer in front of it.

Both examples count the address that connected to the proxy. If another proxy or CDN sits
in front, they would count everyone as one client. Have nginx take the client address from
its trusted hops with the `realip` module and `set_real_ip_from`. On Traefik, list those hops
in the entry point's `forwardedHeaders.trustedIPs`, and set `sourceCriterion.ipStrategy.depth`
to their number on all four middlewares. Do not count the raw `X-Forwarded-For` header, whose
content a client can choose.

Both also count each IPv6 address separately, and a client usually controls a whole /64,
so changing address avoids these limits. If you publish an AAAA record, also limit each
/64 at a firewall.

### Terminal sessions behind a reverse proxy

[Interactive troubleshooting](interactive-troubleshooting.md) uses WebSockets for both
the browser and the host agent, on the same origin as the dashboard. It needs
`ASTILBA_TROUBLESHOOTING=single-instance`, because both streams of a session must
reach the same instance. Your proxy must:

- forward WebSocket upgrades for `/agent/v1/troubleshooting/` and
  `/api/v1/workspaces/*/troubleshooting-sessions/*/stream`;
- allow an idle timeout of at least 35 seconds, because the streams ping every 30 seconds
  and a proxy limit of exactly 30 seconds ends them;
- not cap a stream's total duration below 60 minutes.

A proxy that refuses upgrades closes a session within about a minute, without starting
a shell. A shorter idle or duration limit ends a running session early, and its shell
with it. Nothing else is affected.

These configurations carry a session through each proxy. `make verify-agent-host-core`
reads them from this page and runs them with pinned nginx 1.30.7, Caddy 2.11.9 and
Traefik 3.7.19 images.

nginx needs the upgrade headers, and its `proxy_read_timeout` is the idle limit:

```nginx
map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      close;
}

server {
    listen 443 ssl;
    server_name platform.example.com;
    ssl_certificate /etc/ssl/platform/fullchain.pem;
    ssl_certificate_key /etc/ssl/platform/privkey.pem;

    # The largest request is a workspace import.
    client_max_body_size 45m;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $connection_upgrade;
        proxy_buffering off;
        proxy_read_timeout 120s;
        proxy_send_timeout 120s;
    }
}
```

Caddy forwards upgrades and sets no stream limit by default:

```caddyfile
platform.example.com {
    reverse_proxy 127.0.0.1:8080
}
```

Use Caddy 2.11.8 or later. 2.11.7 can read the rest of a large request that was refused
early as a new request, and answer the client's next request on that HTTP/1.1 connection
with a 431.

Traefik does too. This is its static configuration, followed by the file it loads:

```yaml
entryPoints:
  websecure:
    address: ":443"
providers:
  file:
    filename: /etc/traefik/dynamic.yml
```

```yaml
http:
  routers:
    platform:
      rule: Host(`platform.example.com`)
      entryPoints: [websecure]
      service: platform
      tls: {}
  services:
    platform:
      loadBalancer:
        servers:
          - url: http://127.0.0.1:8080
tls:
  certificates:
    - certFile: /etc/ssl/platform/fullchain.pem
      keyFile: /etc/ssl/platform/privkey.pem
```

## Hosted admission and billing

Set `ASTILBA_HOSTED=true`, plus all of:

- `ASTILBA_DATABASE_URL_FILE`: hosting reads every credential from a file. See [secret settings](#secret-settings).
- `ASTILBA_INSTALLATION_ID`: the installation ID from `astilba custody status`. See [key custody](#key-custody).
- `ASTILBA_HOSTED_COHORT_LIMIT`: total admitted and reserved workspace invitations.
- `ASTILBA_HOSTED_SERVER_LIMIT`: allowance applied to new hosted workspaces.
- `ASTILBA_HOSTED_SUPPORT`: published support hours and scope.

Issue an invitation with `astilba invite --email owner@example.com`. Each emailed
link creates one workspace, expires after 48 hours and verifies that email. The
same admission rule applies to additional workspaces created by existing users.
Hosted writes require both verified email and an MFA-authenticated session.

After signup, `/onboarding?workspace=…` guides authenticator setup, recovery-code
saving and subscription setup. Existing completed steps are skipped; workspace
settings offer a resume link. Recovery confirmation is saved for the current code
generation only. Refreshing before confirmation offers replacement codes; plaintext
codes are never saved in browser storage. Existing accounts retain their previous
completed recovery status until codes are replaced or exhausted.

Stripe is optional. For paid Checkout, configure `ASTILBA_STRIPE_SECRET_FILE`,
`ASTILBA_STRIPE_PRICE` and `ASTILBA_STRIPE_WEBHOOK_SECRET_FILE` together. Use one recurring
monthly price with quantity one and configure the Stripe customer portal. Pin the
webhook endpoint to API version `2026-09-30.endive`, matching the client, at
`/hooks/stripe`. Subscribe to `checkout.session.completed`,
`customer.subscription.updated`, `customer.subscription.deleted` and `invoice.paid`.

The operator creates and verifies the Stripe product/price outside the application.
Use test mode first. Checkout reserves one durable intent per workspace and reuses
it after network failure. Completion is reconciled before an expired intent is
replaced. Webhooks verify their timestamped raw-body signature, deduplicate events
and retrieve the current subscription instead of trusting event delivery order.
Unrecognized customers and subscriptions never grant access. Management is extended only by
a paid invoice: it lasts until the end of the latest period a paid invoice covers, plus 24
hours for Stripe to charge the next renewal. A renewal that fails, or whose collection is
paused, keeps the period already paid for and nothing more. Ending the subscription ends
management at the time it ends. An `invoice.paid` event that arrives before its checkout is
applied is answered 409, so Stripe delivers it again. New checkout success
and cancellation return to the workspace onboarding route. The URL is a navigation
hint; setup completes only when the server reports active management access. If
Stripe is not configured, onboarding explains how to contact the operator.

For an unpaid private evaluation, the operator can issue a bounded grant:

```sh
astilba grant-management --workspace WORKSPACE_UUID --until RFC3339_EXPIRY --servers ALLOWANCE
```

A grant cannot overwrite a Stripe-managed subscription. Published prices and
allowances should be based on measured costs before switching to paid admission.

At expiry, new configuration, builds and deployments are refused. Queued execution
is checked again at dispatch, and the agent receives cancellation for active work.
Cancellation uses the existing checkpoint/recovery rules. It never issues a blanket
container stop, deletes a volume, or disables an installed schedule. Recovery and
encrypted export remain available for 30 days after the entitlement ends. Owners
receive a durable expiry notice; a failed delivery is retried. This first beta does
not automatically delete workspaces. Any later deletion policy needs a separate
announced retention period and a preceding owner notification.

Taking access away never needs a subscription, however long ago it ended, so an owner
can always shut out someone who should no longer be there. An owner can still:

- remove a member or lower their role;
- revoke an invitation or an automation credential;
- revoke a server, remove it from private networks, or rotate its key. Peers still
  receive the change that drops a removed server from the network;
- turn [interactive troubleshooting](interactive-troubleshooting.md) off or limit it
  to owners;
- pause a [preview policy](pull-request-previews.md), turn off automatic deployment
  from Git, or disconnect a GitHub repository;
- require two-factor authentication for the workspace.

These still need everything else a change needs: the owner role, two-factor
authentication, a verified email and, where the action asks for it, recent identity
confirmation. Ending an open terminal session needs only membership and the role, as
it always has.

Anything that grants access waits for renewal: inviting or promoting a member,
accepting an invitation, enrolling a server, issuing a credential, and turning a
policy on or widening it. An invitation refused this way can still be accepted after
renewal, until it expires.

## Generated application names

`ASTILBA_APPLICATION_DOMAIN` turns on
[generated application names](server-onboarding.md#optional-generated-names) of the
form `a<hash>.s<server>.<base>`. Browsers group names into sites using the
[Public Suffix List](https://publicsuffix.org/) (PSL). Unless the list isolates the
base, every generated name belongs to one site, the base's registrable domain. Then
an application can:

- set cookies that the same browser sends to every other workspace's applications,
  which allows cookie injection and session fixation;
- make same-site requests to them, so `SameSite` cookies no longer protect them
  from cross-site request forgery;
- use up certificate limits counted per registered domain, such as Let's Encrypt's
  certificates per registered domain, and block other workspaces' certificates.

The base is isolated when it is itself a public suffix, listed exactly as
`astilba.app` would be or matched by a wildcard rule on its parent. Each server's
name `s<server>.<base>` is then its own site. A server belongs to one workspace, so
the applications that share its site belong to one workspace too. A `*.<base>` rule
also isolates the base, more finely: each server's name becomes a public suffix and
each application's name its own site.

### Hosted installations

With `ASTILBA_HOSTED=true`, `astilba serve` refuses to start with an application
domain that the list does not isolate. Leave `ASTILBA_APPLICATION_DOMAIN` empty
until all of these are true:

1. The base's entry has merged into the private section of the list. Follow
   [the list's guidelines](https://github.com/publicsuffix/list/wiki/Guidelines):
   the domain needs more than two years of registration left when you apply, then
   more than one year and the `_psl` TXT record for as long as it stays listed.
2. A release of Astilba carries a [pinned list](#the-pinned-list) with the entry.
3. Browsers your customers use have shipped the entry. Each browser and operating
   system copies the list into its own releases, so this takes weeks to months
   after the merge, and longer for clients that update rarely. The startup check
   cannot see what browsers have shipped.

Hosted Astilba uses `astilba.app` and keeps generated names off until its entry
has shipped.

### Self-hosted installations

A self-hosted installation starts with any base and logs a warning when the list
does not isolate it. Cookie and same-site sharing across workspaces is acceptable
when everyone who can deploy to the installation trusts each other, such as the
members of one organisation. If its workspaces belong to parties that do not trust
each other, either leave generated names off and give each application a custom
domain, or use a base the list isolates. The list accepts private entries only for
services with thousands of users, so most installations should not apply.

### Removing generated records

With automatic Cloudflare DNS, Astilba removes a server's records when the server
is revoked, when the application domain changes and, on hosted installations, when
the workspace's management stops being active. A customer who leaves therefore
leaves no record pointing at an address they may give up. Removal happens when
management ends, not when the 30-day recovery period after it ends (see
[hosted admission and billing](#hosted-admission-and-billing)). The owner's address
approval is kept, so the records come back within a few minutes of management
resuming. See
[server onboarding](server-onboarding.md#when-automatic-records-are-removed).

A server revoked while automatic DNS is off has its records removed once automation
is back in the same zone. Astilba removes records only in the zone it has credentials for. If you change
`ASTILBA_DNS_CLOUDFLARE_ZONE`, or turn automatic DNS off, the old zone keeps every
record Astilba made there, for live and revoked servers alike. Delete them yourself:
their comment starts with `astilba:` followed by the installation's ID. At startup,
management logs a warning with the number of names it can no longer clean up.

### Records the database has lost

The database is Astilba's only record of which names it published. It can lose some: a restore
from an older [management backup](management-backups.md) forgets every server enrolled or
approved after the backup, and a crash, or a provider request that lands after its job gave up,
can leave a record the database doesn't know about. Such a record may point at an address the
server no longer holds, which someone else could then be given.

So with automatic Cloudflare DNS, management compares the zone with the database at startup,
which covers a restore, and every five minutes after. It lists the zone's records whose comment
starts with `astilba:` and this installation's ID, and reads the server and base from each one's
comment and name. Then, for each name:

- **The record is newer than its server's approval.** It is at the name of the server's last
  approval, holds an address the approval doesn't, and Cloudflare says it changed more than two
  and a half minutes after the approval. That's what a restore leaves when the owner moved the
  server after the backup. The approval ends, so the older addresses are never published again,
  and the record is removed, audited with reason `approval_outdated`. An owner approves the
  server's addresses again. See
  [server onboarding](server-onboarding.md#when-an-approval-is-older-than-dns).
- **The database records it.** Nothing changes here: the rules in
  [removing generated records](#removing-generated-records) apply, so a server fenced by
  recovery keeps its records.
- **The database lost it, and the server's approval for that name is current.** The name is
  recorded again and the server's records are reconciled with the approval. Approved records are
  never removed by the comparison.
- **Anything else.** The record is unbacked and is removed. That includes servers the database
  has never heard of, servers no longer approved, and names under a base other than
  `ASTILBA_APPLICATION_DOMAIN`. Each deletion is audited first, with reason `unbacked`.

A DNS job checks the same before it publishes, and also ends the approval when a record it last
saw is gone without the database having deleted it, such as after a restore from a backup taken
before the server was revoked. That needs the backup to hold the record the job last saw: one
taken before the server's records were first published, or published again after its approval
ended or its base changed, or while hosted management was inactive, holds none. The comparison can't check it, because a listing can miss a record. Removal because a hosted workspace's management is inactive checks the same first, since
the approval is published again when management resumes. The records a job last saw are forgotten
when the approval ends this way or its base changes, and kept when the provider fails, so a
failed job never hides a missing record.

The margin of two and a half minutes covers a job's request that lands late, and the database
host's clock running up to a minute behind Cloudflare's. Keep the database host's clock
synchronised.

Records whose comment carries another installation's ID, records without the comment, and records
Astilba never makes are never removed. Records Astilba never makes are anything other than A or
AAAA, names that aren't the commented server's, and comments that match this installation's only
when case is ignored. Management logs a warning counting them.

The comparison reads at most 30,000 of this installation's records. A zone holding more isn't
compared at all, and management logs an error every five minutes.

#### When many records would go at once

If one comparison would remove more than 10 records, unbacked or newer than their approval
together, and more than a fifth of this installation's records it listed, it removes none of them
and holds them instead. Approvals it finds outdated end all the same. That covers a fault in the
comparison, and a management that shouldn't be acting on this zone at all, such as a restore
drill given the live zone's credentials. A genuine restore from an older backup can trip it too.
While records are held, management logs an error every five minutes. On a self-hosted
installation, each workspace whose servers have held records also gets a
[`dns_withdrawal_held` alert](operational-alerts.md). Held records may resolve to addresses
Astilba no longer controls, so review them promptly:

```sh
astilba dns withdrawals
astilba dns confirm-withdrawals --hold HOLD_ID --count N --operator NAME --note REASON
```

`withdrawals` shows each hold: how many records it holds per workspace, a sample of names and
addresses, and the exact command to confirm it. `--count` must match the number of records the
hold holds. If the comparison has since found a record the hold doesn't hold, the hold is
replaced, and the command asks you to look again. The next comparison, within five minutes,
removes the confirmed records it still finds should go. Records found later are judged afresh. A
confirmed hold closes once all its records are removed. Otherwise the confirmation lapses after a
day. A hold whose records fall back under the threshold, because some were backed
again or deleted by hand, closes on its own and the rest are removed as usual.

The threshold covers only this comparison between the zone and the database. Removals the
database itself decides on, such as a revoked server's, are never held.

Never give a restore drill the DNS settings: see [restore drills](management-backups.md#restore-drills).

### The pinned list

Astilba checks against its own copy of the list in
`services/platform/internal/publicsuffix`, pinned to one commit of
[publicsuffix/list](https://github.com/publicsuffix/list). The startup refusal and
warning name that commit. `golang.org/x/net` has its own copy, but refreshes it only
about once a year, too slowly for a new entry.

To bring in a newly merged entry, run `node scripts/public-suffix-list.mjs` from the
repository root, with `GITHUB_TOKEN` set if GitHub's unauthenticated rate limit is
in the way. It pins the commit that was the tip of the list's main branch 24 hours
ago, the release-age gate, timed from GitHub's record of each push rather than from
the commit's own dates. The commit must still be on main, and is recorded in
`source.go`.
Check that the diff of `public_suffix_list.dat` adds the expected entry, and open a
pull request. The [vulnerability scan](continuous-integration.md#vulnerability-scan)
confirms that the commit was on upstream's main branch before the gate and that the
committed files match it. The entry reaches
operators in the next release built from it. Routine dependency upgrades move the
pin as well.

## Operational bounds and retention

Admission permits at most 50 unfinished execution operations in one workspace.
The existing per-server and per-environment exclusion still applies; reaching the
workspace limit returns backpressure before another operation is queued. Archive
operations are serialized per management replica, limited to 32 MiB and 10,000
records, and use fixed 64 MiB Argon2id derivation parameters. An account can make
five exports and five imports an hour, and each request is charged before its body is
read, so one whose body never finishes, or does not parse, still pays. An import's
account is checked for recent sign-in, and in hosted mode a second factor and verified
email, before its body is read, and its body then waits for one of two places per
replica, so a replica holds at most two import bodies. An export's authority is checked
before it waits. Either then waits for the replica's archive turn, in arrival order,
for up to ten seconds each time, and gets a 503 asking it to retry in a few seconds if
the wait runs out. Neither wait shortens the time it has to send its body or to
finish once its turn comes. An account has one export or import in progress on a replica at a time, and
another gets a 503 at once without being charged.

The database keeps all history. An export carries the workspace's configuration and what the
app lists:
- unfinished work, each environment's current runtime and the newest 100 operations;
- each environment's 20 releases, 50 revisions, 100 pipeline runs and 100 draft submissions;
- each preview template's 100 preview requests;
- the newest 100 audit events and build artifacts;
- everything those name, including the build artifacts a configuration uses;
- of each secret, its 10 newest versions, its current version, and every version anything else the
  export carries names, such as a revision, release, plan, operation, preview or upgrade.

A submission still waiting is imported as failed, since its attempts stay behind; submit the draft
again. So an export grows with the workspace's configuration, not its age, even for a secret that
automation sets on every deploy. An imported workspace shows the same lists as its source, except
that preview environments retired before the export aren't listed, older entries can't be opened
by ID, and a secret lists only the versions the export carried. An audit event can name a version
the export left out.
Audit history beyond the newest 100 stays in the source installation's database.

A cross-host recovery checkpoint carries the workspace's configuration, unfinished work, the
newest 100 operations and audit events, the revisions the app lists or a record names, and a
compact record of the runtime changes committed in the 90 days before it was captured. Of each
secret of the environments it carries, it carries the 10 newest versions, the current one and
every version anything else it carries names other than an audit event. It doesn't carry the
other erased versions: it lists them as ranges of versions erased one after another, and recovery
also erases every value of a retired secret, a purged environment and a preview that has ended. So
recovering from a backup that still holds a retired or purged value erases it again, however old
the backup, and the checkpoint's size follows the configuration, not the workspace's age or how
many values were erased, apart from erased versions created in the week before it was captured,
which it lists one by one. A busy workspace whose history doesn't fit
gets a shorter window, and management warns while it is under 35 days. Checkpoints are compressed
with zstd. Cross-host recovery can use a management backup taken after the newest checkpoint's
window opened, which the Workspace page shows; [Recovering management from an older
backup](cross-host-placement.md#the-recovery-window) says what comes back. A workspace recovered
from a backup doesn't get back the housekeeping, releases, revisions, build runs, audit events or
secret versions recorded after the backup that the checkpoint left out.

Work that Git webhooks start runs in a background queue of its own, with four workers
per replica: source refreshes, draft submissions, pull-request previews and GitHub App
events. A submission attempt has a minute. A burst of
it never delays deployments, DNS or the sweeps. A signed push starts a refresh only for
a branch that one of the workspace's sources or automatic build targets tracks, and
pushes for a branch with a refresh pending join it, so a workspace has at most one
refresh per tracked branch. A pull-request event adds nothing when the same preview job
is about to run at the same priority or sooner. Once a workspace has 50 jobs for request
events waiting, further events add nothing, and discovery, which finds only the
provider's open requests, picks them up on its cycle of about five minutes, a page of 50
requests at a time. Discovery itself waits for its next cycle while the workspace has 100
request jobs waiting.

The queue takes jobs oldest first, except that a workspace's jobs queued while it already
has four waiting go behind every other workspace's first four. A workspace uses at most
three of the four workers, and one with jobs running lets a workspace with none go first.
A workspace with nothing running therefore starts each of its first four waiting jobs on
the free worker, or after at most a few other jobs, however much another has queued; jobs
it queues beyond those wait, oldest first, with other workspaces' backlogs. Replicas that
start jobs at the same moment can briefly exceed these shares. Waiting on a provider holds a worker but not a database connection.

The private network, coordinated backup, operational alert and expiry notice sweeps take one workspace
at a time, each under its own deadline, and carry on past a failure. A failure costs that
workspace its turn, and each failing workspace delays the others by no more than that
deadline, though many failing at once add up because sweep capacity is shared. Each is logged
as `background sweep item failed` with the sweep name and the workspace; the log keeps the
failure's category rather than its text, which can contain stored values. Alert on that
message. The workspace's owner also sees an [operational alert](operational-alerts.md) if a
network or coordinated backup stays blocked, unless a held workspace lock is the cause: that
stops alert evaluation for the workspace too, so only the log shows it.

A background job left running by a management process that was killed, or lost its host, holds
its place until a running process takes it back: after three minutes for most jobs, eight for a
backup key re-mint and ten and a half for a backup account check. Each job is made to end a minute
before then, timed from when the database recorded its start, so keep management's clock and
the database host's synchronised. A management clock ahead of the database's shortens every job
by the difference, and one more than a minute ahead can stop jobs before they finish.

Each class of retention cleanup commits separately, so one that fails does not stop the
others, and logs `retention cleanup failed` with the class. The preview sweep takes every workspace's oldest due work before any
workspace's second, and its jobs run in the Git queue described above, sharing it by workspace.

Secret access records note every time management was given the keys to a workspace's stored
values: who it was for, why, which items by ID, and how it ended. Workspace owners see them on
the workspace page and through `GET /api/v1/workspaces/{workspaceId}/secret-access`. Key
maintenance across the installation, a rewrap or the keyring check before an installation's first
canaries, is one record for the whole installation rather than one per workspace. Workspace pages
don't show it; the installation's [key history](#key-custody) does. Records are not part of
workspace exports. `ASTILBA_SECRET_ACCESS_RETENTION_DAYS` sets how long they are
kept, from 30 to 3650 days with a default of 400; hosted installations keep 400. `astilba
migrate` writes the value into the database, so a change takes effect at the next migrate, and
serving never changes it. An hourly job removes expired records, up to 5,000 a run. The same
job blanks the operator and reason of [installation key events](#key-custody) past that period.

`ASTILBA_LOG_RETENTION_DAYS` controls terminal operation diagnostics and build log
retention, defaulting to 30 days. Cleanup processes at most 100 records from each
category per minute, including historical cross-host receipt logs, and leaves
active operations and current runtime snapshots alone. Receipt cleanup reads only operations
whose receipts still carry logs, so it doesn't slow as cleaned history grows. Public workspace archives
omit application/build logs and free-text operation/upgrade notes, which can contain
captured output; machine states and recovery metadata remain. Internal recovery
checkpoints preserve their original payloads. Configuration revisions (a save
that leaves the draft unchanged adds none), audit events, artifact identities and backup metadata are retained for recovery;
this is not a claim of constant total database size. Monitor their storage growth
and set the hosted cohort, allowance and price from measured usage. Billing event
IDs are retained for 90 days; processing a later redelivery still retrieves current
provider state and does not create a charge. No automatic workspace deletion runs.

The repeatable `TestHistoryRetentionAcrossRepresentativeFleet` fixture seeds five
workspaces, 25 server records and 2,500 completed operations with four 1 KiB
diagnostic outputs and a 1 KiB note each. It also preserves active and recent
records and checks that build artifact metadata survives log pruning. This is a
synthetic management-data measurement, not a fleet of running customer workloads.
On a local PostgreSQL 18 container, 25 cleanup batches removed approximately
12.96 MB of diagnostic payload in under a second. PostgreSQL retains allocated
space for reuse; this does not promise an immediate reduction in disk usage.
The test prints current timings and database size on every run. Measure sustained
polls, builds, backups and actual provider charges before setting commercial
capacity or availability commitments.

## Installation backup and recovery

A management backup consists of **both** PostgreSQL and the wrapping keyring.
Back them up separately into encrypted storage with independent access controls.
Neither an application backup nor a workspace transfer archive replaces an
installation backup: accounts, authentication configuration and membership belong
to the installation database.

Use the PostgreSQL client's custom archive format and a private output file. For
example, when the database is managed by Compose:

```sh
umask 077
docker compose exec -T database pg_dump --username astilba --format=custom astilba > management.pgdump
```

Use the actual database service/name configured for the installation. Keep database
credentials out of command-line arguments and terminal transcripts. Test restoring
both pieces; a successful upload alone is not a verified backup.
[Management backups](management-backups.md) has a reference script and timer that
encrypt and upload the database nightly to storage the server cannot erase, with an
alert when it fails, and the full restore procedure.

Restore with the matching application version, or a newer one after `astilba migrate`,
into a clean database and private keyring mount. With automatic DNS, the restored management
removes, as soon as it starts, the records of servers enrolled or approved after the backup. It
never publishes again an address the owner replaced after the backup: that server's approval
ends, and an owner approves its addresses again. See
[records the database has lost](#records-the-database-has-lost). Cross-host recovery reads the checkpoints the
hosts hold, so run it with the release that sealed the newest of them or a newer one, even when
the backup is older. Restore the backup, migrate to that release, then recover. An older release
refuses those checkpoints. Recovery starts from the workspaces the backup holds and opens their
checkpoints with each workspace's own key, which only management's database keeps. A workspace
created after the backup can't be recovered from its hosts' capsules, so take a backup after
creating a workspace; recovery refuses such a workspace, and one whose key the backup lacks, and
says which. Keep the restored management process stopped while fencing every
restored server:

```sh
astilba prepare-recovery --server SERVER_UUID --controller-generation NEW_GENERATION
```

`NEW_GENERATION` must exceed the generation installed on that host, including
transfers that happened after the backup. This invalidates restored credentials,
marks pending work cancelled, clears its delivery records and disables automatic
Git/build deployment policies for the workspace. It preserves configuration,
secrets, runtime ownership and schedule records.

Inspect the installed generation without disclosing credentials with
`sudo astilba-agent inspect-controller`. A controller change also resets its
execution counters; commands from the old controller remain fenced by generation.

Start the recovered dashboard, prepare each server's transfer ticket, stop its
agent, and locally transfer it to the recovered origin with the new generation.
Resolve unfinished local work before transfer. The target compares preserved unit
and schedule identities before admitting commands. Re-enable automatic policies
only after reviewing the recovered state. A stale database or incomplete archive
can fail this comparison; keep the host running and reconcile the discrepancy
instead of overwriting its journal or deleting volumes.

Private networks take only removals until you approve them again. That approval
replaces what each host holds, including peers the backup does not know about. See
[cross-host placement](cross-host-placement.md).

## Transfer a workspace between installations

1. Finish or reconcile active operations and database upgrades. Export the
   workspace from its Workspace page using a unique passphrase of at least 20
   characters. Keep the encrypted file and passphrase separately: the archive
   contains application secrets and provider credentials.
2. Revoke the source server connections after export and avoid further source
   changes. Existing containers, volumes and installed schedules continue running.
   Choose **hand over storage keys** for a server with [managed backup
   keys](backups.md#managed-keys), or revoking it revokes them and its installed
   schedules' backups fail. Afterwards the source's account check raises an
   alert for the first user the importer makes in the AWS account, such as a
   key it mints for a renewed server. Add the importer as a peer from that
   alert. Each of the importer's users, that one included, then raises its own
   alert until it is acknowledged by name on the Workspace page. The importer
   lists the source as a peer, and raises the same alert for each user the
   source makes after the export.
3. Sign in as the intended owner at the destination, complete MFA where required,
   and import the archive from Projects. A hosted destination also requires a
   workspace invitation. The importer becomes the owner and author of imported
   history. Accounts, login credentials, billing state and runnable queue jobs
   are not transferred. Automatic Git/build policies require renewed approval.
   A workspace has at most 100 servers, revoked ones included, as adding a
   server enforces, so an archive holding more is refused.
4. On the destination's Servers page, prepare each local transfer. Independently
   verify the destination's agent release public key with its operator. Save the
   transfer code in an owner-only file on the host, then stop the agent service.
5. Run the displayed command as the host owner, for example:

   ```sh
   sudo astilba-agent transfer --management https://panel.example.com \
     --server SERVER_UUID --transfer-generation NEW_GENERATION \
     --token-file /root/astilba-transfer-token \
     --release-key /etc/astilba/release-public.pem
   sudo systemctl start astilba-agent
   ```

   The journal must be exclusively available, with no unfinished operation,
   active database upgrade or uncertain scheduled run. The command atomically
   replaces controller trust while preserving workload and schedule identities.
   The agent retries enrollment if the destination is unavailable; local
   schedules still run during that retry. An expired ticket can be replaced by
   repeating preparation and the same transfer command with its new code.
6. Confirm connection and inventory at the destination before making changes.
   Remove the temporary token file. Review Git/build policies before enabling
   automation. A previously revoked imported server can be reactivated through
   the same explicit transfer preparation, subject to its server allowance.

Transfer does not redeploy applications or move volumes. Exact unit hashes and
schedule generations must match the destination's records; disagreement stops
enrollment. Take a fresh export or reconcile the source state when possible.
An incomplete or stale backup is not permission to overwrite the host's journal.

Workspace exports use archive version 26, which adds the IAM user ID of each managed key's user, which the [account check](backups.md#managed-keys) compares, to version 24's each backup storage account's [key rotation](backups.md#rotating-managed-keys), added to version 21's managed backup storage accounts, with their admin keys, and the keys management minted with them, to version 19's server each S3 backup destination is bound to, or that it is shared, to version 17's latest discard of each restore, version 15's restores of a lost server's snapshots onto another server (each backup policy's newest 100, and the restore of each operation the export carries), version 13's record of when each server's revocation began and when management first received each backup snapshot, and to version 11's record of which preview requests revoking their preview host released, version 9's environment purges, retired secrets and erased secret values, version 8's environment retirement and PostgreSQL majors, version 7's draft submissions and version 6's committed runtime outcomes, replica specifications, runtime inventories, schedules and lifecycle metadata. Cross-host recovery checkpoints use version 27, with version 26's tables and ranges of erased secret versions in place of their rows; version 25 is a checkpoint with version 24's tables and erasure ranges, version 23 is a checkpoint with version 21's tables and erasure ranges, versions 22, 20, 18, 16, 14, 12 and 10 are checkpoints with version 21's, version 19's, version 17's, version 15's, version 13's, version 11's and version 9's, and no export uses any of them. Versions 1–25 remain importable. Nothing in versions 1–25 records a managed key's IAM user ID, so an imported key has none until a check finds the key on its user; nothing in versions 1–23 records a storage account's key rotation, so an import gives each account 90 days, as the upgrade gave existing accounts; nothing in versions 1–20 has storage accounts; nothing in versions 1–18 records a destination's server, so an import binds each S3 destination as [the upgrade did](backups.md#storage-keys-per-server), nothing in versions 1–16 records a restore's discard, nothing in versions 1–13 records a restore onto another server, nothing in versions 1–11 records when a revocation began or when a snapshot was first reported, nothing in versions 1–9 is recorded as released by revocation, and nothing in versions 1–8 is purged or erased. Their environments import as active or retired as recorded, and versions before 6 leave runtime provenance unknown. Older controllers reject a newer version rather than discard what it carries, such as a purge. See [Retiring an environment](environment-retirement.md#exports-and-recovery). Imported preview policies and fork/cleanup grants are disabled; review resources and transfer agents before renewed owner approval. See [Pull-request previews](pull-request-previews.md), [application scaling](application-scaling.md) and [cross-host recovery](cross-host-placement.md).
