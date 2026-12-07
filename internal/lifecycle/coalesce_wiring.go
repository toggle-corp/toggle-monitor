package lifecycle

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/alert"
	"github.com/toggle-corp/toggle-monitor/internal/coalesce"
	"github.com/toggle-corp/toggle-monitor/internal/depindex"
	"github.com/toggle-corp/toggle-monitor/internal/scheduler"
	"github.com/toggle-corp/toggle-monitor/internal/slack"
	"github.com/toggle-corp/toggle-monitor/internal/store"
)

// digestPoster adapts *slack.Client to coalesce.Poster. It resolves each
// channel slug to its ChannelInfo (ID + bot token) via the same lookup
// the notifier uses, then posts/edits/replies to the digest message.
type digestPoster struct {
	client   *slack.Client
	channels func(slug string) (slack.ChannelInfo, bool)
}

func (p *digestPoster) PostDigest(ctx context.Context, channelSlug string, msg slack.ParentMessage) (string, string, error) {
	ch, ok := p.channels(channelSlug)
	if !ok {
		return "", "", fmt.Errorf("slack channel slug %q is not registered", channelSlug)
	}
	res, err := p.client.PostMessage(ctx, ch.Token, slack.PostMessageInput{
		ChannelID:   ch.ID,
		Blocks:      msg.Blocks,
		Attachments: msg.Attachments,
	})
	if err != nil {
		return "", "", err
	}
	return res.Channel, res.TS, nil
}

func (p *digestPoster) UpdateDigest(ctx context.Context, channelSlug, ts string, msg slack.ParentMessage) error {
	ch, ok := p.channels(channelSlug)
	if !ok {
		return fmt.Errorf("slack channel slug %q is not registered", channelSlug)
	}
	return p.client.UpdateMessage(ctx, ch.Token, slack.UpdateMessageInput{
		ChannelID:   ch.ID,
		TS:          ts,
		Blocks:      msg.Blocks,
		Attachments: msg.Attachments,
	})
}

func (p *digestPoster) Reply(ctx context.Context, channelSlug, ts string, blocks []slack.Block) error {
	ch, ok := p.channels(channelSlug)
	if !ok {
		return fmt.Errorf("slack channel slug %q is not registered", channelSlug)
	}
	_, err := p.client.PostMessage(ctx, ch.Token, slack.PostMessageInput{
		ChannelID: ch.ID,
		ThreadTS:  ts,
		Blocks:    blocks,
	})
	return err
}

// PostAnnouncement posts a maintenance message to channelSlug: as a
// reply in thread when its TS is set and the slug still maps to the
// thread's channel, otherwise top level. It returns the channel ID and
// ts of the posted message.
func (p *digestPoster) PostAnnouncement(ctx context.Context, channelSlug string, msg slack.ParentMessage, thread announceThread) (string, string, error) {
	ch, ok := p.channels(channelSlug)
	if !ok {
		return "", "", fmt.Errorf("slack channel slug %q is not registered", channelSlug)
	}
	in := slack.PostMessageInput{
		ChannelID:   ch.ID,
		Blocks:      msg.Blocks,
		Attachments: msg.Attachments,
	}
	if thread.TS != "" && thread.ChannelID == ch.ID {
		in.ThreadTS = thread.TS
		in.ReplyBroadcast = thread.Broadcast
	}
	res, err := p.client.PostMessage(ctx, ch.Token, in)
	if err != nil {
		return "", "", err
	}
	channelID := res.Channel
	if channelID == "" {
		channelID = ch.ID
	}
	return channelID, res.TS, nil
}

// groupSinkAdapter adapts *coalesce.Manager to scheduler.GroupSink,
// translating the scheduler's GroupMember into coalesce.MemberInfo.
// detailURL fills MemberInfo.DetailURL, the per-monitor link the
// dispatcher's grouped messages render; nil leaves it empty.
type groupSinkAdapter struct {
	m         *coalesce.Manager
	detailURL func(slug string) string
}

func (a groupSinkAdapter) member(gm scheduler.GroupMember) coalesce.MemberInfo {
	info := coalesce.MemberInfo{
		Slug:         gm.Slug,
		FriendlyName: gm.FriendlyName,
		Mentions:     gm.Mentions,
	}
	if a.detailURL != nil {
		info.DetailURL = a.detailURL(gm.Slug)
	}
	return info
}

