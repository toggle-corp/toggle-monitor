package coalesce

import (
	"context"
	"testing"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/alert"
	"github.com/toggle-corp/toggle-monitor/internal/group"
	"github.com/toggle-corp/toggle-monitor/internal/slack"
	"github.com/toggle-corp/toggle-monitor/internal/store"
)

// switchGate is a MaintenanceGate whose answer the test flips.
type switchGate struct{ on bool }

func (g *switchGate) Paused(time.Time) bool { return g.on }

// withGate wires gate into m, as Options.Maintenance does.
func withGate(m *Manager, gate MaintenanceGate) { m.maintenance = gate }

// TestMaintenance_pausedPassDropsPendingWithoutPosting: a pool due
// while paused neither flushes nor promotes; the paused pass drops it.
// After the pause, the next failure opens a fresh pending window and
// flushes normally.
func TestMaintenance_pausedPassDropsPendingWithoutPosting(t *testing.T) {
	clock := base
	m, fs, fp, sink := newDispatchManager(t, &clock, 2, 0)
	gate := &switchGate{}
	withGate(m, gate)
	ctx := context.Background()

	m.Route(ctx, "ops", downEntry("a", clock))
	m.Route(ctx, "ops", downEntry("b", clock))
	gate.on = true
	clock = base.Add(time.Hour)
	m.evaluateAll(ctx)

	if len(sink.calls) != 0 || fp.posts != 0 {
		t.Fatalf("paused pass posted: sink=%d digests=%d", len(sink.calls), fp.posts)
	}
	if open, _ := fs.ListOpenIncidentGroups(ctx); len(open) != 0 {
		t.Fatalf("paused pass created a group: %d", len(open))
	}
	cs := m.channels["ops"]
	if cs.mode != modeIndividual || len(cs.pending) != 0 || len(cs.down) != 0 {
		t.Fatalf("channel after drop: mode=%v pending=%d down=%d", cs.mode, len(cs.pending), len(cs.down))
	}

	gate.on = false
	clock = clock.Add(time.Minute)
	m.evaluateAll(ctx)
	if len(sink.calls) != 0 || fp.posts != 0 {
		t.Fatalf("resume pass posted a dropped open: sink=%d digests=%d", len(sink.calls), fp.posts)
	}

	// The scheduler re-announces a still-failing monitor as an Open.
	m.Route(ctx, "ops", downEntry("a", clock))
	clock = clock.Add(31 * time.Second)
	m.evaluateAll(ctx)
	if got := sink.countByType(alert.EventOpen); got != 1 {
		t.Fatalf("re-announced open: got %d flushes, want 1", got)
	}
}

