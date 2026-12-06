// dispatch.go holds the three-state per-channel routing layer
// introduced by ADR-0004. Per channel, the dispatcher walks:
//
//	individual → pending → individual (sub-threshold flush) or group
//	group      → individual (when the open group closes)
//
// A failure in individual-mode arms a pendingWait timer; further
// failures join the pool. At expiry, the channel's burst count decides:
// < burstThreshold becomes N per-monitor messages (the legacy notifier
// path via Sink), ≥ burstThreshold becomes a single digest (the
// internal/group state machine). A failure that arrives while a group
// is already open joins the group directly, with no second pending
// window.
//
// The burst count is cumulative over burstWindow, not the size of the
// one pending pool. The scheduler jitters each monitor's first tick
// across its whole interval, so a cluster-wide outage reaches the
// dispatcher as a trickle spread over roughly one probe interval —
// commonly a monitor or two per pendingWait. Sizing the burst off a
// single pool therefore under-counts every real outage: each window
// flushes sub-threshold, the channel drops back to individual-mode, and
// the operator gets one message per monitor. Counting every monitor the
// channel currently has down inside burstWindow caps that at
// burstThreshold-1 individual messages, after which the channel
// promotes and the rest of the outage lands in one digest.
//
// A recovery whose Open failed to reach Slack — no uptime thread ts on
// file, and the row marked as having its Open delivery fail — has no
// parent message to edit. Each would otherwise post its own standalone
// "is UP" message, so an outage that also took Slack down ends in one
// message per monitor. These orphan resolves pool per channel for
// burstWindow from the first of them, since recoveries trickle in
// across a probe interval just as failures do (ADR-0017). At expiry a
// lone orphan goes through the per-monitor sink unchanged; two or more
// become one grouped recovery message.
//
// A recovery with neither a thread ts nor that mark belongs to an
// incident no message was ever attempted for — typically a dependsOn
// child paused out of the pending pool before it flushed. Nobody was
// paged, so it posts nothing. The exception is a monitor whose Open
// this dispatcher flushed to the per-monitor sink: its recovery can
// commit while that post is still in flight, so the row says nothing
// yet. That recovery goes to the sink, which waits for the Open's
// delivery and acts on its outcome (ADR-0018).
//
// An Open can reach the dispatcher after its own recovery. The
// on-demand parent probe and the self-health commit route the Open they
// committed only after other work, and the monitor's own tick can
// resolve the incident in between. The dispatcher remembers, per
// monitor, the incident its latest recovery ended, and an Open for that
// incident posts nothing: its DOWN would have no recovery left to edit
// it. A recovery also takes its monitor out of the pending pool, so an
// Open pooled before it never flushes.
//
// The dispatch state is in-memory only. A restart loses any pending
// pools (they re-fill from the next probe) and reattaches open groups
// from incident_groups; the channel mode is derivable on the fly
// from "is there a live group?". A restart also loses any orphan pool:
// those monitors are already up in the DB and their Open never reached
// Slack, so the channel simply never hears of that incident.

package coalesce

import (
	"context"
	"sort"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/alert"
	"github.com/toggle-corp/toggle-monitor/internal/group"
	"github.com/toggle-corp/toggle-monitor/internal/store"
)

// Sink is the per-monitor "immediate individual notification" seam,
// the same shape as the scheduler's legacy EventSink. The dispatcher
// calls it once per pool entry when a pending pool flushes
// sub-threshold, and once per non-pooled event in individual-mode
// (recovery after a flushed Open, reminders, etc.).
//
// nil Sink disables individual-mode entirely — every non-critical
// failure waits in pending and (if sub-threshold at expiry) silently
// discards. Not generally useful; lifecycle wires the real notifier.
type Sink func(ctx context.Context, row store.MonitorRow, channelSlug string, mentions []string, event *alert.Event) error

