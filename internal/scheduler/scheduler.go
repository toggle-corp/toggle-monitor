// Package scheduler drives one ticker per monitor with startup jitter
// and in-cycle retries, honoring dependsOn gating and context cancel.
package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/proxy"

	"github.com/toggle-corp/toggle-monitor/internal/alert"
	"github.com/toggle-corp/toggle-monitor/internal/probe"
	tmsentry "github.com/toggle-corp/toggle-monitor/internal/sentry"
	"github.com/toggle-corp/toggle-monitor/internal/slack"
	"github.com/toggle-corp/toggle-monitor/internal/store"
)

// Plan is everything the scheduler needs to drive one monitor. It is
// derived from the YAML config (config.Monitor) plus the global
// httpClient.userAgent — the config package owns the source of truth;
// the scheduler operates on this flatter shape so it doesn't need to
// import config.
type Plan struct {
	Slug string
	// Kind is the probe kind: "http" (default), "smtp" or "ping".
	// Display + plan-equality only; the actual probe behaviour lives in
	// Prober.
	Kind         string
	FriendlyName string
	URL          string
	HTTPMethod   string
	// Host / Port / TLSMode describe an SMTP monitor; a ping monitor
	// sets Host only; all three are empty for HTTP. Carried for the
	// detail UI; the probe itself reads them via Prober.
	Host                string
	Port                int
	TLSMode             string
	AcceptedStatusCodes []int
	Interval            time.Duration
	Timeout             time.Duration
	Retries             int
	RetryBackoff        time.Duration
	FollowRedirects     bool
	// Prober runs one probe tick and returns the neutral probe.Result.
	// Resolved by the wiring layer (httpcheck.Config / smtpcheck.Config /
	// pingcheck.Config all satisfy probe.Prober). The scheduler is
	// probe-agnostic: it
	// never inspects Kind to decide how to probe, only Prober.
	Prober probe.Prober
	// TLSInsecureSkipVerify disables Go's TLS chain verification on
	// the probe — for endpoints with self-signed certs we intentionally
	// trust. Implies SSL state is forced to skipped.
	TLSInsecureSkipVerify bool
	// ProxyDialer routes the probe through an outbound proxy
	// (currently SOCKS5). Resolved from the YAML `proxies:` block at
	// startup, looked up by the lifecycle per monitor's proxy slug.
	// nil → direct dial. Carried for plan-equality; the Prober already
	// holds its own dialer.
	ProxyDialer proxy.Dialer
	// Proxy is the slug of the configured outbound proxy (or empty
	// for direct dial). Carried alongside ProxyDialer so the UI can
	// surface *which* proxy applies without reflecting on the dialer.
	Proxy string
	// Preset is the kube preset slug that produced this plan. Empty
	// for YAML-static monitors. Surfaced in the detail UI so the
	// operator can tell at a glance which preset drove a given
	// auto-discovered monitor's config.
	Preset           string
	UserAgent        string
	ReminderInterval time.Duration
	ChannelSlug      string   // slack destination slug; empty disables Slack output
	Mentions         []string // pre-resolved raw Slack markup (parent-only)
	DependsOn        []string // upstream static-monitor slugs; any of them down or paused pauses this monitor
	// Critical opts the monitor OUT of alert coalescing: its uptime
	// events post an immediate, individually-paged per-monitor message
	// (the legacy EventSink path) instead of joining the per-channel
	// digest. dependsOn pause still wins — a paused critical monitor
	// stays silent. Default false → the monitor coalesces.
	Critical bool

	// SSL thresholds; SSL evaluation is skipped when all are zero
	// (which is also the case for plaintext monitors).
	SSLAlertThreshold      time.Duration
	SSLEscalationThreshold time.Duration
	SSLReminderInterval    time.Duration
	// TLSBearing marks a monitor whose probe presents a certificate we
	// track for expiry (HTTPS, or SMTP with starttls/implicit). False →
	// SSL state is ssl-skipped. Generalizes the former IsHTTPS flag.
	TLSBearing bool
}

// EventSink is the seam the scheduler uses to dispatch alert events
// (open / reminder / resolve). Production wires
// slack.Notifier.Notify; tests can pass nil to disable. The monitor
// row is the snapshot store.CommitCheck read before its write, so
// callers see thread refs that are about to be cleared on resolve.
type EventSink func(ctx context.Context, m store.MonitorRow, channelSlug string, mentions []string, event *alert.Event) error

// SSLSink is the analogous seam for SSL events.
type SSLSink func(ctx context.Context, m store.MonitorRow, channelSlug string, mentions []string, event *alert.SSLEvent) error

// GroupMember is the display data a monitor contributes to the digest
// when its uptime event is routed into the coalescing layer.
type GroupMember struct {
	Slug         string
	FriendlyName string
	Mentions     []string
}

