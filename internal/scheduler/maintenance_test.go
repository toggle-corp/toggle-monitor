package scheduler

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/alert"
	"github.com/toggle-corp/toggle-monitor/internal/probe"
	"github.com/toggle-corp/toggle-monitor/internal/store"
)

// switchGate is a MaintenanceGate whose answer the test flips. start
// and end are what LastPauseStart and LastPauseSpan report, in Unix
// nanoseconds; zero means none.
type switchGate struct {
	on    atomic.Bool
	start atomic.Int64
	end   atomic.Int64
}

func (g *switchGate) Paused(time.Time) bool { return g.on.Load() }

func (g *switchGate) LastPauseStart() time.Time { return unixOrZero(g.start.Load()) }

func (g *switchGate) LastPauseSpan() (time.Time, time.Time) {
	return unixOrZero(g.start.Load()), unixOrZero(g.end.Load())
}

// unixOrZero is time.Unix(0, n), or the zero time when n is zero.
func unixOrZero(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

// recordingMetrics records the scheduler's metric calls.
type recordingMetrics struct {
	mu       sync.Mutex
	statuses []string
	ticks    int
}

func (m *recordingMetrics) ObserveCheck(_, status string, _ time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statuses = append(m.statuses, status)
}

func (m *recordingMetrics) SetWorkerLastTick(float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ticks++
}

func (m *recordingMetrics) SetActiveIncident(string, string, bool) {}

// panicGroupSink fails the test on any dispatcher call.
type panicGroupSink struct{ t *testing.T }

func (g panicGroupSink) Down(context.Context, string, GroupMember, time.Time) {
	g.t.Error("Down called while paused")
}
func (g panicGroupSink) Up(context.Context, string, string, time.Time) {
	g.t.Error("Up called while paused")
}
func (g panicGroupSink) Pause(context.Context, string, string, time.Time) {
	g.t.Error("Pause called while paused")
}
func (g panicGroupSink) Route(context.Context, string, GroupMember, store.MonitorRow, []string, *alert.Event) {
	g.t.Error("Route called while paused")
}

// countingProber counts probes and runs an optional hook inside each.
type countingProber struct {
	calls atomic.Int32
	res   probe.Result
	hook  func()
}

func (p *countingProber) Probe(context.Context) probe.Result {
	p.calls.Add(1)
	if p.hook != nil {
		p.hook()
	}
	return p.res
}

// pausedScheduler builds a Scheduler over a nil repo: any store access
// panics, which proves a gated tick never touches the row.
func pausedScheduler(t *testing.T, gate MaintenanceGate, met *recordingMetrics, fr *fakeReporter) *Scheduler {
	t.Helper()
	return New(nil,
		WithMaintenance(gate),
		WithMetrics(met),
		WithSelfHealth(fr),
		WithGroupSink(panicGroupSink{t: t}),
		WithEventSink(func(context.Context, store.MonitorRow, string, []string, *alert.Event) error {
			t.Error("event sink called while paused")
			return nil
		}),
		WithSSLSink(func(context.Context, store.MonitorRow, string, []string, *alert.SSLEvent) error {
			t.Error("ssl sink called while paused")
			return nil
		}),
	)
}

func assertMaintenanceOnly(t *testing.T, met *recordingMetrics, fr *fakeReporter) {
	t.Helper()
	met.mu.Lock()
	defer met.mu.Unlock()
	if len(met.statuses) != 1 || met.statuses[0] != "maintenance" {
		t.Errorf("check statuses: got %v, want [maintenance]", met.statuses)
	}
	if met.ticks != 0 {
		t.Errorf("SetWorkerLastTick called %d times on a gated tick", met.ticks)
	}
	if len(fr.slugs) != 0 {
		t.Errorf("self-health reports on a gated tick: %v", fr.slugs)
	}
}

// TestTick_maintenance_skipsBeforeProbeAndDependsOn: a tick that starts
// paused probes nothing and returns before the dependsOn gate, which
// would read parents and write temporary-paused.
func TestTick_maintenance_skipsBeforeProbeAndDependsOn(t *testing.T) {
	gate := &switchGate{}
	gate.on.Store(true)
	met := &recordingMetrics{}
	fr := &fakeReporter{}
	s := pausedScheduler(t, gate, met, fr)
	prober := &countingProber{res: probe.Result{Code: 503, Error: "down"}}

	err := s.Tick(context.Background(), Plan{
		Slug: "api", ChannelSlug: "ops", DependsOn: []string{"parent"}, Prober: prober,
	})
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if n := prober.calls.Load(); n != 0 {
		t.Errorf("probes while paused: %d", n)
	}
	assertMaintenanceOnly(t, met, fr)
}

// TestTick_maintenance_discardsProbeInFlight: the pause starts while
// the probe runs. Its failure is neither reported to self-health nor
// recorded: the tick returns before the store.
func TestTick_maintenance_discardsProbeInFlight(t *testing.T) {
	for _, kind := range []probe.FailKind{probe.FailKindHTTP, probe.FailKindDNS} {
		t.Run(string(kind), func(t *testing.T) {
			gate := &switchGate{}
			met := &recordingMetrics{}
			fr := &fakeReporter{}
			s := pausedScheduler(t, gate, met, fr)
			prober := &countingProber{
				res:  probe.Result{Code: 503, Error: "down", FailKind: kind},
				hook: func() { gate.on.Store(true) },
			}
			err := s.Tick(context.Background(), Plan{Slug: "api", ChannelSlug: "ops", Prober: prober})
			if err != nil {
				t.Fatalf("Tick: %v", err)
			}
			assertMaintenanceOnly(t, met, fr)
		})
	}
}

// TestTick_maintenance_stopsRetries: a pause that starts between
// attempts ends the tick before the next attempt.
func TestTick_maintenance_stopsRetries(t *testing.T) {
	gate := &switchGate{}
	met := &recordingMetrics{}
	fr := &fakeReporter{}
	s := pausedScheduler(t, gate, met, fr)
	prober := &countingProber{
		res:  probe.Result{Code: 503, Error: "down"},
		hook: func() { gate.on.Store(true) },
	}
	err := s.Tick(context.Background(), Plan{
		Slug: "api", ChannelSlug: "ops", Retries: 3, RetryBackoff: time.Millisecond, Prober: prober,
	})
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if n := prober.calls.Load(); n != 1 {
		t.Errorf("probes: got %d, want 1", n)
	}
	assertMaintenanceOnly(t, met, fr)
}

// TestTick_nilMaintenance_neverReadsClock: without a gate the tick
// reads the clock exactly as before, so tests that step a clock per
// call keep their timestamps.
func TestTick_nilMaintenance_neverReadsClock(t *testing.T) {
	calls := 0
	fr := &fakeReporter{}
	s := New(nil, WithSelfHealth(fr), WithNow(func() time.Time {
		calls++
		return time.Unix(1000, 0)
	}))
	p := Plan{Slug: "api", Prober: staticProber{res: probe.Result{Error: "lookup x", FailKind: probe.FailKindDNS}}}
	if err := s.Tick(context.Background(), p); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if calls != 1 {
		t.Errorf("clock reads: got %d, want 1 (the self-health report)", calls)
	}
}

// TestFirstCheckAfterPause: a row last checked before the latest
// observed pause is the first check after it; one checked after it, or
// any row while no pause was observed, is not.
func TestFirstCheckAfterPause(t *testing.T) {
	s := New(nil)
	t0 := time.Unix(1000, 0)
	before, after := t0.Add(-time.Minute), t0.Add(time.Minute)

	if s.firstCheckAfterPause(store.MonitorRow{LastCheckedAt: &before}) {
		t.Error("no pause observed: want false")
	}
	s.ObservePause(t0)
	s.ObservePause(t0.Add(-time.Hour)) // older observations never rewind it
	if !s.firstCheckAfterPause(store.MonitorRow{LastCheckedAt: &before}) {
		t.Error("checked before the pause: want true")
	}
	if s.firstCheckAfterPause(store.MonitorRow{LastCheckedAt: &after}) {
		t.Error("checked after the pause: want false")
	}
	if s.firstCheckAfterPause(store.MonitorRow{}) {
		t.Error("never checked: want false")
	}
}

// nthGate reports a pause from its nth Paused call on (1-based).
type nthGate struct {
	switchGate
	calls atomic.Int32
	from  int32
}

func (g *nthGate) Paused(time.Time) bool { return g.calls.Add(1) >= g.from }

// TestTick_maintenance_gateBeforeFirstProbe: a pause that starts after
// the tick's first gate check, before the first attempt, probes nothing.
func TestTick_maintenance_gateBeforeFirstProbe(t *testing.T) {
	gate := &nthGate{from: 2}
	met := &recordingMetrics{}
	fr := &fakeReporter{}
	s := pausedScheduler(t, gate, met, fr)
	prober := &countingProber{res: probe.Result{Code: 503, Error: "down"}}
	if err := s.Tick(context.Background(), Plan{Slug: "api", ChannelSlug: "ops", Prober: prober}); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if n := prober.calls.Load(); n != 0 {
		t.Errorf("probes: got %d, want 0", n)
	}
	assertMaintenanceOnly(t, met, fr)
}

// TestFirstCheckAfterPause_gateStart: a pause the gate reports through
// LastPauseStart, such as one from before a restart, counts although no
// tick observed it.
func TestFirstCheckAfterPause_gateStart(t *testing.T) {
	gate := &switchGate{}
	s := New(nil, WithMaintenance(gate))
	t0 := time.Unix(1000, 0)
	before, after := t0.Add(-time.Minute), t0.Add(time.Minute)
	if s.firstCheckAfterPause(store.MonitorRow{LastCheckedAt: &before}) {
		t.Error("no pause: want false")
	}
	gate.start.Store(t0.UnixNano())
	if !s.firstCheckAfterPause(store.MonitorRow{LastCheckedAt: &before}) {
		t.Error("checked before the gate's pause start: want true")
	}
	if s.firstCheckAfterPause(store.MonitorRow{LastCheckedAt: &after}) {
		t.Error("checked after it: want false")
	}
}

// TestSkipPause: a down row last checked before the newest pause
// started gets its reminder clock moved past the pause, capped at now;
// a row checked since the pause started, a row never checked, or a
// scheduler with no gate keeps its clock.
func TestSkipPause(t *testing.T) {
	t0 := time.Unix(100_000, 0)
	start, end := t0.Add(15*time.Minute), t0.Add(45*time.Minute)
	gate := &switchGate{}
	gate.start.Store(start.UnixNano())
	gate.end.Store(end.UnixNano())
	prev := alert.State{Status: alert.StatusDown, OpenedAt: t0, LastReminderAt: t0}
	before, since := t0.Add(10*time.Minute), t0.Add(46*time.Minute)

	cases := []struct {
		name    string
		gate    MaintenanceGate
		checked *time.Time
		now     time.Time
		want    time.Time
	}{
		{"first check after pause", gate, &before, t0.Add(50 * time.Minute), t0.Add(30 * time.Minute)},
		{"pause end capped at now", gate, &before, t0.Add(25 * time.Minute), t0.Add(10 * time.Minute)},
		{"checked since the pause started", gate, &since, t0.Add(50 * time.Minute), t0},
		{"never checked", gate, nil, t0.Add(50 * time.Minute), t0},
		{"no pause yet", &switchGate{}, &before, t0.Add(50 * time.Minute), t0},
		{"no gate", nil, &before, t0.Add(50 * time.Minute), t0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var opts []Option
			if tc.gate != nil {
				opts = append(opts, WithMaintenance(tc.gate))
			}
			s := New(nil, opts...)
			got := s.skipPause(prev, store.MonitorRow{LastCheckedAt: tc.checked}, tc.now)
			if !got.LastReminderAt.Equal(tc.want) {
				t.Errorf("LastReminderAt: got %s, want %s", got.LastReminderAt, tc.want)
			}
		})
	}
}