// Entry is the dispatcher's per-event input. It carries everything
// both flush paths need: group-mode reads MemberInfo (for the digest
// rendering), individual-mode reads Row+Event (for the legacy
// notifier).
type Entry struct {
	// Member is the digest-side display info used when the entry
	// promotes to group-mode.
	Member MemberInfo
	// Row is the persisted monitor row — required for the individual
	// notifier path.
	Row store.MonitorRow
	// Event is the alert state-machine event that produced this dispatch
	// call. Type drives the routing branch (Open vs Resolve vs Reminder).
	Event *alert.Event
	// Mentions carries the channel's pre-resolved Slack markup for the
	// individual notifier. Group-mode uses Member.Mentions instead.
	Mentions []string
}

// channelMode is the per-channel dispatcher state.
type channelMode int

const (
	modeIndividual channelMode = iota
	modePending
	modeGroup
)

// pendingEntry is one monitor's slot in a per-channel pending pool.
// The whole entry is replayed verbatim into either the individual
// sink (sub-threshold flush) or the group state machine (promote),
// so it must remember everything required by both paths.
type pendingEntry struct {
	entry     Entry
	enteredAt time.Time
}

// channelState tracks the per-channel dispatcher mode plus any pending
// pool. The group itself (when modeGroup) is looked up via
// Manager.groups[channel] — keeping it there means existing reattach
// and evaluator code paths work unmodified.
type channelState struct {
	mode       channelMode
	pending    map[string]*pendingEntry // slug → entry
	pendingDue time.Time                // pendingWait expiry; zero outside modePending

	// down records, per slug, when this channel last saw the monitor open
	// an incident. An entry lives until the monitor recovers or is paused,
	// or until it ages past burstWindow. Its size is the burst count the
	// promote decision reads — see the package comment on why the pending
	// pool alone is the wrong measure.
	down map[string]time.Time
	// individual holds the slugs whose incident was announced through the
	// per-monitor notifier. Their reminders and recovery keep flowing
	// through that same message even after the channel promotes to
	// group-mode, so a parent posted individually always gets its resolve
	// edit instead of being swallowed by a group it was never a member of.
	individual map[string]struct{}

	// orphans holds the recoveries of monitors whose Open failed to
	// reach Slack, keyed by slug, until orphansDue. See the package
	// comment.
	orphans    map[string]Entry
	orphansDue time.Time // zero while orphans is empty
}

// poolOrphan adds a recovery to the channel's orphan pool. The first
// entry arms the due time; later ones join that window without
// extending it.
func (cs *channelState) poolOrphan(e Entry, due time.Time) {
	if len(cs.orphans) == 0 {
		cs.orphans = map[string]Entry{}
		cs.orphansDue = due
	}
	cs.orphans[e.Member.Slug] = e
}

// dropOrphan removes a monitor from the orphan pool: it failed again,
// was paused, or left the estate, so its pooled recovery is stale.
func (cs *channelState) dropOrphan(slug string) {
	if _, ok := cs.orphans[slug]; !ok {
		return
	}
	delete(cs.orphans, slug)
	if len(cs.orphans) == 0 {
		cs.orphans = nil
		cs.orphansDue = time.Time{}
	}
}

// takeOrphans empties the orphan pool and returns its entries sorted
// by slug.
func (cs *channelState) takeOrphans() []Entry {
	out := make([]Entry, 0, len(cs.orphans))
	for _, e := range cs.orphans {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Member.Slug < out[j].Member.Slug })
	cs.orphans = nil
	cs.orphansDue = time.Time{}
	return out
}

// unpool removes a monitor from the pending pool, retiring the pending
// state when the pool empties so the next failure starts fresh.
func (cs *channelState) unpool(slug string) {
	if _, ok := cs.pending[slug]; !ok {
		return
	}
	delete(cs.pending, slug)
	if len(cs.pending) == 0 {
		cs.mode = modeIndividual
		cs.pending = nil
		cs.pendingDue = time.Time{}
	}
}

// openIncident identifies the incident an Open belongs to: the row's
// OpenedAt, or for an Open from an up monitor, whose row has none yet,
// the Open's own time, which becomes OpenedAt when it commits.
func openIncident(e Entry) time.Time {
	if e.Row.OpenedAt != nil {
		return *e.Row.OpenedAt
	}
	return e.Event.At
}

// sameIncident reports whether two incident start times are the same
// incident. A row's opened_at round-trips through Postgres at
// microsecond precision, hence the tolerance.
func sameIncident(a, b time.Time) bool {
	d := a.Sub(b)
	return d < time.Millisecond && d > -time.Millisecond
}

