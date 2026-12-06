//go:build integration

package scheduler_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/alert"
	"github.com/toggle-corp/toggle-monitor/internal/maintenance"
	"github.com/toggle-corp/toggle-monitor/internal/probe"
	"github.com/toggle-corp/toggle-monitor/internal/scheduler"
	"github.com/toggle-corp/toggle-monitor/internal/store"
)

// callGate reports a pause from its nth Paused call on (1-based), or
// never when from is 0. It also flips by hand through on.
type callGate struct {
	calls atomic.Int32
	from  int32
	on    atomic.Bool
	start atomic.Int64
	end   atomic.Int64
}

func (g *callGate) Paused(time.Time) bool {
	n := g.calls.Add(1)
	return g.on.Load() || (g.from > 0 && n >= g.from)
}

// LastPauseStart reports start, in Unix nanoseconds, or none when zero.
func (g *callGate) LastPauseStart() time.Time {
	if n := g.start.Load(); n != 0 {
		return time.Unix(0, n)
	}
	return time.Time{}
}

// LastPauseSpan reports start and end, in Unix nanoseconds, each the
// zero time when zero.
func (g *callGate) LastPauseSpan() (time.Time, time.Time) {
	span := func(n int64) time.Time {
		if n == 0 {
			return time.Time{}
		}
		return time.Unix(0, n)
	}
	return span(g.start.Load()), span(g.end.Load())
}

// statusMetrics records check statuses.
type statusMetrics struct{ statuses []string }

func (m *statusMetrics) ObserveCheck(_, status string, _ time.Duration) {
	m.statuses = append(m.statuses, status)
}
func (m *statusMetrics) SetWorkerLastTick(float64)              {}
func (m *statusMetrics) SetActiveIncident(string, string, bool) {}

