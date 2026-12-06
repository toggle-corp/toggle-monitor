// Package coalesce wires the per-channel group state machine
// (internal/group) into the running system: it owns the in-memory live
// groups, drives them from a single central evaluator goroutine, posts
// the digest messages to Slack, and persists every step so a restart
// reattaches to the existing digest instead of re-storming.
//
// The scheduler stages monitor transitions here (Down/Up/Pause) instead
// of posting per-monitor messages; the evaluator turns the group's
// Actions into Slack calls using the digest builders.
package coalesce

import (
	"context"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/alert"
	"github.com/toggle-corp/toggle-monitor/internal/group"
	"github.com/toggle-corp/toggle-monitor/internal/slack"
	"github.com/toggle-corp/toggle-monitor/internal/store"
)

// GroupStore is the persistence seam (satisfied by *store.Repo).
type GroupStore interface {
	CreateIncidentGroup(ctx context.Context, channelSlug string, openedAt time.Time) (int64, error)
	FindOpenIncidentGroup(ctx context.Context, channelSlug string) (store.IncidentGroupRow, bool, error)
	ListOpenIncidentGroups(ctx context.Context) ([]store.IncidentGroupRow, error)
	SaveIncidentGroup(ctx context.Context, g store.IncidentGroupRow) error
	// ListGoneMonitorSlugs returns the subset of slugs whose monitor is
	// archived or absent. Drives the removed-member sweep.
	ListGoneMonitorSlugs(ctx context.Context, slugs []string) ([]string, error)
	// ListUpMonitorSlugs returns the subset of slugs whose live monitor
	// is up. Drives the recovered-member sweep.
	ListUpMonitorSlugs(ctx context.Context, slugs []string) ([]string, error)
}

// Poster is the Slack seam. Every call addresses Slack by channel *slug*
// so the implementation can resolve the per-channel bot token; the ts
// identifies the digest message within that channel. PostDigest posts
// the parent and returns the resolved channel ID + message ts; Update
// edits the parent; Reply posts a threaded reply. Implemented in
// lifecycle over *slack.Client; faked in tests.
type Poster interface {
	PostDigest(ctx context.Context, channelSlug string, msg slack.ParentMessage) (channelID, ts string, err error)
	UpdateDigest(ctx context.Context, channelSlug, ts string, msg slack.ParentMessage) error
	Reply(ctx context.Context, channelSlug, ts string, blocks []slack.Block) error
}

// MemberInfo is the display data a monitor contributes to the digest.
type MemberInfo struct {
	Slug         string
	FriendlyName string
	Mentions     []string // raw Slack markup
	DetailURL    string
}

// liveGroup pairs an in-memory group with its persisted id and the
// per-member display info (lost across restart; repopulated lazily).
type liveGroup struct {
	id   int64
	g    *group.Group
	info map[string]MemberInfo
}

// OnDemandParentProbe is the hook the dispatcher invokes at
// pendingWait expiry for each "hot" parent — a dependsOn target shared
// by ≥2 pool entries that isn't itself in the pool. The hook is
// expected to (1) fire a bounded probe of the parent, (2) if down,
// drive alert.Apply + persist the EventOpen, and (3) fire
// push-propagation so the parent's children are drained from this
// pool before the flush-vs-promote decision.
//
// nil disables the on-demand probe pass; pool flushes proceed on the
// raw pool contents.
type OnDemandParentProbe func(ctx context.Context, parentSlug string)

// MaintenanceGate reports whether the global maintenance pause
// (ADR-0020) is in effect at now. *maintenance.Manager satisfies it.
type MaintenanceGate interface {
	Paused(now time.Time) bool
}

// ParentPosted reports whether the per-monitor sink posted an uptime
// parent for the monitor's incident that opened at openedAt and still
// holds its thread ref. The failed-delivery mark also covers a parent
// that was posted but whose thread ref could not be stored; only the
// sink can still edit that one.
type ParentPosted func(slug string, openedAt time.Time) bool

