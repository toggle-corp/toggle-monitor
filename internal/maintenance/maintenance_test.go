package maintenance_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/toggle-corp/toggle-monitor/internal/maintenance"
	"github.com/toggle-corp/toggle-monitor/internal/store"
)

// fakeClock is a settable clock safe for use from Run's goroutine.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// fakeStore is an in-memory maintenance_windows table with the same
// one-active-row rule as the partial unique index.
type fakeStore struct {
	mu      sync.Mutex
	rows    []store.MaintenanceWindow
	failEnd error
	claims  int // ClaimMaintenanceReminder calls
}

func (s *fakeStore) StartMaintenanceWindow(_ context.Context, startedAt, until time.Time, reason string, holdAM bool) (store.MaintenanceWindow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.rows {
		if r.EndedAt == nil {
			return store.MaintenanceWindow{}, store.ErrMaintenanceActive
		}
	}
	w := store.MaintenanceWindow{
		ID: int64(len(s.rows) + 1), StartedAt: startedAt, Until: until, Reason: reason, HoldAM: holdAM,
	}
	s.rows = append(s.rows, w)
	return w, nil
}

func (s *fakeStore) ExtendMaintenanceWindow(_ context.Context, id int64, until time.Time, skipReminder bool) (store.MaintenanceWindow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.rows {
		if s.rows[i].ID == id && s.rows[i].EndedAt == nil {
			s.rows[i].Until = until
			s.rows[i].ExtendCount++
			if skipReminder {
				u := until
				s.rows[i].RemindedUntil = &u
			}
			return s.rows[i], nil
		}
	}
	return store.MaintenanceWindow{}, store.ErrNoActiveMaintenance
}

func (s *fakeStore) ClaimMaintenanceReminder(_ context.Context, id int64, until time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claims++
	for i := range s.rows {
		r := &s.rows[i]
		if r.ID != id || r.EndedAt != nil || !r.Until.Equal(until) {
			continue
		}
		if r.RemindedUntil != nil && r.RemindedUntil.Equal(until) {
			return false, nil
		}
		u := until
		r.RemindedUntil = &u
		return true, nil
	}
	return false, nil
}

func (s *fakeStore) EndMaintenanceWindow(_ context.Context, id int64, endedAt time.Time, kind string) (store.MaintenanceWindow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failEnd != nil {
		return store.MaintenanceWindow{}, s.failEnd
	}
	for i := range s.rows {
		if s.rows[i].ID == id && s.rows[i].EndedAt == nil {
			e := endedAt
			s.rows[i].EndedAt = &e
			s.rows[i].EndKind = kind
			return s.rows[i], nil
		}
	}
	return store.MaintenanceWindow{}, store.ErrNoActiveMaintenance
}

func (s *fakeStore) ActiveMaintenanceWindow(context.Context) (store.MaintenanceWindow, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.rows {
		if r.EndedAt == nil {
			return r, true, nil
		}
	}
	return store.MaintenanceWindow{}, false, nil
}

func (s *fakeStore) RecentMaintenanceWindows(_ context.Context, limit int) ([]store.MaintenanceWindow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.MaintenanceWindow
	for i := len(s.rows) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, s.rows[i])
	}
	return out, nil
}

func (s *fakeStore) row(id int64) store.MaintenanceWindow {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rows[id-1]
}

// recorder is a subscriber that records every event it sees.
type recorder struct {
	mu     sync.Mutex
	events []maintenance.Event
}

func (r *recorder) sub(_ context.Context, ev maintenance.Event) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	return "", nil
}

// kinds returns the kinds of every event delivered once m is idle.
func kinds(t *testing.T, m *maintenance.Manager, r *recorder) []maintenance.EventKind {
	t.Helper()
	idle(t, m)
	return r.kinds()
}

func (r *recorder) kinds() []maintenance.EventKind {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]maintenance.EventKind, len(r.events))
	for i, ev := range r.events {
		out[i] = ev.Kind
	}
	return out
}

var t0 = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

func newManager(t *testing.T, st *fakeStore) (*maintenance.Manager, *fakeClock, *recorder) {
	t.Helper()
	clk := &fakeClock{t: t0}
	m := maintenance.New(st, maintenance.WithNow(clk.Now), maintenance.WithTickInterval(5*time.Millisecond))
	rec := &recorder{}
	m.Subscribe(rec.sub)
	if err := m.Load(context.Background()); err != nil {
		t.Fatalf("Load: %v", err)
	}
	startRun(t, m)
	return m, clk, rec
}

