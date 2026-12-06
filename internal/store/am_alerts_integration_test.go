//go:build integration

package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/store"
)

// baseInsert is a convenience factory used by most am_alerts tests —
// fingerprint and channelSlug are the routinely-varied knobs, the rest
// stays uniform so test bodies focus on the methods under test.
func baseInsert(fp, channel string, started time.Time) store.AMIncidentInsert {
	return store.AMIncidentInsert{
		Fingerprint:    fp,
		Alertname:      "HighCPU",
		Labels:         map[string]string{"alertname": "HighCPU", "severity": "critical", "instance": "pod-1"},
		Annotations:    map[string]string{"summary": "CPU is hot", "runbook_url": "https://runbooks.example.test/cpu"},
		StartedAt:      started,
		ChannelSlug:    channel,
		RuleChain:      "root>critical",
		ResolvedNotify: []string{"ops-team", "<!channel>"},
		ExternalURL:    "https://am.prod.example.test",
		Receiver:       "toggle_monitor",
	}
}

func TestInsertOpenAMIncident_insertAndIdempotency(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	started := time.Date(2026, 6, 4, 10, 0, 0, 0, time.UTC)

	first, inserted, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp-1", "ops", started))
	if err != nil {
		t.Fatalf("first insert: %v", err)
	}
	if !inserted {
		t.Fatal("first insert should report inserted=true")
	}
	if first == nil || first.ID == 0 {
		t.Fatalf("first insert returned nil/zero-id row: %+v", first)
	}
	if first.Alertname != "HighCPU" {
		t.Errorf("Alertname: got %q, want HighCPU", first.Alertname)
	}
	if first.Labels["severity"] != "critical" {
		t.Errorf("Labels[severity]: got %q", first.Labels["severity"])
	}
	if first.Annotations["summary"] != "CPU is hot" {
		t.Errorf("Annotations[summary]: got %q", first.Annotations["summary"])
	}
	if len(first.ResolvedNotify) != 2 || first.ResolvedNotify[0] != "ops-team" {
		t.Errorf("ResolvedNotify roundtrip: got %v", first.ResolvedNotify)
	}
	if first.EndedAt.Valid {
		t.Errorf("EndedAt should be NULL for a fresh insert, got %+v", first.EndedAt)
	}
	if first.ChannelSlug != "ops" {
		t.Errorf("ChannelSlug: got %q", first.ChannelSlug)
	}

	// Second call for the same fingerprint while the first is open:
	// the partial unique index makes the INSERT a no-op; we still get
	// the existing live row back so the handler can read slack_ts.
	again, inserted, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp-1", "ops", started.Add(time.Minute)))
	if err != nil {
		t.Fatalf("second insert: %v", err)
	}
	if inserted {
		t.Error("second insert (same fingerprint open) should report inserted=false")
	}
	if again == nil || again.ID != first.ID {
		t.Errorf("expected same ID on idempotency replay, got %+v", again)
	}
}

func TestInsertOpenAMIncident_newRowAfterResolve(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	started := time.Date(2026, 6, 4, 10, 0, 0, 0, time.UTC)

	first, _, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp-1", "ops", started))
	if err != nil {
		t.Fatalf("insert #1: %v", err)
	}
	resolveAt := started.Add(10 * time.Minute)
	if _, err := repo.MarkAMResolved(ctx, "fp-1", resolveAt); err != nil {
		t.Fatalf("resolve: %v", err)
	}

	second, inserted, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp-1", "ops", started.Add(time.Hour)))
	if err != nil {
		t.Fatalf("insert #2: %v", err)
	}
	if !inserted {
		t.Fatal("re-firing after resolve should produce a fresh row (inserted=true)")
	}
	if second.ID == first.ID {
		t.Errorf("expected a new ID after resolve, got same %d", first.ID)
	}
}