// GroupSink is the seam the scheduler uses to stage non-critical uptime
// transitions into the alert-coalescing layer (internal/coalesce). Under
// ADR-0004 the primary entrypoint is Route, which lets the dispatcher
// decide individual-vs-group routing per channel. Down/Up are retained
// as deprecated shims while wiring catches up; Pause is the
// push-propagation hook (parent failed → child rolled into parent's
// narrative). Reminders are NOT forwarded for non-critical monitors —
// the dispatcher and group evaluator own those.
type GroupSink interface {
	Down(ctx context.Context, channel string, m GroupMember, at time.Time)
	Up(ctx context.Context, channel, slug string, at time.Time)
	Pause(ctx context.Context, channel, slug string, at time.Time)
	// Route hands the dispatcher a full event payload. The dispatcher
	// branches on event.Type and channel mode (individual / pending /
	// group). Row + mentions are required so a sub-threshold flush can
	// call the per-monitor notifier with the same payload it would
	// have received in the legacy direct-EventSink path.
	Route(ctx context.Context, channel string, m GroupMember, row store.MonitorRow, mentions []string, event *alert.Event)
}

// PushPropagation is the hook the scheduler invokes after a parent
// monitor's tick emits EventOpen (ADR-0004). The hook is expected to
// look up the parent's descendants through reverse-dependsOn, persist
// each as temporary-paused, and call GroupSink.Pause for its channel —
// so the parent's failure pages once and the children silently roll
// into its narrative instead of each generating their own alert.
//
// nil disables push-propagation (the scheduler's existing per-child
// pull-gate at Tick still applies, just on the slower cadence).
type PushPropagation func(ctx context.Context, parentSlug string, at time.Time)

// Metrics is the slim seam the scheduler uses to emit Prometheus
// data points. Production wires observability.Metrics; tests pass
// nil to disable.
type Metrics interface {
	ObserveCheck(monitor string, status string, duration time.Duration)
	SetWorkerLastTick(unixSeconds float64)
	SetActiveIncident(typeLabel, monitor string, active bool)
}

// SelfHealthReporter is the seam the scheduler uses to feed the
// self-health detector (ADR-0008). Every tick's outcome is reported;
// Degraded lets Tick decide whether a DNS failure should be held
// provisional (deferred, no alert/dispatch) rather than committed. nil
// disables the feature (selfHealth block omitted): DNS failures commit
// immediately, as before.
type SelfHealthReporter interface {
	Report(slug string, kind probe.FailKind, success bool, at time.Time)
}

// MaintenanceGate reports the global maintenance pause (ADR-0020).
// *maintenance.Manager satisfies it.
type MaintenanceGate interface {
	// Paused reports whether a pause is in effect at now.
	Paused(now time.Time) bool
	// LastPauseStart returns when the newest pause started, active or
	// ended, or the zero time when there has been none. It changes with
	// Paused, so a tick that saw no pause at its start can tell one
	// started, and maybe ended, while its probe was out.
	LastPauseStart() time.Time
	// LastPauseSpan returns when the newest pause started and when it
	// ended, or its planned end while it is open. Both are zero when
	// there has been none.
	LastPauseSpan() (start, end time.Time)
}

// Scheduler drives the configured set of monitors.
type Scheduler struct {
	repo        *store.Repo
	sink        EventSink
	sslSink     SSLSink
	groupSink   GroupSink
	pushPropag  PushPropagation
	metrics     Metrics
	selfHealth  SelfHealthReporter
	maintenance MaintenanceGate
	log         *slog.Logger
	now         func() time.Time

	// pauseSeen is the latest time, in Unix nanoseconds, at which a
	// maintenance pause was observed in effect. A committed check whose
	// row was last checked before it, or before the gate's
	// LastPauseStart, is the monitor's first check after a pause. Zero
	// when no pause has been observed.
	pauseSeen atomic.Int64

	// missingParents tracks dependsOn references that didn't resolve
	// to a known monitor at lookup time. Surfaced on /issues so the
	// operator notices a typo or drift between config and DB without
	// having to grep the logs.
	missingMu      sync.RWMutex
	missingParents map[string]map[string]time.Time // parent slug → child slug → last-seen
}

// MissingParent is one entry in the dependsOn-failure listing.
type MissingParent struct {
	Parent   string    // the slug that didn't resolve
	Children []string  // monitors that reference it
	LastSeen time.Time // most recent time the lookup failed
}

// Option configures a Scheduler. Used by tests to inject a deterministic
// clock or fake check function.
type Option func(*Scheduler)

// WithNow overrides the time source (defaults to time.Now).
func WithNow(f func() time.Time) Option { return func(s *Scheduler) { s.now = f } }

// WithLogger overrides the logger (defaults to slog.Default()).
func WithLogger(l *slog.Logger) Option { return func(s *Scheduler) { s.log = l } }

// WithEventSink wires the Slack notifier (or any other consumer of
// alert events). Defaults to a no-op.
func WithEventSink(sink EventSink) Option { return func(s *Scheduler) { s.sink = sink } }