// startRun runs m.Run until the test ends.
func startRun(t *testing.T, m *maintenance.Manager) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// activeID returns the active window's ID, or 0 when none is active.
func activeID(m *maintenance.Manager) int64 {
	w, _ := m.Active()
	return w.ID
}

// idle waits for m to deliver every queued event.
func idle(t *testing.T, m *maintenance.Manager) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}
}

func TestPause_setsCacheAndNotifies(t *testing.T) {
	st := &fakeStore{}
	m, _, rec := newManager(t, st)
	ctx := context.Background()

	if m.Paused(t0) {
		t.Fatal("Paused before any pause")
	}
	w, err := m.Pause(ctx, 2*time.Hour, "  cluster upgrade  ", true)
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if w.Reason != "cluster upgrade" {
		t.Errorf("reason not trimmed: %q", w.Reason)
	}
	if !w.StartedAt.Equal(t0) || !w.Until.Equal(t0.Add(2*time.Hour)) || !w.HoldAM {
		t.Errorf("window: %+v", w)
	}
	active, ok := m.Active()
	if !ok || active.ID != w.ID {
		t.Fatalf("Active: %+v %v", active, ok)
	}
	if !m.Paused(t0.Add(time.Hour)) || !m.HoldAM(t0.Add(time.Hour)) {
		t.Error("Paused/HoldAM should hold inside the window")
	}
	if m.Paused(t0.Add(2*time.Hour)) || m.HoldAM(t0.Add(2*time.Hour)) {
		t.Error("Paused/HoldAM must be false at Until")
	}
	if got := kinds(t, m, rec); !reflect.DeepEqual(got, []maintenance.EventKind{maintenance.EventStarted}) {
		t.Errorf("events: %v", got)
	}
}

func TestHoldAM_falseWhenPauseDoesNotHold(t *testing.T) {
	m, _, _ := newManager(t, &fakeStore{})
	if _, err := m.Pause(context.Background(), time.Hour, "upgrade", false); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if !m.Paused(t0) || m.HoldAM(t0) {
		t.Errorf("Paused=%v HoldAM=%v, want true/false", m.Paused(t0), m.HoldAM(t0))
	}
}

func TestPause_validation(t *testing.T) {
	m, _, rec := newManager(t, &fakeStore{})
	ctx := context.Background()
	cases := []struct {
		name   string
		d      time.Duration
		reason string
		want   error
	}{
		{"zero duration", 0, "upgrade", maintenance.ErrInvalidDuration},
		{"negative duration", -time.Hour, "upgrade", maintenance.ErrInvalidDuration},
		{"over cap", maintenance.MaxDuration + time.Second, "upgrade", maintenance.ErrInvalidDuration},
		{"blank reason", time.Hour, " \t\n", maintenance.ErrReasonRequired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := m.Pause(ctx, tc.d, tc.reason, false); !errors.Is(err, tc.want) {
				t.Errorf("got %v, want %v", err, tc.want)
			}
		})
	}
	if _, err := m.Pause(ctx, maintenance.MaxDuration, "upgrade", false); err != nil {
		t.Fatalf("Pause at exactly the cap: %v", err)
	}
	if _, err := m.Pause(ctx, time.Hour, "again", false); !errors.Is(err, maintenance.ErrAlreadyPaused) {
		t.Errorf("second Pause: got %v, want ErrAlreadyPaused", err)
	}
	if got := len(kinds(t, m, rec)); got != 1 {
		t.Errorf("only the valid pause should notify, got %d events", got)
	}
}