func TestUpdateAMSlackRef_roundtrip(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	started := time.Date(2026, 6, 4, 10, 0, 0, 0, time.UTC)

	row, _, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp-1", "ops", started))
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := repo.UpdateAMSlackRef(ctx, row.ID, "C123", "1700000000.0001"); err != nil {
		t.Fatalf("update slack ref: %v", err)
	}
	got, err := repo.GetAMIncident(ctx, row.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.SlackChannel != "C123" || got.SlackTS != "1700000000.0001" {
		t.Errorf("slack ref roundtrip: got (%q, %q)", got.SlackChannel, got.SlackTS)
	}
	// Idempotent: same values, no error.
	if err := repo.UpdateAMSlackRef(ctx, row.ID, "C123", "1700000000.0001"); err != nil {
		t.Errorf("idempotent re-update: %v", err)
	}
}

func TestMarkAMResolved_happyPath(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	started := time.Date(2026, 6, 4, 10, 0, 0, 0, time.UTC)

	row, _, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp-1", "ops", started))
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	endAt := started.Add(20 * time.Minute)
	resolved, err := repo.MarkAMResolved(ctx, "fp-1", endAt)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if resolved == nil || resolved.ID != row.ID {
		t.Fatalf("expected resolved row id=%d, got %+v", row.ID, resolved)
	}
	if !resolved.EndedAt.Valid || !resolved.EndedAt.Time.Equal(endAt) {
		t.Errorf("EndedAt: got %+v, want %v", resolved.EndedAt, endAt)
	}
}

func TestMarkAMResolved_noOpenRow(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	end := time.Date(2026, 6, 4, 10, 30, 0, 0, time.UTC)
	got, err := repo.MarkAMResolved(ctx, "fp-never-fired", end)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != nil {
		t.Errorf("expected nil incident for late-resolve, got %+v", got)
	}
}

func TestAppendAMEvent_andSweepCascades(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	started := time.Date(2026, 6, 4, 10, 0, 0, 0, time.UTC)
	row, _, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp-1", "ops", started))
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := repo.AppendAMEvent(ctx, row.ID, store.AMEventFiring, []byte(`{"k":"v1"}`)); err != nil {
		t.Fatalf("append #1: %v", err)
	}
	if err := repo.AppendAMEvent(ctx, row.ID, store.AMEventRepeatFiring, []byte(`{"k":"v2"}`)); err != nil {
		t.Fatalf("append #2: %v", err)
	}
	endAt := started.Add(5 * time.Minute)
	if _, err := repo.MarkAMResolved(ctx, "fp-1", endAt); err != nil {
		t.Fatalf("resolve: %v", err)
	}

	// Sweep keeps rows resolved before cutoff; here cutoff is well after
	// endAt so the row should go away, taking events with it via cascade.
	cutoff := endAt.Add(time.Hour)
	n, err := repo.SweepAMResolved(ctx, cutoff)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n != 1 {
		t.Errorf("Sweep rows: got %d, want 1", n)
	}
	gone, err := repo.GetAMIncident(ctx, row.ID)
	if err != nil {
		t.Fatalf("get after sweep: %v", err)
	}
	if gone != nil {
		t.Errorf("expected nil after sweep, got %+v", gone)
	}
}

func TestSweepAMResolved_leavesFiringRowsUntouched(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	started := time.Date(2026, 6, 4, 10, 0, 0, 0, time.UTC)

	openRow, _, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp-open", "ops", started))
	if err != nil {
		t.Fatalf("insert open: %v", err)
	}
	resolvedRow, _, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp-resolved", "ops", started))
	if err != nil {
		t.Fatalf("insert resolved: %v", err)
	}
	endAt := started.Add(5 * time.Minute)
	if _, err := repo.MarkAMResolved(ctx, "fp-resolved", endAt); err != nil {
		t.Fatalf("resolve: %v", err)
	}

	n, err := repo.SweepAMResolved(ctx, endAt.Add(time.Hour))
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n != 1 {
		t.Errorf("Sweep rows: got %d, want 1", n)
	}
	open, err := repo.GetAMIncident(ctx, openRow.ID)
	if err != nil {
		t.Fatalf("get open: %v", err)
	}
	if open == nil {
		t.Error("firing row should survive sweep")
	}
	gone, err := repo.GetAMIncident(ctx, resolvedRow.ID)
	if err != nil {
		t.Fatalf("get resolved: %v", err)
	}
	if gone != nil {
		t.Errorf("resolved row should be swept, got %+v", gone)
	}
}

func TestGetAMIncident_missingReturnsNilNil(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	got, err := repo.GetAMIncident(ctx, 99999)
	if err != nil {
		t.Errorf("expected nil error for missing row, got %v", err)
	}
	if got != nil {
		t.Errorf("expected nil row, got %+v", got)
	}
}

func TestListAMIncidents_filtersAcrossEveryDimension(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	t0 := time.Date(2026, 6, 4, 10, 0, 0, 0, time.UTC)

	// Build a varied population that lets each filter discriminate.
	inserts := []store.AMIncidentInsert{
		{
			Fingerprint: "a", Alertname: "HighCPU",
			Labels:      map[string]string{"alertname": "HighCPU", "severity": "critical"},
			StartedAt:   t0,
			ChannelSlug: "ops", Receiver: "toggle_monitor", RuleChain: "root",
			Annotations: map[string]string{}, ResolvedNotify: []string{}, ExternalURL: "https://am1.example.test",
		},
		{
			Fingerprint: "b", Alertname: "LowDisk",
			Labels:      map[string]string{"alertname": "LowDisk", "severity": "warning"},
			StartedAt:   t0.Add(time.Minute),
			ChannelSlug: "infra", Receiver: "toggle_monitor", RuleChain: "root",
			Annotations: map[string]string{}, ResolvedNotify: []string{}, ExternalURL: "https://am1.example.test",
		},
		{
			Fingerprint: "c", Alertname: "HighCPU",
			Labels:      map[string]string{"alertname": "HighCPU", "severity": "warning"},
			StartedAt:   t0.Add(2 * time.Minute),
			ChannelSlug: "ops", Receiver: "other_receiver", RuleChain: "root",
			Annotations: map[string]string{}, ResolvedNotify: []string{}, ExternalURL: "https://am1.example.test",
		},
	}
	for _, in := range inserts {
		if _, _, err := repo.InsertOpenAMIncident(ctx, in); err != nil {
			t.Fatalf("insert %s: %v", in.Fingerprint, err)
		}
	}
	// Resolve `b` so we can test status filter.
	if _, err := repo.MarkAMResolved(ctx, "b", t0.Add(5*time.Minute)); err != nil {
		t.Fatalf("resolve b: %v", err)
	}

	check := func(name string, f store.AMListFilter, wantFps ...string) {
		t.Helper()
		got, err := repo.ListAMIncidents(ctx, f)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		gotFps := make([]string, 0, len(got))
		for _, r := range got {
			gotFps = append(gotFps, r.Fingerprint)
		}
		if len(gotFps) != len(wantFps) {
			t.Errorf("%s: got %v, want %v", name, gotFps, wantFps)
			return
		}
		// Order: started_at DESC. Verify membership and that the slice
		// contains exactly the wanted set (test cases pass want in
		// DESC-by-started-at order to also pin ordering).
		for i := range wantFps {
			if gotFps[i] != wantFps[i] {
				t.Errorf("%s: got %v, want %v", name, gotFps, wantFps)
				return
			}
		}
	}

	check("no filter", store.AMListFilter{}, "c", "b", "a")
	check("status=firing", store.AMListFilter{Status: "firing"}, "c", "a")
	check("status=resolved", store.AMListFilter{Status: "resolved"}, "b")
	check("severity=critical", store.AMListFilter{Severity: "critical"}, "a")
	check("alertname=HighCPU", store.AMListFilter{Alertname: "HighCPU"}, "c", "a")
	check("channel=infra", store.AMListFilter{ChannelSlug: "infra"}, "b")
	check("receiver=other", store.AMListFilter{Receiver: "other_receiver"}, "c")

	from := t0.Add(time.Minute).Add(-time.Second)
	to := t0.Add(time.Minute).Add(time.Second)
	check("from/to window", store.AMListFilter{From: &from, To: &to}, "b")

	// Limit + offset: total 3, slice [1:2] in DESC order is "b".
	check("limit+offset", store.AMListFilter{Limit: 1, Offset: 1}, "b")
}

func TestListAMIncidentsByFingerprint_DESCAndLimit(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	t0 := time.Date(2026, 6, 4, 10, 0, 0, 0, time.UTC)

	// Three incidents with the same fingerprint, separated by resolves.
	for i := 0; i < 3; i++ {
		started := t0.Add(time.Duration(i) * time.Hour)
		if _, _, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp", "ops", started)); err != nil {
			t.Fatalf("insert #%d: %v", i, err)
		}
		if i < 2 {
			if _, err := repo.MarkAMResolved(ctx, "fp", started.Add(30*time.Minute)); err != nil {
				t.Fatalf("resolve #%d: %v", i, err)
			}
		}
	}
	got, err := repo.ListAMIncidentsByFingerprint(ctx, "fp", 10)
	if err != nil {
		t.Fatalf("list by fp: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("count: got %d, want 3", len(got))
	}
	// DESC by started_at: i=2, i=1, i=0
	if !got[0].StartedAt.Equal(t0.Add(2 * time.Hour)) {
		t.Errorf("ordering: got[0].StartedAt %v", got[0].StartedAt)
	}
	limited, err := repo.ListAMIncidentsByFingerprint(ctx, "fp", 2)
	if err != nil {
		t.Fatalf("list with limit: %v", err)
	}
	if len(limited) != 2 {
		t.Errorf("limited count: got %d, want 2", len(limited))
	}
}

func TestAMHeldRows_markListRelease(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	pauseAt := t0.Add(time.Hour)

	// posted: fired and posted before the pause.
	posted, _, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp-posted", "ops", t0))
	if err != nil {
		t.Fatalf("insert posted: %v", err)
	}
	if err := repo.UpdateAMSlackRef(ctx, posted.ID, "C0123456789", "1700000000.000100"); err != nil {
		t.Fatalf("slack ref: %v", err)
	}
	// held: fired during the pause, never posted.
	held, _, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp-held", "ops", pauseAt.Add(time.Minute)))
	if err != nil {
		t.Fatalf("insert held: %v", err)
	}
	// untouched: fired during the pause before any hold applied.
	if _, _, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp-plain", "ops", pauseAt)); err != nil {
		t.Fatalf("insert plain: %v", err)
	}

	ok, err := repo.MarkAMHeld(ctx, held.ID, pauseAt.Add(time.Minute))
	if err != nil || !ok {
		t.Fatalf("MarkAMHeld(held): ok=%v err=%v", ok, err)
	}
	// A repeat-firing of an already-posted alert is not held.
	ok, err = repo.MarkAMHeld(ctx, posted.ID, pauseAt.Add(2*time.Minute))
	if err != nil || ok {
		t.Fatalf("MarkAMHeld(posted): ok=%v err=%v, want false", ok, err)
	}
	// A second MarkAMHeld keeps the first held_at.
	if _, err := repo.MarkAMHeld(ctx, held.ID, pauseAt.Add(10*time.Minute)); err != nil {
		t.Fatalf("MarkAMHeld again: %v", err)
	}

	resolved, err := repo.MarkAMResolvedHeld(ctx, "fp-posted", pauseAt.Add(5*time.Minute), pauseAt.Add(5*time.Minute))
	if err != nil || resolved == nil {
		t.Fatalf("resolve posted: %v", err)
	}
	if !resolved.EndedAt.Valid || !resolved.ResolveHeldAt.Valid {
		t.Fatalf("resolve posted: want ended_at and resolve_held_at in one write, got %+v", resolved)
	}

	list, err := repo.ListUnreleasedHeldAM(ctx)
	if err != nil {
		t.Fatalf("ListUnreleasedHeldAM: %v", err)
	}
	if len(list) != 2 || list[0].ID != posted.ID || list[1].ID != held.ID {
		t.Fatalf("unreleased: got %+v, want [posted, held] oldest first", list)
	}
	if !list[0].ResolveHeldAt.Valid || list[0].HeldAt.Valid {
		t.Errorf("posted row held markers: %+v", list[0])
	}
	if !list[1].HeldAt.Valid || !list[1].HeldAt.Time.Equal(pauseAt.Add(time.Minute)) {
		t.Errorf("held row HeldAt: got %+v, want first mark kept", list[1].HeldAt)
	}

	releaseAt := pauseAt.Add(2 * time.Hour)
	for _, inc := range list {
		if err := repo.MarkAMReleased(ctx, inc.ID, releaseAt); err != nil {
			t.Fatalf("MarkAMReleased(%d): %v", inc.ID, err)
		}
	}
	if left, err := repo.ListUnreleasedHeldAM(ctx); err != nil || len(left) != 0 {
		t.Fatalf("after release: got %+v, %v", left, err)
	}
	got, err := repo.GetAMIncident(ctx, held.ID)
	if err != nil || got == nil {
		t.Fatalf("get held: %v", err)
	}
	if !got.ReleasedAt.Valid || !got.ReleasedAt.Time.Equal(releaseAt) {
		t.Errorf("ReleasedAt: got %+v", got.ReleasedAt)
	}

	// Holding a released, still-unposted row again re-arms it.
	rearm := releaseAt.Add(time.Hour)
	if ok, err := repo.MarkAMHeld(ctx, held.ID, rearm); err != nil || !ok {
		t.Fatalf("re-arm: ok=%v err=%v", ok, err)
	}
	again, err := repo.ListUnreleasedHeldAM(ctx)
	if err != nil {
		t.Fatalf("list after re-arm: %v", err)
	}
	if len(again) != 1 || again[0].ID != held.ID || !again[0].HeldAt.Time.Equal(rearm) || again[0].ReleasedAt.Valid {
		t.Fatalf("after re-arm: got %+v", again)
	}
}