// TestMaintenance_dropUnannounced_keepsAnnouncedState: DropUnannounced
// clears only pending pools. A digest, the notifier's claims and the
// orphan pool survive, nothing posts, and a dropped monitor's later
// recovery posts nothing.
func TestMaintenance_dropUnannounced_keepsAnnouncedState(t *testing.T) {
	clock := base
	m, _, fp, sink := newDispatchManager(t, &clock, 2, 0)
	ctx := context.Background()

	// "grp": a posted digest with two members.
	m.Route(ctx, "grp", downEntry("g1", clock))
	m.Route(ctx, "grp", downEntry("g2", clock))
	// "ind": one monitor flushed individually.
	m.Route(ctx, "ind", downEntry("i1", clock))
	clock = base.Add(31 * time.Second)
	m.evaluateAll(ctx)
	if fp.posts != 1 || sink.countByType(alert.EventOpen) != 1 {
		t.Fatalf("setup: digests=%d opens=%d", fp.posts, sink.countByType(alert.EventOpen))
	}
	// "ind": an orphan recovery waiting for its window, plus a pooled
	// Open from another monitor.
	m.Route(ctx, "ind", orphanResolveEntry("o1", base, clock))
	m.Route(ctx, "ind", downEntry("p1", clock))
	m.Route(ctx, "ops", downEntry("p2", clock))
	posts, sinkCalls := fp.posts, len(sink.calls)

	if n := m.DropUnannounced(ctx); n != 2 {
		t.Fatalf("dropped: got %d, want 2", n)
	}
	if fp.posts != posts || fp.updates != 0 || fp.replies != 0 || len(sink.calls) != sinkCalls {
		t.Fatalf("DropUnannounced posted: digests=%d updates=%d replies=%d sink=%d",
			fp.posts, fp.updates, fp.replies, len(sink.calls))
	}
	if lg := m.groups["grp"]; lg == nil || lg.g.Scoreboard().Down != 2 || m.channels["grp"].mode != modeGroup {
		t.Fatal("digest membership changed")
	}
	ind := m.channels["ind"]
	if ind.mode != modeIndividual || len(ind.pending) != 0 {
		t.Fatalf("ind pool: mode=%v pending=%d", ind.mode, len(ind.pending))
	}
	if !ind.ownedByIndividual("i1") {
		t.Error("notifier claim on i1 dropped")
	}
	if _, ok := ind.orphans["o1"]; !ok {
		t.Error("orphan recovery dropped")
	}
	if _, ok := ind.down["p1"]; ok {
		t.Error("dropped p1 still counts toward the burst")
	}
	if n := m.DropUnannounced(ctx); n != 0 {
		t.Errorf("second drop: got %d, want 0", n)
	}

	// p2 recovers after the pause: its incident was never announced.
	m.Route(ctx, "ops", unannouncedResolveEntry("p2", clock, clock.Add(time.Hour)))
	if len(sink.calls) != sinkCalls {
		t.Errorf("recovery of a dropped open reached the sink: %d calls", len(sink.calls)-sinkCalls)
	}
}

// TestMaintenance_freezesDigestAndDefersClocks: no digest update,
// reminder or orphan flush while paused, and the first pass after the
// pause fires no catch-up reminder. The next reminder lands one
// repeatInterval of unpaused time after the last one.
func TestMaintenance_freezesDigestAndDefersClocks(t *testing.T) {
	clock := base
	m, _, fp, sink := newDispatchManager(t, &clock, 2, 0)
	gate := &switchGate{}
	withGate(m, gate)
	ctx := context.Background()

	m.Route(ctx, "ops", downEntry("a", clock))
	m.Route(ctx, "ops", downEntry("b", clock))
	clock = base.Add(31 * time.Second)
	m.evaluateAll(ctx) // digest posted; reminder due at +30m31s
	m.Route(ctx, "ops", downEntry("c", clock.Add(time.Minute)))
	m.Route(ctx, "other", orphanResolveEntry("o1", base, clock))
	replies, updates := fp.replies, fp.updates

	// Pause from +10m31s to +3h10m31s.
	pauseAt := base.Add(10*time.Minute + 31*time.Second)
	gate.on = true
	for clock = pauseAt; clock.Before(pauseAt.Add(3 * time.Hour)); clock = clock.Add(time.Minute) {
		m.evaluateAll(ctx)
	}
	if fp.replies != replies || fp.updates != updates || len(sink.calls) != 0 {
		t.Fatalf("paused passes posted: replies=%d updates=%d sink=%d",
			fp.replies-replies, fp.updates-updates, len(sink.calls))
	}

	gate.on = false
	resumeAt := pauseAt.Add(3 * time.Hour)
	clock = resumeAt
	m.evaluateAll(ctx)
	if fp.replies-replies > 1 {
		t.Fatalf("resume pass: %d replies, want at most the delta reply", fp.replies-replies)
	}
	if len(sink.calls) != 1 {
		t.Errorf("orphan recovery after resume: got %d sink calls, want 1", len(sink.calls))
	}
	afterResume := fp.replies

	// Reminder was 20m away when the pause began: none at +19m, one at
	// +20m.
	clock = resumeAt.Add(19 * time.Minute)
	m.evaluateAll(ctx)
	if fp.replies != afterResume {
		t.Fatalf("reminder fired early: %d replies", fp.replies-afterResume)
	}
	clock = resumeAt.Add(20 * time.Minute)
	m.evaluateAll(ctx)
	if fp.replies != afterResume+1 {
		t.Fatalf("reminder at the deferred time: got %d replies, want 1", fp.replies-afterResume)
	}
}