func TestExtend_addsToUntilAndCapsAt72hFromNow(t *testing.T) {
	st := &fakeStore{}
	m, clk, rec := newManager(t, st)
	ctx := context.Background()

	if _, err := m.Extend(ctx, activeID(m), time.Hour); !errors.Is(err, maintenance.ErrNotPaused) {
		t.Fatalf("Extend with no pause: got %v", err)
	}
	if _, err := m.Pause(ctx, 2*time.Hour, "upgrade", true); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	clk.Advance(time.Hour)
	w, err := m.Extend(ctx, activeID(m), 3*time.Hour)
	if err != nil {
		t.Fatalf("Extend: %v", err)
	}
	if !w.Until.Equal(t0.Add(5*time.Hour)) || w.ExtendCount != 1 || !w.HoldAM {
		t.Errorf("after extend: %+v", w)
	}
	if active, _ := m.Active(); !active.Until.Equal(w.Until) {
		t.Errorf("cache not updated: %+v", active)
	}

	// 5h + 72h overshoots now (t0+1h) + 72h, so Until clamps there.
	w, err = m.Extend(ctx, activeID(m), maintenance.MaxDuration)
	if err != nil {
		t.Fatalf("Extend to cap: %v", err)
	}
	if want := t0.Add(time.Hour + maintenance.MaxDuration); !w.Until.Equal(want) {
		t.Errorf("Until: got %s, want %s", w.Until, want)
	}
	if _, err := m.Extend(ctx, activeID(m), time.Hour); !errors.Is(err, maintenance.ErrAtCap) {
		t.Errorf("Extend at cap: got %v, want ErrAtCap", err)
	}
	if _, err := m.Extend(ctx, activeID(m), 0); !errors.Is(err, maintenance.ErrInvalidDuration) {
		t.Errorf("Extend(0): got %v", err)
	}
	want := []maintenance.EventKind{maintenance.EventStarted, maintenance.EventExtended, maintenance.EventExtended}
	if got := kinds(t, m, rec); !reflect.DeepEqual(got, want) {
		t.Errorf("events: got %v, want %v", got, want)
	}
}

func TestResume_endsNowAndClearsCache(t *testing.T) {
	st := &fakeStore{}
	m, clk, rec := newManager(t, st)
	ctx := context.Background()

	if _, err := m.Resume(ctx, activeID(m)); !errors.Is(err, maintenance.ErrNotPaused) {
		t.Fatalf("Resume with no pause: got %v", err)
	}
	p, err := m.Pause(ctx, 4*time.Hour, "upgrade", false)
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}
	clk.Advance(30 * time.Minute)
	w, err := m.Resume(ctx, activeID(m))
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if w.ID != p.ID || w.EndKind != maintenance.EndResumed || w.EndedAt == nil || !w.EndedAt.Equal(t0.Add(30*time.Minute)) {
		t.Errorf("resumed window: %+v", w)
	}
	if _, ok := m.Active(); ok || m.Paused(clk.Now()) {
		t.Error("cache should be empty after Resume")
	}
	if got := kinds(t, m, rec); !reflect.DeepEqual(got, []maintenance.EventKind{maintenance.EventStarted, maintenance.EventResumed}) {
		t.Errorf("events: %v", got)
	}
	// A new pause may start once the previous one ended.
	if _, err := m.Pause(ctx, time.Hour, "db migration", false); err != nil {
		t.Errorf("Pause after Resume: %v", err)
	}
}

func TestRun_expiresWindowAtUntil(t *testing.T) {
	st := &fakeStore{}
	m, clk, rec := newManager(t, st)
	ctx := context.Background()

	p, err := m.Pause(ctx, time.Hour, "upgrade", false)
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}

	time.Sleep(30 * time.Millisecond)
	if _, ok := m.Active(); !ok {
		t.Fatal("window expired before Until")
	}

	clk.Advance(time.Hour + 10*time.Second)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, ok := m.Active(); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Run did not expire the window")
		}
		time.Sleep(5 * time.Millisecond)
	}

	row := st.row(p.ID)
	if row.EndKind != store.MaintenanceEndExpired || row.EndedAt == nil || !row.EndedAt.Equal(p.Until) {
		t.Errorf("stored row: %+v, want expired with EndedAt = Until", row)
	}
	if got := kinds(t, m, rec); !reflect.DeepEqual(got, []maintenance.EventKind{maintenance.EventStarted, maintenance.EventExpired}) {
		t.Errorf("events: %v", got)
	}
}

func TestLoad_restoresActiveWindow(t *testing.T) {
	st := &fakeStore{}
	if _, err := st.StartMaintenanceWindow(context.Background(), t0.Add(-time.Hour), t0.Add(time.Hour), "upgrade", true); err != nil {
		t.Fatal(err)
	}
	m, _, rec := newManager(t, st)
	w, ok := m.Active()
	if !ok || w.Reason != "upgrade" || !w.HoldAM {
		t.Fatalf("Active after Load: %+v %v", w, ok)
	}
	if !m.Paused(t0) {
		t.Error("Paused should hold after Load")
	}
	if len(kinds(t, m, rec)) != 0 {
		t.Errorf("Load of a live window must not notify, got %v", kinds(t, m, rec))
	}
}