// Manager owns the live groups, the per-channel dispatcher state, and
// the central evaluator. Under ADR-0004 the dispatcher decides
// individual-vs-group routing per channel; the legacy "always coalesce"
// path is replaced by the pending-pool decision.
type Manager struct {
	store          GroupStore
	poster         Poster
	sink           Sink // per-monitor individual notifier; see dispatch.go
	parentProbe    OnDemandParentProbe
	parentPosted   ParentPosted
	cfg            group.Config
	pendingWait    time.Duration
	burstThreshold int
	burstWindow    time.Duration
	groupMention   string // "" | "channel" | "here" | "none"
	maintenance    MaintenanceGate
	log            *slog.Logger
	now            func() time.Time

	mu          sync.Mutex
	groups      map[string]*liveGroup    // open per-channel digests
	channels    map[string]*channelState // dispatcher state per channel
	resolved    map[string]time.Time     // slug → OpenedAt of the incident its latest recovery ended
	lastSweptAt time.Time                // last removed-member sweep
	pausedSince time.Time                // first evaluator pass of the current maintenance pause; zero outside one
	pauseCredit time.Duration            // paused span of a restored, already-ended window not yet applied to digest clocks
}

// Options configures a Manager.
type Options struct {
	Store               GroupStore
	Poster              Poster
	Sink                Sink                // per-monitor individual notifier
	OnDemandParentProbe OnDemandParentProbe // hot-parent probe at pendingWait expiry
	ParentPosted        ParentPosted        // sink's record of posted parents; nil → none
	Config              group.Config        // group state-machine intervals
	PendingWait         time.Duration       // dispatcher pending window; <=0 → 30s
	BurstThreshold      int                 // promote at-or-above this many monitors down in BurstWindow; 0 disables group-mode
	BurstWindow         time.Duration       // rolling window the burst count spans; <=0 → 5m, floored at PendingWait
	GroupMention        string              // "channel"|"here"|"none"; "" → no broadcast marker injected
	Maintenance         MaintenanceGate     // global maintenance pause (ADR-0020); nil → never paused
	Logger              *slog.Logger
	Now                 func() time.Time
}

// defaultPendingWait mirrors config.DefaultPendingWait. Duplicating
// the constant keeps internal/coalesce from importing internal/config
// just for a default.
const defaultPendingWait = 30 * time.Second

// defaultBurstWindow mirrors config.DefaultBurstWindow, for the same
// reason as defaultPendingWait.
const defaultBurstWindow = 5 * time.Minute

// sweepInterval is how often the evaluator re-checks open digest
// members against the monitors table. One indexed query over the
// members of the open digests, so the cadence can be tight.
const sweepInterval = time.Minute

// New builds a Manager.
func New(opts Options) *Manager {
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	pw := opts.PendingWait
	if pw <= 0 {
		pw = defaultPendingWait
	}
	bw := opts.BurstWindow
	if bw <= 0 {
		bw = defaultBurstWindow
	}
	if bw < pw {
		bw = pw
	}
	return &Manager{
		store:          opts.Store,
		poster:         opts.Poster,
		sink:           opts.Sink,
		parentProbe:    opts.OnDemandParentProbe,
		parentPosted:   opts.ParentPosted,
		cfg:            opts.Config,
		pendingWait:    pw,
		burstThreshold: opts.BurstThreshold,
		burstWindow:    bw,
		groupMention:   opts.GroupMention,
		maintenance:    opts.Maintenance,
		log:            log,
		now:            now,
		groups:         map[string]*liveGroup{},
		channels:       map[string]*channelState{},
		resolved:       map[string]time.Time{},
	}
}

// broadcastMarker maps the configured GroupMention policy to a raw
// Slack mention marker. Returns "" when the policy is empty or
// explicitly disabled — the caller skips injection in that case.
func (m *Manager) broadcastMarker() string {
	switch m.groupMention {
	case "channel":
		return "<!channel>"
	case "here":
		return "<!here>"
	}
	return ""
}

// SinkWired reports whether an individual-notification sink is
// configured. lifecycle uses it as a fail-fast boot guard: the real
// daemon must never run without one, because sub-threshold failures
// (the 90% case) flush through the sink and a nil sink discards them
// silently — a past ADR-0004 regression hit exactly this path.
// Tests may legitimately run sink-less; they just don't call this
// guard.
func (m *Manager) SinkWired() bool { return m.sink != nil }

// SetOnDemandParentProbe wires the on-demand parent-probe hook
// post-construction. Used by lifecycle when the hook captures the
// Manager itself (the probe needs to Route the parent's failure back
// through this same dispatcher), creating a chicken-and-egg around
// New(). Safe to call once at startup before the evaluator goroutine
// starts; concurrent calls are not supported.
func (m *Manager) SetOnDemandParentProbe(p OnDemandParentProbe) {
	m.parentProbe = p
}