// WithSSLSink wires the Slack notifier for SSL events. Defaults to nil.
func WithSSLSink(sink SSLSink) Option { return func(s *Scheduler) { s.sslSink = sink } }

// WithGroupSink wires the alert-coalescing layer. When set, non-critical
// uptime opens/resolves route into it (digest) instead of the
// per-monitor EventSink. Defaults to nil (coalescing disabled).
func WithGroupSink(sink GroupSink) Option { return func(s *Scheduler) { s.groupSink = sink } }

// WithPushPropagation wires the parent-EventOpen → reverse-deps hook
// described in ADR-0004. nil disables push-propagation; the per-child
// pull-gate at the start of Tick still pauses children on their own
// next tick.
func WithPushPropagation(p PushPropagation) Option {
	return func(s *Scheduler) { s.pushPropag = p }
}

// WithMetrics wires the Prometheus metrics sink. Defaults to a no-op
// (tests that don't care about metrics need no setup).
func WithMetrics(m Metrics) Option { return func(s *Scheduler) { s.metrics = m } }

// WithSelfHealth wires the self-health detector (ADR-0008). When set, a
// FailKindDNS tick is reported and held provisional — no alert.Apply, no
// DB write, no dispatch — while the detector is (or may become)
// degraded. nil disables the feature.
func WithSelfHealth(r SelfHealthReporter) Option {
	return func(s *Scheduler) { s.selfHealth = r }
}

// WithMaintenance wires the global maintenance pause (ADR-0020). While
// the gate reports a pause, a tick probes nothing and writes nothing:
// no last_* fields, no alert_events, no SSL state, no dependsOn pause,
// no sink, dispatcher or self-health call. A probe already in flight
// when the pause starts is discarded. nil means never paused.
func WithMaintenance(g MaintenanceGate) Option {
	return func(s *Scheduler) { s.maintenance = g }
}