func TestLoad_endsOverdueWindowAsExpiredAndNotifies(t *testing.T) {
	st := &fakeStore{}
	until := t0.Add(-10 * time.Minute)
	if _, err := st.StartMaintenanceWindow(context.Background(), t0.Add(-2*time.Hour), until, "upgrade", false); err != nil {
		t.Fatal(err)
	}
	m, _, rec := newManager(t, st)
	if _, ok := m.Active(); ok {
		t.Fatal("overdue window should not stay active after Load")
	}
	idle(t, m)
	row := st.row(1)
	if row.EndKind != store.MaintenanceEndExpired || row.EndedAt == nil || !row.EndedAt.Equal(until) {
		t.Errorf("stored row: %+v", row)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.events) != 1 || rec.events[0].Kind != maintenance.EventExpired || rec.events[0].Window.EndKind != maintenance.EndExpired {
		t.Errorf("events: %+v", rec.events)
	}
}

func TestPause_expiresOverdueWindowFirst(t *testing.T) {
	st := &fakeStore{}
	m, clk, rec := newManager(t, st)
	ctx := context.Background()
	if _, err := m.Pause(ctx, time.Hour, "first", false); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	// Past Until but before Run's next tick.
	clk.Advance(time.Hour)
	w, err := m.Pause(ctx, time.Hour, "second", false)
	if err != nil {
		t.Fatalf("Pause over an overdue window: %v", err)
	}
	if w.Reason != "second" {
		t.Errorf("window: %+v", w)
	}
	want := []maintenance.EventKind{maintenance.EventStarted, maintenance.EventExpired, maintenance.EventStarted}
	if got := kinds(t, m, rec); !reflect.DeepEqual(got, want) {
		t.Errorf("events: got %v, want %v", got, want)
	}
}

func TestResume_overdueWindowEndsAsExpired(t *testing.T) {
	st := &fakeStore{}
	m, clk, _ := newManager(t, st)
	ctx := context.Background()
	p, err := m.Pause(ctx, time.Hour, "upgrade", false)
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}
	clk.Advance(2 * time.Hour)
	if _, err := m.Resume(ctx, activeID(m)); !errors.Is(err, maintenance.ErrNotPaused) {
		t.Errorf("Resume of overdue window: got %v, want ErrNotPaused", err)
	}
	if row := st.row(p.ID); row.EndKind != store.MaintenanceEndExpired {
		t.Errorf("stored row: %+v, want expired", row)
	}
}

func TestSubscribers_runInOrderAndPassSummaries(t *testing.T) {
	st := &fakeStore{}
	clk := &fakeClock{t: t0}
	m := maintenance.New(st, maintenance.WithNow(clk.Now))

	var order []string
	var announced []maintenance.Event
	var announceCtxErr error
	m.Subscribe(func(_ context.Context, ev maintenance.Event) (string, error) {
		order = append(order, "drop")
		return "", nil
	})
	m.Subscribe(func(_ context.Context, ev maintenance.Event) (string, error) {
		order = append(order, "flush")
		if !ev.Kind.Ended() {
			return "", nil
		}
		return "AM: 3 held alerts posted, 7 resolved during maintenance", errors.New("one post failed")
	})
	m.Subscribe(func(c context.Context, ev maintenance.Event) (string, error) {
		order = append(order, "announce")
		announced = append(announced, ev)
		announceCtxErr = c.Err()
		return "", nil
	})
	if err := m.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	startRun(t, m)

	if _, err := m.Pause(context.Background(), time.Hour, "upgrade", true); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	// The fake store ignores ctx, so Resume succeeds with a cancelled
	// caller context; subscribers must still get a live one.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Resume(ctx, activeID(m)); err != nil {
		t.Fatalf("Resume: %v (a subscriber error must not fail the change)", err)
	}
	idle(t, m)

	wantOrder := []string{"drop", "flush", "announce", "drop", "flush", "announce"}
	if !reflect.DeepEqual(order, wantOrder) {
		t.Errorf("order: got %v, want %v", order, wantOrder)
	}
	if len(announced) != 2 {
		t.Fatalf("announced %d events, want 2", len(announced))
	}
	if announced[0].Kind != maintenance.EventStarted || len(announced[0].Summaries) != 0 {
		t.Errorf("start event: %+v", announced[0])
	}
	if announced[1].Kind != maintenance.EventResumed ||
		!reflect.DeepEqual(announced[1].Summaries, []string{"AM: 3 held alerts posted, 7 resolved during maintenance"}) {
		t.Errorf("end event: %+v", announced[1])
	}
	if announced[1].Window.EndKind != maintenance.EndResumed || !announced[1].Window.HoldAM {
		t.Errorf("end event window: %+v", announced[1].Window)
	}
	if announceCtxErr != nil {
		t.Errorf("subscriber context cancelled: %v", announceCtxErr)
	}
}