// Down is a transitional compatibility shim: a synthesized EventOpen
// routed through the new dispatcher (ADR-0004). The scheduler will be
// updated in a follow-up commit to call Route directly with a full
// Entry (carrying Row + alert.Event); until then, lifecycle's
// groupSinkAdapter.Down lands here and the Sink path stays unused.
//
// Deprecated: use Route with an EventOpen Entry.
func (m *Manager) Down(ctx context.Context, channel string, info MemberInfo, at time.Time) {
	m.Route(ctx, channel, Entry{
		Member: info,
		Event:  &alert.Event{Type: alert.EventOpen, At: at},
	})
}

// Up stages a monitor recovery. Routes by channel mode:
//   - group: MarkUp on the live group.
//   - pending: retract from the pool (a failure that recovered before
//     it ever flushed).
//   - individual: no-op (recoveries for individually-notified monitors
//     flow through Route with EventResolve, not this method).
func (m *Manager) Up(ctx context.Context, channel, slug string, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cs := m.channelStateFor(channel)
	cs.clearDown(slug)
	switch cs.mode {
	case modeGroup:
		if lg := m.groups[channel]; lg != nil {
			lg.g.MarkUp(slug, at)
		}
	case modePending:
		delete(cs.pending, slug)
		if len(cs.pending) == 0 {
			cs.mode = modeIndividual
			cs.pending = nil
			cs.pendingDue = time.Time{}
		}
	}
}

// Pause stages a dependsOn push-propagation pause: a parent's incident
// just opened, so each of its children's failures rolls into the
// parent's narrative. Routes by channel mode:
//   - group: MarkPaused — render as paused in the digest.
//   - pending: drop from the pool — the child never got individually
//     notified and won't (parent's failure is the page).
//   - individual: silent (per ADR-0004 Q11b).
//
// In every mode the child also leaves the orphan-resolve pool.
func (m *Manager) Pause(ctx context.Context, channel, slug string, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cs := m.channelStateFor(channel)
	// A paused child's failure belongs to its parent's incident, so it
	// must not count toward this channel's burst. Its notifier claim
	// survives: a child already paged individually still has a message
	// its eventual recovery has to edit.
	cs.forgetDown(slug)
	cs.dropOrphan(slug)
	switch cs.mode {
	case modeGroup:
		if lg := m.groups[channel]; lg != nil {
			lg.g.MarkPaused(slug, at)
		}
	case modePending:
		delete(cs.pending, slug)
		if len(cs.pending) == 0 {
			cs.mode = modeIndividual
			cs.pending = nil
			cs.pendingDue = time.Time{}
		}
	}
}

// Remove stages a monitor's departure from the estate: config stopped
// declaring it, or its Ingress was deleted. The per-monitor notifier
// closes the monitor's own thread (slack.Notifier.NotifyRemoved) and
// posts the removal warning, so this call only has to stop the
// dispatcher and the digest from reporting a monitor that no longer
// exists. Routes by channel mode:
//   - group: MarkRemoved — the digest renders it removed and stops
//     counting it down, so the incident closes on what remains.
//   - pending: drop from the pool — the removal notice is the message,
//     and no individual was ever posted.
//   - individual: nothing left to do here.
//
// In every mode the monitor also leaves the orphan-resolve pool: the
// removal notice is the last word on it.
//
// The group is persisted inline rather than at the evaluator's next
// pass: removals arrive from the kube watcher and the config reconcile,
// so a restart in between would reattach a digest that still counts the
// removed monitor as down.
func (m *Manager) Remove(ctx context.Context, channel, slug string, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.resolved, slug)
	cs := m.channelStateFor(channel)
	cs.clearDown(slug)
	cs.dropOrphan(slug)
	switch cs.mode {
	case modeGroup:
		lg := m.groups[channel]
		if lg == nil {
			return
		}
		lg.g.MarkRemoved(slug, at)
		if err := m.store.SaveIncidentGroup(ctx, m.toRow(lg)); err != nil {
			m.log.Warn("save incident group", "channel", channel, "error", err)
		}
	case modePending:
		delete(cs.pending, slug)
		if len(cs.pending) == 0 {
			cs.mode = modeIndividual
			cs.pending = nil
			cs.pendingDue = time.Time{}
		}
	}
}

