# Operational alerts

Open **Alerts** to review problems in a workspace. Members can read the inbox;
operators and owners can acknowledge a record. Acknowledgement records that the
problem has been seen and suppresses unsent problem notifications. It does not
restart a service, declare it healthy or resolve a firing incident.

The attention view contains firing incidents and unacknowledged operation
problems. **All history** includes acknowledged and resolved records. Each page
contains at most 100 records. Completed/event history is retained for 30 days,
up to 1,000 records per workspace; firing incidents remain until recovery or an
explicit end to monitoring. Delivery status is visible on each record.

## Detection and recovery

The management process evaluates durable state independently of deployment and
agent-report handling. It checks up to 20 workspaces per minute, oldest checked
first. A delayed or failed alert sweep cannot prevent the agent from executing
work or accepting reports. Detection requires the management application to be
running; it is not an external uptime service.

- **Identity conflict:** management saw proof that a second copy of a server's agent uses
  its key in its current enrollment, which a restored backup of its state directory also
  produces. It stays firing until the server is enrolled again with
  a new code, or revoked. See [the agent's key](agent.md#identity-conflicts).
- **Server disconnected:** an enrolled server has not sent a heartbeat for more
  than two minutes. A heartbeat less than 45 seconds old establishes recovery.
  Revocation or controller transfer ends monitoring explicitly.
- **Filesystem pressure:** three consecutive minute samples show at least 90%
  usage; two below 85% establish recovery. Docker and agent-filesystem readings
  are separate evidence. A fallback reading cannot recover Docker pressure.
- **Service unavailable:** three consecutive samples show a desired service
  stopped, paused or restarting, or absent from a complete inventory. A partial
  or truncated inventory cannot establish absence. An explicit running reading
  establishes runtime recovery.
- **Service health check failed:** three consecutive explicit unhealthy readings.
  Recovery requires an explicit healthy reading. Missing or starting health is
  inconclusive; an explicit removal of the health check ends that monitoring.
- **Scheduled backup failed or overdue:** the latest backup-producing outcome failed
  or needs attention, including an interrupted run without a finish time. A
  later successful backup establishes recovery. Restoring
  an older snapshot is not a successful backup and cannot recover this alert. A
  coordinated backup also raises this alert when the scheduler has tried and its occurrence
  is more than 15 minutes late with no run under way, because one that never starts leaves
  no outcome to judge. It can't start while its environment no longer matches the plan its
  policy was saved with; saving the policy again rebinds it. An overdue alert ends once a
  later occurrence has started and the latest finished backup succeeded. If that run fails,
  the alert fires again.
- **Private network updates are failing:** the management sweep has kept failing to
  reconcile the workspace's network for two minutes, so its members, including removals of
  revoked peers, are not receiving changes. A successful pass establishes recovery. Network
  members show as pending throughout; a removal is not complete until peers acknowledge it.
- **Cross-host recovery window is shorter than 35 days:** the workspace's newest recovery
  checkpoint's window is shorter than 35 days, because the workspace's runtime changes or its
  cross-host roots, such as coordinated backups, are too many to fit. Cross-host
  recovery refuses a management backup taken before the window opened that holds a runtime the
  window doesn't reach, so backups kept for the 35 days [management
  backups](management-backups.md) suggests may be too old. The Workspace
  page shows owners and operators the checkpoint's time and its window. Its resource is the
  workspace. A later checkpoint whose window is at least 35 days establishes recovery. See
  [the recovery window](cross-host-placement.md#the-recovery-window).
- **DNS records may resolve to addresses Astilba no longer controls:** on a self-hosted
  installation, records of the workspace's servers that nothing in the database backs are held
  for the operator, because the zone comparison would have removed too many records at once. Its
  resource is the workspace. The operator reviews them with `astilba dns withdrawals`. Confirming
  the hold, or the held records falling back under the threshold, establishes recovery. The hosted
  service doesn't raise it, because its owners can't confirm. See
  [records the database has lost](hosting.md#records-the-database-has-lost).
- **A revoked server holds a backup destination's storage keys:** an S3 backup destination is
  [exposed](backups.md#destination-setup), because a revoked server was given its keys. Its
  resource is the destination, and the Alerts page names it and the policies using it: one alert
  covers every policy on the destination. It recovers once each such server is renewed. Revoking
  the keys at the provider doesn't establish recovery, since Astilba can't see it; move backups to
  a destination with new keys. A [managed](backups.md#managed-keys) destination recovers an hour
  after AWS confirms its keys revoked, which management does itself.
- **A backup storage account's check failed or found keys management didn't make:** the daily
  [account check](backups.md#managed-keys) couldn't list the account's users, for example
  because its admin policy was detached, or `management_failed` when management itself couldn't
  finish it, which is retried after a minute, then less often up to hourly while it lasts, and
  whose kind management's logs give, or found a user under the workspace's path that isn't one of
  management's or a peer installation's, a user without the boundary, or another access key on
  one of management's users, which it deleted, or is still deleting until a check that completes
  confirms it gone, even if the check that set out to delete it failed. Its resource is the
  storage account. A later check that finds none of these, with no key still being deleted,
  establishes recovery.
- **A backup storage account has a peer installation's user to acknowledge:** the account check
  found a user with the boundary tagged with one of the account's [peer
  installations](backups.md#managed-keys), which someone holding a leaked admin key could also
  have made. One alert is raised for each such user, the first time a check finds it, so an earlier
  alert acknowledged in the inbox doesn't hide a later user. A sweep raises or resolves at most 200
  of them for a workspace, and the following sweeps the rest. Its resource is the user's identity
  under the account, and the Alerts page names the user and its account while the account's latest
  check finds it. Acknowledging the user by name on the Workspace page, if that installation made
  it, revoking it there if not, or the user being gone, establishes recovery. The user made again
  under the same name, or given another access key, raises it again.
- **Operation problem:** a deployment, image build or backup operation failed or
  needs attention. One record is created per operation, including when a
  needs-attention operation later fails. This is a historical event, not a claim
  about current service health. Cancellation alone does not create an alert.

Consecutive metric evidence must have no missing minute and the newest reading
must be no more than three minutes old. Unavailable or stale observations do not
prove recovery. Removing a service from the applied specification ends its
monitoring with that reason. Runtime monitoring works with older agents; Docker
health monitoring requires the updated agent. The agent reads only the health
status from Docker inspection when a list response lacks its health summary;
inspection configuration and health-check output are not reported.

Operations already terminal when this feature is installed, and imported
operation history, do not generate retrospective notifications. In-progress
operations remain eligible. Scheduled backup detection uses the latest reported
backup outcome, so a failure followed by recovery entirely during management
downtime may not be notified. No offline notification delivery is promised.

## Optional notifications

An owner with a recent identity confirmation can enable email and/or a signed
webhook. Both start disabled. The inbox works without SMTP or a webhook.

Email goes only to current verified owners. Recipients are checked again before
sending; an unverified or removed owner is skipped. Fan-out is limited to 100
verified owners per transition; exceeding that limit records failed email
instead of sending only a subset. Messages contain a fixed summary and resource
identities, not deployment logs, environment values or operation notes.

Webhook URL and secret are encrypted and write-only. Leave both fields blank to
retain the existing destination, replace both to rotate it, or disable webhooks
to remove it. Public HTTPS destinations are supported; private destinations or
HTTP require an explicit operator origin in `ASTILBA_ALERT_WEBHOOK_ORIGINS`
(comma-separated exact origins). Development mode also allows HTTP loopback.
Each connection resolves and dials the same permitted IP, bypasses environment
proxies and refuses redirects. Response bodies are not stored.

Webhook bodies contain `deliveryId`, `alertId`, `workspaceId`, `resourceId`,
`kind`, `state`, `reason` and `occurredAt`. `Idempotency-Key` and
`X-Astilba-Delivery` contain the stable delivery UUID. Verify
`X-Astilba-Signature` as `sha256=` followed by the hex HMAC-SHA256 of the
`X-Astilba-Timestamp` value, a newline, then the exact request body, using the
configured secret. Receivers should enforce a timestamp tolerance and deduplicate
delivery IDs. A retry retains its delivery ID but receives a fresh signature.

Delivery uses a persisted queue, at most five attempts and a 24-hour expiry.
A webhook attempt has five seconds to connect and receive a 2xx response, so
acknowledge at once and do any slower work afterwards. An email attempt has ten
seconds. Retry delays are 1, 2, 4, 8 and 16 minutes, with no retry after the
fifth failure. Each management replica makes up to eight attempts at once,
oldest due first, and looks for due deliveries whenever an attempt finishes and
every ten seconds. A workspace has at most one webhook attempt in flight, so a
webhook that is slow to answer delays only that workspace's later webhook
notifications, not its email or any other workspace's. Replicas that claim at
the same moment can briefly each have one in flight. Each delivery shows why
its latest attempt failed, such as a receiver that did not answer within five
seconds or answered with an error status. A failed email
attempt logs `operational alert mail delivery failed`, since mail goes through
the operator's relay; webhook failures show only on the alert.
A crashed lease becomes eligible after 30 seconds and retains its attempt
count. External acceptance followed by a crash can duplicate a notification;
there is no exactly-once SMTP promise.

Changing settings cancels queued deliveries for the old settings revision.
Acknowledging an event or problem suppresses its unsent notifications; a
recovery notification is separate. Recipient and policy changes cannot recall a
message already handed to the network. Failed delivery remains visible and does
not fail the underlying operation.

Alert history, delivery jobs and destination settings are excluded from
workspace transfer archives. Configure notifications explicitly on the new
installation. Full management backups include this database state normally.
