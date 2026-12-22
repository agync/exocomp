---
type: Reference
title: "The /api/v1 operator surface"
description: "The read and write routes on the LAN listener, the wire envelope, idempotency, and the error-code-to-HTTP-status table."
status: stable
tags: [operations, api]
---

# The `/api/v1` operator surface

A JSON API mounted on the same [Decision 0009](../decisions/0009-lan-access-tokens.md) token-gated
listener the browser and phone-approval surface use (`internal/web`) — not a second
listener, not a second auth story. Every route reuses the browser's own auth resolution
(session or bearer, the KDF gate, `TouchToken`) and marshals the same `internal/wire`
envelope the CLI's `--output json` emits (see
[Machine-readable output](machine-output.md)), so a resource's API bytes and its CLI bytes
are identical. Design rationale: [agent-interface.md §3.4](../design/agent-interface.md);
recorded in [Decision 0014](../decisions/0014-agent-facing-surface.md).

Both the read routes (`internal/web/api.go`) and the write routes
(`internal/web/api_write.go`) are mounted: plan/apply/run/decide are live.

## Auth: bearer + three scopes

Serve the listener with `exocomp serve --web-addr <addr>` or `exocomp web --addr <addr>`
([LAN access](lan-access.md)). Every request needs `Authorization: Bearer <token>` (or the
browser's session cookie); a non-loopback bind refuses to start with no active token.
Tokens carry one of three scopes, checked **before any store read**:

| Scope | May |
|---|---|
| `readonly` | every `GET` route |
| `operator` | every `GET` route, plus every enqueuing `POST` (plan/apply/playbook run/ad-hoc run), the maintenance cordon/uncordon, the source, secret and run-secret writes, and the schedule and rule writes |
| `approve` | every `GET` route, plus `POST /approvals/{id}/decision` |

`operator` does **not** cover decisions on this face: a token that can enqueue a gated apply
must not also settle its approval, so `POST /approvals/{id}/decision` takes the `approve`
scope alone, and refuses even that token when the gated job's ledger records it as the
principal that asked (see the [threat model](../security/threat-model.md)). The browser's approve button keeps
its operator-or-approve floor — that is the human at the console, not a credential handed to
an agent. An out-of-scope call gets `403 forbidden` before the request touches the store or
queue.

`GET /approvals/{id}/plan` is the one `GET` route above the `readonly` floor: it opens the
sealed plan, so it takes the same plan-view scope (operator or approve) the browser renders it
behind. It returns a structured, redacted diff — `{destroys, changes, creates, summary,
line_count, artifact_id}`, destroys first — classified through the same core the web plan view
uses, so a secret-backed attribute value the web shows as `[redacted · secret]` is redacted
here too, never carried as plaintext.

## The envelope

Every response — success or failure — is one shape:

```json
{ "schema_version": 1, "kind": "job.list", "data": [ … ] }
{ "schema_version": 1, "kind": "error",
  "error": { "code": "concurrency_held", "message": "…", "hint": "wait for job 412 or cancel it" } }
```

`schema_version` is a pinned contract; a shape change bumps it. `data` is never omitted on
success — an empty list still renders `"data":[]`, so an agent can tell "no rows" from
"wrong kind." Field values are values-free by construction: identifiers, states, keys, and
counts travel; attribute values, ciphertext, and token hashes never do (the `wire` package's
projection types have no field they could occupy).

## Read endpoints (`readonly`+)

```
GET /api/v1/whoami                              # the calling token's own identity + server identity
GET /api/v1/jobs?state=&runbook=&concurrency_key=&limit=
GET /api/v1/jobs/{id}
GET /api/v1/jobs/{id}/events?since=<seq>
GET /api/v1/jobs/{id}/stream                    # SSE, done-on-terminal
GET /api/v1/workspaces
GET /api/v1/sources
GET /api/v1/approvals?all=                      # pending-only unless all=true
GET /api/v1/approvals/{id}                       # + structured stale + provenance (see below)
GET /api/v1/approvals/{id}/plan                 # structured redacted diff (operator/approve, not readonly)
GET /api/v1/approvals/stream                    # SSE, snapshot-on-connect + on-change
GET /api/v1/schedules                         # + created_by: who added it, in the job ledger's words
GET /api/v1/netgroups                         # [{id, name, prefixes, excludes}]
GET /api/v1/checks                            # per target: status + netgroup + duration + last_change
GET /api/v1/rules                             # action fields: workspace, source/playbook/limit/tags/check/diff/timeout; no shell argv; + created_by
GET /api/v1/silences?all=                       # active-only unless all=true
GET /api/v1/mutes?all=                           # notify-layer mutes; active-only unless all=true
GET /api/v1/notify/endpoints                     # this token's own registered push endpoints
GET /api/v1/events?source=&outcome=&limit=       # default 25; any non-negative limit passes through
GET /api/v1/events/summary                     # funnel counts by outcome, all-time
GET /api/v1/events/{id}
GET /api/v1/secrets                             # metadata only — no field a value could occupy
GET /api/v1/backups
GET /api/v1/health                              # the same probe `doctor --output json` runs
GET /api/v1/audit?since=&until=&action=&resource=&cursor=&limit=
                                                # control-plane audit rows, newest first (default limit 50; 0: all)
GET /api/v1/maintenance/readiness               # safe to reboot? (drain)
GET /api/v1/maintenance/interrupted             # jobs a reboot left interrupted, newest first
GET /api/v1/maintenance/restart                 # restart status / drain progress
```

`GET /whoami` reflects the calling token — `{id, name, scope, via, expires_at}` — and adds
`server: {version, hostname, started_at}`: the daemon's own build version (`internal/version`),
the host it runs on, and the time the process came up — `started_at` is the exact "since
daemon start" anchor the events screen's cold-start label uses. An identity line reads
`exocompd 0.7.4 · pve-01.lan` without probing. Each server field is omitted when it has no
value (no version stamp, an unnameable host, or no start time); the request never fails on a
missing hostname.

`GET /events/summary` tallies every stored event by outcome —
`{received, ignored, matched, suppressed, gated, fired, error}`, all ints — through
`store.CountEventsByOutcome`, the same `event` table and `outcome` column `GET /events` and
`event list` read, so the two can never disagree. `received` is the total, all-time: the
aggregation is unwindowed, matching `GET /events`' own row listing, so there is no `?since=`
or `?window=` param here either.

`jobs`/`events` have no cursor param beyond `since`/`limit`; there is no `?cursor=` yet —
that would be a store change, out of scope for the read routes. `GET /jobs/{id}/stream` reuses
the same append-only `job_event` tail, monotonic `Seq` cursor, and `done`-on-terminal ending
the browser's own job page streams, so the two surfaces cannot diverge.

`GET /events` passes any non-negative `limit` straight through — `?limit=0` returns the whole
table — and defaults to 25 when the param is absent (the CLI's own default), with a negative
value rejected as a 400. The browser's events page applies its own separate bounds (a floor
of 100 and a cap of 500) to the same underlying list; that is a page convenience, not the
API's contract.

`GET /events` and `GET /events/{id}` rows are the values-free `EventView` projection. A check
transition's row additionally carries `check_observations`, the hysteresis ledger that
produced it — one `{observed_at, status, consecutive}` per probe, newest last; absent for
alert and non-check events.

`GET /audit` returns `audit.list`, projecting append-only control-plane audit rows newest first
as `{id, ts, actor_kind, actor_name, face, action, resource_kind, resource_name, summary}` —
values-free metadata only, never secret values, tokens, or shell argvs. `since` and `until`
accept RFC3339 timestamps or positive Go durations relative to now (e.g. `24h`); `action` and
`resource` match exact strings; `cursor` (`<unix_ms>:<id>`) pages strictly older entries;
`limit` defaults to 50 (`0` returns all matching rows in one response; negative is `400`).
Remote `exocomp audit export` paginates via `cursor` to stay under the client's 8 MiB response
limit. Every `/api/v1` source, secret, run-secret, schedule, rule, silence, mute, check, and
netgroup mutation records an entry here.

`GET /approvals/{id}` adds two structured blocks to the approval, both sourced from the
store, never from a rendered sentence, and both carrying identifiers and states only — never
a plan attribute value:

- `stale: {plan_serial, current_serial, moved_by_job, moved_via, moved_at}` — present only
  when the workspace advanced past the saved plan's serial. `moved_by_job`/`moved_via`/
  `moved_at` name the job that first moved it, its trigger, and when, and are omitted when
  the mover is outside the control plane. A fresh approval carries no `stale` block. The
  same block rides the `409 stale_plan` decision error body under `error.stale`.
- `provenance: {origin, alert, rule, matched_at}` — `origin` is `alert` (a reactive rule
  raised it), `manual` (an operator asked by hand), or `schedule` (a schedule fired it). For
  an `alert` origin, `alert`, `rule`, and `matched_at` come from the event ledger row that
  named the job; a `manual`/`schedule` origin omits them.

`GET /approvals/stream` has no per-job terminal state to end on — the pending set itself is
the resource — so it sends one `event: approvals` snapshot on connect (the same
`[]ApprovalView` `GET /approvals` returns, even when empty), then another only when that
projection changes, replacing a phone's poll of `GET /approvals` with one open connection.

Both stream routes are capped — defaulting to 8 concurrent approvals streams and 8 job tails
per process, 4 per identity — so a fleet of stale tabs cannot multiply the one-connection store
pool's load without bound. Each ceiling is configurable via `exocomp serve` (`--max-job-streams`,
`--max-job-streams-per-token`, `--max-approval-streams`, `--max-approval-streams-per-token`;
`1..1024` with `per-token <= total`; see [serve flags](serve.md#flags)). An over-cap attach is
refused with `503 streams_over_cap` and `Retry-After: 30` (a distinct code from the auth gate's
`kdf_busy`, so a caller never mistakes a saturated stream for an auth backoff); `jobs follow
--remote` treats it as the retryable busy it is, and a browser EventSource keeps reconnecting on
its own while a permanent refusal surfaces the page's stale-live-updates banner.

## Write endpoints (`operator`)

```
POST /api/v1/workspaces/{name}/plan
POST /api/v1/workspaces/{name}/apply
POST /api/v1/playbooks/run
POST /api/v1/adhoc/run                          # `command` / `ansible`: one module on a host pattern
POST /api/v1/maintenance/cordon                 # drain: stop new fires + claims
POST /api/v1/maintenance/uncordon               # lift the cordon
POST /api/v1/maintenance/restart                # drain and re-exec binary in place
POST   /api/v1/mutes                            # hold notifications for a scope
DELETE /api/v1/mutes/{id}                       # lift a mute before it expires
POST   /api/v1/jobs/{id}/notify                 # page once when the job goes terminal
POST   /api/v1/notify/endpoints                 # register a UnifiedPush endpoint for this token
DELETE /api/v1/notify/endpoints/{id}            # unregister one of this token's endpoints
POST   /api/v1/checks                           # register a probe check -> check.get
PUT    /api/v1/checks/{name}                    # re-point targets/interval -> check.get
POST   /api/v1/checks/{name}/enable             # let it run again -> check.get
POST   /api/v1/checks/{name}/disable            # stop probing, keep state -> check.get
DELETE /api/v1/checks/{name}                    # remove the check and its state -> 204
POST   /api/v1/checks/{name}/probe              # probe now, write nothing -> check.probe (readonly+)
POST   /api/v1/netgroups                        # register a named CIDR set -> netgroup.get
PUT    /api/v1/netgroups/{name}                 # replace the set in place -> netgroup.get
DELETE /api/v1/netgroups/{name}                 # remove the set -> 204
POST   /api/v1/hosts/self/requests            # host scope: ask to run an approved job on self -> host.request (?timeout max 5m; ?wait=true) (?wait=true blocks to terminal)
```

`POST /jobs/{id}/notify` arms a one-shot, attributed page: the daemon notifies once when the
job reaches its terminal state — a clean finish included, which the failure sweep never pages
on — so the phone learns the outcome even if the app was killed. It enqueues and runs
nothing; it records one durable, audited row (attributed to the calling token) in the event
ledger, and the reactive daemon's terminal-state sweep raises the single page, sharing the
job-failure sweep's checkpoint so a job that also fails is never paged twice. A repeat request
for the same job is idempotent. A job that is **already terminal** is a `409` — there is
nothing to wait for; read its terminal state instead. An unknown id is a `404`. Like the
other job write, it takes the `operator` scope as a bearer, not a browser session.

`POST /mutes` and `DELETE /mutes/{id}` write the notify-layer mute over the same
`store.NotifyMute` the CLI's `mute add`/`rm` and the web banner use — the job still runs;
only its announcement is held (distinct from a silence, which suppresses the rule). The body
is `{scope_kind, scope_value, reason, for | expires_at}`: the scope ladder is `alert`
(this-alert), `host` (one-host), or `global`, and a non-`global` scope needs a `scope_value`.
Exactly one of `for` (a positive Go duration) or `expires_at` (an absolute RFC3339 time in
the future) is required — the store refuses a mute with no future expiry. The create returns
one `mute.get` object `{id, scope_kind, scope_value, reason, created_via, expires_at}`; the
delete returns `204`, and an unknown id is `404`. Both writes are `operator`-scoped (a
bearer, not a browser session); `GET /mutes` is readable by any authed token.

`POST /notify/endpoints` registers the URL of a device's UnifiedPush distributor so the daemon
delivers approvals and job pages to it; the body is `{endpoint, label?}`. The create returns one
`notify.endpoint` object `{id, endpoint, label?, created_at}` — no token material is echoed. `GET
/notify/endpoints` lists the caller's own endpoints, and `DELETE /notify/endpoints/{id}` unregisters
one; both are scoped to the registering token, so a device sees and drops only what it registered
(an id owned by another token reads as `404`, never a cross-device probe or drop). An unknown id is a
`404`, and a token at its endpoint cap gets a `409`. Registration and deletion are `operator`-scoped
(a bearer, not a browser session), matching the other writes.

The `checks` and `netgroups` routes write the same rows the CLI's `check`/`netgroup`
commands and the `/checks` page do, over the same `store` verbs — a create is
`store.CreateCheck`, a re-point is `store.UpdateCheck`, and the target rules are
the shared per-kind parser, so there is no second validation path. The create body
is `{name, kind, interval, targets}` plus the kind's optional fields: `expect`
(http), `min_days` (tls), `expect_addr` (dns), `op` and `value` (metric; both
required). `targets` is an array of `name=spec` (`tcp`/`tls` `name=ip:port`,
`ping` `name=ip`, `http`/`metric` `name=url`, `dns` `name=hostname`); a field that
belongs to another kind is a `400`. The update body carries `targets` (required)
and an optional `interval`; the kind is fixed, and a target whose name is kept
keeps its state row. Creates and updates return `check.get`, deletes return `204`,
and an unknown name is a `404`. A duplicate check or netgroup name is a `409`
`duplicate`; a bad name, target, or interval is a `400`.

The netgroup body is `{name, prefixes}`, where `prefixes` is the CLI's
comma-separated CIDR list (`home` = `192.168.0.0/16,!192.168.5.0/24`; a
`!`-prefixed member is an exclusion); creates and updates return `netgroup.get`
and a delete returns `204`.

`POST /checks/{name}/probe` runs the check's probes immediately and returns
`check.probe` — `{check, targets: [{target, up, duration_ms, netgroup, detail}]}`.
It writes no state and emits no event (D3), so it takes the `readonly` floor, not
the `operator` write floor; an optional `?target=<name>` narrows the run. An
unknown check is a `404`, an unknown target a `400`.

The endpoint URL is **client-supplied and the daemon POSTs to it**, so it is guarded against SSRF in
two layers. At registration the URL must be `https`, must not carry credentials, and its host must
resolve **exclusively** to public addresses — any host (literal or DNS) that resolves to loopback, an
RFC1918/ULA private range, link-local (`169.254/16`, `fe80::/10`), the cloud metadata address
(`169.254.169.254`), a multicast, or the unspecified/broadcast address is a `400`. At send time the
transport dials through a `net.Dialer.Control` hook that re-checks the **actual connected IP** against
the same deny-list and refuses the socket — the check registration alone cannot make, because DNS can
be re-pointed at a private address after the URL is stored (rebinding). A distributor that answers
`404`/`410` has dropped the subscription, so the endpoint self-prunes; other per-endpoint failures are
isolated and recorded on the row, never blocking the other endpoints or the other transports.

The `maintenance/*` routes drive a planned-reboot drain ([Draining for a planned
reboot](drain-mode.md)): `cordon`/`uncordon` are `operator`-scoped and are **not** enqueues —
a cordon is control-plane state, so there is no `queue.Spec` and no ledger row. All four
return `maintenance.readiness: {cordoned, in_flight, safe_to_reboot}`, except the interrupted
listing, which returns the ordinary `job.list`. A surface that runs no job queue (a
standalone `exocomp web`) answers `503` rather than pretending to cordon a daemon it does not
own.

`POST /hosts/self/requests` is the `host` scope's one route, and the scope is **write-only** —
a host token is refused by every read route, `GET /jobs` included. The body is
`{request, reason?, status?, metadata?}`; `request` names the class of job, and the host
identity comes from the token, never the body, so a host can only ask for action on itself.
The response is `host.request: {event_id, outcome, reason, job_id, approval_id}`; `job_id`
names the job the request fired or gated (null when it fired none), and `approval_id` the
approval gating it (null when there is none). By default it returns at once, a pure enqueue through the same
reactive rules, guardrails, and gates as any other event. With `?wait=true` (or `?wait=1`) the
handler blocks until the job reaches a terminal state and adds `job_state` and, when the store
recorded one, `exit_code` to the same response. `?timeout=` is a Go duration bounding that
block; it defaults to `30s` and is capped at `5m` — an over-cap value is a
`400 invalid_argument` naming the maximum, never a silent clamp.

Two `job_state` values in that response are deliberately **not** `store.JobState`. `"pending"`
means the deadline passed without a terminal state — an approval-gated job lands here, and
`approval_id` names the approval it waits on. `"disconnected"` means the caller's connection
went away while the handler was waiting; the job itself is untouched, so the value names the
waiter that left rather than claiming the job was `cancelled`.

The blocking path is itself the polling surface. For an asynchronous follow-up, reissue the
same request with the same `Idempotency-Key`: dedup suppression returns the original `job_id`,
and adding `?wait=true` to that retry waits on that original job — poll-without-enumeration,
with no read path handed to the host ([Decision 0021](../decisions/0021-host-request-polling.md)).

Every write is a **pure enqueue**: the route builds a `queue.Spec` through the same
`internal/service` verb the CLI calls, inserts the row, and returns at once — it never runs
the job itself. A running `exocomp serve` on the same data dir claims and runs the row on
its own poll.

- **`POST /workspaces/{name}/plan`** — body `{run_secrets, timeout, idempotency_key via header}`.
  Returns `job.enqueued: {job_id, state}`. The plan runs under the "api" trigger so the
  daemon seals its `-out` file into a consumable artifact post-run (a CLI plan seals its
  own); a later apply names that artifact by id.
- **`POST /workspaces/{name}/apply`** — body `{run_secrets, timeout, plan: "<artifact id>"}`.
  No `plan` is a fresh, auto-approved apply. With a saved plan, its recorded policy verdict
  decides the outcome: a `deny` verdict is refused (`409 conflict`), a `require_approval`
  verdict lands the job in `awaiting_approval` and returns `approval.pending: {approval_id,
  job_id, state, expires_at, ttl_seconds, policy, plan_artifact_id}`, and a clean verdict
  applies straight through. The apply enqueues against the **sealed** plan path; the daemon
  that claims the row decrypts it into a run-private plaintext for that one run — this
  pure-enqueue face never leaves a plaintext plan in the shared data dir.
- **`POST /playbooks/run`** — body `{playbook, inventory, vault_project, run_secrets,
  source, limit, tags, skip_tags, check, diff, extra_vars, tolerate_unreachable, timeout,
  ssh_identity_files}`. Each `ssh_identity_files` entry must be a file
  the daemon's operator allowed with `serve --allow-ssh-identity`, or the request is a `400`.
  `inventory` and `source` names resolve through the same service resolvers the CLI uses.
  `inventory` is a registered inventory or an absolute path on the daemon. A relative path is
  a `400` rather than a path under the daemon's working directory. A field the route does not
  take, or a second JSON value, is a `400`, and a body over 64 KiB is a `413`. A
  `source` whose checkout declares `.exocomp/hooks.yml` is refused with `501` — that
  lifecycle is a composed workflow the CLI owns, not one queued play, and is not offered on
  this face yet.
- **`POST /adhoc/run`** — body `{runbook, host, module, args, become, source, inventory,
  vault_project, run_secrets, runner, require_approval, tolerate_unreachable, timeout,
  ssh_identity_files}`. `runbook` is `command` (the default) or `ansible`, the label the job
  list shows; `module` defaults to `command`. The host pattern, module and args get the same
  injection guards the CLI applies, and a bad one is a `400`. The `inventory` and body rules
  are those of `/playbooks/run`. A `source` run executes from
  that source's checkout on the daemon, so its `ansible.cfg` and relative inventory apply, and
  queue admission adds the source's default egress ([Decision
  0023](../decisions/0023-source-egress-defaults.md)). Neither this route nor `/playbooks/run`
  offers a privileged run. The module and its arguments are the caller's, so an operator token
  can print what the run can read ([threat model](../security/threat-model.md)). Returns
  `job.enqueued`, or `approval.pending` when `require_approval` gated the job.

