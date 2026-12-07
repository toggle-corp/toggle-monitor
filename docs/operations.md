# toggle-monitor operations guide

Practical reference for running toggle-monitor in production. Aimed
at the SRE on-call who needs to know "what does this endpoint do",
"what does this metric mean", and "why is X happening".

If you're deploying for the first time, start with
[`deploy/helm/toggle-monitor/README.md`](../deploy/helm/toggle-monitor/README.md);
this doc assumes the chart is already installed.

## Endpoints

The binary exposes a single HTTP listener on port `:8080`. Routes:

| Path | Auth | What it returns |
|---|---|---|
| `GET /` | none | Homepage: up/down/paused/ssl stat tiles, latest alerts (paginated), Slack mapping health panel (only when something's flagged). |
| `GET /monitors` | none | Paginated monitor listing with filters: `?q=`, `?status=`, `?group=`, `?archived=true`, `?page=`, `?per_page=` (capped at `ui.maxPerPage`). |
| `GET /monitor/{slug}` | none | Per-monitor detail: current state, last error, paginated alert history (`?page=`, `?per_page=`), SSL info, gating-parent links when `temporary-paused`. |
| `GET /group/{slug}` | none | Per-group monitor listing. |
| `GET /discovery` | none | Auto-discovery snapshot: every observed Ingress with status + reason + materialized monitor link. |
| `GET /discovery/{ns}/{name}/{host}` | none | Per-ingress detail: raw annotation set, resolved preset, materialization outcome. |
| `GET /healthz` | none | `200 ok` while the listener is up. Used by the Kubernetes liveness probe. |
| `GET /readyz` | none | `200 ready` only after Postgres connected + config loaded. `503 not ready` otherwise. Used by the readiness probe. |
| `GET /metrics` | none | Prometheus exposition format. See [Metrics](#metrics) below. |
| `GET /static/...` | none | Embedded CSS + assets. |
| `GET /admin` | Basic | Maintenance pause state, the pause form, extend, resume, and the last 20 pauses. 404 when admin is disabled. |
| `POST /admin/pause` | Basic + CSRF | Start a pause: duration (max 72h), reason, optional Alertmanager hold. |
| `POST /admin/extend` | Basic + CSRF | Set a new end time for the active pause, capped at 72h from now. |
| `POST /admin/resume` | Basic + CSRF | End the active pause now. |

Read-only pages have **no authentication**. `/admin` uses HTTP Basic
Auth against `admin.usernameEnv` / `admin.passwordEnv` (see
[`config-schema.md`](config-schema.md) §2d). If either env var is unset
or empty, `/admin` returns 404 and startup logs that admin is disabled.
Each write is a POST that carries a CSRF token and must come from the
same origin: a POST with neither a `Sec-Fetch-Site` nor an `Origin`
header is refused, so scripted clients must send one. Extend and resume
name the pause the page was loaded for; if that pause has ended since,
the page re-renders with 409 and the current state.

Basic Auth sends credentials on every request, so serve the UI over
TLS. Restrict access to the read-only pages via:
- The Ingress's network policy (e.g. `nginx.ingress.kubernetes.io/whitelist-source-range`).
- A private LoadBalancer.
- `kubectl port-forward` for ad-hoc access.

## Metrics

`/metrics` is the Prometheus exposition. Series:

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `toggle_monitor_checks_total` | counter | `monitor`, `status="ok|fail|paused|maintenance"` | Probes performed per monitor, partitioned by outcome. `paused` covers the dependsOn short-circuit; `maintenance` counts ticks skipped or discarded by a maintenance pause. |
| `toggle_monitor_check_duration_seconds` | histogram | `monitor` | Wall-clock duration of each probe per monitor. |
| `toggle_monitor_active_incidents` | gauge | `type="uptime|ssl"`, `monitor` | `1` while an incident is open, `0` while resolved. |
| `toggle_monitor_config_load_total` | counter | `result="success|fail"` | Registered; **not yet incremented in v0.1**. Tracked as a follow-up. |
| `toggle_monitor_slack_post_total` | counter | `result="success|fail"`, `reason="ok|transient|persistent|permanent_bug|unknown"` | Per-Notify outcome. Worst error class wins when a Notify makes more than one API call. `reason=transient` indicates retries exhausted (operator noise); `persistent` indicates auth/channel/scope (operator-actionable). |
| `toggle_monitor_slack_retry_total` | counter | `outcome="recovered|exhausted"`, `code` (slack error code or `dns`/`dial`/`http_500`/…) | Per-retry-loop outcome from the slack client. `recovered` = retry saved the call; `exhausted` = budget ran out. |
| `toggle_monitor_slack_fresh_parent_total` | counter | `kind="uptime|ssl"` | Fresh-parent fallbacks: a reminder fired with no parent thread ts on file (initial Open delivery had failed), so the notifier synthesized a new parent. Non-zero in a healthy cluster suggests the retry budget is too small. |
| `toggle_monitor_ingress_reconcile_total` | counter | `result="added|skipped|removed"` | Registered; **not yet incremented in v0.1**. Tracked as a follow-up. |
| `toggle_monitor_worker_last_tick_seconds` | gauge | — | Unix time of the most recent check completion (success or failure). Drives the heartbeat liveness criterion. |
| `toggle_monitor_self_degraded` | gauge | — | `1` while the monitor considers itself blind (self-health degraded mode, ADR-0008), `0` otherwise. Emitted independently of Slack. |
| `toggle_monitor_self_degraded_entries_total` | counter | — | Number of times the monitor entered self-health degraded mode. |
| `toggle_monitor_maintenance_active` | gauge | — | `1` while a global maintenance pause is active, `0` otherwise (ADR-0020). |
| `toggle_monitor_maintenance_until_seconds` | gauge | — | Unix time the active pause ends, `0` when none is active. |
| `toggle_monitor_issues` | gauge | `source="kube-invalid\|slack-mapping\|missing-parent\|annotation"` | Operator-actionable issues currently detected — the same four sections `/issues` renders (ADR-0010). Refreshed once a minute. Zero is published, not dropped, so an alert on it can resolve. A source that can't read its input holds its last value rather than writing a zero. |

Plus the Go runtime + process collectors via
`promhttp` (`go_goroutines`, `go_gc_*`, `process_*`, etc.).

### Useful PromQL

```promql
# Down monitors right now:
sum(toggle_monitor_active_incidents{type="uptime"})

# 5m error rate per monitor:
sum(rate(toggle_monitor_checks_total{status="fail"}[5m])) by (monitor)

# Worker liveness: alert if no tick in 6 min.
time() - toggle_monitor_worker_last_tick_seconds > 360

# Slack delivery health: persistent failures need an operator (auth /
# channel / scope). Transient failures are usually noise the retry
# loop didn't catch — only worth looking at if sustained.
sum(rate(toggle_monitor_slack_post_total{reason="persistent"}[5m]))
sum(rate(toggle_monitor_slack_post_total{reason="transient"}[15m]))

# Retry-loop effectiveness. If `exhausted` ≫ `recovered`, the budget
# is too small for your link's failure profile.
sum by (outcome) (rate(toggle_monitor_slack_retry_total[15m]))
```

### Self-alerting on `/issues` (ADR-0010)

`/issues` only exists while someone is looking at it. The
`toggle_monitor_issues` gauge is what makes those misconfigurations
alertable — a `kube-invalid` row means an ingress host **is not being
probed at all**, and nothing pages when that count leaves zero.

The chart ships the rules, off by default:

```yaml
serviceMonitor:
  enabled: true          # required — the rules need the gauge scraped
prometheusRule:
  enabled: true
```

Four alerts, one per source, each individually toggleable under
`prometheusRule.issues.*` with its own `for` window and `severity`.
The windows are tuned to blast radius: `kubeInvalid` after 15m (a host
is unmonitored), a rejected `annotation` only after 1h (the monitor
still probes on its cascade value, and a chart rollout should be
allowed to settle). A fifth rule, `ToggleMonitorDown`, covers the case
none of the others can — while toggle-monitor is down it publishes no
gauge, so every rule above goes silent.

A sixth rule, `ToggleMonitorAMValueSourceRejections`
(`prometheusRule.amValueSources.*`), is not an `/issues` source. It
alerts on `toggle_monitor_am_value_source_rejections_total`, the counter
for namespace annotations an `alertmanager.match` rule could not use
(ADR-0013). Those are events, not a current set — an AM rule is
evaluated once per inbound alert — so the rule uses
`increase(…[window]) > 0` rather than a gauge threshold: `window` is how
long one rejection keeps the alert up, and `for` must stay well below it
or the alert can never trip.

If you point an Alertmanager receiver at toggle-monitor's own webhook
endpoint (ADR-0005), these land on `/alerts` alongside every other
alert it receives.

To write your own rules instead, leave `prometheusRule.enabled: false`:

```promql
# Anything at all needing an operator:
sum(toggle_monitor_issues) > 0

# Only the one that means something is unmonitored:
toggle_monitor_issues{source="kube-invalid"} > 0
```

### Dead-man's-switch rules (self-health, ADR-0008)

When a cluster-internal DNS/network outage blinds the monitor, its
self-health Slack notice usually cannot be delivered (Slack needs DNS
too) until connectivity returns. Prometheus scrapes pods **by IP** (k8s
service discovery) and therefore lives *outside* that DNS failure
domain — it is the authoritative "the monitor can't tell anyone"
signal. Configure **both** rules, covering the two failure modes:

```promql
# Pod alive but blind: self-health degraded mode is engaged.
toggle_monitor_self_degraded == 1

# Pod dead / unscrapeable / totally partitioned: either the target has
# vanished from service discovery, or no worker tick has landed for
# several minutes (adjust the threshold to a few probe intervals).
absent(up{job="toggle-monitor"}) == 1
or time() - toggle_monitor_worker_last_tick_seconds > 360
```

A push-heartbeat to a third party (healthchecks.io, Dead Man's Snitch)
is an option for Prometheus-less operators, but it would itself need
egress the outage may have killed — Prometheus's IP-based scrape is
strictly more resilient. See [Heartbeat](#heartbeat) for the outbound
option.

**Note — residual Slack-only outage:** self-health suppresses the storm
for the *network-blind* case. A pure Slack-only outage (probes fine,
only Slack unreachable) is not blindness, so it does not trip degraded
mode; the sub-threshold path can still emit up to `burstThreshold − 1`
late fresh-parent messages *per channel* when reminders fire after
Slack returns — bounded below your own burst line, and cross-channel
coalescing was deferred in ADR-0004.

Monitors that recover before any reminder re-posts their parent have
no Slack message to edit. Their recoveries pool per channel for
`burstWindow` from the first of them, then land as **one** green
message that lists every recovered monitor under the banner
`⚠️ Initial notification delivery failed. These monitors are back up.`
It has no mentions and no thread. A lone recovery in the pool still posts its own standalone
resolve. A restart drops the pool: those monitors are up in the DB and
the channel never heard of the incident. Only monitors whose Open post
actually failed (`monitors.uptime_open_failed_at`) count; a monitor no
message was ever sent for, such as a `dependsOn` child paused before
its Open flushed, recovers silently. See
[ADR-0017](adr/0017-group-orphan-resolves.md).

**Sizing `burstWindow`.** The `burstThreshold − 1` bound above only
holds if the dispatcher counts a whole outage. It counts monitors down
inside `slack.coalesce.burstWindow` (default `5m`), so that window must
be wider than your widest `monitors[].interval` — the scheduler jitters
each monitor's first tick across a full interval, so an outage reaches
the dispatcher as a trickle spread over roughly one interval, not as a
burst inside one `pendingWait`. With `burstWindow` set too narrow the
count never reaches `burstThreshold` and every monitor pages
separately. See [ADR-0015](adr/0015-cumulative-burst-window.md).

**If an outage still produced one message per monitor,** check in this
order:

1. `slack.coalesce.burstWindow` vs the widest `monitors[].interval`.
2. `slack.coalesce.burstThreshold` — lower it (minimum `2`) to shorten
   the individual prefix.
3. Whether the `selfHealth:` block is present at all. It is opt-in;
   omitting it disables ADR-0008 degraded mode entirely, so a
   monitor-blind outage manufactures one incident per monitor instead
   of one self-health notice. `toggle_monitor_self_degraded` never
   leaving `0` during a known blind outage is the tell.
4. `monitors[].critical: true` — critical monitors bypass the
   dispatcher by design and always page individually.

## Logs

Structured JSON via stdlib `slog`. One line per log entry.

```json
{"time":"2026-05-22T02:30:39Z","level":"INFO","msg":"http server listening","addr":"[::]:8080"}
{"time":"2026-05-22T02:30:41Z","level":"INFO","msg":"monitor removed from config (soft-deleted)","slug":"legacy-api","was_status":"up"}
{"time":"2026-05-22T02:30:42Z","level":"WARN","msg":"reminder skipped: no parent thread ref","monitor":"api"}
```

Log levels:

- `INFO` (default): state transitions, Slack post outcomes, config
  load summary, ingress reconcile summary, startup + shutdown.
- `WARN`: best-effort failures the worker recovered from (Slack
  retry exhausted, snapshot pruning hiccup, soft-delete lookup
  miss, **scheduler tick error**, **SSL apply failure**, **kube
  reconcile failure**).
- `ERROR`: operator-actionable failures — Slack notifier sink
  errors, HTTP listener crash, recovered goroutine panics. These
  are also the events forwarded to Sentry when the integration is
  enabled (see [Sentry](#sentry) below).
- `DEBUG` (opt-in): every check result, full Slack call detail,
  individual ingress events. Toggle via `--log-level=debug`.

### Sentry

The binary ships with an optional Sentry forwarder (see
[`config-schema.md`](config-schema.md) §`sentry`). When enabled, two
classes of events reach Sentry:

1. **`ERROR`-level slog records.** Routine failures (monitor probes
   failing, transient apiserver errors, SSL cert problems) are
   classified WARN by design and never reach Sentry — they belong
   in Prometheus + the Slack alerting pipeline. The remaining ERROR
   sites (`event sink`, `ssl sink`, `http server`, `recovered
   panic`) are what an operator should look at.
2. **Recovered panics** in the HTTP server, scheduler worker, and
   kube reconciler. Each carries a full stacktrace.

Each event is tagged with `monitor=<slug>` (when applicable),
stamped with the binary's build-time `version` as the release, and
labelled with `environment` from the YAML config. The bridge is a
no-op when `sentry.enabled: false` or the `sentry:` block is absent.

### Secret masking

Anything wrapped in `secret.SecretString` (DB password, Slack bot
tokens) gets masked at the slog formatter layer: `SU****RD` for
length ≥ 8, `****` otherwise. The asterisk count is fixed at 4 so
logs don't leak the true secret length.

## Schema migrations

Migrations live in
[`internal/migrate/migrations/`](../internal/migrate/migrations/),
embedded into the binary via `embed.FS`. Run on the same binary:

```bash
toggle-monitor migrate            # apply pending migrations
toggle-monitor migrate --check    # exit 0 if already at the latest version
```

The Helm chart wires this as an ArgoCD `PreSync` hook (or a Helm
`pre-install,pre-upgrade` hook on non-ArgoCD installs), so the
migrate Job runs before the new app pod rolls out.

**The app refuses to start when the schema version doesn't match
its embedded migrations.** If you see `schema at version N; binary
expects M (run toggle-monitor migrate)`, the migrate Job didn't run
— check `kubectl logs job/<release>-migrate-<rev>` in ArgoCD's
sync history.

## Heartbeat

Optional outbound deadman to any healthchecks.io-compatible URL:

```yaml
heartbeat:
  url: https://hc-ping.com/<uuid>
  interval: 1m
  failOnStalledWorker: true
```

Behavior:

- Every `interval`, POST a JSON body `{"openIncidents": N,
  "lastTickAt": "<RFC3339>"}` to `url`.
- Stall criterion: `now - lastTick > max(2 × interval, 6 min)`. The
  6-min floor avoids false stalls when the smallest monitor
  interval is 5 min.
- When stalled AND `failOnStalledWorker: true`, the POST goes to
  `{url}/fail` (healthchecks.io's "fail" convention; other deadman
  services accept the same path).
- On graceful shutdown the binary sends one final
  `{"event":"shutdown"}` POST to `url`.
- During a maintenance pause the stall check is skipped (no probe
  runs, so `lastTick` stops moving), and every POST goes to `url`.
  After the pause the worker gets the full liveness threshold, counted
  from the last beat that saw the pause, to complete its first check.

Omit the `heartbeat:` block to disable the loop entirely.

## Slack message preview (CLI)

Sanity-check the bot token, channel binding, and message rendering
without waiting for a real monitor to flap:

```bash
# Uptime: Down → 2 reminders → prompt → Resolve
toggle-monitor slack test uptime --channel ops-alerts

# SSL: Expiring → 2 reminders → prompt → Renewed
toggle-monitor slack test ssl --channel ops-alerts
```

Useful flags: `--name`, `--reminders N`, `--interval 5s`, `--no-prompt`
(skip the "press Enter to resolve" pause), `--config <path>` (defaults
to `deploy/local/config.yaml`), and `--notify` (repeatable or
comma-separated): exercise the mentions row with userMapping slugs or
raw Slack markup, e.g.:

```bash
toggle-monitor slack test uptime --channel ops-alerts \
    --notify oncall --notify '<!here>'
```

Both commands hit the real Slack API against the channel's `tokenEnv`,
so pick a low-traffic channel.

## Slack workspace + userMapping health

Two background checks keep the Slack integration honest:

| Check | Cadence | What it does |
|---|---|---|
| Workspace `auth.test` | Hourly | Calls `auth.test` for every distinct bot token. Multi-workspace (different `team_id`s) was already rejected at startup; this catches token rotation / revocation. Cached state surfaces in the UI. |
| `userMapping` revalidation | 24h | Calls `users.info` per `U…` ID and `usergroups.list` once for all `S…` IDs. Flagged entries appear in the homepage "Slack mapping issues" panel until fixed. |

A transient `auth.test` failure at startup is a **warning**, not a
blocker; the cache surfaces in the UI and the next hourly tick
retries. A multi-workspace mismatch refuses to start.

## Common failure modes

### App CrashLoopBackOff with `schema at version N; binary expects M`

The migrate Job didn't run, or partially ran. Check
`kubectl logs job/<release>-migrate-<rev>`. Re-trigger by deleting
the failed Job (ArgoCD will recreate on next sync).

### `/readyz` returns 503 but `/healthz` is 200

The DB hasn't connected yet, OR the config hasn't been loaded.
Check the most recent INFO/ERROR log lines for `database connect
failed, retrying`. Startup tolerates ~60s of backoff before
exiting.

### `slack workspace check: slack tokens span multiple workspaces`

v1 is single-workspace only. Every channel's `tokenEnv` must
resolve to a bot token whose `auth.test` returns the same
`team_id`. Either consolidate to one workspace or wait for the v2
multi-workspace work.

### Monitor stuck at `temporary-paused` after parent recovers

The next tick re-evaluates. A parent that is itself
`temporary-paused` holds the child as a down one does, so a nested
tree resumes one level per tick: the parent's next tick resumes it,
then the child's next tick probes normally. If the child is stuck for
longer than its parents' intervals added up, check whether its parent
chain still has a down node somewhere (a transitive `dependsOn`).

### An annotation on an Ingress or Namespace has no effect

Check `/issues` → "Rejected annotation values", or the discovery detail
page for that host. A `*From` value that fails validation is dropped
with a warning and the monitor keeps probing on its cascade value
(ADR-0009), so there is no outage to notice — only the warning.

Common causes, in rough order of frequency:

- The `notify` entry is not a `slack.userMapping` slug. Annotations may
  only select from the reviewed roster; raw `<@U123>` markup is
  rejected on purpose.
- The `slack` value names a channel that isn't in `slack.channels[]`.
- The `path` value doesn't start with `/`.
- No rule in the tree reads that annotation key. The cluster carrying
  an annotation does nothing on its own — a `config:` block has to
  declare a `*From` for it. Run `toggle-monitor explain --ingress
  ns/name` and look at the `provenance:` block.
- The annotation renders empty (`{{ .Values.x | join "," }}` over an
  empty list). Empty is treated as *absent*, so the `default:` or the
  cascade value applies — deliberately, so a values typo can't resolve
  to "notify nobody".
- For `namespaceAnnotation:` sources, the pod lacks
  `get/list/watch namespaces`. Check the ClusterRole.

Changes take up to `kube.resyncInterval` (30m default) to be picked up.

### Ingresses don't appear under `/discovery`

- `rbac.ingressWatch` must be `true` in the values file
  (default). Without the `ClusterRole`, `client-go` can't list
  Ingress resources.
- The `kube:` block must be present in `config`. Without it,
  auto-discovery is disabled even if RBAC is in place.

### Slack alerts not posting

1. **Distinguish noise from a real problem.** Check
   `toggle_monitor_slack_post_total` partitioned by `reason`:
   - `reason="persistent"` — operator-actionable. Auth / channel /
     scope. **Fix in config or in Slack.**
   - `reason="permanent_bug"` — we sent a malformed Block Kit
     payload. **File a bug.** These also forward to Sentry.
   - `reason="transient"` — the retry loop already gave up on a
     transient (DNS, 5xx, 429). Usually network noise; only worth
     digging into if sustained or correlated with `fresh_parent_total`.
2. Check the logs:
   - `level=ERROR msg="event sink: slack failure"` carries
     `slack_code`, `slack_method`, `attempts`, `elapsed_ms`. The
     `slack_code` (`invalid_auth`, `channel_not_found`,
     `not_in_channel`, `missing_scope`, …) tells you what to fix.
   - `level=WARN msg="event sink: transient slack failure"` is the
     budget-exhausted case — same fields, no Sentry.
3. The homepage Slack mapping panel flags bad userMapping entries
   within 24h of revocation.

### Long-running Slack outage during a state transition

The DB transition is committed; Slack delivery is retried (default
10s budget) and, if still failing, logged at WARN. The notifier
recovers later via the reminder cadence:

- A failed uptime `Open` post sets `monitors.uptime_open_failed_at`;
  storing a parent ts or resolving clears it. A delivered parent whose
  thread ts cannot be stored (the write is retried twice, 100ms then
  200ms apart) sets the mark too, so its recovery posts the late-notice
  resolve instead of nothing. The SSL thread ts gets the same retry.
- For a missed `Open`, the next `Reminder` tick posts a **fresh
  Down parent** with the banner `⚠️ Initial notification delivery
  failed. This alert is current.`, persists its ts, and subsequent
  reminders thread onto it normally. This emits
  `toggle_monitor_slack_fresh_parent_total{kind="uptime"}` (or
  `kind="ssl"` for the SSL path). A monitor with no parent and no
  failed `Open` gets a plain Down parent instead: no banner, no
  fresh-parent count. A `dependsOn` child resumed still down after its
  parent recovered does not wait for this: its first resumed tick
  routes it to the dispatcher as an `Open`, so children that resume
  down together land as one digest, or as at most `burstThreshold − 1`
  individual pages first.
- For a missed `Resolve` with no parent on file, the standalone
  resolve post is rendered with the same body as the parent edit
  (status, downtime, details) — so operators still get the full
  story even when both Open and Resolve missed delivery. Non-critical
  monitors wait `burstWindow` first; two or more such recoveries on one
  channel post as a single grouped message instead (ADR-0017). A
  recovery with no parent and no failed `Open` posts nothing (logged at
  INFO as `resolve of a never-announced incident`).
- A recovery that arrives while its monitor's `Open` is still being
  posted waits for that post and edits the message it produced. An
  `Open` that reaches the notifier after its own recovery posts nothing
  (logged at INFO as `open of an incident already announced or
  resolved`). See [ADR-0018](adr/0018-serialize-uptime-deliveries-per-monitor.md).

This is intentional: the design favors "DB is the source of truth,
Slack is best-effort" over blocking the worker on a Slack outage.
The fresh-parent fallback ensures we don't go fully silent across a
sustained outage; non-zero `fresh_parent_total` in a healthy cluster
suggests the retry budget should be tuned up.

## ICMP (ping monitors)

`pingMonitors:` sends real ICMP echo requests from the pod. The process
runs as nonroot (UID/GID 65532) and has **no CAP_NET_RAW** — it uses an
*unprivileged* ICMP datagram socket instead, which the kernel grants
only to processes whose GID falls inside `net.ipv4.ping_group_range`.

Enable it in the chart:

```yaml
ping:
  enabled: true      # renders the pod sysctl net.ipv4.ping_group_range: "65532 65532"
```

`net.ipv4.ping_group_range` is a Kubernetes **safe** sysctl: namespaced
per-pod, no kubelet flag, no node configuration, and not itself a
restricted-PodSecurityStandard violation (verified on a namespace
enforcing `restricted`).

Some runtimes already widen the range for every sandbox —
containerd's `enable_unprivileged_icmp` sets `0 2147483647` and is on by
default in containerd 2.x, so pods there can ping with no sysctl at all.
Others (older containerd, CRI-O, or an explicit
`enable_unprivileged_icmp = false`) leave the pod's network namespace at
the kernel default `1 0`, where the socket call fails. Setting it in the
chart makes ping work the same way on every cluster. To check what your
nodes do:

```bash
kubectl run icmp-check --rm -it --image=busybox:1.36 --restart=Never \
  -- cat /proc/sys/net/ipv4/ping_group_range
# "0  2147483647" → the runtime already allows it
# "1  0"          → the sysctl is required
```

The binary calls a one-shot preflight at startup whenever
`pingMonitors` is non-empty, so a pod missing the sysctl fails loudly:

```
ping monitors declared but ICMP is unavailable: open unprivileged ICMP
socket: … permission denied — the process GID must be inside
net.ipv4.ping_group_range …
```

That is deliberate. Without it the pod would start and report every
ping target as down for a purely local reason.

### Ping monitors all down, everything else fine

In order of likelihood:

1. **`ping.enabled` is false** — but then the pod is in
   CrashLoopBackOff with the message above, not running (unless the
   runtime allows unprivileged ICMP on its own, in which case ping works
   without the sysctl and this is not your problem).
2. **NetworkPolicy.** A `NetworkPolicy` can only select TCP, UDP and
   SCTP; it has no ICMP protocol. A namespace with a default-deny
   egress policy therefore blocks echo requests and *cannot* re-allow
   them in stock NetworkPolicy — you need a CNI-specific rule
   (`CiliumNetworkPolicy` with an `icmps:` rule, or a Calico
   `GlobalNetworkPolicy`).
3. **The target drops ICMP.** Plenty of hosts and cloud load balancers
   answer HTTP but never answer a ping. Confirm from outside the
   cluster before treating it as an outage.
4. **Egress firewall / security group** strips ICMP on the way out of
   the node.

### Why a ping monitor has no status code

ICMP carries no application-level reply code, so the check persists
code `0` — which the store writes as NULL and the detail page renders
as no code at all. Only the error line distinguishes the failure modes
(`resolve …` for DNS, `echo … i/o timeout` for no reply).

## Backups + retention

- **Postgres backups** are CNPG's responsibility (WAL archiving +
  scheduled backups). The binary doesn't manage them.
- **Alert history** is kept forever in v1. At ~10–100k rows/year
  for 200 monitors the table stays small.
- **Soft-deleted monitors** are kept indefinitely; slug reuse
  reattaches to the old history.
- **No manual purge CLI/endpoint.** If retention ever matters, run
  SQL directly via `psql`.

## Operator runbooks

### Adding a static monitor

1. Edit the YAML in the ConfigMap (via your usual GitOps path).
2. `stakater/reloader` (if installed) restarts the pod. Otherwise
   `kubectl rollout restart deploy/<release>`.
3. The startup reconcile inserts the monitor; the scheduler picks
   it up immediately.

### Removing a static monitor

1. Delete the entry from the YAML.
2. After the rolling restart, the lifecycle reconcile detects the
   missing slug, soft-deletes the row, and posts:
   - An in-thread closeout reply + parent edit if the monitor was
     down at the time.
   - A non-threaded `⚠️ Monitor removed` warning to the
     last-known channel.

The detail page remains accessible via the slug; the listing
hides it by default (use `?archived=true` to surface).

### Rotating the Slack bot token

1. Replace the Secret's `bot-token` value.
2. The pod restarts via `stakater/reloader`.
3. The startup `auth.test` validates the new token. If multiple
   tokens are in play (multiple channels with distinct `tokenEnv`s),
   all must agree on `team_id`.

### Rotating the Postgres password

1. Replace the Secret's `password` value.
2. The pod restarts. The startup connect retries up to ~60s of
   exp-backoff against the new credential.

### Maintenance window

Use the global maintenance pause on `/admin` (ADR-0020). It needs the
`admin:` block and both env vars set (see
[`config-schema.md`](config-schema.md) §2d).

**Pause.** Open `/admin`, pick a duration (1h, 2h, 4h, 8h, 24h, or
custom hours up to 72h) and enter a reason (up to 500 characters).
The reason is the only context the team gets, since the credentials
carry no identity. There is no indefinite pause: every pause ends on
its own at expiry.

While the pause is active:

- No uptime probe runs and nothing about uptime is recorded or posted.
  A probe in flight when the pause starts is discarded.
- Open incidents freeze as they are. Pending monitors that were never
  announced are dropped without a post. No digest reminders,
  promotions, on-demand parent probes or self-health notices.
- Kube removal notices keep posting.
- Alertmanager alerts keep posting unless the pause was started with
  **Also hold Alertmanager notifications** (see below).
- The heartbeat skips its stall check, so the external deadman stays
  quiet.

**Extend.** Sets a new end time, capped at 72h from now. The AM hold
setting stays as it was.

**Resume reminder.** `admin.resumeReminder.before` (default 30m) before
the end, a reminder replies in the pause announcement's thread with the
end time, a link to `/admin` and the `resumeReminder.notify` mentions.
Extend from there if the work is not done. Extending after the
reminder arms a new one for the new end time; an extend that leaves
less than `before` sends none, and so does a pause shorter than
`before`. If the pod is down at the due time and back before the end,
the reminder goes out late, once. The reminder is marked sent in
`maintenance_windows.reminded_until` before it is posted, so a restart
never sends it twice; a crash between the mark and the post, or a
failed post, loses it (logged as `maintenance: subscriber failed`).

**Resume.** Ends the pause now. Otherwise it ends at expiry. If the pod
was down at expiry, the window closes at the next startup and is
announced then. On either end, each monitor runs at its next normal
tick with no grace period and resolves or continues its incident.
`downtime_seconds` for an incident open across the pause includes the
pause. Reminder timers shift by the pause span, for a monitor announced
on its own (critical, or in individual mode) as for a digest, so the
pause neither fires a catch-up reminder nor counts toward the next one:
a monitor last reminded 10 minutes before a 30-minute pause, with a
20-minute `reminderInterval`, sends its next reminder 10 minutes after
the pause ends. This holds across a pod restart during the pause, or
while the pod was down at expiry. Only the latest pause shifts a
monitor's timer: if a monitor commits no check between two pauses
(held by `dependsOn`, say), the earlier one still counts. SSL expiry
reminders do not shift.

**Alertmanager hold.** The checkbox is off by default and fixed for the
life of the pause. When on, alerts are stored but not posted. At the
end a flush posts held alerts still firing (with a note giving when
they fired), applies held resolves to their existing messages, skips
alerts that fired and resolved inside the window, and respects
`rateLimit.perChannel` for the parents it posts. See
[`alertmanager.md`](alertmanager.md#hold-during-maintenance).

**Announcements.** Pause, extend, resume and expiry each post to Slack
with the reason and end time, to `admin.announceChannels` or to every
configured channel. Titles use `admin.label` as the subject ("tc-talos
monitoring paused"). The pause post is top level; extend replies in its
thread, and resume or expiry reply in the thread and are also sent to
the channel. The thread refs live in `maintenance_announcements`. A
channel with no stored pause post gets top-level posts. The end announcement includes the AM flush counts
when the hold was on. They go out just after the change is saved, not
inside the admin request, so the page returns before Slack answers. A
failed post is logged (`maintenance: subscriber failed`) and not
retried. Announcements still queued at shutdown get until the shutdown
deadline; any left are logged (`maintenance: events not delivered`).

**Where it shows:**

- Every internal UI page shows a banner while paused, headed with
  `admin.label` ("tc-talos monitoring paused"): end time, relative
  time, reason, and whether AM is held.
- The homepage shows the last pause (date, duration, reason) for 7 days
  after it ends.
- `/status/{slug}` shows "Maintenance until <time>", which outranks
  Operational and Degraded. It omits the reason.
- History lives in the `maintenance_windows` table; `/admin` lists the
  last 20 pauses.

**Alert on a long pause.** A pause during a real outage hides it.
Suggested rules:

```promql
# A pause has been active for the last 8h.
min_over_time(toggle_monitor_maintenance_active[8h]) == 1

# A pause is set to run more than 24h from now.
toggle_monitor_maintenance_active == 1
and toggle_monitor_maintenance_until_seconds - time() > 86400
```

**Without `/admin`.** Scaling to zero still works, but state
transitions while scaled to zero are lost, and the healthchecks.io
check needs pausing by hand first:

1. Pause the healthchecks.io check.
2. `kubectl scale deploy/<release> --replicas=0`.
3. Do the maintenance.
4. `kubectl scale deploy/<release> --replicas=1`.
5. Resume the healthchecks.io check.

## See also

- [Architecture](architecture.md) — how the modules fit together.
- [Design decisions](internal/design-decisions.md) — the rationale behind
  every locked choice.
- [Config schema](config-schema.md) — per-field reference.
- [Helm chart README](../deploy/helm/toggle-monitor/README.md) —
  deployment + values reference + production checklist.