// TestTick_maintenance_pauseUnderRowLockWritesNothing: the pause starts
// after the tick's own gate checks, while the row is locked. The probe's
// failure and its certificate are discarded: no last_* fields, no
// alert_events, no SSL state, nothing sent.
func TestTick_maintenance_pauseUnderRowLockWritesNothing(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	reconcileAll(t, repo, "api")

	// Paused calls: Tick top (1), before the probe (2), after the probe
	// (3), under the row lock (4).
	gate := &callGate{from: 4}
	groups := &recordingGroupSink{}
	met := &statusMetrics{}
	var sent int
	s := scheduler.New(repo,
		scheduler.WithMaintenance(gate),
		scheduler.WithMetrics(met),
		scheduler.WithGroupSink(groups),
		scheduler.WithEventSink(func(context.Context, store.MonitorRow, string, []string, *alert.Event) error {
			sent++
			return nil
		}),
		scheduler.WithSSLSink(func(context.Context, store.MonitorRow, string, []string, *alert.SSLEvent) error {
			sent++
			return nil
		}),
	)
	plan := scheduler.Plan{
		Slug: "api", URL: "https://api.example.test", HTTPMethod: "GET",
		AcceptedStatusCodes: []int{200}, Interval: time.Minute, Timeout: time.Second,
		ReminderInterval: time.Hour, ChannelSlug: "ops", TLSBearing: true,
		SSLAlertThreshold: 30 * 24 * time.Hour, SSLEscalationThreshold: 7 * 24 * time.Hour,
		Prober: constProber{res: probe.Result{
			Code: 503, Error: "down",
			TLS: &probe.CertInfo{NotAfter: time.Now().Add(24 * time.Hour), Issuer: "CA", Subject: "api"},
		}},
	}
	if err := s.Tick(ctx, plan); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	if n := gate.calls.Load(); n != 4 {
		t.Fatalf("gate calls: got %d, want 4 (the row-lock check must be the one that fires)", n)
	}
	row, err := repo.GetMonitor(ctx, "api")
	if err != nil {
		t.Fatal(err)
	}
	if row.LastCheckedAt != nil || row.LastStatusCode != nil || row.LastError != nil {
		t.Errorf("last_* written: checked=%v code=%v err=%v", row.LastCheckedAt, row.LastStatusCode, row.LastError)
	}
	if row.Status != alert.StatusUp || row.OpenedAt != nil {
		t.Errorf("status changed: %q opened=%v", row.Status, row.OpenedAt)
	}
	if row.SSLStatus != nil || row.SSLExpiresAt != nil {
		t.Errorf("ssl written: status=%v expires=%v", row.SSLStatus, row.SSLExpiresAt)
	}
	listing, err := repo.ListAlertsForMonitor(ctx, "api", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(listing.Items) != 0 {
		t.Errorf("alert events written: %d", len(listing.Items))
	}
	if routed, paused := groups.snapshot(); len(routed) != 0 || len(paused) != 0 || sent != 0 {
		t.Errorf("dispatch while paused: routed=%v paused=%v sent=%d", routed, paused, sent)
	}
	if len(met.statuses) != 1 || met.statuses[0] != "maintenance" {
		t.Errorf("check statuses: got %v, want [maintenance]", met.statuses)
	}
}

// TestTick_maintenance_firstFailingCheckAfterPauseAnnounces: a monitor
// whose incident opened before a pause and was never announced (its
// pooled Open was dropped when the pause started) announces it as an
// Open on its first failing check after the pause, once. An announced
// incident just continues.
func TestTick_maintenance_firstFailingCheckAfterPauseAnnounces(t *testing.T) {
	cases := []struct {
		name          string
		pause         bool
		threadTS      bool
		openFailed    bool
		critical      bool
		wantAnnounced bool
	}{
		{name: "dropped pending", pause: true, wantAnnounced: true},
		{name: "critical", pause: true, critical: true, wantAnnounced: true},
		{name: "no pause", pause: false},
		{name: "already announced", pause: true, threadTS: true},
		{name: "open delivery failed", pause: true, openFailed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newRepo(t)
			ctx := context.Background()
			reconcileAll(t, repo, "api")
			opened := time.Now().Add(-time.Hour)
			openIncident(t, repo, "api", opened)
			if tc.threadTS {
				if err := repo.SetUptimeThread(ctx, "api", opened, "C1", "1700000000.000100"); err != nil {
					t.Fatal(err)
				}
			}
			if tc.openFailed {
				if err := repo.MarkUptimeOpenFailed(ctx, "api", opened); err != nil {
					t.Fatal(err)
				}
			}

			gate := &callGate{}
			groups := &recordingGroupSink{}
			var sent []alert.EventType
			s := scheduler.New(repo,
				scheduler.WithMaintenance(gate),
				scheduler.WithGroupSink(groups),
				scheduler.WithEventSink(func(_ context.Context, _ store.MonitorRow, _ string, _ []string, ev *alert.Event) error {
					sent = append(sent, ev.Type)
					return nil
				}),
			)
			plan := scheduler.Plan{
				Slug: "api", URL: "http://api.example.test", HTTPMethod: "GET",
				AcceptedStatusCodes: []int{200}, Interval: time.Minute, Timeout: time.Second,
				ReminderInterval: 24 * time.Hour, ChannelSlug: "ops", Critical: tc.critical,
				Prober: constProber{res: probe.Result{Code: 503, Error: "still down"}},
			}
			if tc.pause {
				gate.on.Store(true)
				if err := s.Tick(ctx, plan); err != nil {
					t.Fatalf("paused tick: %v", err)
				}
				gate.on.Store(false)
			}
			for i := 0; i < 2; i++ {
				if err := s.Tick(ctx, plan); err != nil {
					t.Fatalf("tick %d: %v", i, err)
				}
			}

			routed, _ := groups.snapshot()
			got := append(routed, sent...)
			want := 0
			if tc.wantAnnounced {
				want = 1
			}
			if len(got) != want || (want == 1 && got[0] != alert.EventOpen) {
				t.Errorf("events: got %v, want %d Open", got, want)
			}
			if tc.wantAnnounced && tc.critical != (len(sent) == 1) {
				t.Errorf("critical=%v: sent %v, routed %v", tc.critical, sent, routed)
			}
			listing, err := repo.ListAlertsForMonitor(ctx, "api", 10, 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(listing.Items) != 1 {
				t.Errorf("stored events: got %d, want 1 (the incident continues)", len(listing.Items))
			}
		})
	}
}

// TestTick_maintenance_observePauseCountsUnseenPause: a pause no tick
// saw still makes the next check the first after it, once the wiring
// reports it through ObservePause.
func TestTick_maintenance_observePauseCountsUnseenPause(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	reconcileAll(t, repo, "api")
	openIncident(t, repo, "api", time.Now().Add(-time.Hour))

	groups := &recordingGroupSink{}
	s := scheduler.New(repo, scheduler.WithMaintenance(&callGate{}), scheduler.WithGroupSink(groups))
	s.ObservePause(time.Now())
	plan := scheduler.Plan{
		Slug: "api", URL: "http://api.example.test", HTTPMethod: "GET",
		AcceptedStatusCodes: []int{200}, Interval: time.Minute, Timeout: time.Second,
		ReminderInterval: 24 * time.Hour, ChannelSlug: "ops",
		Prober: constProber{res: probe.Result{Code: 503, Error: "still down"}},
	}
	if err := s.Tick(ctx, plan); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if routed, _ := groups.snapshot(); len(routed) != 1 || routed[0] != alert.EventOpen {
		t.Errorf("routed: got %v, want [open]", routed)
	}
}

// hookProber runs hook inside each probe and returns res.
type hookProber struct {
	res  probe.Result
	hook func()
}

func (p hookProber) Probe(context.Context) probe.Result {
	if p.hook != nil {
		p.hook()
	}
	return p.res
}

func maintPlan(slug string, prober probe.Prober) scheduler.Plan {
	return scheduler.Plan{
		Slug: slug, URL: "https://" + slug + ".example.test", HTTPMethod: "GET",
		AcceptedStatusCodes: []int{200}, Interval: time.Minute, Timeout: time.Second,
		ReminderInterval: 24 * time.Hour, ChannelSlug: "ops", TLSBearing: true,
		SSLAlertThreshold: 30 * 24 * time.Hour, SSLEscalationThreshold: 7 * 24 * time.Hour,
		Prober: prober,
	}
}

// TestTick_maintenance_pauseCrossingProbeWritesNothing: a pause starts
// and is resumed while the probe is out, so every Paused check says no.
// The pause started after the tick did, and the result is discarded.
func TestTick_maintenance_pauseCrossingProbeWritesNothing(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	reconcileAll(t, repo, "api")

	gate := &callGate{}
	groups := &recordingGroupSink{}
	met := &statusMetrics{}
	s := scheduler.New(repo, scheduler.WithMaintenance(gate), scheduler.WithMetrics(met), scheduler.WithGroupSink(groups))
	plan := maintPlan("api", hookProber{
		res: probe.Result{Code: 503, Error: "down"},
		hook: func() {
			if gate.start.Load() == 0 {
				gate.start.Store(time.Now().UnixNano())
			}
		},
	})
	if err := s.Tick(ctx, plan); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	row, err := repo.GetMonitor(ctx, "api")
	if err != nil {
		t.Fatal(err)
	}
	if row.LastCheckedAt != nil || row.OpenedAt != nil {
		t.Errorf("committed across a pause: checked=%v opened=%v", row.LastCheckedAt, row.OpenedAt)
	}
	if routed, _ := groups.snapshot(); len(routed) != 0 {
		t.Errorf("routed: %v", routed)
	}
	if len(met.statuses) != 1 || met.statuses[0] != "maintenance" {
		t.Errorf("check statuses: got %v, want [maintenance]", met.statuses)
	}

	// A pause that started before the tick does not hold it back.
	if err := s.Tick(ctx, plan); err != nil {
		t.Fatalf("second Tick: %v", err)
	}
	if row, err = repo.GetMonitor(ctx, "api"); err != nil {
		t.Fatal(err)
	}
	if row.LastCheckedAt == nil {
		t.Error("tick after the pause did not commit")
	}
}

// TestTick_maintenance_noTemporaryPausedWrite: a pause that starts while
// the dependsOn gate reads the parent stops the tick before it marks the
// child temporary-paused.
func TestTick_maintenance_noTemporaryPausedWrite(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	reconcileAll(t, repo, "parent", "child")
	openIncident(t, repo, "parent", time.Now().Add(-time.Hour))

	// Paused calls: Tick top (1), pause() before the write (2).
	gate := &callGate{from: 2}
	groups := &recordingGroupSink{}
	met := &statusMetrics{}
	s := scheduler.New(repo, scheduler.WithMaintenance(gate), scheduler.WithMetrics(met), scheduler.WithGroupSink(groups))
	plan := maintPlan("child", constProber{res: probe.Result{Code: 503, Error: "down"}})
	plan.DependsOn = []string{"parent"}
	if err := s.Tick(ctx, plan); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	row, err := repo.GetMonitor(ctx, "child")
	if err != nil {
		t.Fatal(err)
	}
	if row.Status == alert.StatusTemporaryPaused {
		t.Error("child marked temporary-paused during maintenance")
	}
	if _, paused := groups.snapshot(); len(paused) != 0 {
		t.Errorf("dispatcher Pause during maintenance: %v", paused)
	}
	if len(met.statuses) != 1 || met.statuses[0] != "maintenance" {
		t.Errorf("check statuses: got %v, want [maintenance]", met.statuses)
	}
}

// TestTick_maintenance_pauseAfterCommit: a pause that starts after the
// uptime commit holds back the Open and the SSL pass. The incident stays
// committed and never announced, and the first failing check after the
// pause announces it. A Resolve committed before the pause still posts.
func TestTick_maintenance_pauseAfterCommit(t *testing.T) {
	expiring := &probe.CertInfo{NotAfter: time.Now().Add(24 * time.Hour), Issuer: "CA", Subject: "api"}

	t.Run("open held then announced", func(t *testing.T) {
		repo := newRepo(t)
		ctx := context.Background()
		reconcileAll(t, repo, "api")
		// Paused calls: top (1), before probe (2), after probe (3),
		// row lock (4), post (5).
		gate := &callGate{from: 5}
		var sent []alert.EventType
		var sslSent int
		s := scheduler.New(repo,
			scheduler.WithMaintenance(gate),
			scheduler.WithEventSink(func(_ context.Context, _ store.MonitorRow, _ string, _ []string, ev *alert.Event) error {
				sent = append(sent, ev.Type)
				return nil
			}),
			scheduler.WithSSLSink(func(context.Context, store.MonitorRow, string, []string, *alert.SSLEvent) error {
				sslSent++
				return nil
			}),
		)
		plan := maintPlan("api", constProber{res: probe.Result{Code: 503, Error: "down", TLS: expiring}})
		plan.Critical = true
		if err := s.Tick(ctx, plan); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		row, err := repo.GetMonitor(ctx, "api")
		if err != nil {
			t.Fatal(err)
		}
		if row.OpenedAt == nil {
			t.Fatal("incident not committed")
		}
		if len(sent) != 0 || sslSent != 0 || row.SSLStatus != nil {
			t.Fatalf("posted during the pause: sent=%v ssl=%d sslStatus=%v", sent, sslSent, row.SSLStatus)
		}

		gate.from = 0
		gate.on.Store(false)
		if err := s.Tick(ctx, plan); err != nil {
			t.Fatalf("Tick after pause: %v", err)
		}
		if len(sent) != 1 || sent[0] != alert.EventOpen {
			t.Errorf("after the pause: sent %v, want one Open", sent)
		}
	})

	t.Run("resolve still posts", func(t *testing.T) {
		repo := newRepo(t)
		ctx := context.Background()
		reconcileAll(t, repo, "api")
		opened := time.Now().Add(-time.Hour)
		openIncident(t, repo, "api", opened)
		if err := repo.SetUptimeThread(ctx, "api", opened, "C1", "1700000000.000100"); err != nil {
			t.Fatal(err)
		}
		gate := &callGate{from: 5}
		var sent []alert.EventType
		s := scheduler.New(repo,
			scheduler.WithMaintenance(gate),
			scheduler.WithEventSink(func(_ context.Context, _ store.MonitorRow, _ string, _ []string, ev *alert.Event) error {
				sent = append(sent, ev.Type)
				return nil
			}),
		)
		plan := maintPlan("api", constProber{res: probe.Result{Code: 200}})
		plan.Critical = true
		if err := s.Tick(ctx, plan); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if len(sent) != 1 || sent[0] != alert.EventResolve {
			t.Errorf("sent %v, want one Resolve", sent)
		}
	})
}

// testClock is a settable clock shared by the scheduler and the
// maintenance manager.
type testClock struct{ n atomic.Int64 }

func (c *testClock) set(t time.Time) { c.n.Store(t.UnixNano()) }
func (c *testClock) now() time.Time  { return time.Unix(0, c.n.Load()) }

// TestTick_maintenance_pauseShiftsReminderClock: a monitor announced on
// its own, still down across a pause longer than its reminderInterval,
// sends no catch-up reminder on its first check after the pause. Its
// reminder clock moves forward by the paused span, once, and the next
// reminder lands where it would have without the pause. The shift is
// the same when the process restarts inside the pause or after it
// expired.
//
// Timeline (reminderInterval 20m): open and announced at t0, a check
// at t0+10m, a pause from t0+15m to t0+45m. Without the shift the
// first check after the pause would remind; with it the clock moves
// from t0 to t0+30m and the next reminder is due at t0+50m.
func TestTick_maintenance_pauseShiftsReminderClock(t *testing.T) {
	modes := []string{"resume", "restart inside pause", "restart after expiry"}
	for _, mode := range modes {
		for _, critical := range []bool{true, false} {
			name := mode + "/individual"
			if critical {
				name = mode + "/critical"
			}
			t.Run(name, func(t *testing.T) {
				repo := newRepo(t)
				ctx := context.Background()
				reconcileAll(t, repo, "api")
				t0 := time.Now().Add(-24 * time.Hour).Truncate(time.Second)
				openIncident(t, repo, "api", t0)
				if err := repo.SetUptimeThread(ctx, "api", t0, "C1", "1700000000.000100"); err != nil {
					t.Fatal(err)
				}

				clk := &testClock{}
				clk.set(t0)
				groups := &recordingGroupSink{}
				var sent []alert.EventType
				newSched := func(gate scheduler.MaintenanceGate) *scheduler.Scheduler {
					return scheduler.New(repo,
						scheduler.WithNow(clk.now),
						scheduler.WithMaintenance(gate),
						scheduler.WithGroupSink(groups),
						scheduler.WithEventSink(func(_ context.Context, _ store.MonitorRow, _ string, _ []string, ev *alert.Event) error {
							sent = append(sent, ev.Type)
							return nil
						}),
					)
				}
				newMgr := func() *maintenance.Manager {
					m := maintenance.New(repo, maintenance.WithNow(clk.now))
					if err := m.Load(ctx); err != nil {
						t.Fatalf("Load: %v", err)
					}
					return m
				}
				plan := scheduler.Plan{
					Slug: "api", URL: "http://api.example.test", HTTPMethod: "GET",
					AcceptedStatusCodes: []int{200}, Interval: time.Minute, Timeout: time.Second,
					ReminderInterval: 20 * time.Minute, ChannelSlug: "ops", Critical: critical,
					Prober: constProber{res: probe.Result{Code: 503, Error: "still down"}},
				}
				events := func() []alert.EventType {
					routed, _ := groups.snapshot()
					return append(routed, sent...)
				}
				tickAt := func(at time.Time, s *scheduler.Scheduler) {
					t.Helper()
					clk.set(at)
					if err := s.Tick(ctx, plan); err != nil {
						t.Fatalf("tick at t0+%s: %v", at.Sub(t0), err)
					}
				}
				wantClock := func(want time.Time) {
					t.Helper()
					row, err := repo.GetMonitor(ctx, "api")
					if err != nil {
						t.Fatal(err)
					}
					if row.LastReminderAt == nil || !row.LastReminderAt.Equal(want) {
						t.Errorf("last_reminder_at: got %v, want t0+%s", row.LastReminderAt, want.Sub(t0))
					}
				}

				mgr := newMgr()
				s := newSched(mgr)
				tickAt(t0.Add(10*time.Minute), s)

				// Resumed modes pause for an hour and resume at t0+45m;
				// the expiry mode pauses for 30m, ending at t0+45m.
				length := time.Hour
				if mode == "restart after expiry" {
					length = 30 * time.Minute
				}
				clk.set(t0.Add(15 * time.Minute))
				w, err := mgr.Pause(ctx, length, "upgrade", false)
				if err != nil {
					t.Fatalf("Pause: %v", err)
				}
				tickAt(t0.Add(30*time.Minute), s) // gated

				switch mode {
				case "resume":
					clk.set(t0.Add(45 * time.Minute))
					if _, err := mgr.Resume(ctx, w.ID); err != nil {
						t.Fatalf("Resume: %v", err)
					}
				case "restart inside pause":
					clk.set(t0.Add(35 * time.Minute))
					mgr = newMgr()
					s = newSched(mgr)
					clk.set(t0.Add(45 * time.Minute))
					if _, err := mgr.Resume(ctx, w.ID); err != nil {
						t.Fatalf("Resume: %v", err)
					}
				case "restart after expiry":
					clk.set(t0.Add(46 * time.Minute))
					mgr = newMgr() // closes the window as expired at its Until, t0+45m
					s = newSched(mgr)
				}

				tickAt(t0.Add(46*time.Minute), s)
				if got := events(); len(got) != 0 {
					t.Fatalf("first check after the pause: got %v, want nothing", got)
				}
				wantClock(t0.Add(30 * time.Minute))

				tickAt(t0.Add(48*time.Minute), s)
				if got := events(); len(got) != 0 {
					t.Fatalf("second check after the pause: got %v, want nothing", got)
				}
				wantClock(t0.Add(30 * time.Minute)) // not shifted twice

				tickAt(t0.Add(50*time.Minute), s)
				if got := events(); len(got) != 1 || got[0] != alert.EventReminder {
					t.Fatalf("at the shifted due time: got %v, want [reminder]", got)
				}
				if critical != (len(sent) == 1) {
					t.Errorf("critical=%v: sent %v", critical, sent)
				}
				wantClock(t0.Add(50 * time.Minute))
			})
		}
	}
}
