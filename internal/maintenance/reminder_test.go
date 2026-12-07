package maintenance_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/maintenance"
	"github.com/toggle-corp/toggle-monitor/internal/store"
)

const remindBefore = 30 * time.Minute

func (s *fakeStore) claimCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.claims
}

// newReminderManager is newManager with the resume reminder set to
// remindBefore. The clock starts at start.
func newReminderManager(t *testing.T, st *fakeStore, start time.Time) (*maintenance.Manager, *fakeClock, *recorder) {
	t.Helper()
	clk := &fakeClock{t: start}
	m := maintenance.New(st,
		maintenance.WithNow(clk.Now),
		maintenance.WithTickInterval(2*time.Millisecond),
		maintenance.WithResumeReminder(remindBefore),
	)
	rec := &recorder{}
	m.Subscribe(rec.sub)
	if err := m.Load(context.Background()); err != nil {
		t.Fatalf("Load: %v", err)
	}
	startRun(t, m)
	return m, clk, rec
}

// settle lets Run tick several times, then waits for the worker.
func settle(t *testing.T, m *maintenance.Manager) {
	t.Helper()
	time.Sleep(30 * time.Millisecond)
	idle(t, m)
}

// reminders returns the reminder events delivered once m is idle.
func reminders(t *testing.T, m *maintenance.Manager, r *recorder) []maintenance.Window {
	t.Helper()
	settle(t, m)
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []maintenance.Window
	for _, ev := range r.events {
		if ev.Kind == maintenance.EventReminder {
			out = append(out, ev.Window)
		}
	}
	return out
}

func TestReminder_firesOnceWhenDue(t *testing.T) {
	st := &fakeStore{}
	m, clk, rec := newReminderManager(t, st, t0)
	p, err := m.Pause(context.Background(), 2*time.Hour, "upgrade", false)
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}

	clk.Advance(89 * time.Minute)
	if got := reminders(t, m, rec); len(got) != 0 {
		t.Fatalf("reminder before it was due: %+v", got)
	}

	clk.Advance(time.Minute) // Until - 30m
	got := reminders(t, m, rec)
	if len(got) != 1 || !got[0].Until.Equal(p.Until) {
		t.Fatalf("reminders: got %+v, want one for Until %v", got, p.Until)
	}
	if ru := got[0].RemindedUntil; ru == nil || !ru.Equal(p.Until) {
		t.Errorf("event window RemindedUntil = %v, want %v", ru, p.Until)
	}
	if ru := st.row(p.ID).RemindedUntil; ru == nil || !ru.Equal(p.Until) {
		t.Errorf("stored reminded_until = %v, want %v", ru, p.Until)
	}

	clk.Advance(10 * time.Minute)
	if got := reminders(t, m, rec); len(got) != 1 {
		t.Errorf("reminders after more ticks: got %d, want still 1", len(got))
	}
}

func TestReminder_shortPauseNeverArms(t *testing.T) {
	for _, d := range []time.Duration{20 * time.Minute, remindBefore} {
		t.Run(d.String(), func(t *testing.T) {
			st := &fakeStore{}
			m, clk, rec := newReminderManager(t, st, t0)
			if _, err := m.Pause(context.Background(), d, "quick restart", false); err != nil {
				t.Fatalf("Pause: %v", err)
			}
			clk.Advance(d - time.Minute)
			if got := reminders(t, m, rec); len(got) != 0 {
				t.Errorf("a pause no longer than before got a reminder: %+v", got)
			}
		})
	}
}

func TestReminder_extendBeforeReminderMovesIt(t *testing.T) {
	st := &fakeStore{}
	m, clk, rec := newReminderManager(t, st, t0)
	ctx := context.Background()
	p, err := m.Pause(ctx, 2*time.Hour, "upgrade", false)
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}
	clk.Advance(time.Hour)
	ext, err := m.Extend(ctx, p.ID, time.Hour)
	if err != nil {
		t.Fatalf("Extend: %v", err)
	}

	clk.Advance(time.Hour) // past the old due time, before the new one
	if got := reminders(t, m, rec); len(got) != 0 {
		t.Fatalf("reminder at the old due time: %+v", got)
	}
	clk.Advance(31 * time.Minute)
	got := reminders(t, m, rec)
	if len(got) != 1 || !got[0].Until.Equal(ext.Until) {
		t.Fatalf("reminders: got %+v, want one for the extended Until %v", got, ext.Until)
	}
}

