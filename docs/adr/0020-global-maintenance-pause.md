---
status: accepted
date: 2026-12-06
deciders: [monitoring-team]
---

# ADR 0020 — Global maintenance pause behind an authenticated /admin page

**Status:** Accepted
**Date:** 2026-12-06
**Relates to:** ADR-0004 (burst dispatcher, `temporary-paused`),
ADR-0005 (Alertmanager receiver), ADR-0008 (self-health), ADR-0003
(status pages), ADR-0019 (row-locked commits).

## Context

During planned maintenance (cluster upgrades, database migrations) every
monitor fails at once. The burst dispatcher limits the noise, but the
team still gets a digest, reminders every `repeatInterval`, and a stream
of opens and resolves as services come back. The only pause that exists
is `temporary-paused`, which dependsOn sets per monitor. Nothing lets an
operator stop monitoring for a while and have it start again on its own.

The web UI has no auth and no write endpoints. The deployment runs one
replica with `strategy: Recreate`, and any config or secret change
restarts the pod.

## Decision

### The pause

One global switch. While a pause is active, no uptime probe runs and
nothing about uptime is recorded or sent.

- Every pause has a duration and ends on its own at expiry. The form
  offers 1h, 2h, 4h, 8h, 24h and custom hours, capped at 72h. There is no
  indefinite pause, so a forgotten one cannot silence monitoring for
  good.
- An operator can resume early or extend. Extending sets a new end
  time, capped at 72h from now.
- A reason is required, at most 500 characters. Static credentials
  carry no identity, so the reason is the only context the team gets.

### State

Pauses live in a new append-only table, `maintenance_windows`:
`started_at`, `until`, `ended_at`, `end_kind` (`expired` or `resumed`),
`reason`, `extend_count`, `hold_am`. A partial unique index on
`ended_at IS NULL` allows one active pause at most. The table keeps
history for the UI and survives pod restarts.

The pause is an overlay. It never writes `monitors.status`, so
dependsOn's `temporary-paused` and every incident keep their own state
underneath it. An in-process `maintenance.Manager` caches the active
window so hot paths read it without a query. It ends a window whose
`until` has passed within seconds, and at startup, so a pod that was
down at expiry closes the window late and announces it.

The database write and the cache update happen together, so every gate
flips the moment a change is saved. Subscribers (the dispatcher drop,
the Alertmanager flush, the gauges, the announcements) run afterwards
on one worker goroutine, in order, with a two-minute budget per event,
so a slow Slack never holds the admin request or startup. On shutdown
the worker drains what is queued until the shutdown deadline.

### Uptime pipeline while paused

- The scheduler checks the pause at the top of `Tick`, before each
  probe attempt, before it writes `temporary-paused`, and inside
  `CommitCheck`'s `decide`. A probe already in flight when the pause
  starts is discarded, not committed, and so is one that a whole pause
  started and ended under.
- A check committed just before a pause starts still has its
  side effects. Its Open or Reminder is not posted (the Open is
  announced on the first check after the pause), its SSL pass is
  skipped, and its Resolve is posted, so a message already in the
  channel never stays down. Push-propagation from its Open still writes
  `temporary-paused` to the children, which posts nothing.
- Open incidents freeze as they are. On resume each monitor runs at its
  next normal tick, with no grace period, and resolves or continues its
  incident. `downtime_seconds` includes the pause window. No uptime
  percentage exists for it to skew.
- The pause does not count toward an announced incident's reminder. On
  a down monitor's first committed check after the pause, `decide`
  moves `last_reminder_at` (`opened_at` before the first reminder)
  forward by the part of the pause after it, and writes it with the
  check. The first check is the one whose row was last checked before
  the newest pause started; its write moves `last_checked_at` past the
  pause, so no later check shifts again, across restarts too. Only the
  newest pause is cached, so an older one a monitor sat through without
  a committed check still counts. Never-announced incidents, announced
  again as an Open, keep their clock. SSL reminders do not shift: their
  cadence follows the certificate's real expiry.
- The coalesce evaluator freezes: no digest reminders, no promotions,
  no pending-pool expiry. Members still pending and never announced
  when the pause starts are dropped without a post, and so are those of
  an individual flush the pause interrupts. Each is announced on its
  first failing check after the pause, which the scheduler recognises
  from the start of the newest window, including one from before a
  restart. Digest heartbeat and reminder clocks shift by the paused
  span, also across a restart inside the pause. No on-demand parent
  probe or self-health re-probe runs. The self-health notifier stays
  quiet.
- Kube removal notices keep posting. They describe config changes, not
  probe results.
- The heartbeat skips its worker-stall check while paused, so a pause
  does not trip the external deadman.

### Alertmanager hold

The Alertmanager receiver keeps forwarding during a pause unless the
pause was started with "Also hold Alertmanager notifications" (default
off, fixed for the life of the pause).

While held, alerts are stored as usual and nothing goes to Slack:

