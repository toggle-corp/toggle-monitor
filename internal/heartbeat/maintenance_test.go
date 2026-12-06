package heartbeat_test

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/heartbeat"
)

// switchGate is a MaintenanceGate whose answer the test flips.
type switchGate struct{ on bool }

func (g *switchGate) Paused(time.Time) bool { return g.on }

// TestHeartbeat_maintenance_skipsStallCheck: no check completes during
// a pause, so a stale LastTick posts to the plain URL, not /fail. After
// the pause the worker gets the full threshold, measured from the last
// paused beat, before the stall check fails it.
func TestHeartbeat_maintenance_skipsStallCheck(t *testing.T) {
	recorder := &deadmanRecorder{}
	srv := httptest.NewServer(recorder.handler())
	t.Cleanup(srv.Close)

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	src := &fakeSource{lastTick: now.Add(-time.Minute)}
	gate := &switchGate{}
	hb := heartbeat.New(heartbeat.Options{
		URL:                 srv.URL + "/ping",
		Interval:            30 * time.Second,
		FailOnStalledWorker: true,
		Source:              src,
		Maintenance:         gate,
		Now:                 func() time.Time { return now },
	})
	ctx := context.Background()
	failHits := func() int {
		recorder.mu.Lock()
		defer recorder.mu.Unlock()
		return recorder.failHits
	}

	// Two hours paused, LastTick frozen.
	gate.on = true
	for i := 0; i < 4; i++ {
		now = now.Add(30 * time.Minute)
		hb.Beat(ctx)
	}
	if n := failHits(); n != 0 {
		t.Fatalf("/fail while paused: %d", n)
	}

	// Resumed: the threshold is max(2*30s, 6m) = 6m from the last
	// paused beat.
	gate.on = false
	pausedBeat := now
	now = pausedBeat.Add(5 * time.Minute)
	hb.Beat(ctx)
	if n := failHits(); n != 0 {
		t.Fatalf("/fail inside the threshold after the pause: %d", n)
	}
	now = pausedBeat.Add(7 * time.Minute)
	hb.Beat(ctx)
	if n := failHits(); n != 1 {
		t.Fatalf("/fail once the threshold passed with no check: got %d, want 1", n)
	}
}