// ensureGroupLocked returns the live group for a channel, loading a
// persisted open group or creating a new one. Caller holds m.mu.
func (m *Manager) ensureGroupLocked(ctx context.Context, channel string, at time.Time) *liveGroup {
	if lg := m.groups[channel]; lg != nil {
		return lg
	}
	// Reattach a persisted open group if one exists.
	if row, ok, err := m.store.FindOpenIncidentGroup(ctx, channel); err != nil {
		m.log.Warn("find open incident group", "channel", channel, "error", err)
	} else if ok {
		lg := m.fromRow(row)
		m.groups[channel] = lg
		return lg
	}
	id, err := m.store.CreateIncidentGroup(ctx, channel, at)
	if err != nil {
		m.log.Warn("create incident group", "channel", channel, "error", err)
		return nil
	}
	lg := &liveGroup{id: id, g: group.New(channel, at, m.cfg), info: map[string]MemberInfo{}}
	m.groups[channel] = lg
	return lg
}

// Reattach reloads every open group from the store on startup so
// post-restart deltas edit the existing digest. Display info (friendly
// names / mentions) is not persisted; rows fall back to the slug until
// the monitor next transitions and repopulates it.
func (m *Manager) Reattach(ctx context.Context) error {
	rows, err := m.store.ListOpenIncidentGroups(ctx)
	if err != nil {
		return err
	}
	m.mu.Lock()
	for _, row := range rows {
		m.groups[row.ChannelSlug] = m.fromRow(row)
	}
	m.mu.Unlock()
	if len(rows) > 0 {
		m.log.Info("reattached open incident groups", "count", len(rows))
	}
	// A digest that reattaches may carry monitors torn down, or
	// recovered, while this process was stopped, which no event will
	// ever revisit.
	m.SweepRemoved(ctx, m.now())
	m.SweepRecovered(ctx, m.now())
	return nil
}

// SweepRemoved reconciles every open digest's membership against the
// estate: a member whose monitor is archived (or gone from the table)
// is marked removed, so the digest stops counting it down and the
// incident can close on the monitors that remain.
//
// The Remove event path handles a removal as it happens, but only that:
// kubeRemovalSink early-returns on an already-archived row, and the kube
// prune routes each vacated slug exactly once. So a monitor removed
// while the daemon was down — or during any window where the event was
// missed — would otherwise sit in the digest as down forever. This
// sweep is what makes that state self-healing rather than permanent.
func (m *Manager) SweepRemoved(ctx context.Context, now time.Time) {
	m.mu.Lock()
	seen := map[string]struct{}{}
	for _, lg := range m.groups {
		for slug, mem := range lg.g.Members {
			if mem.State == group.MemberRemoved {
				continue
			}
			seen[slug] = struct{}{}
		}
	}
	m.mu.Unlock()
	if len(seen) == 0 {
		return
	}
	slugs := make([]string, 0, len(seen))
	for slug := range seen {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)

	gone, err := m.store.ListGoneMonitorSlugs(ctx, slugs)
	if err != nil {
		m.log.Warn("sweep removed digest members", "error", err)
		return
	}
	if len(gone) == 0 {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for channel, lg := range m.groups {
		var marked []string
		for _, slug := range gone {
			mem := lg.g.Members[slug]
			if mem == nil || mem.State == group.MemberRemoved {
				continue
			}
			lg.g.MarkRemoved(slug, now)
			marked = append(marked, slug)
		}
		if len(marked) == 0 {
			continue
		}
		m.log.Info("digest members no longer in the estate",
			"channel", channel, "count", len(marked), "slugs", marked)
		if err := m.store.SaveIncidentGroup(ctx, m.toRow(lg)); err != nil {
			m.log.Warn("save incident group", "channel", channel, "error", err)
		}
	}
}

// SweepRecovered reconciles every open digest's down members against
// the monitors table: a member whose monitor is up is marked
// recovering, so the digest renders the recovery and the incident can
// close.
//
// A resolve commits to the monitors table before its Route reaches the
// group, and the group persists only on the evaluator's next pass. A
// process that dies in between reattaches a digest that counts the
// monitor down, and the monitor never emits a second resolve, so the
// digest would remind the channel forever.
//
// m.mu is held across the query. The scheduler commits a transition
// before it routes it, and routing takes m.mu, so an up read here
// cannot overwrite a newer failure: that failure's MarkDown lands after
// the sweep releases the lock.
func (m *Manager) SweepRecovered(ctx context.Context, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := map[string]struct{}{}
	for _, lg := range m.groups {
		for _, slug := range lg.g.DownSlugs() {
			seen[slug] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return
	}
	slugs := make([]string, 0, len(seen))
	for slug := range seen {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)

	up, err := m.store.ListUpMonitorSlugs(ctx, slugs)
	if err != nil {
		m.log.Warn("sweep recovered digest members", "error", err)
		return
	}
	if len(up) == 0 {
		return
	}

	for channel, lg := range m.groups {
		var marked []string
		for _, slug := range up {
			mem := lg.g.Members[slug]
			if mem == nil || mem.State != group.MemberDown {
				continue
			}
			lg.g.MarkUp(slug, now)
			marked = append(marked, slug)
		}
		if len(marked) == 0 {
			continue
		}
		cs := m.channelStateFor(channel)
		for _, slug := range marked {
			cs.forgetDown(slug)
		}
		m.log.Info("digest members already recovered",
			"channel", channel, "count", len(marked), "slugs", marked)
		if err := m.store.SaveIncidentGroup(ctx, m.toRow(lg)); err != nil {
			m.log.Warn("save incident group", "channel", channel, "error", err)
		}
	}
}

// RunEvaluator is the central evaluator goroutine: every `interval` it
// advances each live group and dispatches the resulting Slack actions.
// Blocks until ctx is cancelled.
func (m *Manager) RunEvaluator(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.evaluateAll(ctx)
		}
	}
}