## Sources, secrets and run-secrets (`operator`)

```
POST   /api/v1/sources                          # {name, path | url, ref?, writable, signed, allowed_signers, auto_sync?} -> source.added
DELETE /api/v1/sources/{name}                   # -> source.removed {name, caches_removed}
POST   /api/v1/sources/{name}/sync              # {ref?}; clone/fetch inline -> source.synced {name, ref, sha}
PUT    /api/v1/sources/{name}/auto-sync         # {auto_sync}; git only -> source.get
PUT    /api/v1/sources/{name}/egress            # {ports}; [] clears -> source.get
PUT    /api/v1/sources/{name}/run-secrets       # {binding}; "" clears -> source.get
POST   /api/v1/secrets                          # {name, kind, value | generate, expires_at} -> secret.sealed
PUT    /api/v1/secrets/{name}                   # {value | generate, set_expiry, expires_at} -> secret.replaced
DELETE /api/v1/secrets/{name}                   # ?force=true past bindings -> secret.removed
GET    /api/v1/run-secrets                      # binding names (readonly+) -> run_secret.bindings
GET    /api/v1/run-secrets/{binding}            # pairs (readonly+) -> run_secret.pairs
POST   /api/v1/run-secrets/{binding}            # {env_name, secret} -> run_secret.bound
DELETE /api/v1/run-secrets/{binding}            # every pair under it -> run_secret.removed
```