// New constructs a Scheduler with sensible defaults.
func New(repo *store.Repo, opts ...Option) *Scheduler {
	s := &Scheduler{
		repo: repo,
		log:  slog.Default(),
		now:  time.Now,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// PlanSource produces the current desired plan set. Called by
// RunDynamic each refresh interval to drive add/remove decisions.
// Implementations are expected to be cheap and safe to call from
// any goroutine.
type PlanSource interface {
	CurrentPlans() []Plan
}

// staticSource is the trivial PlanSource that always returns the
// same slice — used by Run() for back-compat.
type staticSource struct{ plans []Plan }

func (s staticSource) CurrentPlans() []Plan { return s.plans }

// Run starts one goroutine per plan and blocks until ctx is cancelled
// AND every goroutine has exited. Equivalent to RunDynamic with a
// static source.
func (s *Scheduler) Run(ctx context.Context, plans []Plan) {
	s.RunDynamic(ctx, staticSource{plans: plans}, 0)
}

// RunDynamic drives a *changing* plan set: every refreshInterval (or
// once if 0) it pulls the latest plans from source, spawns new
// goroutines for newly-appeared slugs, cancels goroutines whose
// slugs disappeared, and respawns the rest only when their plan
// changed (deep equal). Blocks until ctx is cancelled AND every
// goroutine has exited.
func (s *Scheduler) RunDynamic(ctx context.Context, source PlanSource, refreshInterval time.Duration) {
	type entry struct {
		plan   Plan
		cancel context.CancelFunc
	}
	running := map[string]entry{}
	var wg sync.WaitGroup

	spawn := func(p Plan) {
		monCtx, cancel := context.WithCancel(ctx)
		running[p.Slug] = entry{plan: p, cancel: cancel}
		wg.Add(1)
		go func(p Plan) {
			defer wg.Done()
			s.runMonitor(monCtx, p)
		}(p)
	}

	reconcile := func() {
		plans := source.CurrentPlans()
		desired := make(map[string]Plan, len(plans))
		for _, p := range plans {
			desired[p.Slug] = p
		}
		// Cancel removed.
		for slug, e := range running {
			if _, kept := desired[slug]; !kept {
				e.cancel()
				delete(running, slug)
			}
		}
		// Spawn new + restart changed.
		for slug, p := range desired {
			if existing, ok := running[slug]; ok {
				if plansEqual(existing.plan, p) {
					continue
				}
				existing.cancel()
				delete(running, slug)
			}
			spawn(p)
		}
	}

	reconcile()

	if refreshInterval <= 0 {
		// Static-set fast path: wait for ctx cancel then drain.
		<-ctx.Done()
		wg.Wait()
		return
	}

	t := time.NewTicker(refreshInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case <-t.C:
			reconcile()
		}
	}
}

// plansEqual reports whether two Plans match on every field used by
// the worker. Used to decide whether a slug whose entry is already
// running needs to be respawned with the new params.
func plansEqual(a, b Plan) bool {
	return reflect.DeepEqual(a, b)
}

func (s *Scheduler) runMonitor(ctx context.Context, p Plan) {
	// Startup jitter: rand(0, interval) before the first tick.
	if p.Interval > 0 {
		jitter := time.Duration(rand.Int64N(int64(p.Interval)))
		if !sleep(ctx, jitter) {
			return
		}
	}

	for {
		func() {
			// Recover panics per-tick so a single bad monitor cannot kill
			// the scheduler. The panic is reported to Sentry + logged;
			// the next tick proceeds normally.
			defer tmsentry.RecoverPanic(s.log, "scheduler.tick")
			if err := s.Tick(ctx, p); err != nil && !errors.Is(err, context.Canceled) {
				// WARN, not ERROR: a probed endpoint failing is the
				// tool's expected business signal — Prometheus +
				// Slack carry the operator-actionable surface. Routing
				// this through ERROR would flood Sentry for every
				// down-tick of every down monitor.
				s.log.Warn("tick error", "monitor", p.Slug, "error", err)
			}
		}()
		if !sleep(ctx, p.Interval) {
			return
		}
	}
}

// Tick performs one check cycle (including in-cycle retries) and
// applies the resulting transition (if any) to the store. Exported so
// integration tests can drive the scheduler without running the
// jittered loop.
func (s *Scheduler) Tick(ctx context.Context, p Plan) error {
	// Maintenance gate (ADR-0020): checked before the dependsOn gate,
	// which writes temporary-paused, so a paused tick touches nothing.
	// tickAt anchors the check for a pause that starts and ends while
	// this tick runs (pausedSince).
	tickAt, paused := s.gateNow()
	if paused {
		return s.maintenanceTick(p, 0)
	}

	// dependsOn gate: any parent down, or paused behind a parent of its
	// own → skip the probe and mark the child temporary-paused. No HTTP,
	// no DB write to last_*, no alert event.
	if len(p.DependsOn) > 0 && s.parentHolds(ctx, p.Slug, p.DependsOn) {
		return s.pause(ctx, p, 0)
	}

	var res probe.Result
	attempts := p.Retries + 1
	tickStart := time.Now()
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			if !sleep(ctx, p.RetryBackoff) {
				return ctx.Err()
			}
		}
		// Re-read before every attempt: the first one may follow a
		// parent-status query, and every other a retry backoff.
		if s.paused() {
			return s.maintenanceTick(p, time.Since(tickStart))
		}
		res = p.Prober.Probe(ctx)
		if ctx.Err() != nil {
			// SIGTERM mid-check: do NOT record context cancellation as
			// failure (per design — it's not signal about the
			// monitored service).
			return ctx.Err()
		}
		if res.Error == "" {
			break
		}
	}

	// A pause that started while the probe was in flight discards its
	// result before anything reports or records it.
	if s.paused() {
		return s.maintenanceTick(p, time.Since(tickStart))
	}

	// A parent can go down, or be paused behind its own parent, while
	// this child's probe and its retries are in flight: the gate above
	// saw it up, but the failure the probe brings back is the parent's
	// outage. Re-check before reporting the failure and end the tick
	// exactly as a paused one, so the child neither opens an incident
	// nor reaches Slack. CommitCheck reads the parents once more under
	// the row lock, for a parent that goes down after this check.
	if res.Error != "" && len(p.DependsOn) > 0 && s.parentHolds(ctx, p.Slug, p.DependsOn) {
		return s.pause(ctx, p, time.Since(tickStart))
	}

	// observeCheck records the completed check. It runs once the tick
	// knows the check stands: a pause found under the row lock records
	// the tick as a maintenance tick instead.
	took := time.Since(tickStart)
	observeCheck := func() {
		if s.metrics == nil {
			return
		}
		status := "ok"
		if res.Error != "" {
			status = "fail"
		}
		s.metrics.ObserveCheck(p.Slug, status, took)
		s.metrics.SetWorkerLastTick(float64(s.now().Unix()))
	}

	// Self-health defer-and-decide (ADR-0008). Report every outcome so
	// the detector can track the zero-success veto and the DNS-burst
	// count. A DNS-resolution failure is *not signal about the monitored
	// service* while the monitor may be blind — hold it provisional and
	// early-return before alert.Apply / dispatch, mirroring the SIGTERM
	// "not signal" precedent above. The central evaluator later decides
	// whether to commit (isolated blip) or discard (real blindness).
	// Freeze is uniform — critical monitors included: a DNS failure while
	// blind carries zero information about a critical service. Everything
	// that is not a DNS failure (including application errors,
	// Code!=0 / FailKindHTTP) falls through and transitions normally.
	if s.selfHealth != nil {
		s.selfHealth.Report(p.Slug, res.FailKind, res.Error == "", s.now())
		if res.FailKind == probe.FailKindDNS {
			observeCheck()
			return nil
		}
	}

	outcome := alert.OutcomeFail
	if res.Error == "" {
		outcome = alert.OutcomeOK
	}

	// Apply the result to the row as it is at commit time, not as it was
	// when the probe started: the dispatcher's on-demand probe or the
	// self-health commit can open an incident on this monitor while its
	// probe is out, and this result has to resolve or continue it. The
	// check is stamped under the row lock, so it never predates an
	// incident it resolves.
	//
	// The dependsOn parents are read under the same lock. A parent can
	// go down and push-propagation pause this child after the checks
	// above; a paused row read here is then that fresh pause, not one to
	// resume from. While a parent holds the child, the result is not
	// applied, whether it failed or succeeded, and the tick ends as a
	// paused one.
	//
	// The maintenance pause is read under the lock as well, first, so a
	// pause that starts after the checks above still discards the
	// result, and so does one that started and ended while the probe was
	// out, which no check above saw.
	//
	// On the first check after a pause, an announced incident's reminder
	// clock moves past the paused span before the state machine runs
	// (skipPause), and the moved clock is written with the check. A
	// never-announced incident keeps its clock: it is announced again as
	// an Open below.
	var (
		now        time.Time
		resumed    bool
		afterPause bool
		gated      bool
		held       bool
		event      *alert.Event
	)
	row, _, err := s.repo.CommitCheck(ctx, p.Slug, p.DependsOn, func(row store.MonitorRow, parents map[string]alert.Status) (store.CheckCommit, bool) {
		if s.paused() || s.pausedSince(tickAt) {
			gated = true
			return store.CheckCommit{}, false
		}
		if anyHolds(parents) {
			held = true
			return store.CheckCommit{}, false
		}
		now = s.now()
		prev, paused := resumeState(row)
		if !neverAnnounced(row) {
			prev = s.skipPause(prev, row, now)
		}
		next, ev := alert.Apply(prev, alert.Check{
			Outcome:          outcome,
			At:               now,
			StatusCode:       res.Code,
			Error:            res.Error,
			ReminderInterval: p.ReminderInterval,
		})
		resumed, event = paused, ev
		afterPause = s.firstCheckAfterPause(row)
		return store.CheckCommit{Next: next, At: now, StatusCode: res.Code, Error: res.Error, Event: ev}, true
	})
	if gated {
		return s.maintenanceTick(p, took)
	}
	observeCheck()
	if err != nil {
		return err
	}
	if held {
		return s.hold(ctx, p)
	}
	if resumed {
		row.Status = resumedStatus(row)
	}

	// A child that failed, was paused before any message about it went
	// out (pulled from the dispatcher's pending pool), and resumes still
	// failing continues its incident, so the state machine emits nothing
	// until a reminder. Nobody has been paged about it yet: announce it
	// now as an Open, so it pools and counts toward the burst like any
	// other failure. The stored incident is unchanged. Only the first
	// resumed tick qualifies, so the announcement happens once.
	//
	// The first check after a maintenance pause qualifies the same way:
	// the dispatcher drops pooled, never-announced Opens when a pause
	// starts (coalesce.Manager.DropUnannounced), and this is where they
	// are announced again if the monitor is still failing.
	if (resumed || afterPause) && outcome == alert.OutcomeFail && neverAnnounced(row) {
		event = &alert.Event{Type: alert.EventOpen, At: now, StatusCode: res.Code, Error: res.Error}
	}

	// Active-incident gauge: 1 while down, 0 while up.
	if s.metrics != nil && event != nil {
		switch event.Type {
		case alert.EventOpen:
			s.metrics.SetActiveIncident("uptime", p.Slug, true)
		case alert.EventResolve:
			s.metrics.SetActiveIncident("uptime", p.Slug, false)
		}
	}

	// Dispatch the uptime event AFTER the DB transaction has committed.
	// Routing (ADR-0004):
	//   - critical monitors → per-monitor EventSink, the immediate
	//     individually-paged message. We pass the *pre*-update row so
	//     the resolve handler still sees the uptime thread refs that
	//     CommitCheck just cleared.
	//   - everything else → the dispatcher's Route, which decides
	//     individual-vs-group per channel (pending pool with burst
	//     threshold). Reminders for non-critical monitors are forwarded
	//     too; the dispatcher silently drops them in pending/group mode
	//     and flushes through the per-monitor sink in individual mode.
	if event != nil && p.ChannelSlug != "" {
		switch {
		case s.skipPost(event):
			// A maintenance pause started after the commit. A skipped
			// Open leaves the incident never announced, and the first
			// check after the pause announces it; a skipped Reminder
			// waits for the next one.
		case p.Critical:
			if s.sink != nil {
				if err := s.sink(ctx, row, p.ChannelSlug, p.Mentions, event); err != nil {
					logSinkError(s.log, "event sink", p.Slug, string(event.Type), err)
					// Don't propagate: the DB transition is committed;
					// on a transient/exhausted failure the next
					// reminder tick synthesizes a fresh parent via the
					// notifier.
				}
			}
		case s.groupSink != nil:
			s.groupSink.Route(ctx, p.ChannelSlug,
				GroupMember{Slug: p.Slug, FriendlyName: p.FriendlyName, Mentions: p.Mentions},
				row, p.Mentions, event)
		case s.sink != nil:
			// No dispatcher wired (e.g., unit tests) — fall back to the
			// per-monitor sink for non-critical events too.
			if err := s.sink(ctx, row, p.ChannelSlug, p.Mentions, event); err != nil {
				logSinkError(s.log, "event sink", p.Slug, string(event.Type), err)
			}
		}
	}

	// Push-propagation: a parent's freshly-opened incident immediately
	// pauses every child that depends on it, before each child's next
	// tick gets a chance to fire its own alert. The hook is provided
	// by lifecycle, which holds the reverse-dependsOn index and the
	// per-monitor channel map.
	//
	// It runs even if a maintenance pause started after the commit: the
	// temporary-paused writes and pool removals it makes follow from the
	// committed Open, post nothing, and leave the children where the
	// parent's incident needs them once the pause ends.
	if event != nil && event.Type == alert.EventOpen && s.pushPropag != nil {
		s.pushPropag(ctx, p.Slug, now)
	}

	// SSL state machine, driven independently from the uptime side.
	// Plaintext monitors (HTTP, or SMTP tls:none) get ssl-skipped;
	// TLS-bearing monitors check against the configured thresholds when
	// the probe captured cert info (it won't have if the probe
	// transport-failed). tlsInsecureSkipVerify implies "don't track SSL
	// expiry": present the SSL state machine with TLSBearing=false so it
	// routes to SSLStatusSkipped and emits no events.
	//
	// A maintenance pause that started after the uptime commit skips the
	// SSL pass, its state write and its alert alike; the next check
	// after the pause runs it from the stored state. Once the state is
	// written, its alert goes out.
	if s.paused() {
		return nil
	}
	tlsBearingForSSL := p.TLSBearing && !p.TLSInsecureSkipVerify
	sslCheck := alert.SSLCheck{
		At:                  now,
		TLSBearing:          tlsBearingForSSL,
		AlertThreshold:      p.SSLAlertThreshold,
		EscalationThreshold: p.SSLEscalationThreshold,
		ReminderInterval:    p.SSLReminderInterval,
	}
	var issuer, subject string
	if res.TLS != nil {
		sslCheck.ExpiresAt = res.TLS.NotAfter
		issuer = res.TLS.Issuer
		subject = res.TLS.Subject
	}
	prevSSL := row.SSL()
	nextSSL, sslEvent := alert.ApplySSL(prevSSL, sslCheck)
	if err := s.repo.ApplySSLCheck(ctx, p.Slug, nextSSL, sslCheck.ExpiresAt, issuer, subject, sslEvent); err != nil {
		// WARN, not ERROR: the uptime side is already committed and the
		// next tick will retry. Not Sentry-worthy.
		s.log.Warn("apply ssl check", "monitor", p.Slug, "error", err)
		return nil // not fatal — uptime side already committed
	}

	if s.metrics != nil && sslEvent != nil {
		switch sslEvent.Type {
		case alert.EventSSLOpen:
			s.metrics.SetActiveIncident("ssl", p.Slug, true)
		case alert.EventSSLResolve:
			s.metrics.SetActiveIncident("ssl", p.Slug, false)
		}
	}

	if sslEvent != nil && s.sslSink != nil && p.ChannelSlug != "" {
		if err := s.sslSink(ctx, row, p.ChannelSlug, p.Mentions, sslEvent); err != nil {
			logSinkError(s.log, "ssl sink", p.Slug, string(sslEvent.Type), err)
		}
	}
	return nil
}