// evaluateAll runs one evaluation pass over every live group AND every
// channel whose pending or orphan-resolve pool may have expired. The
// pending pass runs first because expirePending can promote a pool to a
// brand-new group that this same tick should then advance.
//
// While a maintenance pause is in effect the pass does nothing but drop
// pooled, never-announced Opens (see DropUnannounced): no pending
// expiry, promotion, on-demand parent probe, orphan flush, sweep,
// digest update or reminder. The pause is re-read before each phase
// that posts and before each channel's posts within it, so a pause that
// starts mid-pass stops it there. The first pass after a pause pushes
// every live digest's heartbeat and reminder clocks forward by the
// paused span, so the pause neither fires a catch-up reminder nor
// counts toward the next one; RestorePause carries that span across a
// restart.
func (m *Manager) evaluateAll(ctx context.Context) {
	now := m.now()
	if m.paused(now) {
		m.mu.Lock()
		if m.pausedSince.IsZero() {
			m.pausedSince = now
		}
		n := m.dropUnannouncedLocked()
		m.mu.Unlock()
		if n > 0 {
			m.log.Info("maintenance: dropped never-announced pending opens", "count", n)
		}
		return
	}
	m.mu.Lock()
	if !m.pausedSince.IsZero() || m.pauseCredit > 0 {
		d := m.pauseCredit
		if !m.pausedSince.IsZero() {
			d += now.Sub(m.pausedSince)
		}
		m.deferGroupClocksLocked(d)
		m.pausedSince = time.Time{}
		m.pauseCredit = 0
	}
	m.mu.Unlock()

	// 1. Pending-pool expiry pass.
	m.mu.Lock()
	pendingChannels := make([]string, 0, len(m.channels))
	for ch, cs := range m.channels {
		if cs.mode == modePending && !now.Before(cs.pendingDue) {
			pendingChannels = append(pendingChannels, ch)
		}
	}
	sort.Strings(pendingChannels)
	for _, ch := range pendingChannels {
		cs := m.channels[ch]
		if cs == nil || cs.mode != modePending {
			continue
		}
		m.expirePending(ctx, ch, cs, now)
	}
	m.mu.Unlock()

	if m.pausedNow() {
		return
	}

	// 2. Orphan-resolve pass. One channel at a time, each pool is taken
	//    under the lock just before it posts and posted outside it. A
	//    pool waiting behind another channel's post stays in place, so a
	//    new Open, a pause or a removal can still drop its entries.
	m.mu.Lock()
	orphanChannels := []string{}
	for ch, cs := range m.channels {
		if len(cs.orphans) > 0 && !now.Before(cs.orphansDue) {
			orphanChannels = append(orphanChannels, ch)
		}
	}
	m.mu.Unlock()
	sort.Strings(orphanChannels)
	for _, ch := range orphanChannels {
		// A pause that starts mid-pass leaves the remaining pools in
		// place; they flush after it.
		if m.pausedNow() {
			return
		}
		m.mu.Lock()
		cs := m.channels[ch]
		if cs == nil || len(cs.orphans) == 0 || now.Before(cs.orphansDue) {
			m.mu.Unlock()
			continue
		}
		entries := cs.takeOrphans()
		m.mu.Unlock()
		m.flushOrphans(ctx, ch, entries)
	}

	// 3. Removed- and recovered-member sweeps, throttled. Run before the
	//    evaluator pass so a member that left the estate or recovered is
	//    rendered — and can close the incident — on this same tick.
	m.mu.Lock()
	due := now.Sub(m.lastSweptAt) >= sweepInterval
	if due {
		m.lastSweptAt = now
	}
	m.mu.Unlock()
	if due {
		m.SweepRemoved(ctx, now)
		m.SweepRecovered(ctx, now)
	}

	if m.pausedNow() {
		return
	}

	// 4. Group evaluator pass.
	m.mu.Lock()
	channels := make([]string, 0, len(m.groups))
	for ch := range m.groups {
		channels = append(channels, ch)
	}
	sort.Strings(channels)
	m.mu.Unlock()

	for _, ch := range channels {
		// A pause that starts mid-pass leaves the remaining digests
		// unevaluated, their clocks untouched.
		if m.pausedNow() {
			return
		}
		m.mu.Lock()
		lg := m.groups[ch]
		if lg == nil {
			m.mu.Unlock()
			continue
		}
		actions := lg.g.Evaluate(now)
		retire := m.dispatch(ctx, lg, actions, now)
		if err := m.store.SaveIncidentGroup(ctx, m.toRow(lg)); err != nil {
			m.log.Warn("save incident group", "channel", ch, "error", err)
		}
		if retire {
			delete(m.groups, ch)
			// Group retired: collapse the channel back to individual
			// mode so the next failure starts a fresh pending window.
			m.retireGroupChannel(ch)
		}
		m.mu.Unlock()
	}
}

