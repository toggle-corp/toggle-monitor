package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/maintenance"
	"github.com/toggle-corp/toggle-monitor/internal/slack"
	"github.com/toggle-corp/toggle-monitor/internal/store"
)

// fakeAnnouncePoster records announcement posts per channel and fails
// the channels listed in fail. Each post gets the ts "<channel>-<n>"
// and the channel ID "C-<channel>".
type fakeAnnouncePoster struct {
	mu      sync.Mutex
	posts   map[string][]slack.ParentMessage
	threads map[string][]announceThread
	fail    map[string]bool
	block   bool // wait for ctx to end, as a dead Slack would
}

func (p *fakeAnnouncePoster) PostAnnouncement(ctx context.Context, channel string, msg slack.ParentMessage, thread announceThread) (string, string, error) {
	if p.block {
		<-ctx.Done()
		return "", "", ctx.Err()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail[channel] {
		return "", "", errors.New("slack unreachable")
	}
	if p.posts == nil {
		p.posts = map[string][]slack.ParentMessage{}
		p.threads = map[string][]announceThread{}
	}
	p.posts[channel] = append(p.posts[channel], msg)
	p.threads[channel] = append(p.threads[channel], thread)
	return "C-" + channel, fmt.Sprintf("%s-%d", channel, len(p.posts[channel])), nil
}

func (p *fakeAnnouncePoster) thread(channel string, i int) announceThread {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.threads[channel][i]
}

// fakeThreads is an in-memory maintenance_announcements table.
type fakeThreads struct {
	mu      sync.Mutex
	rows    []store.MaintenanceAnnouncement
	readErr error
}

func (f *fakeThreads) RecordMaintenanceAnnouncement(_ context.Context, a store.MaintenanceAnnouncement) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows = append(f.rows, a)
	return nil
}

func (f *fakeThreads) MaintenanceAnnouncements(_ context.Context, windowID int64) ([]store.MaintenanceAnnouncement, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return nil, f.readErr
	}
	var out []store.MaintenanceAnnouncement
	for _, r := range f.rows {
		if r.WindowID == windowID {
			out = append(out, r)
		}
	}
	return out, nil
}

// fakeActive is the reminder's view of the active window.
type fakeActive struct {
	w  maintenance.Window
	ok bool
}

func (f fakeActive) Active() (maintenance.Window, bool) { return f.w, f.ok }

// announcer builds the announcer under test over p, posting to
// channels with a one-second timeout.
func announcer(p announcePoster, channels ...string) maintenance.Subscriber {
	return newMaintenanceAnnouncer(maintenanceAnnouncerOptions{Poster: p, Channels: channels, Timeout: time.Second})
}

func (p *fakeAnnouncePoster) text(t *testing.T, channel string, i int) string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if i >= len(p.posts[channel]) {
		t.Fatalf("%s: no post %d (have %d)", channel, i, len(p.posts[channel]))
	}
	raw, err := json.Marshal(p.posts[channel][i].Blocks)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func (p *fakeAnnouncePoster) count(channel string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.posts[channel])
}

var maintT0 = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

func maintWindow() maintenance.Window {
	return maintenance.Window{ID: 7, StartedAt: maintT0, Until: maintT0.Add(4 * time.Hour), Reason: "cluster upgrade", HoldAM: true}
}

func TestMaintenanceAnnouncer_postsEachEventOncePerChannel(t *testing.T) {
	p := &fakeAnnouncePoster{}
	announce := announcer(p, "ops", "infra")
	ctx := context.Background()

	w := maintWindow()
	if _, err := announce(ctx, maintenance.Event{Kind: maintenance.EventStarted, Window: w}); err != nil {
		t.Fatalf("started: %v", err)
	}
	w.Until = maintT0.Add(6 * time.Hour)
	w.ExtendCount = 1
	if _, err := announce(ctx, maintenance.Event{Kind: maintenance.EventExtended, Window: w}); err != nil {
		t.Fatalf("extended: %v", err)
	}
	ended := maintT0.Add(72 * time.Minute)
	w.EndedAt = &ended
	w.EndKind = maintenance.EndResumed
	if _, err := announce(ctx, maintenance.Event{
		Kind: maintenance.EventResumed, Window: w,
		Summaries: []string{"AM: 3 held alerts posted, 7 resolved during maintenance"},
	}); err != nil {
		t.Fatalf("resumed: %v", err)
	}

	for _, ch := range []string{"ops", "infra"} {
		if n := p.count(ch); n != 3 {
			t.Fatalf("%s: got %d posts, want 3", ch, n)
		}
		checks := []struct {
			i    int
			want []string
		}{
			{0, []string{"Monitoring paused", "(4h)", "cluster upgrade", "Alertmanager notifications held"}},
			{1, []string{"Monitoring pause extended"}},
			{2, []string{"Monitoring resumed early", "paused for 1h 12m", "AM: 3 held alerts posted, 7 resolved during maintenance"}},
		}
		for _, c := range checks {
			got := p.text(t, ch, c.i)
			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Errorf("%s post %d: missing %q in %s", ch, c.i, w, got)
				}
			}
		}
	}
}