// paused reports whether the maintenance gate reports a pause now, and
// records the observation for firstCheckAfterPause. The clock is read
// only when a gate is wired.
func (s *Scheduler) paused() bool {
	_, p := s.gateNow()
	return p
}

// gateNow is paused that also returns the time it read. The time is
// zero when no gate is wired.
func (s *Scheduler) gateNow() (time.Time, bool) {
	if s.maintenance == nil {
		return time.Time{}, false
	}
	now := s.now()
	if !s.maintenance.Paused(now) {
		return now, false
	}
	s.ObservePause(now)
	return now, true
}

// pausedSince reports whether a maintenance pause started at or after
// at: one that began, and maybe already ended, after the tick's own
// gate saw none. False when no gate is wired.
func (s *Scheduler) pausedSince(at time.Time) bool {
	if s.maintenance == nil {
		return false
	}
	start := s.maintenance.LastPauseStart()
	return !start.IsZero() && !start.Before(at)
}

// skipPost reports whether a pause in effect now holds back a direct
// post of an event committed before it. Opens and Reminders are held:
// the first check after the pause announces a never-announced incident
// again, and the next reminder follows its interval. A Resolve is
// posted, so a message already in the channel never stays down.
func (s *Scheduler) skipPost(ev *alert.Event) bool {
	if ev.Type == alert.EventResolve {
		return false
	}
	return s.paused()
}