// RestorePause hands the evaluator a maintenance window the previous
// process exited inside, so the digest clocks it reattached shift by
// the paused span as they would have in that process. Call it after
// Reattach and before RunEvaluator.
//
// The previous process shifts clocks on its first pass after a pause,
// so a window it saw end needs nothing here; only a window still
// active in the database at startup does. For one still active,
// endedAt is nil and the shift runs from startedAt to the first pass
// after the pause. For one that startup ended as expired, the shift is
// its span, startedAt to endedAt, applied on the next pass.
func (m *Manager) RestorePause(startedAt time.Time, endedAt *time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if endedAt == nil {
		if m.pausedSince.IsZero() || startedAt.Before(m.pausedSince) {
			m.pausedSince = startedAt
		}
		return
	}
	if d := endedAt.Sub(startedAt); d > 0 {
		m.pauseCredit += d
	}
}

// paused reports whether the maintenance gate reports a pause at now.
func (m *Manager) paused(now time.Time) bool {
	return m.maintenance != nil && m.maintenance.Paused(now)
}

// pausedNow is paused at the current time. The clock is read only when
// a gate is wired.
func (m *Manager) pausedNow() bool {
	return m.maintenance != nil && m.maintenance.Paused(m.now())
}

// DropUnannounced empties every channel's pending pool without posting
// and returns how many Opens it dropped. Called when a maintenance
// pause starts (ADR-0020); the evaluator also calls it on every paused
// pass, for an Open routed just as the pause began.
//
// A pooled Open is an incident committed to the monitors table that no
// message was attempted for: the row has no thread ts and no
// failed-delivery mark. Dropping it leaves exactly that state, which
// the rest of the pipeline already handles. The monitor leaves the
// burst count, and a channel left with no pool returns to
// individual-mode. Its first failing check after the pause announces
// the incident again as an Open (the scheduler's first-check-after-
// pause rule), and a recovery posts nothing, as for any never-announced
// incident. Digest members, the per-monitor notifier's claims and the
// orphan-resolve pools are untouched: a message about each of those
// was already attempted.
func (m *Manager) DropUnannounced(ctx context.Context) int {
	m.mu.Lock()
	n := m.dropUnannouncedLocked()
	m.mu.Unlock()
	if n > 0 {
		m.log.InfoContext(ctx, "maintenance: dropped never-announced pending opens", "count", n)
	}
	return n
}

// dropUnannouncedLocked is DropUnannounced without the lock or the
// log. Caller holds m.mu.
func (m *Manager) dropUnannouncedLocked() int {
	n := 0
	for _, cs := range m.channels {
		if cs.mode != modePending {
			continue
		}
		for slug := range cs.pending {
			cs.forgetDown(slug)
			n++
		}
		cs.mode = modeIndividual
		cs.pending = nil
		cs.pendingDue = time.Time{}
	}
	return n
}

