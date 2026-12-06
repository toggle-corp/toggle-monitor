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

	ext, err := repo.ExtendMaintenanceWindow(ctx, w.ID, start.Add(5*time.Hour))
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
	if _, err := repo.ExtendMaintenanceWindow(ctx, w.ID, endedAt); !errors.Is(err, store.ErrNoActiveMaintenance) {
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