// ObservePause records that a maintenance pause was in effect at at.
// Ticks record every pause they see; the wiring also calls it when a
// pause starts, so a pause shorter than every monitor's interval still
// counts for firstCheckAfterPause.
func (s *Scheduler) ObservePause(at time.Time) {
	n := at.UnixNano()
	for {
		cur := s.pauseSeen.Load()
		if n <= cur || s.pauseSeen.CompareAndSwap(cur, n) {
			return
		}
	}
}

// firstCheckAfterPause reports whether the row's last committed check
// predates the latest observed maintenance pause, or the start of the
// newest pause the gate knows of. The gate's answer covers a pause no
// tick saw, including one from before this process started.
func (s *Scheduler) firstCheckAfterPause(row store.MonitorRow) bool {
	seen := s.pauseSeen.Load()
	if s.maintenance != nil {
		if start := s.maintenance.LastPauseStart(); !start.IsZero() && start.UnixNano() > seen {
			seen = start.UnixNano()
		}
	}
	return seen != 0 && row.LastCheckedAt != nil && row.LastCheckedAt.UnixNano() < seen
}

// skipPause moves a down row's reminder clock forward by the part of
// the newest maintenance pause that falls after it, so the paused time
// does not count toward the next reminder and the first check after
// the pause sends no catch-up reminder (ADR-0020). The newest pause's
// end is capped at now.
//
// It applies only while the row was last checked before that pause
// started, which holds for the row's first committed check after the
// pause alone: that commit writes last_checked_at after the pause, in
// the same transaction as the shifted clock, so no later check shifts
// it again, before or after a restart. Only the newest pause is known.
// An older pause the row sat through without a committed check counts
// toward its reminder.
func (s *Scheduler) skipPause(prev alert.State, row store.MonitorRow, now time.Time) alert.State {
	if s.maintenance == nil || row.LastCheckedAt == nil {
		return prev
	}
	start, end := s.maintenance.LastPauseSpan()
	if start.IsZero() || !row.LastCheckedAt.Before(start) {
		return prev
	}
	if end.After(now) {
		end = now
	}
	return prev.SkipSpan(start, end)
}