func TestMarkAMResolvedHeld_setsResolveHeldOnlyForPostedRows(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	endAt := t0.Add(30 * time.Minute)
	heldAt := t0.Add(31 * time.Minute)

	// posted: has a Slack parent and a released_at from an earlier flush.
	posted, _, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp-posted", "ops", t0))
	if err != nil {
		t.Fatalf("insert posted: %v", err)
	}
	if err := repo.UpdateAMSlackRef(ctx, posted.ID, "C0123456789", "1700000000.000100"); err != nil {
		t.Fatalf("slack ref: %v", err)
	}
	if err := repo.MarkAMReleased(ctx, posted.ID, t0.Add(time.Minute)); err != nil {
		t.Fatalf("release posted: %v", err)
	}
	// unposted: held firing, no Slack parent.
	unposted, _, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp-unposted", "ops", t0))
	if err != nil {
		t.Fatalf("insert unposted: %v", err)
	}
	if ok, err := repo.MarkAMHeld(ctx, unposted.ID, t0.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("hold unposted: ok=%v err=%v", ok, err)
	}

	got, err := repo.MarkAMResolvedHeld(ctx, "fp-posted", endAt, heldAt)
	if err != nil || got == nil {
		t.Fatalf("resolve posted: got %v, err %v", got, err)
	}
	if !got.EndedAt.Valid || !got.EndedAt.Time.Equal(endAt) {
		t.Errorf("posted EndedAt: got %+v, want %v", got.EndedAt, endAt)
	}
	if !got.ResolveHeldAt.Valid || !got.ResolveHeldAt.Time.Equal(heldAt) {
		t.Errorf("posted ResolveHeldAt: got %+v, want %v", got.ResolveHeldAt, heldAt)
	}
	if got.ReleasedAt.Valid {
		t.Errorf("posted ReleasedAt: got %+v, want cleared", got.ReleasedAt)
	}

	got, err = repo.MarkAMResolvedHeld(ctx, "fp-unposted", endAt, heldAt)
	if err != nil || got == nil {
		t.Fatalf("resolve unposted: got %v, err %v", got, err)
	}
	if !got.EndedAt.Valid || got.ResolveHeldAt.Valid {
		t.Errorf("unposted: want ended without resolve_held_at, got ended=%+v resolveHeld=%+v", got.EndedAt, got.ResolveHeldAt)
	}
	if !got.HeldAt.Valid {
		t.Errorf("unposted: held_at lost: %+v", got.HeldAt)
	}

	// Already resolved, and never fired: no open row.
	for _, fp := range []string{"fp-posted", "fp-never-fired"} {
		if got, err := repo.MarkAMResolvedHeld(ctx, fp, endAt, heldAt); err != nil || got != nil {
			t.Errorf("%s: got %v, err %v; want (nil, nil)", fp, got, err)
		}
	}
}