func (a groupSinkAdapter) Down(ctx context.Context, channel string, gm scheduler.GroupMember, at time.Time) {
	a.m.Route(ctx, channel, coalesce.Entry{
		Member: a.member(gm),
		Event:  &alert.Event{Type: alert.EventOpen, At: at},
	})
}

func (a groupSinkAdapter) Up(ctx context.Context, channel, slug string, at time.Time) {
	a.m.Up(ctx, channel, slug, at)
}

func (a groupSinkAdapter) Pause(ctx context.Context, channel, slug string, at time.Time) {
	a.m.Pause(ctx, channel, slug, at)
}

// Route is the ADR-0004 primary entrypoint: it translates the
// scheduler's per-event payload into a coalesce.Entry, which the
// dispatcher branches on. Row + mentions flow through so the
// dispatcher's individual-mode flush can call the per-monitor
// notifier with the same payload the legacy EventSink path used.
func (a groupSinkAdapter) Route(ctx context.Context, channel string, gm scheduler.GroupMember, row store.MonitorRow, mentions []string, event *alert.Event) {
	a.m.Route(ctx, channel, coalesce.Entry{
		Member:   a.member(gm),
		Row:      row,
		Event:    event,
		Mentions: mentions,
	})
}

// dispatchPauser is the subset of *coalesce.Manager that
// push-propagation needs — kept narrow so makePushPropagation is
// trivially testable with a fake.
type dispatchPauser interface {
	Pause(ctx context.Context, channel, slug string, at time.Time)
}

// planProvider is the subset of *combinedPlanSource that
// push-propagation needs (a snapshot of currently-active plans for
// the reverse-dependsOn walk and channel lookup).
type planProvider interface {
	CurrentPlans() []scheduler.Plan
}

// makeOnDemandParentProbe builds the hot-parent probe hook the
// dispatcher invokes at pendingWait expiry (ADR-0004 Q11a). A candidate
// parent that is temporary-paused is held behind a parent of its own,
// so it holds its children too: it is neither probed nor opened, and
// push-propagation runs from it so the pool's children drain. The same
// goes for a candidate whose own parent is found holding it at commit
// time, before push-propagation paused it. For any other candidate:
// fire one bounded probe through the parent's configured Prober; if
// down, commit its EventOpen through commitExtraFailure, fire
// push-propagation so the pool's children drain, and
// announce the parent's failure the way its own scheduler tick would:
// a critical parent through sink (the per-monitor notifier), any other
// through the dispatcher for its own channel. Either way the parent
// ends up named in some Slack artifact rather than silently failing.
//
// Lifecycle owns construction so the callback can capture the same
// repo / planSource / push closure used elsewhere. Errors are logged
// (best-effort) — a probe failure must never crash the evaluator
// goroutine.
func makeOnDemandParentProbe(
	repo *store.Repo,
	mgr *coalesce.Manager,
	plans planProvider,
	push scheduler.PushPropagation,
	sink scheduler.EventSink,
	timeout time.Duration,
	now func() time.Time,
	gate scheduler.MaintenanceGate,
	log *slog.Logger,
) coalesce.OnDemandParentProbe {
	return func(ctx context.Context, parentSlug string) {
		var pl scheduler.Plan
		var found bool
		for _, p := range plans.CurrentPlans() {
			if p.Slug == parentSlug {
				pl = p
				found = true
				break
			}
		}
		if !found || pl.Prober == nil {
			return
		}

		before, err := repo.GetMonitor(ctx, parentSlug)
		if err != nil {
			log.Warn("on-demand probe: get monitor", "parent", parentSlug, "error", err)
			return
		}
		// No probe and no push-propagation while a maintenance pause is
		// in effect. Read here, after the query, as close to the probe
		// as the paused-parent branch allows.
		if gate != nil && gate.Paused(now()) {
			return
		}
		if before.Status == alert.StatusTemporaryPaused && !before.Archived {
			if push != nil {
				push(ctx, parentSlug, now())
			}
			return
		}

		probeAt := now()
		probeCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		res := pl.Prober.Probe(probeCtx)
		if probeCtx.Err() != nil || res.Error == "" {
			return // up, or probe timed out inconclusively
		}

		at := now()
		row, event, held, err := commitExtraFailure(ctx, repo, gate, probeAt, pl, before, alert.Check{
			Outcome:          alert.OutcomeFail,
			At:               at,
			StatusCode:       res.Code,
			Error:            res.Error,
			ReminderInterval: pl.ReminderInterval,
		})
		if err != nil {
			log.Warn("on-demand probe: commit check", "parent", parentSlug, "error", err)
			return
		}

		if event != nil {
			// Push-propagation drains the children from the dispatcher's pool.
			if push != nil {
				push(ctx, parentSlug, at)
			}
			// Announce the parent's EventOpen on its own channel, routed
			// as scheduler.Tick routes it: critical → per-monitor sink,
			// with the pre-update row; non-critical → dispatcher.
			switch {
			case pl.ChannelSlug == "":
				// No Slack destination: nothing to announce.
			case pl.Critical:
				if sink != nil {
					if err := sink(ctx, row, pl.ChannelSlug, pl.Mentions, event); err != nil {
						log.Warn("on-demand probe: notify", "parent", parentSlug, "error", err)
					}
				}
			default:
				mgr.Route(ctx, pl.ChannelSlug, coalesce.Entry{
					Member: coalesce.MemberInfo{
						Slug:         pl.Slug,
						FriendlyName: pl.FriendlyName,
						Mentions:     pl.Mentions,
					},
					Row:      row,
					Event:    event,
					Mentions: pl.Mentions,
				})
			}
			return
		}

		// A pause found under the lock wrote nothing, and nothing else
		// is written while it lasts.
		if gate != nil && gate.Paused(now()) {
			return
		}

		// Parent already holding its children (known down, or paused or
		// held behind its own parent since it was read; no fresh
		// EventOpen). Push-propagation may not have fired from it yet —
		// fire it now so the children get drained.
		if (held || (row.Status.HoldsChildren() && !row.Archived)) && push != nil {
			push(ctx, parentSlug, at)
		}
	}
}

