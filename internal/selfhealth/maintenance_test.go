package selfhealth_test

import (
	"testing"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/probe"
	"github.com/toggle-corp/toggle-monitor/internal/selfhealth"
)

// switchGate is a MaintenanceGate whose answer the test flips.
type switchGate struct{ on bool }

func (g *switchGate) Paused(time.Time) bool { return g.on }

// TestMaintenance_pausedDecideDecidesNothing: a burst that would trip,
// and an isolated failure that would commit, both yield an empty
// Paused decision while paused, and the held provisionals are gone
// after the pause, so the first pass after it neither trips nor
// commits a stale failure.
func TestMaintenance_pausedDecideDecidesNothing(t *testing.T) {
	gate := &switchGate{}
	d := selfhealth.New(cfg(), selfhealth.WithMaintenance(gate))
	t0 := time.Unix(1000, 0)
	for _, slug := range []string{"a", "b", "c"} {
		d.Report(slug, probe.FailKindDNS, false, t0)
	}

	gate.on = true
	dec := d.Decide(t0.Add(time.Second))
	if !dec.Paused || dec.Entered || dec.Exited || len(dec.Commit) != 0 {
		t.Fatalf("paused decision: %+v", dec)
	}
	if d.Degraded() {
		t.Fatal("entered degraded mode while paused")
	}

	gate.on = false
	dec = d.Decide(t0.Add(2 * time.Second))
	if dec.Paused || dec.Entered || len(dec.Commit) != 0 {
		t.Fatalf("first pass after the pause acted on pre-pause provisionals: %+v", dec)
	}
}

// TestMaintenance_reportIgnoredWhilePaused: outcomes reported during a
// pause never reach the detector.
func TestMaintenance_reportIgnoredWhilePaused(t *testing.T) {
	gate := &switchGate{on: true}
	d := selfhealth.New(cfg(), selfhealth.WithMaintenance(gate))
	t0 := time.Unix(1000, 0)
	for _, slug := range []string{"a", "b", "c"} {
		d.Report(slug, probe.FailKindDNS, false, t0)
	}
	gate.on = false
	if dec := d.Decide(t0.Add(time.Second)); dec.Entered || len(dec.Commit) != 0 {
		t.Fatalf("paused reports were counted: %+v", dec)
	}
}

// TestMaintenance_degradedAcrossPauseClosesOnce: a degraded episode
// open when the pause starts stays open through it, emits nothing
// while paused, and exits on the normal condition after it.
func TestMaintenance_degradedAcrossPauseClosesOnce(t *testing.T) {
	gate := &switchGate{}
	d := selfhealth.New(cfg(), selfhealth.WithMaintenance(gate))
	t0 := time.Unix(1000, 0)
	for _, slug := range []string{"a", "b", "c"} {
		d.Report(slug, probe.FailKindDNS, false, t0)
	}
	if dec := d.Decide(t0); !dec.Entered {
		t.Fatalf("setup: want Entered, got %+v", dec)
	}
	d.Report("a", probe.FailKindDNS, false, t0.Add(10*time.Second)) // suppressed while blind

	gate.on = true
	d.Report("b", probe.FailKindDNS, false, t0.Add(20*time.Second)) // dropped by the pause gate
	for i := 1; i <= 5; i++ {
		if dec := d.Decide(t0.Add(time.Duration(i) * time.Minute)); !dec.Paused || dec.Exited {
			t.Fatalf("paused pass %d: %+v", i, dec)
		}
	}
	if !d.Degraded() {
		t.Fatal("pause cleared degraded mode")
	}

	gate.on = false
	resume := t0.Add(time.Hour)
	if dec := d.Decide(resume); dec.Exited {
		t.Fatalf("exited with no success since the pause: %+v", dec)
	}
	d.Report("healthy", probe.FailKindNone, true, resume.Add(time.Second))
	dec := d.Decide(resume.Add(2 * time.Second))
	if !dec.Exited {
		t.Fatalf("want Exited after a success, got %+v", dec)
	}
	// 3 dropped at trip + 1 suppressed while blind.
	if dec.Suppressed != 4 {
		t.Errorf("suppressed: got %d, want 4", dec.Suppressed)
	}
}