These are what `exocomp source`, `secrets` and `run-secret` do on the daemon's own host, and the
CLI uses them when a remote is selected ([Decision
0027](../decisions/0027-credential-plane-over-the-api.md)). The writes take the `operator` scope
as a bearer, and a browser session is refused, as on every write route. A secret's `value` is
base64 in the request body, so binary bytes arrive unchanged, and it is never in an answer.
Answers carry names, kinds, sources, sizes and expiry. A secret name may contain `/` (escape it
as `%2F` in the path). `expires_at` is an RFC3339 instant. A path source's `path` is a tree on
the daemon's host. A path that covers the data dir, or a relative one that leaves the data
volume, is a `400`: the sandbox would refuse every run from it.

- A body with a field the route does not take, or more than one JSON value, is a `400`, so a
  misspelt field is not dropped quietly. A body over the size limit is a `413`.
- Sealing and a git source's deploy key need the envelope: a process that holds none answers
  `503`.
- `POST /sources` with a `url` generates and seals a deploy key and returns its public half in
  `public_key` once. The `url` must be a git URL, `ref` applies to it alone and may not start
  with `-`, and `writable` applies to a path source alone. `signed` and `allowed_signers` (the
  file's content) go together. A name whose deploy key an earlier source left sealed is a `409`.
- `DELETE /secrets/{name}` of a secret a binding still maps is a `409` naming the bindings,
  unless `?force=true`.
- A secret exocomp makes for itself is a `403` on seal, replace, remove and bind, by kind
  (`deploy-key`, `fleet-ssh-key`, `ansible-output`, `tofu-output`) and by name
  (`source/<name>/deploy-key`, `fleet/ssh`, `ansible-output/...`, `tofu-output/...`), whether or
  not one is sealed there yet. So are the `ab:` and `tf:` bindings that collect outputs, on
  `POST` and `DELETE /run-secrets/{binding}` and as a source's run-secrets default. Binding one
  would hand a value no operator held to a run, and replacing, removing or squatting one would
  break or take over what exocomp fills there.
- `POST /sources/{name}/sync` runs the git fetch inside the request, as the browser's Sync does.
  A sync git fails is a `502` with a fixed message, and git's output goes to the daemon log.

## Schedules and rules (`operator`)

```
POST   /api/v1/schedules                        # {name, cron, kind, argv, target, source, tolerate_unreachable, concurrency_key, jitter_s} -> schedule.get
DELETE /api/v1/schedules/{name}                 # -> schedule.removed
POST   /api/v1/schedules/{name}/enable          # -> schedule.get
POST   /api/v1/schedules/{name}/disable         # -> schedule.get
POST   /api/v1/rules                            # {name, source_filter, expr, action, argv, workspace, source, playbook,
                                                #  limit, tags, check, diff, timeout, egress, ssh_identity_files,
                                                #  cooldown_s, daily_cap, require_approval} -> rule.get
DELETE /api/v1/rules/{name}                     # with its fire ledger -> rule.removed
POST   /api/v1/rules/{name}/enable              # -> rule.get
POST   /api/v1/rules/{name}/disable             # -> rule.get
```

These are `exocomp schedule` and `exocomp rule` on the daemon's own host, checked the way the
scheduler and the engine will read them: the cron parses, the kind's or action's fields fit
it, the rule's expression compiles, and a play schedule or playbook rule naming a `source`
resolves to a plain playbook in that checkout. Anything else is a `400` and nothing is
stored. A rule's `ssh_identity_files` must each be a file the daemon's operator allowed with
`serve --allow-ssh-identity`. A rule gets no `allow_cross_host` here, as the CLI offers none.
A running daemon picks up a schedule change on its next reload (`POST
/api/v1/maintenance/reload`), as it does for one the CLI writes.

The row records the token that added it as `created_by` (`token ci via api`). A `shell`
schedule or rule runs its argv as the daemon's user with no kernel sandbox, and each job it
fires logs `running UNSANDBOXED (shell)`. That reach is an operator token's by design ([Decision
0027](../decisions/0027-credential-plane-over-the-api.md)).