// makeSelfHealthCommit builds the commit callback the self-health
// evaluator invokes for an isolated DNS failure that did NOT trip
// degraded mode (ADR-0008). Such a failure was held provisional by the
// scheduler (no alert.Apply, no dispatch); committing re-probes the
// monitor and, if still failing, commits an EventOpen through
// commitExtraFailure, then routes it through the normal path (critical →
// per-monitor notifier; non-critical → dispatcher) so it pages ~W late
// as a normal EventOpen. A monitor that recovered in the meantime (probe
// now succeeds) simply commits nothing.
//
// This mirrors makeOnDemandParentProbe's re-probe-and-commit shape.
// Errors are logged best-effort; a failure here must never crash the
// evaluator goroutine.
func makeSelfHealthCommit(
	repo *store.Repo,
	mgr *coalesce.Manager,
	plans planProvider,
	push scheduler.PushPropagation,
	notifier *slack.Notifier,
	now func() time.Time,
	gate scheduler.MaintenanceGate,
	log *slog.Logger,
) commitFunc {
	return func(ctx context.Context, slug string) {
		var pl scheduler.Plan
		var found bool
		for _, p := range plans.CurrentPlans() {
			if p.Slug == slug {
				pl = p
				found = true
				break
			}
		}
		if !found || pl.Prober == nil {
			return
		}

		before, err := repo.GetMonitor(ctx, slug)
		if err != nil {
			log.Warn("self-health commit: get monitor", "slug", slug, "error", err)
			return
		}

		// No re-probe while a maintenance pause is in effect; the held
		// failure is discarded, as Decide discards every provisional
		// during a pause.
		if gate != nil && gate.Paused(now()) {
			return
		}
		probeAt := now()
		res := pl.Prober.Probe(ctx)
		if ctx.Err() != nil || res.Error == "" {
			return // recovered or cancelled — commit nothing
		}

		at := now()
		row, event, _, err := commitExtraFailure(ctx, repo, gate, probeAt, pl, before, alert.Check{
			Outcome:          alert.OutcomeFail,
			At:               at,
			StatusCode:       res.Code,
			Error:            res.Error,
			ReminderInterval: pl.ReminderInterval,
		})
		if err != nil {
			log.Warn("self-health commit: commit check", "slug", slug, "error", err)
			return
		}
		if event == nil || pl.ChannelSlug == "" {
			return
		}
		// Route the committed failure through the normal path.
		switch {
		case pl.Critical:
			mv := monitorViewFromRow(row)
			if event.StatusCode != 0 {
				mv.StatusCode = event.StatusCode
			}
			if event.Error != "" {
				mv.LastError = event.Error
			}
			if err := notifier.Notify(ctx, pl.ChannelSlug, pl.Mentions, mv, event); err != nil {
				log.Warn("self-health commit: notify", "slug", slug, "error", err)
			}
		default:
			mgr.Route(ctx, pl.ChannelSlug, coalesce.Entry{
				Member: coalesce.MemberInfo{
					Slug:         pl.Slug,
					FriendlyName: pl.FriendlyName,
					Mentions:     pl.Mentions,
				},
				Row:      row,
				Event:    event,
				Mentions: pl.Mentions,
			})
		}
		// Push-propagation: a committed EventOpen may have children to
		// pause, same as a normal tick's EventOpen.
		if push != nil {
			push(ctx, slug, at)
		}
	}
}