// maintenanceTick ends a tick gated by the maintenance pause. It
// records only the check metric.
func (s *Scheduler) maintenanceTick(p Plan, took time.Duration) error {
	if s.metrics != nil {
		s.metrics.ObserveCheck(p.Slug, "maintenance", took)
	}
	return nil
}

// resumeState returns the state alert.Apply continues from. A
// temporary-paused row resumes with its pre-pause classification, so
// the state machine continues the prior story instead of
// double-emitting transitions: MarkTemporaryPaused only overwrites
// `status`, so a non-nil OpenedAt means the monitor was already in an
// open incident when its parent went down. Resuming it as up would
// open a duplicate incident on the next failing tick. resumed reports
// whether the row was paused.
func resumeState(row store.MonitorRow) (prev alert.State, resumed bool) {
	prev = row.State()
	if row.Status == alert.StatusTemporaryPaused {
		prev.Status = resumedStatus(row)
		return prev, true
	}
	return prev, false
}

// resumedStatus is the status a temporary-paused row resumes as.
func resumedStatus(row store.MonitorRow) alert.Status {
	if row.OpenedAt != nil {
		return alert.StatusDown
	}
	return alert.StatusUp
}

// neverAnnounced reports whether the row is in an open incident that no
// Slack message was attempted for: no parent thread ts on file and no
// failed-delivery mark.
func neverAnnounced(row store.MonitorRow) bool {
	return row.OpenedAt != nil &&
		(row.UptimeThreadTS == nil || *row.UptimeThreadTS == "") &&
		row.UptimeOpenFailedAt == nil
}

// pause ends a tick for a child held by a dependsOn parent: no
// incident, no alert event, the child marked temporary-paused and pulled
// out of its channel's dispatcher state (no-op if it holds none). Pause
// beats critical — even a critical monitor stays silent while its parent
// holds it, so this applies regardless of p.Critical.
func (s *Scheduler) pause(ctx context.Context, p Plan, took time.Duration) error {
	if s.paused() {
		return s.maintenanceTick(p, took)
	}
	if s.metrics != nil {
		s.metrics.ObserveCheck(p.Slug, "paused", took)
	}
	return s.hold(ctx, p)
}