func TestRun_storeErrorKeepsWindowAndRetries(t *testing.T) {
	st := &fakeStore{}
	m, clk, rec := newManager(t, st)
	ctx := context.Background()
	if _, err := m.Pause(ctx, time.Hour, "upgrade", false); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	st.mu.Lock()
	st.failEnd = errors.New("db down")
	st.mu.Unlock()

	clk.Advance(2 * time.Hour)
	time.Sleep(30 * time.Millisecond)
	if _, ok := m.Active(); !ok {
		t.Fatal("window dropped from cache although the end write failed")
	}
	if m.Paused(clk.Now()) {
		t.Error("Paused must be false past Until even while the end write fails")
	}

	st.mu.Lock()
	st.failEnd = nil
	st.mu.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, ok := m.Active(); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Run did not retry the expiry")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := kinds(t, m, rec); !reflect.DeepEqual(got, []maintenance.EventKind{maintenance.EventStarted, maintenance.EventExpired}) {
		t.Errorf("events: %v", got)
	}
}

func TestRecent_newestFirst(t *testing.T) {
	st := &fakeStore{}
	m, clk, _ := newManager(t, st)
	ctx := context.Background()
	for _, reason := range []string{"a", "b", "c"} {
		if _, err := m.Pause(ctx, time.Hour, reason, false); err != nil {
			t.Fatalf("Pause %s: %v", reason, err)
		}
		clk.Advance(10 * time.Minute)
		if reason != "c" {
			if _, err := m.Resume(ctx, activeID(m)); err != nil {
				t.Fatalf("Resume %s: %v", reason, err)
			}
		}
	}
	got, err := m.Recent(ctx, 2)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(got) != 2 || got[0].Reason != "c" || got[1].Reason != "b" {
		t.Fatalf("Recent(2): %+v", got)
	}
	if got[0].EndedAt != nil || got[1].EndKind != maintenance.EndResumed {
		t.Errorf("Recent end state: %+v", got)
	}
}

func TestPause_reasonLength(t *testing.T) {
	m, _, _ := newManager(t, &fakeStore{})
	ctx := context.Background()
	long := strings.Repeat("é", maintenance.MaxReasonLength+1)
	if _, err := m.Pause(ctx, time.Hour, long, false); !errors.Is(err, maintenance.ErrReasonTooLong) {
		t.Fatalf("over the limit: got %v, want ErrReasonTooLong", err)
	}
	// Surrounding whitespace is trimmed before counting.
	atLimit := "  " + strings.Repeat("é", maintenance.MaxReasonLength) + "\n"
	w, err := m.Pause(ctx, time.Hour, atLimit, false)
	if err != nil {
		t.Fatalf("at the limit: %v", err)
	}
	if n := utf8.RuneCountInString(w.Reason); n != maintenance.MaxReasonLength {
		t.Errorf("stored reason: %d runes, want %d", n, maintenance.MaxReasonLength)
	}
}

// TestSubscribers_slowSubscriberDoesNotBlockChanges: a subscriber stuck
// on Slack holds neither the caller nor the next change. The gate flips
// at once, and events still arrive in order once it returns.
func TestSubscribers_slowSubscriberDoesNotBlockChanges(t *testing.T) {
	st := &fakeStore{}
	m, clk, rec := newManager(t, st)
	release := make(chan struct{})
	entered := make(chan struct{}, 4)
	m.Subscribe(func(ctx context.Context, ev maintenance.Event) (string, error) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return "", nil
	})
	ctx := context.Background()

	if _, err := m.Pause(ctx, time.Hour, "upgrade", false); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if !m.Paused(clk.Now()) {
		t.Fatal("gate did not flip with the write")
	}
	<-entered
	if _, err := m.Resume(ctx, activeID(m)); err != nil {
		t.Fatalf("Resume while a subscriber is stuck: %v", err)
	}
	if m.Paused(clk.Now()) {
		t.Fatal("gate did not clear with the write")
	}
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := m.WaitIdle(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitIdle with a stuck subscriber: got %v, want deadline", err)
	}
	close(release)
	want := []maintenance.EventKind{maintenance.EventStarted, maintenance.EventResumed}
	if got := kinds(t, m, rec); !reflect.DeepEqual(got, want) {
		t.Errorf("events: got %v, want %v", got, want)
	}
}