// deferGroupClocksLocked pushes every live digest's heartbeat and
// reminder clocks forward by d, the span of a maintenance pause. The
// evaluator persists each group on its pass. Caller holds m.mu.
func (m *Manager) deferGroupClocksLocked(d time.Duration) {
	if d <= 0 {
		return
	}
	for _, lg := range m.groups {
		if !lg.g.LastFlushAt.IsZero() {
			lg.g.LastFlushAt = lg.g.LastFlushAt.Add(d)
		}
		if !lg.g.LastReminderAt.IsZero() {
			lg.g.LastReminderAt = lg.g.LastReminderAt.Add(d)
		}
	}
}

// dispatch executes a group's actions against Slack and reports whether
// the group should be retired from memory (closed/discarded). Caller
// holds m.mu.
func (m *Manager) dispatch(ctx context.Context, lg *liveGroup, actions []group.Action, now time.Time) bool {
	retire := false
	for _, a := range actions {
		switch a.Kind {
		case group.ActionDiscard:
			retire = true
		case group.ActionPostDigest:
			m.postDigest(ctx, lg, false)
		case group.ActionUpdate:
			m.ensurePosted(ctx, lg)
			m.editDigest(ctx, lg, false)
			if blocks := slack.BuildDigestDelta(m.deltaInput(lg, a.Delta)); blocks != nil {
				m.reply(ctx, lg, blocks)
			}
		case group.ActionRemind:
			m.ensurePosted(ctx, lg)
			sb := lg.g.Scoreboard()
			m.reply(ctx, lg, slack.BuildDigestReminderReply(slack.DigestReminderInput{
				DownCount:    sb.Down,
				DownDuration: now.Sub(lg.g.OpenedAt),
				Mentions:     m.unionMentionsWithBroadcast(lg, lg.g.DownSlugs()),
			}))
		case group.ActionClose:
			m.ensurePosted(ctx, lg)
			m.editDigest(ctx, lg, true)
			sb := lg.g.Scoreboard()
			m.reply(ctx, lg, slack.BuildDigestCloseReply(now.Sub(lg.g.OpenedAt), sb.Recovered))
			retire = true
		}
	}
	return retire
}

// ensurePosted synthesizes the initial digest if a later action fired
// before (or despite) a failed PostDigest — the digest-side analogue of
// the notifier's fresh-parent fallback.
func (m *Manager) ensurePosted(ctx context.Context, lg *liveGroup) {
	if lg.g.DigestTS == "" {
		m.postDigest(ctx, lg, false)
	}
}

func (m *Manager) postDigest(ctx context.Context, lg *liveGroup, closed bool) {
	chID, ts, err := m.poster.PostDigest(ctx, lg.g.Channel, m.buildParent(lg, closed, true))
	if err != nil {
		m.log.Warn("post digest", "channel", lg.g.Channel, "error", err)
		return
	}
	lg.g.DigestChannel = chID
	lg.g.DigestTS = ts
}

func (m *Manager) editDigest(ctx context.Context, lg *liveGroup, closed bool) {
	if lg.g.DigestTS == "" {
		return
	}
	// Edits never re-ping (mentions=false); only open + reminder do.
	// Addressed by channel slug so the poster can resolve the bot token;
	// the digest ts identifies the message within that channel.
	if err := m.poster.UpdateDigest(ctx, lg.g.Channel, lg.g.DigestTS, m.buildParent(lg, closed, false)); err != nil {
		m.log.Warn("edit digest", "channel", lg.g.Channel, "error", err)
	}
}

func (m *Manager) reply(ctx context.Context, lg *liveGroup, blocks []slack.Block) {
	if lg.g.DigestTS == "" || len(blocks) == 0 {
		return
	}
	if err := m.poster.Reply(ctx, lg.g.Channel, lg.g.DigestTS, blocks); err != nil {
		m.log.Warn("digest reply", "channel", lg.g.Channel, "error", err)
	}
}