// TestMaintenance_noOnDemandProbeWhilePaused: a pool with a hot parent
// gets no probe while paused, and a pause that starts during the probe
// pass stops it and leaves the pool unflushed.
func TestMaintenance_noOnDemandProbeWhilePaused(t *testing.T) {
	t.Run("paused before the pass", func(t *testing.T) {
		clock := base
		var probes int
		m, _, fp, sink := newProbeManager(t, &clock, 5, func(context.Context, string) { probes++ })
		gate := &switchGate{on: true}
		withGate(m, gate)
		ctx := context.Background()
		for _, slug := range []string{"a", "b"} {
			m.Route(ctx, "ops", downEntryWithDeps(slug, clock, "bastion"))
		}
		clock = base.Add(31 * time.Second)
		m.evaluateAll(ctx)
		if probes != 0 || len(sink.calls) != 0 || fp.posts != 0 {
			t.Fatalf("paused: probes=%d sink=%d digests=%d", probes, len(sink.calls), fp.posts)
		}
	})
	t.Run("pause starts mid-pass", func(t *testing.T) {
		clock := base
		var probes []string
		gate := &switchGate{}
		m, _, fp, sink := newProbeManager(t, &clock, 5, func(_ context.Context, parent string) {
			probes = append(probes, parent)
			gate.on = true
		})
		withGate(m, gate)
		ctx := context.Background()
		for _, slug := range []string{"a", "b"} {
			m.Route(ctx, "ops", downEntryWithDeps(slug, clock, "p1", "p2"))
		}
		clock = base.Add(31 * time.Second)
		m.evaluateAll(ctx)
		if len(probes) != 1 {
			t.Fatalf("probes: got %v, want only the first", probes)
		}
		if len(sink.calls) != 0 || fp.posts != 0 {
			t.Fatalf("flushed after the pause began: sink=%d digests=%d", len(sink.calls), fp.posts)
		}
		m.evaluateAll(ctx)
		if cs := m.channels["ops"]; cs.mode != modeIndividual || len(cs.pending) != 0 {
			t.Fatalf("next paused pass kept the pool: mode=%v pending=%d", cs.mode, len(cs.pending))
		}
	})
}

// replyHookPoster is a fakePoster that runs onReply before counting a reply.
type replyHookPoster struct {
	fakePoster
	onReply func()
}

func (p *replyHookPoster) Reply(ctx context.Context, ch, ts string, blocks []slack.Block) error {
	if p.onReply != nil {
		p.onReply()
	}
	return p.fakePoster.Reply(ctx, ch, ts, blocks)
}