// TestLoad_queuesEventsUntilRun: Load ends an overdue window without
// running a subscriber; Run delivers the Expired event.
func TestLoad_queuesEventsUntilRun(t *testing.T) {
	st := &fakeStore{}
	if _, err := st.StartMaintenanceWindow(context.Background(), t0.Add(-2*time.Hour), t0.Add(-time.Hour), "upgrade", false); err != nil {
		t.Fatal(err)
	}
	clk := &fakeClock{t: t0}
	m := maintenance.New(st, maintenance.WithNow(clk.Now), maintenance.WithTickInterval(time.Hour))
	rec := &recorder{}
	m.Subscribe(rec.sub)
	if err := m.Load(context.Background()); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := rec.kinds(); len(got) != 0 {
		t.Fatalf("Load ran subscribers: %v", got)
	}
	startRun(t, m)
	if got := kinds(t, m, rec); !reflect.DeepEqual(got, []maintenance.EventKind{maintenance.EventExpired}) {
		t.Errorf("events after Run: %v", got)
	}
}

// TestShutdown_givesUpAtDeadline: a subscriber still running at the
// shutdown deadline has its context cancelled, and the queued events
// behind it are dropped.
func TestShutdown_givesUpAtDeadline(t *testing.T) {
	st := &fakeStore{}
	clk := &fakeClock{t: t0}
	m := maintenance.New(st, maintenance.WithNow(clk.Now), maintenance.WithTickInterval(time.Hour))
	var mu sync.Mutex
	var seen []maintenance.EventKind
	var ctxErr error
	m.Subscribe(func(ctx context.Context, ev maintenance.Event) (string, error) {
		mu.Lock()
		seen = append(seen, ev.Kind)
		mu.Unlock()
		<-ctx.Done()
		mu.Lock()
		ctxErr = ctx.Err()
		mu.Unlock()
		return "", nil
	})
	if err := m.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	runCtx, cancelRun := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() { m.Run(runCtx); close(runDone) }()
	if _, err := m.Pause(context.Background(), time.Hour, "upgrade", false); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Resume(context.Background(), activeID(m)); err != nil {
		t.Fatal(err)
	}
	cancelRun()
	<-runDone

	sctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	m.Shutdown(sctx)
	idle(t, m) // the worker stops once the in-flight subscriber returns

	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(seen, []maintenance.EventKind{maintenance.EventStarted}) {
		t.Errorf("delivered: %v, want only the started event", seen)
	}
	if !errors.Is(ctxErr, context.Canceled) {
		t.Errorf("in-flight subscriber ctx: %v, want canceled", ctxErr)
	}
}

// TestShutdown_drainsQueue: Shutdown after Run stops still delivers
// what is queued.
func TestShutdown_drainsQueue(t *testing.T) {
	st := &fakeStore{}
	clk := &fakeClock{t: t0}
	m := maintenance.New(st, maintenance.WithNow(clk.Now), maintenance.WithTickInterval(time.Hour))
	rec := &recorder{}
	m.Subscribe(rec.sub)
	if err := m.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Pause(context.Background(), time.Hour, "upgrade", false); err != nil {
		t.Fatal(err)
	}
	runCtx, cancelRun := context.WithCancel(context.Background())
	cancelRun()
	m.Run(runCtx) // starts the worker and returns at once

	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m.Shutdown(sctx)
	if got := rec.kinds(); !reflect.DeepEqual(got, []maintenance.EventKind{maintenance.EventStarted}) {
		t.Errorf("events: %v", got)
	}
}