// resolvedAlready reports whether e is the Open of an incident whose
// recovery this dispatcher already received, and forgets a recorded
// recovery that a newer incident supersedes. Caller holds m.mu.
func (m *Manager) resolvedAlready(e Entry) bool {
	slug := e.Member.Slug
	ended, ok := m.resolved[slug]
	if !ok {
		return false
	}
	if sameIncident(ended, openIncident(e)) {
		return true
	}
	delete(m.resolved, slug)
	return false
}

// hasUptimeThread reports whether the monitor's Open reached Slack:
// the row snapshot carries the parent ts its resolve edits.
func hasUptimeThread(row store.MonitorRow) bool {
	return row.UptimeThreadTS != nil && *row.UptimeThreadTS != ""
}

// postedParent reports whether a recovery marked as a failed delivery
// belongs to a parent the per-monitor sink did post and still holds the
// thread ref of. Caller must NOT hold m.mu.
func (m *Manager) postedParent(e Entry) bool {
	if m.parentPosted == nil || hasUptimeThread(e.Row) || !openDeliveryFailed(e.Row) || e.Row.OpenedAt == nil {
		return false
	}
	return m.parentPosted(e.Member.Slug, *e.Row.OpenedAt)
}

// openDeliveryFailed reports whether the monitor's Open was sent to
// Slack and the post failed. Without a thread ts and without this mark,
// no Open was ever attempted.
func openDeliveryFailed(row store.MonitorRow) bool {
	return row.UptimeOpenFailedAt != nil
}

// markDown records a monitor as currently down in this channel.
// Ageing is left to pruneDown, which runs against the manager clock at
// every point the count is read; stamping here off the event's own
// timestamp would let a late event rewind the prune anchor.
func (cs *channelState) markDown(slug string, at time.Time) {
	if cs.down == nil {
		cs.down = map[string]time.Time{}
	}
	cs.down[slug] = at
}

// pruneDown drops down-entries older than window. Ageing is what makes
// the count a burst rather than a census: a monitor that has been down
// for hours is not part of the outage that starts now.
func (cs *channelState) pruneDown(now time.Time, window time.Duration) {
	for slug, at := range cs.down {
		if now.Sub(at) >= window {
			delete(cs.down, slug)
		}
	}
}

// forgetDown drops a monitor from the burst count without releasing the
// per-monitor notifier's claim on its incident. A dependsOn pause rolls
// the failure into the parent's narrative, but any message the notifier
// already posted for the child is still the message its recovery has to
// edit.
func (cs *channelState) forgetDown(slug string) {
	delete(cs.down, slug)
}

// clearDown forgets a monitor whose incident ended: it leaves the burst
// count and the per-monitor notifier releases its claim.
func (cs *channelState) clearDown(slug string) {
	cs.forgetDown(slug)
	delete(cs.individual, slug)
}

// ownedByIndividual reports whether the per-monitor notifier owns this
// monitor's current incident.
func (cs *channelState) ownedByIndividual(slug string) bool {
	_, ok := cs.individual[slug]
	return ok
}

// takeIndividual records that the per-monitor notifier now owns this
// monitor's incident.
func (cs *channelState) takeIndividual(slug string) {
	if cs.individual == nil {
		cs.individual = map[string]struct{}{}
	}
	cs.individual[slug] = struct{}{}
}

// digestOwns reports whether the channel's live digest carries this
// monitor. A monitor the digest has no record of cannot be served by
// the group evaluator — Group.MarkUp is a no-op for an unknown member
// — so its recovery and its reminders belong to the per-monitor
// notifier instead. The case arises for a monitor paged individually
// before the channel promoted, and after a restart, where the group
// reattaches from the store while the in-memory ownership set is empty.
// Caller holds m.mu.
func (m *Manager) digestOwns(channel, slug string) bool {
	lg := m.groups[channel]
	return lg != nil && lg.g.Members[slug] != nil
}