func TestMaintenanceAnnouncer_expiredUsesWindowEnd(t *testing.T) {
	p := &fakeAnnouncePoster{}
	announce := announcer(p, "ops")
	w := maintWindow()
	w.HoldAM = false
	ended := w.Until
	w.EndedAt = &ended
	w.EndKind = maintenance.EndExpired
	if _, err := announce(context.Background(), maintenance.Event{Kind: maintenance.EventExpired, Window: w}); err != nil {
		t.Fatalf("expired: %v", err)
	}
	got := p.text(t, "ops", 0)
	for _, want := range []string{"Monitoring resumed*  ·  maintenance window ended", "paused for 4h", "cluster upgrade"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
}

func TestMaintenanceAnnouncer_failureIsReportedAndOtherChannelsStillPost(t *testing.T) {
	p := &fakeAnnouncePoster{fail: map[string]bool{"ops": true}}
	announce := announcer(p, "ops", "infra")
	_, err := announce(context.Background(), maintenance.Event{Kind: maintenance.EventStarted, Window: maintWindow()})
	if err == nil || !strings.Contains(err.Error(), "ops") {
		t.Fatalf("want an error naming ops, got %v", err)
	}
	if n := p.count("infra"); n != 1 {
		t.Errorf("infra: got %d posts, want 1", n)
	}
}

func TestMaintenanceAnnouncer_deadSlackIsBoundedPerPost(t *testing.T) {
	p := &fakeAnnouncePoster{block: true}
	announce := newMaintenanceAnnouncer(maintenanceAnnouncerOptions{
		Poster: p, Channels: []string{"ops", "infra"}, Timeout: 20 * time.Millisecond,
	})
	start := time.Now()
	_, err := announce(context.Background(), maintenance.Event{Kind: maintenance.EventStarted, Window: maintWindow()})
	if err == nil {
		t.Fatal("want an error from a dead Slack")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("announce took %s; each post must be bounded by the timeout", took)
	}
}

type fakeDropper struct{ calls int }

func (f *fakeDropper) DropUnannounced(context.Context) int { f.calls++; return 2 }

func TestPauseStartSubscriber_dropsOnStartedWhilePaused(t *testing.T) {
	d := &fakeDropper{}
	gate := &fakeMaintGate{paused: true}
	sub := newPauseStartSubscriber(d, gate, func() time.Time { return maintT0 })
	ctx := context.Background()
	for _, k := range []maintenance.EventKind{maintenance.EventExtended, maintenance.EventResumed, maintenance.EventExpired} {
		if _, err := sub(ctx, maintenance.Event{Kind: k, Window: maintWindow()}); err != nil {
			t.Fatalf("%s: %v", k, err)
		}
	}
	if d.calls != 0 {
		t.Fatalf("non-start events dropped: %d", d.calls)
	}
	if _, err := sub(ctx, maintenance.Event{Kind: maintenance.EventStarted, Window: maintWindow()}); err != nil {
		t.Fatalf("started: %v", err)
	}
	if d.calls != 1 {
		t.Errorf("started: drops=%d, want 1", d.calls)
	}

	// Delivered after the pause already ended: the pool holds new
	// failures, so nothing is dropped.
	gate.paused = false
	if _, err := sub(ctx, maintenance.Event{Kind: maintenance.EventStarted, Window: maintWindow()}); err != nil {
		t.Fatalf("late started: %v", err)
	}
	if d.calls != 1 {
		t.Errorf("late started dropped: drops=%d, want 1", d.calls)
	}
}

type fakeGauges struct {
	active bool
	until  time.Time
	calls  int
}

func (g *fakeGauges) SetMaintenance(active bool, until time.Time) {
	g.active, g.until = active, until
	g.calls++
}

func TestMaintenanceGaugeSubscriber_followsEveryEvent(t *testing.T) {
	g := &fakeGauges{}
	sub := newMaintenanceGaugeSubscriber(g)
	ctx := context.Background()
	w := maintWindow()

	_, _ = sub(ctx, maintenance.Event{Kind: maintenance.EventStarted, Window: w})
	if !g.active || !g.until.Equal(w.Until) {
		t.Errorf("started: active=%v until=%v", g.active, g.until)
	}
	w.Until = w.Until.Add(time.Hour)
	_, _ = sub(ctx, maintenance.Event{Kind: maintenance.EventExtended, Window: w})
	if !g.active || !g.until.Equal(w.Until) {
		t.Errorf("extended: active=%v until=%v", g.active, g.until)
	}
	_, _ = sub(ctx, maintenance.Event{Kind: maintenance.EventResumed, Window: w})
	if g.active {
		t.Errorf("resumed: still active")
	}
	_, _ = sub(ctx, maintenance.Event{Kind: maintenance.EventStarted, Window: w})
	_, _ = sub(ctx, maintenance.Event{Kind: maintenance.EventExpired, Window: w})
	if g.active || g.calls != 5 {
		t.Errorf("expired: active=%v calls=%d", g.active, g.calls)
	}
}

// fakeMaintGate is a maintenance gate the test flips. start is what
// LastPauseStart reports; LastPauseSpan reports start and end.
type fakeMaintGate struct {
	paused bool
	start  time.Time
	end    time.Time
}

func (g *fakeMaintGate) Paused(time.Time) bool { return g.paused }

func (g *fakeMaintGate) LastPauseStart() time.Time { return g.start }

func (g *fakeMaintGate) LastPauseSpan() (time.Time, time.Time) { return g.start, g.end }