// TestMaintenance_pauseStopsIndividualFlush: a pause that starts after
// the first post of a sub-threshold flush stops the rest. Each unposted
// monitor ends as DropUnannounced leaves it: out of the burst count, not
// owned by the per-monitor notifier, and announced again once the
// scheduler re-routes its Open after the pause.
func TestMaintenance_pauseStopsIndividualFlush(t *testing.T) {
	clock := base
	m, _, _, sink := newDispatchManager(t, &clock, 5, 0)
	gate := &switchGate{}
	withGate(m, gate)
	inner := m.sink
	m.sink = func(ctx context.Context, row store.MonitorRow, ch string, mentions []string, ev *alert.Event) error {
		err := inner(ctx, row, ch, mentions, ev)
		gate.on = true
		return err
	}
	ctx := context.Background()
	for _, slug := range []string{"a", "b", "c"} {
		m.Route(ctx, "ops", downEntry(slug, clock))
	}
	clock = base.Add(31 * time.Second)
	m.evaluateAll(ctx)

	if len(sink.calls) != 1 {
		t.Fatalf("posts: got %d, want 1", len(sink.calls))
	}
	posted := sink.calls[0].slug
	cs := m.channels["ops"]
	if cs.mode != modeIndividual || len(cs.pending) != 0 {
		t.Fatalf("channel: mode=%v pending=%d", cs.mode, len(cs.pending))
	}
	if len(cs.individual) != 1 || !cs.ownedByIndividual(posted) {
		t.Errorf("owned: %v, want only %s", cs.individual, posted)
	}
	if len(cs.down) != 1 {
		t.Errorf("burst count: %v, want only %s", cs.down, posted)
	}

	gate.on = false
	var unposted string
	for _, slug := range []string{"a", "b", "c"} {
		if slug != posted {
			unposted = slug
			break
		}
	}
	m.sink = inner
	clock = clock.Add(time.Minute)
	m.Route(ctx, "ops", downEntry(unposted, clock))
	clock = clock.Add(31 * time.Second)
	m.evaluateAll(ctx)
	if len(sink.calls) != 2 || sink.calls[1].slug != unposted || sink.calls[1].event != alert.EventOpen {
		t.Errorf("re-announced: %+v", sink.calls)
	}
}

// TestMaintenance_pauseStopsOrphanPass: a pause that starts after one
// channel's orphan flush leaves the next channel's pool in place.
func TestMaintenance_pauseStopsOrphanPass(t *testing.T) {
	clock := base
	m, _, _, sink := newDispatchManager(t, &clock, 5, 0)
	gate := &switchGate{}
	withGate(m, gate)
	inner := m.sink
	m.sink = func(ctx context.Context, row store.MonitorRow, ch string, mentions []string, ev *alert.Event) error {
		gate.on = true
		return inner(ctx, row, ch, mentions, ev)
	}
	ctx := context.Background()
	m.Route(ctx, "a-ch", orphanResolveEntry("o1", base, clock))
	m.Route(ctx, "b-ch", orphanResolveEntry("o2", base, clock))
	clock = base.Add(time.Hour)
	m.evaluateAll(ctx)

	if len(sink.calls) != 1 || sink.calls[0].channel != "a-ch" {
		t.Fatalf("posts: %+v, want only a-ch", sink.calls)
	}
	if cs := m.channels["b-ch"]; len(cs.orphans) != 1 {
		t.Fatalf("b-ch orphan pool: %d, want it kept", len(cs.orphans))
	}
	gate.on = false
	m.sink = inner
	m.evaluateAll(ctx)
	if len(sink.calls) != 2 || sink.calls[1].channel != "b-ch" {
		t.Errorf("after the pause: %+v", sink.calls)
	}
}

// TestMaintenance_pauseStopsDigestPass: a pause that starts during one
// digest's reminder leaves the next digest unevaluated, its reminder
// clock untouched.
func TestMaintenance_pauseStopsDigestPass(t *testing.T) {
	clock := base
	fs := newFakeStore()
	gate := &switchGate{}
	fp := &replyHookPoster{}
	sink := &fakeSink{}
	m := New(Options{
		Store:          fs,
		Poster:         fp,
		Sink:           sink.Notify,
		Config:         group.Config{GroupInterval: 5 * time.Minute, RepeatInterval: 30 * time.Minute},
		PendingWait:    30 * time.Second,
		BurstThreshold: 2,
		Maintenance:    gate,
		Now:            func() time.Time { return clock },
	})
	ctx := context.Background()
	for _, ch := range []string{"a-ch", "b-ch"} {
		m.Route(ctx, ch, downEntry(ch+"-1", clock))
		m.Route(ctx, ch, downEntry(ch+"-2", clock))
	}
	clock = base.Add(31 * time.Second)
	m.evaluateAll(ctx)
	if fp.posts != 2 {
		t.Fatalf("setup: %d digests", fp.posts)
	}
	bReminder := m.groups["b-ch"].g.LastReminderAt

	fp.onReply = func() { gate.on = true }
	clock = base.Add(31*time.Second + 30*time.Minute)
	m.evaluateAll(ctx)
	if got := m.groups["b-ch"].g.LastReminderAt; !got.Equal(bReminder) {
		t.Errorf("b-ch evaluated after the pause began: reminder clock %s, want %s", got, bReminder)
	}
	if got := m.groups["a-ch"].g.LastReminderAt; got.Equal(bReminder) {
		t.Error("a-ch reminder did not run")
	}
}