func TestReminder_extendAfterReminderRearms(t *testing.T) {
	st := &fakeStore{}
	m, clk, rec := newReminderManager(t, st, t0)
	ctx := context.Background()
	p, err := m.Pause(ctx, time.Hour, "upgrade", false)
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}
	clk.Advance(31 * time.Minute)
	if got := reminders(t, m, rec); len(got) != 1 {
		t.Fatalf("first reminder: got %d", len(got))
	}

	ext, err := m.Extend(ctx, p.ID, time.Hour) // Until = t0+2h
	if err != nil {
		t.Fatalf("Extend: %v", err)
	}
	clk.Advance(58 * time.Minute) // t0+89m
	if got := reminders(t, m, rec); len(got) != 1 {
		t.Fatalf("second reminder came early: got %d", len(got))
	}
	clk.Advance(time.Minute) // t0+90m = new Until - 30m
	got := reminders(t, m, rec)
	if len(got) != 2 || !got[1].Until.Equal(ext.Until) {
		t.Fatalf("reminders: got %+v, want a second one for %v", got, ext.Until)
	}
	if k := kinds(t, m, rec); !reflect.DeepEqual(k, []maintenance.EventKind{
		maintenance.EventStarted, maintenance.EventReminder, maintenance.EventExtended, maintenance.EventReminder,
	}) {
		t.Errorf("event order: %v", k)
	}
}

func TestReminder_extendLeavingLessThanBeforeSendsNone(t *testing.T) {
	st := &fakeStore{}
	m, clk, rec := newReminderManager(t, st, t0)
	ctx := context.Background()
	p, err := m.Pause(ctx, time.Hour, "upgrade", false)
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}
	clk.Advance(50 * time.Minute)
	if got := reminders(t, m, rec); len(got) != 1 {
		t.Fatalf("first reminder: got %d", len(got))
	}
	ext, err := m.Extend(ctx, p.ID, 5*time.Minute) // Until = t0+65m, 15m from now
	if err != nil {
		t.Fatalf("Extend: %v", err)
	}
	if ru := st.row(p.ID).RemindedUntil; ru == nil || !ru.Equal(ext.Until) {
		t.Errorf("stored reminded_until = %v, want the skipped %v", ru, ext.Until)
	}
	clk.Advance(10 * time.Minute)
	if got := reminders(t, m, rec); len(got) != 1 {
		t.Errorf("reminders: got %d, want only the first", len(got))
	}
}

func TestReminder_extendOfShortPauseArmsWhenItFits(t *testing.T) {
	st := &fakeStore{}
	m, clk, rec := newReminderManager(t, st, t0)
	ctx := context.Background()
	p, err := m.Pause(ctx, 20*time.Minute, "restart", false)
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}
	clk.Advance(5 * time.Minute)
	ext, err := m.Extend(ctx, p.ID, time.Hour) // Until = t0+80m
	if err != nil {
		t.Fatalf("Extend: %v", err)
	}
	clk.Advance(45 * time.Minute) // t0+50m = Until - 30m
	got := reminders(t, m, rec)
	if len(got) != 1 || !got[0].Until.Equal(ext.Until) {
		t.Fatalf("reminders: got %+v, want one for %v", got, ext.Until)
	}
}