// channelStateFor returns the dispatcher state for a channel, creating
// an individual-mode entry if absent. If the channel has an open
// group (e.g., after reattach), the mode is normalized to modeGroup.
// Caller holds m.mu.
func (m *Manager) channelStateFor(channel string) *channelState {
	cs, ok := m.channels[channel]
	if !ok {
		cs = &channelState{mode: modeIndividual}
		m.channels[channel] = cs
	}
	// Reattached open group reads back here as modeGroup.
	if _, hasGroup := m.groups[channel]; hasGroup && cs.mode != modeGroup {
		cs.mode = modeGroup
	}
	return cs
}

// Route is the main dispatcher entry. The scheduler hands every
// non-critical alert.Event here; the dispatcher decides whether to
// stage, pool, or directly act on the group state machine.
func (m *Manager) Route(ctx context.Context, channel string, e Entry) {
	if e.Event == nil {
		return
	}
	switch e.Event.Type {
	case alert.EventOpen:
		m.routeOpen(ctx, channel, e)
	case alert.EventResolve:
		m.routeResolve(ctx, channel, e)
	case alert.EventReminder:
		m.routeReminder(ctx, channel, e)
	}
}

// routeOpen dispatches a new failure based on the channel's current
// mode. An Open whose incident already recovered posts nothing. Caller
// does not hold m.mu.
func (m *Manager) routeOpen(ctx context.Context, channel string, e Entry) {
	m.mu.Lock()
	if m.resolvedAlready(e) {
		m.mu.Unlock()
		m.log.Info("open of an incident already resolved: posting nothing",
			"channel", channel, "slug", e.Member.Slug)
		return
	}
	cs := m.channelStateFor(channel)
	cs.markDown(e.Member.Slug, e.Event.At)
	cs.dropOrphan(e.Member.Slug)
	switch cs.mode {
	case modeGroup:
		// Open group absorbs the failure directly.
		lg := m.ensureGroupLocked(ctx, channel, e.Event.At)
		if lg != nil {
			lg.info[e.Member.Slug] = e.Member
			lg.g.MarkDown(e.Member.Slug, e.Event.At)
		}
		m.mu.Unlock()
	case modeIndividual:
		// First failure of a burst — arm pendingWait.
		cs.mode = modePending
		cs.pending = map[string]*pendingEntry{}
		cs.pendingDue = e.Event.At.Add(m.pendingWait)
		cs.pending[e.Member.Slug] = &pendingEntry{entry: e, enteredAt: e.Event.At}
		m.mu.Unlock()
	case modePending:
		// Add to existing pool — timer is NOT restarted (the burst
		// window stays anchored to the first failure).
		cs.pending[e.Member.Slug] = &pendingEntry{entry: e, enteredAt: e.Event.At}
		m.mu.Unlock()
	}
}

// routeResolve dispatches a recovery. A monitor the per-monitor
// notifier owns recovers through that same message whatever the
// channel's mode, so its parent gets its resolve edit. Otherwise: in
// group-mode, MarkUp on the live group — or, for a monitor the digest
// has no record of, the per-monitor sink, since MarkUp would drop the
// recovery and leave the DOWN message standing; in pending-mode, a
// pooled slug is dropped from the pool silently (no individual was ever
// notified) and any other goes to the per-monitor sink; in
// individual-mode, the recovery flushes through the per-monitor sink.
// Every recovery bound for the sink whose Open failed to reach Slack
// joins the channel's orphan pool instead, and one whose Open was never
// attempted posts nothing. A recovery whose parent the sink posted but
// could not store the thread ref of goes to the sink, which edits it.
// Every recovery records the incident it ended, so a late Open for it
// posts nothing.
func (m *Manager) routeResolve(ctx context.Context, channel string, e Entry) {
	// Asked before m.mu is taken: the sink's record waits for a
	// delivery of this monitor still in flight.
	posted := m.postedParent(e)
	m.mu.Lock()
	if e.Row.OpenedAt != nil {
		m.resolved[e.Member.Slug] = *e.Row.OpenedAt
	}
	cs := m.channelStateFor(channel)
	owned := cs.ownedByIndividual(e.Member.Slug)
	cs.clearDown(e.Member.Slug)
	if owned {
		// An Open pooled again while the notifier owns the monitor
		// belongs to the incident this recovery ends.
		cs.unpool(e.Member.Slug)
		if !hasUptimeThread(e.Row) && !openDeliveryFailed(e.Row) {
			// The Open was flushed to the sink, so a row with neither a
			// thread ts nor the mark only says its post had not finished
			// when this recovery committed. The sink holds the outcome.
			m.mu.Unlock()
			m.flushSink(ctx, channel, e)
			return
		}
		m.resolveIndividually(ctx, channel, cs, e, posted)
		return
	}
	switch cs.mode {
	case modeGroup:
		if !m.digestOwns(channel, e.Member.Slug) {
			m.resolveIndividually(ctx, channel, cs, e, posted)
			return
		}
		m.groups[channel].g.MarkUp(e.Member.Slug, e.Event.At)
		m.mu.Unlock()
	case modePending:
		if _, pooled := cs.pending[e.Member.Slug]; !pooled {
			// Not part of this burst: a monitor first announced by a
			// reminder, or one whose ownership a restart forgot. Its
			// own parent, if it has one, gets the resolve edit.
			m.resolveIndividually(ctx, channel, cs, e, posted)
			return
		}
		// A failure that recovered before its pool ever flushed —
		// silently retract. The pool size shrinks; the flush decision
		// at expiry re-reads it.
		cs.unpool(e.Member.Slug)
		m.mu.Unlock()
	case modeIndividual:
		// Recovery of a previously individually-notified monitor —
		// flush through the sink.
		m.resolveIndividually(ctx, channel, cs, e, posted)
	}
}