// hold marks a child temporary-paused and pulls it out of its channel's
// dispatcher state, as pause does, without recording a check. It writes
// nothing while a maintenance pause is in effect.
func (s *Scheduler) hold(ctx context.Context, p Plan) error {
	if s.paused() {
		return nil
	}
	if s.groupSink != nil && p.ChannelSlug != "" {
		s.groupSink.Pause(ctx, p.ChannelSlug, p.Slug, s.now())
	}
	return s.repo.MarkTemporaryPaused(ctx, p.Slug)
}

// parentHolds reports whether any of the listed parents holds its
// children (alert.Status.HoldsChildren: down, or paused behind a parent
// of its own). All parents are read in one query. A parent with no row
// is skipped (recorded in-memory for the /issues page, and logged at
// most once per (parent, child) pair to avoid hammering stdout on every
// check), and so is every parent when the query fails, so a transient
// lookup failure doesn't ripple into the wrong gating decision.
func (s *Scheduler) parentHolds(ctx context.Context, child string, parents []string) bool {
	statuses, err := s.repo.MonitorStatuses(ctx, parents)
	holds := false
	for _, slug := range parents {
		status, ok := statuses[slug]
		if !ok {
			lookupErr := err
			if lookupErr == nil {
				lookupErr = errors.New("monitor not found")
			}
			if s.recordMissingParent(slug, child) {
				s.log.Warn("dependsOn parent lookup failed", "parent", slug, "child", child, "error", lookupErr)
			}
			continue
		}
		// Successful lookup → drop any stale missing-parent entry
		// so the operator stops seeing the issue once they've
		// reconciled the config (no restart needed).
		s.ClearMissingParent(slug)
		if status.HoldsChildren() {
			holds = true
		}
	}
	return holds
}

// anyHolds reports whether any of the given parent statuses holds its
// children. A parent with no row is absent from the map and holds
// nothing, as in parentHolds.
func anyHolds(parents map[string]alert.Status) bool {
	for _, status := range parents {
		if status.HoldsChildren() {
			return true
		}
	}
	return false
}

// recordMissingParent stamps the (parent, child) pair into the
// in-memory map. Returns true the first time we see this pair (so
// the caller can log it once) and false on subsequent ticks.
func (s *Scheduler) recordMissingParent(parent, child string) bool {
	s.missingMu.Lock()
	defer s.missingMu.Unlock()
	if s.missingParents == nil {
		s.missingParents = map[string]map[string]time.Time{}
	}
	kids, ok := s.missingParents[parent]
	if !ok {
		kids = map[string]time.Time{}
		s.missingParents[parent] = kids
	}
	_, seen := kids[child]
	kids[child] = s.now()
	return !seen
}

// MissingParents returns a snapshot of dependsOn references that
// didn't resolve. Sorted by parent slug for stable rendering. The
// returned slice is safe to read without holding any scheduler lock.
func (s *Scheduler) MissingParents() []MissingParent {
	s.missingMu.RLock()
	defer s.missingMu.RUnlock()
	if len(s.missingParents) == 0 {
		return nil
	}
	out := make([]MissingParent, 0, len(s.missingParents))
	for parent, kids := range s.missingParents {
		children := make([]string, 0, len(kids))
		var last time.Time
		for child, t := range kids {
			children = append(children, child)
			if t.After(last) {
				last = t
			}
		}
		sort.Strings(children)
		out = append(out, MissingParent{Parent: parent, Children: children, LastSeen: last})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Parent < out[j].Parent })
	return out
}

// ClearMissingParent drops the entry for `parent` from the in-memory
// map. Called when a fresh plan reconciliation observes the parent
// is now present, so a resolved typo stops showing on /issues
// without an operator restart.
func (s *Scheduler) ClearMissingParent(parent string) {
	s.missingMu.Lock()
	defer s.missingMu.Unlock()
	delete(s.missingParents, parent)
}

// logSinkError routes a Slack sink failure to WARN or ERROR depending
// on its kind. Transient errors (DNS races, 5xx, 429 — eventually
// exhausted by the client's retry loop) are operator-noise and stay
// at WARN, off the Sentry path. Persistent (auth/channel/scope) and
// permanent-bug (malformed payload) errors are operator-actionable
// and route to ERROR → Sentry.
//
// Context cancellation surfaces as a clean cancel — neither WARN nor
// ERROR; it just means we're shutting down.
func logSinkError(log *slog.Logger, where, monitorSlug, eventType string, err error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	var se *slack.SlackError
	if errors.As(err, &se) {
		args := []any{
			"monitor", monitorSlug,
			"event", eventType,
			"slack_method", se.Method,
			"slack_code", se.Code,
			"attempts", se.Attempts,
			"elapsed_ms", se.Elapsed.Milliseconds(),
			"error", err,
		}
		if se.Kind == slack.KindTransient {
			log.Warn(where+": transient slack failure", args...)
			return
		}
		log.Error(where+": slack failure", args...)
		return
	}
	log.Error(where, "monitor", monitorSlug, "event", eventType, "error", err)
}

// sleep returns false if ctx was cancelled before the duration elapsed.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