- A firing alert is stored with `held_at` set. `slack_ts IS NULL` alone
  already means "crash before post", which AM's next repeat-firing would
  post, so the hold needs its own marker.
- A resolve of an alert posted before the pause marks the row resolved
  and sets `resolve_held_at`. A late resolve with no open row is dropped.

When the pause ends, a flush runs:

- Held alerts still firing are posted through the normal per-channel
  rate limiter, with a note giving the time they fired during
  maintenance. Those over the rate limit get the existing throttle
  notice and stay stored.
- Held resolves get their parent edit and thread reply. They skip the
  rate limiter, like a live resolve with a parent (see ADR-0005).
- Alerts that fired and resolved inside the window are not posted. They
  stay in `/alerts`.

The end-of-pause announcement reports how many held alerts were posted
and how many resolved during the window.

Alerts whose `alertmanager.match` rules resolve `critical: true` (a
rule-level directive beside `ignore:`, deepest wins, `ignore: true`
wins over it) are never held. Each delivery is decided from the current
tree: a critical alert posts and resolves live, its parent carries a
"Critical: posted during maintenance" line, and the row records
`hold_bypassed_at` so later edits keep that line. Critical alerts also
skip the per-channel rate limiter and spend none of its budget. A
critical delivery takes no part in the hold's delivery ordering, since
it writes no held marker and may post during a hold. A row held before
a config change made it critical gets the normal flush.

### Announcements

Pause, extend, resume and expiry each post to Slack with the reason and
end time. They go to every configured channel unless
`admin.announceChannels` lists slugs, each posted once. `admin.label`
(default "Monitoring") is the subject of every title and of the UI
banner, so a team running several instances can tell them apart.

The pause post is top level, and its ts is stored per channel in
`maintenance_announcements`. Later messages of the window reply in that
thread: extend and the resume reminder as plain replies, resume and
expiry also sent to the channel. With no stored ts, or when the slug
now maps to another Slack channel, the message posts top level.

### Resume reminder

`admin.resumeReminder.before` (default 30m, 0 disables) before the end,
a reminder replies in the pause thread with the end time, a link to
`/admin` and the `resumeReminder.notify` mentions. It is armed only
when `before` fits after the moment the end time was set: the start for
a new pause, the extend for an extended one. An extend after the
reminder arms one for the new end time. Resume and expiry send none.

The manager's expiry loop checks for a due reminder. It claims it by
setting `maintenance_windows.reminded_until` to the window's `until` in
a conditional update, then queues it on the event worker, so it stays
ordered with extend and resume. Delivery is at most once per `until`:
the claim is committed before the post, so a restart never sends a
second one, and a crash between claim and post, or a failed post,
loses it. A reminder is a nudge, and a duplicate in the channel is
worse than a rare miss. A pod down at the due time and up before the
end sends it late, once. A queued reminder whose window ended or moved
its end time before delivery is dropped.

### Admin page and auth

`/admin` uses HTTP Basic Auth with a constant-time compare against
`admin.usernameEnv` and `admin.passwordEnv`, which follow the existing
`*Env` pattern and come from a Kubernetes Secret through
`envFromSecrets`. If either is unset or empty, `/admin` returns 404 and
startup logs that admin is disabled.

Browsers resend Basic credentials on every request, so each write is a
POST that carries a CSRF token and must come from the same origin. The
page holds the current state, the pause form, extend, resume now, and
the last 20 pauses. The nav shows the admin link only when admin is
enabled.

### Visibility

- Every internal UI page shows a banner while paused: end time,
  relative time, reason, and whether AM is held.
- The homepage shows the last pause (date, duration, reason) for 7 days
  after it ends.
- `/status/{slug}` shows "Maintenance until <time>", which outranks
  Operational and Degraded. It omits the reason, which may be internal.
- Gauges `toggle_monitor_maintenance_active` (0/1) and
  `toggle_monitor_maintenance_until_seconds` let a Prometheus rule catch
  a pause that runs long.

## Consequences

- A pause during a real outage hides it until the pause ends. The cap,
  the banner, the announcements and the gauges keep a pause visible.
- Downtime numbers for incidents open across a pause include the pause.
- The UI gains its first write path and its first auth. Read-only pages
  stay unauthenticated.
- Prometheus silences remain the tool for muting AM alerts during
  maintenance without starting a pause.
- Scoped pauses (per namespace, group or monitor) are out of scope.
  They can reuse the manager and the overlay.

## References

- `internal/maintenance`: `Manager`
- `internal/scheduler/scheduler.go`: `Tick`
- `internal/coalesce/manager.go`: evaluator loop
- `internal/alertmanager/handler.go`: hold gate and resume flush
- `internal/web`: `/admin`, banner, status page state
- `internal/migrate/migrations/0015_maintenance.up.sql`
- `internal/migrate/migrations/0016_maintenance_reminder.up.sql`