// commitExtraFailure records a failure found by a writer other than the
// monitor's own scheduler tick: the dispatcher's on-demand parent probe
// or the self-health commit. Such a writer only ever opens an incident,
// so it commits only while the row, read under its lock, is up, not
// archived, and has had no check committed since before was read ahead
// of the probe. A monitor already down keeps its incident (no second
// Open), a paused one stays silent behind its parent, and a newer check
// supersedes this older result. The plan's dependsOn parents are read
// under the same lock, as the scheduler tick reads them: while one holds
// the monitor, its failure is that parent's outage, so nothing is
// written and held is true, even though push-propagation has not paused
// the monitor yet. A maintenance pause (ADR-0020) in effect under the
// lock writes nothing either, and neither does one that started at or
// after probeAt and has ended since: the caller checked the pause
// before its probe, and one that started since discards the result, as
// it does a scheduler tick's. A nil gate is never paused. event is the committed
// EventOpen, nil when nothing was written; row is the snapshot read
// before the write.
func commitExtraFailure(
	ctx context.Context,
	repo *store.Repo,
	gate scheduler.MaintenanceGate,
	probeAt time.Time,
	pl scheduler.Plan,
	before store.MonitorRow,
	check alert.Check,
) (row store.MonitorRow, event *alert.Event, held bool, err error) {
	row, _, err = repo.CommitCheck(ctx, pl.Slug, pl.DependsOn, func(row store.MonitorRow, parents map[string]alert.Status) (store.CheckCommit, bool) {
		if gate != nil {
			if gate.Paused(time.Now()) {
				return store.CheckCommit{}, false
			}
			if start := gate.LastPauseStart(); !start.IsZero() && !start.Before(probeAt) {
				return store.CheckCommit{}, false
			}
		}
		if row.Archived || row.Status != alert.StatusUp || !sameTime(row.LastCheckedAt, before.LastCheckedAt) {
			return store.CheckCommit{}, false
		}
		for _, status := range parents {
			if status.HoldsChildren() {
				held = true
				return store.CheckCommit{}, false
			}
		}
		next, ev := alert.Apply(row.State(), check)
		event = ev
		return store.CheckCommit{Next: next, At: check.At, StatusCode: check.StatusCode, Error: check.Error, Event: ev}, true
	})
	return row, event, held, err
}

// sameTime reports whether two optional timestamps are equal.
func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// makePushPropagation builds the parent-EventOpen → reverse-deps hook
// described in ADR-0004. It pauses every descendant of the parent, not
// only its direct children: a paused child holds its own children the
// way a down parent does. The closure rebuilds the depindex from a
// fresh CurrentPlans snapshot on each invocation: kube discovery can
// add/remove monitors at any time, and push-propagation is rare enough
// that an O(N·D) rebuild per call is cheaper than maintaining a live
// inverted index in sync with discovery.
//
// For each descendant, parents before their children: MarkTemporaryPaused
// in the store (best-effort — a store error is logged but the loop
// continues so a single bad row doesn't strand the whole burst), then
// call dispatcher.Pause on the descendant's channel to drain the pending
// pool (or render it as paused in an already-open digest).
func makePushPropagation(repo *store.Repo, disp dispatchPauser, plans planProvider, log *slog.Logger) scheduler.PushPropagation {
	return func(ctx context.Context, parentSlug string, at time.Time) {
		current := plans.CurrentPlans()
		specs := make([]depindex.Spec, len(current))
		channelOf := make(map[string]string, len(current))
		for i, p := range current {
			specs[i] = depindex.Spec{Slug: p.Slug, DependsOn: p.DependsOn}
			channelOf[p.Slug] = p.ChannelSlug
		}
		idx := depindex.Build(specs)
		for _, child := range idx.Descendants(parentSlug) {
			if err := repo.MarkTemporaryPaused(ctx, child); err != nil {
				log.Warn("push-propagation: mark paused",
					"parent", parentSlug, "child", child, "error", err)
				continue
			}
			if channel := channelOf[child]; channel != "" {
				disp.Pause(ctx, channel, child, at)
			}
		}
	}
}
