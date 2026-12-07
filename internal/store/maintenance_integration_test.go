//go:build integration

package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/store"
)

func TestMaintenanceWindow_startExtendEnd(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	start := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	if _, ok, err := repo.ActiveMaintenanceWindow(ctx); err != nil || ok {
		t.Fatalf("fresh DB: ok=%v err=%v, want no active window", ok, err)
	}

	w, err := repo.StartMaintenanceWindow(ctx, start, start.Add(2*time.Hour), "cluster upgrade", true)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if w.ID == 0 || w.Reason != "cluster upgrade" || !w.HoldAM || w.EndedAt != nil || w.EndKind != "" || w.ExtendCount != 0 {
		t.Fatalf("start returned %+v", w)
	}
	if !w.Until.Equal(start.Add(2 * time.Hour)) {
		t.Errorf("Until: got %s", w.Until)
	}

	active, ok, err := repo.ActiveMaintenanceWindow(ctx)
	if err != nil || !ok {
		t.Fatalf("active: ok=%v err=%v", ok, err)
	}
	if active.ID != w.ID {
		t.Errorf("active ID: got %d, want %d", active.ID, w.ID)
	}

	if _, err := repo.StartMaintenanceWindow(ctx, start, start.Add(time.Hour), "second", false); !errors.Is(err, store.ErrMaintenanceActive) {
		t.Fatalf("second start: got %v, want ErrMaintenanceActive", err)
	}

	ext, err := repo.ExtendMaintenanceWindow(ctx, w.ID, start.Add(5*time.Hour), false)
	if err != nil {
		t.Fatalf("extend: %v", err)
	}
	if ext.ExtendCount != 1 || !ext.Until.Equal(start.Add(5*time.Hour)) {
		t.Errorf("extend returned %+v", ext)
	}

	endedAt := start.Add(3 * time.Hour)
	ended, err := repo.EndMaintenanceWindow(ctx, w.ID, endedAt, store.MaintenanceEndResumed)
	if err != nil {
		t.Fatalf("end: %v", err)
	}
	if ended.EndedAt == nil || !ended.EndedAt.Equal(endedAt) || ended.EndKind != store.MaintenanceEndResumed {
		t.Errorf("end returned %+v", ended)
	}
	if _, ok, err := repo.ActiveMaintenanceWindow(ctx); err != nil || ok {
		t.Fatalf("after end: ok=%v err=%v, want no active window", ok, err)
	}

	if _, err := repo.EndMaintenanceWindow(ctx, w.ID, endedAt, store.MaintenanceEndExpired); !errors.Is(err, store.ErrNoActiveMaintenance) {
		t.Errorf("second end: got %v, want ErrNoActiveMaintenance", err)
	}
	if _, err := repo.ExtendMaintenanceWindow(ctx, w.ID, endedAt, false); !errors.Is(err, store.ErrNoActiveMaintenance) {
		t.Errorf("extend ended: got %v, want ErrNoActiveMaintenance", err)
	}

	// A new window can start once the previous one ended.
	if _, err := repo.StartMaintenanceWindow(ctx, start.Add(4*time.Hour), start.Add(5*time.Hour), "db migration", false); err != nil {
		t.Fatalf("start after end: %v", err)
	}
}

func TestMaintenanceWindow_rejectsUnknownEndKind(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	start := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	w, err := repo.StartMaintenanceWindow(ctx, start, start.Add(time.Hour), "upgrade", false)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, err := repo.EndMaintenanceWindow(ctx, w.ID, start, "cancelled"); err == nil {
		t.Fatal("expected the end_kind check constraint to reject an unknown kind")
	}
}

func TestRecentMaintenanceWindows_newestFirstWithLimit(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for i, reason := range []string{"first", "second", "third"} {
		start := base.Add(time.Duration(i) * 24 * time.Hour)
		w, err := repo.StartMaintenanceWindow(ctx, start, start.Add(time.Hour), reason, false)
		if err != nil {
			t.Fatalf("start %s: %v", reason, err)
		}
		if reason == "third" {
			break // leave the newest one active
		}
		if _, err := repo.EndMaintenanceWindow(ctx, w.ID, start.Add(time.Hour), store.MaintenanceEndExpired); err != nil {
			t.Fatalf("end %s: %v", reason, err)
		}
	}

	got, err := repo.RecentMaintenanceWindows(ctx, 2)
	if err != nil {
		t.Fatalf("recent: %v", err)
	}
	if len(got) != 2 || got[0].Reason != "third" || got[1].Reason != "second" {
		t.Fatalf("recent(2): got %+v", got)
	}
	if got[0].EndedAt != nil || got[1].EndKind != store.MaintenanceEndExpired {
		t.Errorf("recent(2) end state: %+v", got)
	}

	if none, err := repo.RecentMaintenanceWindows(ctx, 0); err != nil || len(none) != 0 {
		t.Errorf("recent(0): got %v, %v", none, err)
	}
}