// buildParent renders the digest parent from current group state.
func (m *Manager) buildParent(lg *liveGroup, closed, withMentions bool) slack.ParentMessage {
	sb := lg.g.Scoreboard()
	rows := make([]slack.DigestRow, 0, len(lg.g.Members))
	for slug, mem := range lg.g.Members {
		rows = append(rows, slack.DigestRow{
			Name:      m.displayName(lg, slug),
			Class:     rowClass(mem.State),
			DetailURL: lg.info[slug].DetailURL,
		})
	}
	in := slack.DigestInput{
		Down:      sb.Down,
		Recovered: sb.Recovered,
		Total:     sb.Total,
		OpenedAt:  lg.g.OpenedAt,
		Rows:      rows,
		Closed:    closed,
	}
	if closed {
		in.Downtime = m.now().Sub(lg.g.OpenedAt)
	}
	if withMentions {
		in.Mentions = m.unionMentionsWithBroadcast(lg, lg.g.DownSlugs())
	}
	return slack.BuildDigestParent(in)
}

// buildOrphanParent renders the grouped recovery message for an orphan
// pool: the closed digest shape, one recovered row per monitor, the
// late-notice banner, and a downtime spanning the earliest Open to the
// latest recovery among the entries.
func buildOrphanParent(entries []Entry) slack.ParentMessage {
	var earliest, latest time.Time
	rows := make([]slack.DigestRow, 0, len(entries))
	for _, e := range entries {
		opened := e.Event.At.Add(-e.Event.Downtime)
		if e.Row.OpenedAt != nil {
			opened = *e.Row.OpenedAt
		}
		if earliest.IsZero() || opened.Before(earliest) {
			earliest = opened
		}
		if e.Event.At.After(latest) {
			latest = e.Event.At
		}
		name := e.Member.FriendlyName
		if name == "" {
			name = e.Member.Slug
		}
		rows = append(rows, slack.DigestRow{
			Name:      name,
			Class:     slack.RowRecovered,
			DetailURL: e.Member.DetailURL,
		})
	}
	return slack.BuildDigestParent(slack.DigestInput{
		Recovered: len(entries),
		Total:     len(entries),
		OpenedAt:  earliest,
		Rows:      rows,
		Banner:    slack.OrphanResolvesBanner,
		Closed:    true,
		Downtime:  latest.Sub(earliest),
	})
}

// deltaInput maps a group.Delta (slugs) into the rendered DigestDelta
// (friendly names), CC-ing only the newly-down owners per the mention
// policy.
func (m *Manager) deltaInput(lg *liveGroup, d group.Delta) slack.DigestDeltaInput {
	return slack.DigestDeltaInput{
		NewlyDown: m.names(lg, d.NewlyDown),
		Recovered: m.names(lg, d.Recovered),
		Flapped:   m.names(lg, d.Flapped),
		Paused:    m.names(lg, d.Paused),
		Removed:   m.names(lg, d.Removed),
		Mentions:  m.unionMentions(lg, d.NewlyDown),
	}
}

func (m *Manager) names(lg *liveGroup, slugs []string) []string {
	if len(slugs) == 0 {
		return nil
	}
	out := make([]string, len(slugs))
	for i, s := range slugs {
		out[i] = m.displayName(lg, s)
	}
	return out
}

func (m *Manager) displayName(lg *liveGroup, slug string) string {
	if info, ok := lg.info[slug]; ok && info.FriendlyName != "" {
		return info.FriendlyName
	}
	return slug
}

// unionMentionsWithBroadcast returns the owner-mention union prefixed
// with the configured broadcast marker (<!channel> / <!here>) when
// GroupMention is non-empty. The marker fires on group open and on
// each still-down reminder; edits never re-mention (and call
// unionMentions directly).
func (m *Manager) unionMentionsWithBroadcast(lg *liveGroup, slugs []string) []string {
	owners := m.unionMentions(lg, slugs)
	marker := m.broadcastMarker()
	if marker == "" {
		return owners
	}
	out := make([]string, 0, 1+len(owners))
	out = append(out, marker)
	out = append(out, owners...)
	return out
}

// unionMentions collects the deduplicated mentions of the given slugs,
// in first-seen order.
func (m *Manager) unionMentions(lg *liveGroup, slugs []string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, s := range slugs {
		for _, mention := range lg.info[s].Mentions {
			if _, dup := seen[mention]; dup {
				continue
			}
			seen[mention] = struct{}{}
			out = append(out, mention)
		}
	}
	return out
}

func rowClass(s group.MemberState) slack.DigestRowClass {
	switch s {
	case group.MemberRecovered:
		return slack.RowRecovered
	case group.MemberPaused:
		return slack.RowPaused
	case group.MemberRemoved:
		return slack.RowRemoved
	default:
		return slack.RowActive
	}
}