func TestReminder_noneAfterResumeOrExpiry(t *testing.T) {
	t.Run("resumed early", func(t *testing.T) {
		st := &fakeStore{}
		m, clk, rec := newReminderManager(t, st, t0)
		p, err := m.Pause(context.Background(), 2*time.Hour, "upgrade", false)
		if err != nil {
			t.Fatalf("Pause: %v", err)
		}
		clk.Advance(10 * time.Minute)
		if _, err := m.Resume(context.Background(), p.ID); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		clk.Advance(100 * time.Minute)
		if got := reminders(t, m, rec); len(got) != 0 {
			t.Errorf("reminder after resume: %+v", got)
		}
		if st.claimCount() != 0 {
			t.Errorf("claims after resume: %d", st.claimCount())
		}
	})
	t.Run("expired", func(t *testing.T) {
		st := &fakeStore{}
		m, clk, rec := newReminderManager(t, st, t0)
		if _, err := m.Pause(context.Background(), time.Hour, "upgrade", false); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		clk.Advance(time.Hour) // straight past the due time to Until
		if got := reminders(t, m, rec); len(got) != 0 {
			t.Errorf("reminder at expiry: %+v", got)
		}
		if k := kinds(t, m, rec); !reflect.DeepEqual(k, []maintenance.EventKind{maintenance.EventStarted, maintenance.EventExpired}) {
			t.Errorf("events: %v", k)
		}
	})
}

func TestReminder_restartInsideDueWindowPostsLateOnce(t *testing.T) {
	st := &fakeStore{}
	until := t0.Add(10 * time.Minute)
	if _, err := st.StartMaintenanceWindow(context.Background(), t0.Add(-2*time.Hour), until, "upgrade", false); err != nil {
		t.Fatal(err)
	}

	// The process was down at the due time (Until - 30m) and starts 20m
	// after it.
	m, _, rec := newReminderManager(t, st, t0)
	got := reminders(t, m, rec)
	if len(got) != 1 || !got[0].Until.Equal(until) {
		t.Fatalf("first process: got %+v, want one late reminder", got)
	}

	// Another restart inside the window: the claim is stored.
	m2, _, rec2 := newReminderManager(t, st, t0.Add(time.Minute))
	if got := reminders(t, m2, rec2); len(got) != 0 {
		t.Errorf("second process: got %+v, want none", got)
	}
	if st.claimCount() != 1 {
		t.Errorf("claims: got %d, want 1", st.claimCount())
	}
}

func TestReminder_claimedElsewhereIsNotDelivered(t *testing.T) {
	st := &fakeStore{}
	until := t0.Add(10 * time.Minute)
	w, err := st.StartMaintenanceWindow(context.Background(), t0.Add(-2*time.Hour), until, "upgrade", false)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.ClaimMaintenanceReminder(context.Background(), w.ID, until); !ok {
		t.Fatal("seed claim failed")
	}
	// Load reads the claim with the row.
	m, _, rec := newReminderManager(t, st, t0)
	if got := reminders(t, m, rec); len(got) != 0 {
		t.Errorf("reminder despite a stored claim: %+v", got)
	}
	if st.claimCount() != 1 {
		t.Errorf("claims: got %d, want only the seed", st.claimCount())
	}
}

func TestReminder_disabledWithZeroBefore(t *testing.T) {
	st := &fakeStore{}
	clk := &fakeClock{t: t0}
	m := maintenance.New(st, maintenance.WithNow(clk.Now), maintenance.WithTickInterval(2*time.Millisecond))
	rec := &recorder{}
	m.Subscribe(rec.sub)
	if err := m.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	startRun(t, m)
	p, err := m.Pause(context.Background(), 2*time.Hour, "upgrade", false)
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(119 * time.Minute)
	if got := reminders(t, m, rec); len(got) != 0 {
		t.Errorf("reminder with before = 0: %+v", got)
	}
	if _, err := m.Extend(context.Background(), p.ID, time.Minute); err != nil {
		t.Fatal(err)
	}
	if st.row(p.ID).RemindedUntil != nil || st.claimCount() != 0 {
		t.Errorf("reminder state written while disabled: %+v, claims %d", st.row(p.ID).RemindedUntil, st.claimCount())
	}
}

// The store's RemindedUntil reaches the cached window, so a process
// that loads a claimed window knows it.
func TestLoad_carriesRemindedUntil(t *testing.T) {
	st := &fakeStore{}
	until := t0.Add(time.Hour)
	ru := until
	st.rows = []store.MaintenanceWindow{{ID: 1, StartedAt: t0, Until: until, Reason: "r", RemindedUntil: &ru}}
	m, _, _ := newReminderManager(t, st, t0)
	w, ok := m.Active()
	if !ok || w.RemindedUntil == nil || !w.RemindedUntil.Equal(until) {
		t.Errorf("Active: %+v, %v", w, ok)
	}
}