// TestDeliver_eventTimeoutBoundsChain: the chain shares one deadline.
func TestDeliver_eventTimeoutBoundsChain(t *testing.T) {
	st := &fakeStore{}
	clk := &fakeClock{t: t0}
	m := maintenance.New(st, maintenance.WithNow(clk.Now),
		maintenance.WithTickInterval(time.Hour), maintenance.WithEventTimeout(20*time.Millisecond))
	var first, second error
	m.Subscribe(func(ctx context.Context, _ maintenance.Event) (string, error) {
		<-ctx.Done()
		first = ctx.Err()
		return "", nil
	})
	m.Subscribe(func(ctx context.Context, _ maintenance.Event) (string, error) {
		second = ctx.Err()
		return "", nil
	})
	if err := m.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	startRun(t, m)
	if _, err := m.Pause(context.Background(), time.Hour, "upgrade", false); err != nil {
		t.Fatal(err)
	}
	idle(t, m)
	if !errors.Is(first, context.DeadlineExceeded) || !errors.Is(second, context.DeadlineExceeded) {
		t.Errorf("ctx errors: first=%v second=%v, want deadline for both", first, second)
	}
}

// TestDeliver_panicKeepsWorker: a panicking subscriber is logged; later
// subscribers and later events still run.
func TestDeliver_panicKeepsWorker(t *testing.T) {
	st := &fakeStore{}
	clk := &fakeClock{t: t0}
	m := maintenance.New(st, maintenance.WithNow(clk.Now), maintenance.WithTickInterval(time.Hour))
	m.Subscribe(func(context.Context, maintenance.Event) (string, error) { panic("boom") })
	rec := &recorder{}
	m.Subscribe(rec.sub)
	if err := m.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	startRun(t, m)
	ctx := context.Background()
	if _, err := m.Pause(ctx, time.Hour, "upgrade", false); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Resume(ctx, activeID(m)); err != nil {
		t.Fatal(err)
	}
	want := []maintenance.EventKind{maintenance.EventStarted, maintenance.EventResumed}
	if got := kinds(t, m, rec); !reflect.DeepEqual(got, want) {
		t.Errorf("events: %v", got)
	}
}

// TestLatestRestoredAndLastPauseStart covers the window history Load
// reads and the changes that update it.
func TestLatestRestoredAndLastPauseStart(t *testing.T) {
	ctx := context.Background()

	t.Run("no windows", func(t *testing.T) {
		m, _, _ := newManager(t, &fakeStore{})
		if _, ok := m.Latest(); ok {
			t.Error("Latest with no windows")
		}
		if _, ok := m.Restored(); ok {
			t.Error("Restored with no windows")
		}
		if !m.LastPauseStart().IsZero() {
			t.Error("LastPauseStart with no windows")
		}
	})

	t.Run("ended window", func(t *testing.T) {
		st := &fakeStore{}
		started := t0.Add(-3 * time.Hour)
		w, _ := st.StartMaintenanceWindow(ctx, started, t0.Add(-2*time.Hour), "old", false)
		if _, err := st.EndMaintenanceWindow(ctx, w.ID, t0.Add(-2*time.Hour), store.MaintenanceEndExpired); err != nil {
			t.Fatal(err)
		}
		m, _, _ := newManager(t, st)
		if got, ok := m.Latest(); !ok || got.ID != w.ID || got.EndedAt == nil {
			t.Errorf("Latest: %+v %v", got, ok)
		}
		if _, ok := m.Restored(); ok {
			t.Error("Restored for a window the previous process ended")
		}
		if !m.LastPauseStart().Equal(started) {
			t.Errorf("LastPauseStart: %s, want %s", m.LastPauseStart(), started)
		}
		// Pause moves LastPauseStart before any subscriber runs.
		if _, err := m.Pause(ctx, time.Hour, "new", false); err != nil {
			t.Fatal(err)
		}
		if !m.LastPauseStart().Equal(t0) {
			t.Errorf("LastPauseStart after Pause: %s, want %s", m.LastPauseStart(), t0)
		}
		if _, err := m.Resume(ctx, activeID(m)); err != nil {
			t.Fatal(err)
		}
		if got, _ := m.Latest(); got.EndKind != maintenance.EndResumed || !m.LastPauseStart().Equal(t0) {
			t.Errorf("after Resume: latest %+v start %s", got, m.LastPauseStart())
		}
	})

	t.Run("active window", func(t *testing.T) {
		st := &fakeStore{}
		started := t0.Add(-time.Hour)
		if _, err := st.StartMaintenanceWindow(ctx, started, t0.Add(time.Hour), "live", false); err != nil {
			t.Fatal(err)
		}
		m, _, _ := newManager(t, st)
		r, ok := m.Restored()
		if !ok || r.EndedAt != nil || !r.StartedAt.Equal(started) {
			t.Errorf("Restored: %+v %v", r, ok)
		}
	})

	t.Run("overdue window", func(t *testing.T) {
		st := &fakeStore{}
		until := t0.Add(-time.Hour)
		if _, err := st.StartMaintenanceWindow(ctx, t0.Add(-2*time.Hour), until, "late", false); err != nil {
			t.Fatal(err)
		}
		m, _, _ := newManager(t, st)
		r, ok := m.Restored()
		if !ok || r.EndedAt == nil || !r.EndedAt.Equal(until) || r.EndKind != maintenance.EndExpired {
			t.Errorf("Restored: %+v %v", r, ok)
		}
		if l, _ := m.Latest(); l.EndedAt == nil {
			t.Errorf("Latest not ended: %+v", l)
		}
	})
}