// resolveIndividually sends a recovery to the per-monitor sink, to the
// channel's orphan pool when its Open failed to reach Slack, or nowhere
// when no Open was ever attempted. posted is postedParent's answer for
// e. Caller holds m.mu; this method releases it.
func (m *Manager) resolveIndividually(ctx context.Context, channel string, cs *channelState, e Entry, posted bool) {
	if !hasUptimeThread(e.Row) && !posted {
		if !openDeliveryFailed(e.Row) {
			m.mu.Unlock()
			m.log.Info("resolve of a never-announced incident: posting nothing",
				"channel", channel, "slug", e.Member.Slug)
			return
		}
		cs.poolOrphan(e, e.Event.At.Add(m.burstWindow))
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()
	m.flushSink(ctx, channel, e)
}

// flushOrphans delivers one channel's expired orphan pool. A lone
// recovery goes through the per-monitor sink, which posts the
// standalone resolve with its late-notice banner. Two or more post one
// grouped recovery message instead: no mentions, no thread, and nothing
// persisted, since no incident group ever existed for them. Caller must
// NOT hold m.mu.
func (m *Manager) flushOrphans(ctx context.Context, channel string, entries []Entry) {
	switch len(entries) {
	case 0:
		return
	case 1:
		m.flushSink(ctx, channel, entries[0])
		return
	}
	if _, _, err := m.poster.PostDigest(ctx, channel, buildOrphanParent(entries)); err != nil {
		m.log.Warn("post orphan resolves", "channel", channel, "count", len(entries), "error", err)
	}
}

// routeReminder forwards a per-monitor reminder. Reminders are only
// meaningful for a monitor the per-monitor notifier owns — the group
// evaluator owns the reminders of every monitor its digest carries;
// pending-mode entries haven't been notified yet so a reminder is
// nonsensical (and the scheduler shouldn't emit one for a monitor whose
// Open wasn't yet flushed). Defensive: otherwise the reminder is
// silently dropped.
//
// A reminder does not re-stamp the monitor's burst-window entry. The
// window measures failures that arrived together, so a chronically-down
// monitor ages out of it rather than counting toward every later burst
// on the channel.
func (m *Manager) routeReminder(ctx context.Context, channel string, e Entry) {
	m.mu.Lock()
	cs := m.channelStateFor(channel)
	// The two mode arms also cover a monitor the dispatcher has no
	// record of — after a restart the in-memory state is empty while the
	// incident is still open in the DB, and its reminders must keep
	// flowing whether or not a group reattached on the same channel.
	forward := cs.ownedByIndividual(e.Member.Slug) ||
		cs.mode == modeIndividual ||
		(cs.mode == modeGroup && !m.digestOwns(channel, e.Member.Slug))
	m.mu.Unlock()
	if forward {
		m.flushSink(ctx, channel, e)
	}
}

// flushSink invokes the per-monitor sink, swallowing nil-sink. Caller
// must NOT hold m.mu (the sink may take time / fail).
func (m *Manager) flushSink(ctx context.Context, channel string, e Entry) {
	if m.sink == nil {
		// A nil sink in production silently destroys every sub-threshold
		// (individual-mode) notification — the exact failure mode that
		// caused a past regression where the lifecycle constructor
		// omitted Options.Sink. Scream on the first dropped
		// alert so a future wiring omission surfaces in logs immediately
		// instead of in an incident postmortem. lifecycle additionally
		// refuses to boot with a nil sink (see Manager.SinkWired); this
		// log covers any other caller that legitimately runs sink-less.
		m.log.Error("individual notification dropped: no sink wired",
			"channel", channel, "slug", e.Row.Slug, "event", string(e.Event.Type))
		return
	}
	if err := m.sink(ctx, e.Row, channel, e.Mentions, e.Event); err != nil {
		m.log.Warn("dispatch sink", "channel", channel, "slug", e.Row.Slug, "event", string(e.Event.Type), "error", err)
	}
}

// expirePending processes a pool whose pendingWait has elapsed. It
// runs the on-demand parent-probe pass (which may drain children via
// push-propagation), then decides individual-flush vs group-promote,
// emits the side-effects, and returns the channel to a steady-state
// mode. Caller holds m.mu; this method releases and re-acquires it
// around the probe pass (the probe callback drives alert.Apply +
// push-propagation, which re-enters Manager methods on m.mu).
func (m *Manager) expirePending(ctx context.Context, channel string, cs *channelState, now time.Time) {
	// 1. On-demand parent-probe pass. Run before the flush decision so
	//    push-propagation has a chance to redact children that share a
	//    failing parent. Skipped when no probe is wired or no parent is
	//    shared by ≥2 pool entries.
	//    No probe runs while a maintenance pause is in effect.
	if m.parentProbe != nil {
		hot := hotParents(cs.pending)
		if len(hot) > 0 {
			m.mu.Unlock()
			for _, parent := range hot {
				if m.pausedNow() {
					break
				}
				m.parentProbe(ctx, parent)
			}
			m.mu.Lock()
			// cs may have transitioned during the unlocked window
			// (children paused-out via push-propagation; parent's own
			// EventOpen routed via Route). Re-read mode and bail out
			// if we're no longer in pending — the channel may have
			// promoted, retired, or been wiped while we were probing.
			if cs.mode != modePending {
				return
			}
		}
	}

	// A pause that started during this pass leaves the pool in place for
	// the next paused pass to drop.
	if m.pausedNow() {
		return
	}

	pool := cs.pending
	// Pool emptied during pending (recoveries + pauses drained it): no
	// output. Treat the same as the pre-post group-discard semantic.
	if len(pool) == 0 {
		cs.mode = modeIndividual
		cs.pending = nil
		cs.pendingDue = time.Time{}
		return
	}

	// Burst size is every monitor this channel has down inside
	// burstWindow, unioned with this pool: a jittered estate delivers one
	// outage as a trickle of small pools, so a single pool under-counts
	// the outage. The union keeps the count at or above the pool size —
	// burstWindow may be as narrow as pendingWait, in which case the
	// pool's own entries sit exactly on the ageing boundary.
	cs.pruneDown(now, m.burstWindow)
	burst := len(cs.down)
	for slug := range pool {
		if _, counted := cs.down[slug]; !counted {
			burst++
		}
	}
	if m.burstThreshold > 0 && burst >= m.burstThreshold {
		// Promote to group: pre-warm the group state machine with every
		// pool member, then call Open to bypass the legacy groupWait
		// (the dispatcher already did the waiting in pending). Dispatch
		// the post synchronously so the digest message lands this tick.
		earliest := now
		for _, pe := range pool {
			if pe.enteredAt.Before(earliest) {
				earliest = pe.enteredAt
			}
		}
		lg := m.ensureGroupLocked(ctx, channel, earliest)
		if lg != nil {
			for _, pe := range pool {
				lg.info[pe.entry.Member.Slug] = pe.entry.Member
				lg.g.MarkDown(pe.entry.Member.Slug, pe.enteredAt)
			}
			if action := lg.g.Open(now); action.Kind != "" {
				m.dispatch(ctx, lg, []group.Action{action}, now)
				if err := m.store.SaveIncidentGroup(ctx, m.toRow(lg)); err != nil {
					m.log.Warn("save incident group", "channel", channel, "error", err)
				}
			}
		}
		cs.mode = modeGroup
		cs.pending = nil
		cs.pendingDue = time.Time{}
		return
	}

	// Sub-threshold: flush each pool entry through the per-monitor
	// sink as the legacy EventSink would. Release the lock around the
	// sink calls to keep them out of the critical section.
	entries := make([]Entry, 0, len(pool))
	for _, pe := range pool {
		entries = append(entries, pe.entry)
		// The per-monitor notifier now owns this incident: its reminders
		// and its recovery must keep addressing the message about to be
		// posted, even once a later trickle promotes the channel to
		// group-mode.
		cs.takeIndividual(pe.entry.Member.Slug)
	}
	cs.mode = modeIndividual
	cs.pending = nil
	cs.pendingDue = time.Time{}
	m.mu.Unlock()
	for i, e := range entries {
		// A maintenance pause that starts mid-flush stops it. The
		// entries not posted go back to the state DropUnannounced
		// leaves: never announced, out of the burst count, unowned.
		if m.pausedNow() {
			m.mu.Lock()
			m.releaseUnposted(channel, entries[i:])
			m.mu.Unlock()
			break
		}
		m.flushSink(ctx, channel, e)
	}
	m.mu.Lock()
}

// releaseUnposted undoes a sub-threshold flush for entries whose Open
// was not sent: each monitor leaves the burst count and the per-monitor
// notifier's claim, as a pooled Open dropped by DropUnannounced does. A
// monitor pooled again since keeps its new pool entry and burst stamp.
// Caller holds m.mu.
func (m *Manager) releaseUnposted(channel string, entries []Entry) {
	cs := m.channels[channel]
	if cs == nil {
		return
	}
	for _, e := range entries {
		slug := e.Member.Slug
		if _, pooled := cs.pending[slug]; pooled {
			continue
		}
		cs.forgetDown(slug)
		delete(cs.individual, slug)
	}
	m.log.Info("maintenance: pause stopped an individual flush",
		"channel", channel, "unposted", len(entries))
}

// hotParents identifies dependsOn targets shared by ≥2 entries in the
// pool that are not themselves in the pool. These are the candidates
// the on-demand probe should investigate at pendingWait expiry — a
// confirmed-down parent collapses the children's narrative into the
// parent's incident.
//
// Returns slugs sorted for deterministic probe ordering (useful in
// tests and logs). A parent that is itself in the pool is skipped
// because its own scheduler tick already fired its EventOpen, which
// runs push-propagation through the scheduler before pendingWait
// expires (so its children are already drained from this pool).
func hotParents(pool map[string]*pendingEntry) []string {
	if len(pool) < 2 {
		return nil
	}
	counts := map[string]int{}
	for _, pe := range pool {
		for _, parent := range pe.entry.Row.DependsOn {
			if _, alreadyInPool := pool[parent]; alreadyInPool {
				continue
			}
			counts[parent]++
		}
	}
	var hot []string
	for parent, n := range counts {
		if n >= 2 {
			hot = append(hot, parent)
		}
	}
	sort.Strings(hot)
	return hot
}

// retireGroupChannel collapses a channel back to individual-mode when
// its group retires (closed or discarded). Caller holds m.mu.
func (m *Manager) retireGroupChannel(channel string) {
	cs := m.channels[channel]
	if cs == nil {
		return
	}
	cs.mode = modeIndividual
	cs.pending = nil
	cs.pendingDue = time.Time{}
	// The digest closed, so every monitor it covered is accounted for.
	// Anything still down that the per-monitor notifier owns keeps its
	// entry — its own resolve will clear it.
	for slug := range cs.down {
		if !cs.ownedByIndividual(slug) {
			delete(cs.down, slug)
		}
	}
}