func TestMaintenanceReminder_claimOncePerUntil(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	start := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	until := start.Add(2 * time.Hour)

	w, err := repo.StartMaintenanceWindow(ctx, start, until, "upgrade", false)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if w.RemindedUntil != nil {
		t.Fatalf("new window: reminded_until = %v, want NULL", w.RemindedUntil)
	}

	if ok, err := repo.ClaimMaintenanceReminder(ctx, w.ID, until.Add(time.Minute)); err != nil || ok {
		t.Errorf("claim for another until: ok=%v err=%v, want false", ok, err)
	}
	if ok, err := repo.ClaimMaintenanceReminder(ctx, w.ID, until); err != nil || !ok {
		t.Fatalf("first claim: ok=%v err=%v", ok, err)
	}
	if ok, err := repo.ClaimMaintenanceReminder(ctx, w.ID, until); err != nil || ok {
		t.Errorf("second claim: ok=%v err=%v, want false", ok, err)
	}
	active, _, err := repo.ActiveMaintenanceWindow(ctx)
	if err != nil || active.RemindedUntil == nil || !active.RemindedUntil.Equal(until) {
		t.Fatalf("active after claim: %+v, %v", active.RemindedUntil, err)
	}

	// An extend re-arms: the new until is claimable once.
	newUntil := until.Add(time.Hour)
	ext, err := repo.ExtendMaintenanceWindow(ctx, w.ID, newUntil, false)
	if err != nil {
		t.Fatalf("extend: %v", err)
	}
	if ext.RemindedUntil == nil || !ext.RemindedUntil.Equal(until) {
		t.Errorf("extend kept reminded_until = %v, want the old %v", ext.RemindedUntil, until)
	}
	if ok, err := repo.ClaimMaintenanceReminder(ctx, w.ID, newUntil); err != nil || !ok {
		t.Errorf("claim after extend: ok=%v err=%v", ok, err)
	}

	// An extend that skips the reminder marks the new until in the same
	// write.
	skipUntil := newUntil.Add(5 * time.Minute)
	ext, err = repo.ExtendMaintenanceWindow(ctx, w.ID, skipUntil, true)
	if err != nil {
		t.Fatalf("extend with skip: %v", err)
	}
	if ext.RemindedUntil == nil || !ext.RemindedUntil.Equal(skipUntil) {
		t.Errorf("skip extend: reminded_until = %v, want %v", ext.RemindedUntil, skipUntil)
	}
	if ok, err := repo.ClaimMaintenanceReminder(ctx, w.ID, skipUntil); err != nil || ok {
		t.Errorf("claim after a skipping extend: ok=%v err=%v, want false", ok, err)
	}

	// An ended window is never claimed.
	if _, err := repo.EndMaintenanceWindow(ctx, w.ID, start.Add(time.Hour), store.MaintenanceEndResumed); err != nil {
		t.Fatalf("end: %v", err)
	}
	w2, err := repo.StartMaintenanceWindow(ctx, start.Add(4*time.Hour), start.Add(6*time.Hour), "second", false)
	if err != nil {
		t.Fatalf("second start: %v", err)
	}
	if _, err := repo.EndMaintenanceWindow(ctx, w2.ID, start.Add(5*time.Hour), store.MaintenanceEndResumed); err != nil {
		t.Fatalf("second end: %v", err)
	}
	if ok, err := repo.ClaimMaintenanceReminder(ctx, w2.ID, w2.Until); err != nil || ok {
		t.Errorf("claim on an ended window: ok=%v err=%v, want false", ok, err)
	}
}

func TestMaintenanceAnnouncements_recordAndList(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	start := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	w, err := repo.StartMaintenanceWindow(ctx, start, start.Add(time.Hour), "upgrade", false)
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	got, err := repo.MaintenanceAnnouncements(ctx, w.ID)
	if err != nil || len(got) != 0 {
		t.Fatalf("empty: %+v, %v", got, err)
	}
	for _, a := range []store.MaintenanceAnnouncement{
		{WindowID: w.ID, ChannelSlug: "ops-alerts", SlackChannelID: "C0OPS", TS: "1.1"},
		{WindowID: w.ID, ChannelSlug: "infra-alerts", SlackChannelID: "C0INFRA", TS: "2.1"},
		// A second record for the same pair replaces the first.
		{WindowID: w.ID, ChannelSlug: "ops-alerts", SlackChannelID: "C0OPS", TS: "1.2"},
	} {
		if err := repo.RecordMaintenanceAnnouncement(ctx, a); err != nil {
			t.Fatalf("record %+v: %v", a, err)
		}
	}
	got, err = repo.MaintenanceAnnouncements(ctx, w.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	want := []store.MaintenanceAnnouncement{
		{WindowID: w.ID, ChannelSlug: "infra-alerts", SlackChannelID: "C0INFRA", TS: "2.1"},
		{WindowID: w.ID, ChannelSlug: "ops-alerts", SlackChannelID: "C0OPS", TS: "1.2"},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("list: got %+v, want %+v", got, want)
	}
	if other, err := repo.MaintenanceAnnouncements(ctx, w.ID+1); err != nil || len(other) != 0 {
		t.Errorf("another window: %+v, %v", other, err)
	}
	if err := repo.RecordMaintenanceAnnouncement(ctx, store.MaintenanceAnnouncement{WindowID: w.ID + 100, ChannelSlug: "x", SlackChannelID: "C", TS: "1"}); err == nil {
		t.Error("an announcement for a missing window must fail the foreign key")
	}
}