// TestExtendResume_windowChanged: extend and resume name the window the
// caller read. Another active window refuses both, without a write or
// an event.
func TestExtendResume_windowChanged(t *testing.T) {
	st := &fakeStore{}
	m, _, rec := newManager(t, st)
	ctx := context.Background()
	first, err := m.Pause(ctx, time.Hour, "first", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Resume(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	second, err := m.Pause(ctx, time.Hour, "second", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Extend(ctx, first.ID, time.Hour); !errors.Is(err, maintenance.ErrWindowChanged) {
		t.Errorf("Extend with a stale id: got %v, want ErrWindowChanged", err)
	}
	if _, err := m.Resume(ctx, first.ID); !errors.Is(err, maintenance.ErrWindowChanged) {
		t.Errorf("Resume with a stale id: got %v, want ErrWindowChanged", err)
	}
	if row := st.row(second.ID); row.EndedAt != nil || row.ExtendCount != 0 {
		t.Errorf("second window written: %+v", row)
	}
	want := []maintenance.EventKind{maintenance.EventStarted, maintenance.EventResumed, maintenance.EventStarted}
	if got := kinds(t, m, rec); !reflect.DeepEqual(got, want) {
		t.Errorf("events: got %v, want %v", got, want)
	}
}

// TestLastPauseSpan: the span is the newest window's start and its
// EndedAt, or its Until while it is open, extended or not.
func TestLastPauseSpan(t *testing.T) {
	ctx := context.Background()

	t.Run("live windows", func(t *testing.T) {
		m, clk, _ := newManager(t, &fakeStore{})
		if start, end := m.LastPauseSpan(); !start.IsZero() || !end.IsZero() {
			t.Errorf("no windows: got %s..%s", start, end)
		}
		if _, err := m.Pause(ctx, time.Hour, "upgrade", false); err != nil {
			t.Fatal(err)
		}
		if start, end := m.LastPauseSpan(); !start.Equal(t0) || !end.Equal(t0.Add(time.Hour)) {
			t.Errorf("active: got %s..%s", start, end)
		}
		if _, err := m.Extend(ctx, activeID(m), 2*time.Hour); err != nil {
			t.Fatal(err)
		}
		if _, end := m.LastPauseSpan(); !end.Equal(t0.Add(3 * time.Hour)) {
			t.Errorf("extended: end %s", end)
		}
		clk.Advance(20 * time.Minute)
		if _, err := m.Resume(ctx, activeID(m)); err != nil {
			t.Fatal(err)
		}
		if start, end := m.LastPauseSpan(); !start.Equal(t0) || !end.Equal(t0.Add(20*time.Minute)) {
			t.Errorf("resumed: got %s..%s", start, end)
		}
	})

	t.Run("expired at load", func(t *testing.T) {
		st := &fakeStore{}
		started := t0.Add(-3 * time.Hour)
		if _, err := st.StartMaintenanceWindow(ctx, started, t0.Add(-2*time.Hour), "old", false); err != nil {
			t.Fatal(err)
		}
		m, _, _ := newManager(t, st)
		if start, end := m.LastPauseSpan(); !start.Equal(started) || !end.Equal(t0.Add(-2*time.Hour)) {
			t.Errorf("got %s..%s, want %s..%s", start, end, started, t0.Add(-2*time.Hour))
		}
	})
}