## Deciding an approval

```
POST /api/v1/approvals/{id}/decision   {"decision": "approve" | "reject"}   (scope operator or approve)
```

Routes through the same fail-closed `reactive.Decide` a decision link and `approval decide`
use. The capability token is **derived server-side** from the envelope, never carried by the
caller — a scope is not a bearer capability link. A workspace that moved under a saved plan
since it was approved settles nothing and returns `409 stale_plan`, not a release. That error
body carries the same structured `error.stale: {plan_serial, current_serial, moved_by_job,
moved_via, moved_at}` block `GET /approvals/{id}` exposes, so a client reads why the plan
cannot apply from fields rather than the message.

## Idempotency

Every mutating request accepts `Idempotency-Key: <caller-chosen string>`. When a job already
holds that key, `Enqueue` returns the **existing** job unchanged instead of creating a
second one — a retried request from a flaky connection or a retrying agent cannot
double-apply.

## Errors: code, HTTP status, and the CLI exit code

Every failure maps one taxonomy `code` onto one HTTP status:

| `code` | HTTP status | Source |
|---|---|---|
| `not_found` | 404 | `store.ErrNotFound` |
| `conflict` / `concurrency_held` / `stale_plan` / `duplicate` | 409 | store/reactive sentinels |
| `invalid_argument` | 400 | a malformed id, filter value, or JSON body |
| `unauthenticated` | 401 | no valid token/session (`WWW-Authenticate: Bearer` set) |
| `forbidden` | 403 | token scope too low for the route |
| `kdf_busy` | 503 | the auth gate is saturated (`Retry-After: 1` set); retry |
| `streams_over_cap` | 503 | an approvals or job stream is over the cap (`Retry-After: 30` set); retry |
| anything unmatched | 500 | `internal` |

See [Machine-readable output](machine-output.md) for the shared `code` taxonomy, the
process exit-code table it maps onto (`client.APIError.ExitCode()`), and how much of that
mapping actually reaches the CLI's own exit status today.

Related: [Remote CLI](remote-access.md) · [LAN access](lan-access.md) ·
[Reacting to alerts](reactive.md) · [Gating tofu plans](plan-policy.md).