// TestMaintenance_restorePause: a restart inside a pause, or after a
// window that startup ended as expired, still shifts the reattached
// digest's reminder clock by the paused span, once.
func TestMaintenance_restorePause(t *testing.T) {
	pauseAt := base.Add(10*time.Minute + 31*time.Second)
	endAt := pauseAt.Add(3 * time.Hour)

	// setup posts a digest at +31s (reminder due at +30m31s) and returns
	// a fresh manager reattached to it, as after a restart.
	setup := func(t *testing.T, clock *time.Time) (*Manager, *fakePoster, *switchGate) {
		t.Helper()
		m1, fs, _, _ := newDispatchManager(t, clock, 2, 0)
		ctx := context.Background()
		m1.Route(ctx, "ops", downEntry("a", *clock))
		m1.Route(ctx, "ops", downEntry("b", *clock))
		*clock = base.Add(31 * time.Second)
		m1.evaluateAll(ctx)
		if _, ok := m1.groups["ops"]; !ok {
			t.Fatal("setup: no digest")
		}

		fp := &fakePoster{}
		gate := &switchGate{}
		m2 := New(Options{
			Store:          fs,
			Poster:         fp,
			Sink:           (&fakeSink{}).Notify,
			Config:         group.Config{GroupInterval: 5 * time.Minute, RepeatInterval: 30 * time.Minute},
			PendingWait:    30 * time.Second,
			BurstThreshold: 2,
			Maintenance:    gate,
			Now:            func() time.Time { return *clock },
		})
		*clock = pauseAt.Add(time.Hour)
		if err := m2.Reattach(ctx); err != nil {
			t.Fatal(err)
		}
		return m2, fp, gate
	}
	assertReminderAt := func(t *testing.T, m *Manager, fp *fakePoster, clock *time.Time, due time.Time) {
		t.Helper()
		ctx := context.Background()
		before := fp.replies
		*clock = due.Add(-time.Minute)
		m.evaluateAll(ctx)
		if fp.replies != before {
			t.Fatalf("reminder before %s: %d replies", due, fp.replies-before)
		}
		*clock = due
		m.evaluateAll(ctx)
		if fp.replies != before+1 {
			t.Fatalf("reminder at %s: got %d replies, want 1", due, fp.replies-before)
		}
	}

	t.Run("restart inside the pause", func(t *testing.T) {
		clock := base
		m, fp, gate := setup(t, &clock)
		m.RestorePause(pauseAt, nil)
		gate.on = true
		m.evaluateAll(context.Background())
		gate.on = false
		clock = endAt
		m.evaluateAll(context.Background())
		assertReminderAt(t, m, fp, &clock, endAt.Add(20*time.Minute))
	})

	t.Run("startup ended the window", func(t *testing.T) {
		clock := base
		m, fp, _ := setup(t, &clock)
		end := endAt
		m.RestorePause(pauseAt, &end)
		// The pod came back 5 minutes after Until.
		clock = endAt.Add(5 * time.Minute)
		m.evaluateAll(context.Background())
		if fp.replies != 0 {
			t.Fatalf("catch-up reminder on the first pass: %d replies", fp.replies)
		}
		assertReminderAt(t, m, fp, &clock, endAt.Add(20*time.Minute))
	})
}