func TestSweepAMResolved_keepsUnreleasedHeldRows(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	t0 := time.Date(2026, 6, 4, 10, 0, 0, 0, time.UTC)
	endAt := t0.Add(5 * time.Minute)

	// heldFiring: fired and resolved inside a hold, flush not run yet.
	heldFiring, _, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp-held", "ops", t0))
	if err != nil {
		t.Fatalf("insert held: %v", err)
	}
	if ok, err := repo.MarkAMHeld(ctx, heldFiring.ID, t0.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("hold: ok=%v err=%v", ok, err)
	}
	if _, err := repo.MarkAMResolvedHeld(ctx, "fp-held", endAt, endAt); err != nil {
		t.Fatalf("resolve held: %v", err)
	}
	// heldResolve: posted, resolve held, flush not run yet.
	heldResolve, _, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp-resolve-held", "ops", t0))
	if err != nil {
		t.Fatalf("insert resolve-held: %v", err)
	}
	if err := repo.UpdateAMSlackRef(ctx, heldResolve.ID, "C0123456789", "1700000000.000100"); err != nil {
		t.Fatalf("slack ref: %v", err)
	}
	if _, err := repo.MarkAMResolvedHeld(ctx, "fp-resolve-held", endAt, endAt); err != nil {
		t.Fatalf("resolve held: %v", err)
	}
	// released: held, resolved, then processed by a flush.
	released, _, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp-released", "ops", t0))
	if err != nil {
		t.Fatalf("insert released: %v", err)
	}
	if ok, err := repo.MarkAMHeld(ctx, released.ID, t0.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("hold released: ok=%v err=%v", ok, err)
	}
	if _, err := repo.MarkAMResolvedHeld(ctx, "fp-released", endAt, endAt); err != nil {
		t.Fatalf("resolve released: %v", err)
	}
	if err := repo.MarkAMReleased(ctx, released.ID, endAt.Add(time.Minute)); err != nil {
		t.Fatalf("release: %v", err)
	}

	n, err := repo.SweepAMResolved(ctx, endAt.Add(time.Hour))
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n != 1 {
		t.Errorf("Sweep rows: got %d, want 1 (only the released row)", n)
	}
	for _, id := range []int64{heldFiring.ID, heldResolve.ID} {
		if got, err := repo.GetAMIncident(ctx, id); err != nil || got == nil {
			t.Errorf("unreleased held row %d must survive the sweep: got %v, err %v", id, got, err)
		}
	}
	if got, err := repo.GetAMIncident(ctx, released.ID); err != nil || got != nil {
		t.Errorf("released row should be swept: got %v, err %v", got, err)
	}
}

func TestMarkAMHoldBypassed_isReadBack(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	inc, _, err := repo.InsertOpenAMIncident(ctx, baseInsert("fp-crit", "ops", t0))
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	if inc.HoldBypassedAt.Valid {
		t.Fatalf("fresh row: hold_bypassed_at should be unset, got %+v", inc.HoldBypassedAt)
	}
	at := t0.Add(time.Minute)
	if err := repo.MarkAMHoldBypassed(ctx, inc.ID, at); err != nil {
		t.Fatalf("mark: %v", err)
	}
	got, err := repo.GetAMIncident(ctx, inc.ID)
	if err != nil || got == nil {
		t.Fatalf("get: %v, %v", got, err)
	}
	if !got.HoldBypassedAt.Valid || !got.HoldBypassedAt.Time.Equal(at) {
		t.Errorf("HoldBypassedAt: got %+v, want %v", got.HoldBypassedAt, at)
	}
	if got.HeldAt.Valid || got.ReleasedAt.Valid {
		t.Errorf("hold markers must stay unset, got held=%+v released=%+v", got.HeldAt, got.ReleasedAt)
	}
}
