package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/maintenance"
	"github.com/toggle-corp/toggle-monitor/internal/slack"
	"github.com/toggle-corp/toggle-monitor/internal/store"
)

// threadedAnnouncer builds the announcer with thread storage, a
// reminder set-up and a clock fixed at now.
func threadedAnnouncer(p announcePoster, th announcementStore, gate activeWindow, now time.Time, channels ...string) maintenance.Subscriber {
	return newMaintenanceAnnouncer(maintenanceAnnouncerOptions{
		Poster:   p,
		Threads:  th,
		Gate:     gate,
		Channels: channels,
		Timeout:  time.Second,
		Label:    "tc-talos monitoring",
		AdminURL: "https://monitor.example.test/admin",
		Mentions: []string{"<@U01ABCDEF12>"},
		Now:      func() time.Time { return now },
	})
}

func TestMaintenanceAnnouncer_threadsLaterMessagesOnThePausedPost(t *testing.T) {
	p := &fakeAnnouncePoster{}
	th := &fakeThreads{}
	w := maintWindow()
	announce := threadedAnnouncer(p, th, fakeActive{w: w, ok: true}, w.Until.Add(-30*time.Minute), "ops", "infra")
	ctx := context.Background()

	if _, err := announce(ctx, maintenance.Event{Kind: maintenance.EventStarted, Window: w}); err != nil {
		t.Fatalf("started: %v", err)
	}
	if len(th.rows) != 2 || th.rows[0] != (store.MaintenanceAnnouncement{WindowID: w.ID, ChannelSlug: "ops", SlackChannelID: "C-ops", TS: "ops-1"}) {
		t.Fatalf("stored threads: %+v", th.rows)
	}
	if _, err := announce(ctx, maintenance.Event{Kind: maintenance.EventReminder, Window: w}); err != nil {
		t.Fatalf("reminder: %v", err)
	}
	if _, err := announce(ctx, maintenance.Event{Kind: maintenance.EventExtended, Window: w}); err != nil {
		t.Fatalf("extended: %v", err)
	}
	ended := w.Until
	w.EndedAt, w.EndKind = &ended, maintenance.EndExpired
	if _, err := announce(ctx, maintenance.Event{Kind: maintenance.EventExpired, Window: w}); err != nil {
		t.Fatalf("expired: %v", err)
	}

	for _, ch := range []string{"ops", "infra"} {
		want := []announceThread{
			{},
			{ChannelID: "C-" + ch, TS: ch + "-1"},
			{ChannelID: "C-" + ch, TS: ch + "-1"},
			{ChannelID: "C-" + ch, TS: ch + "-1", Broadcast: true},
		}
		for i, wt := range want {
			if got := p.thread(ch, i); got != wt {
				t.Errorf("%s post %d: thread %+v, want %+v", ch, i, got, wt)
			}
		}
		if got := p.text(t, ch, 0); !strings.Contains(got, "*tc-talos monitoring paused*") {
			t.Errorf("%s started: no label in %s", ch, got)
		}
		reminder := p.rawText(t, ch, 1)
		for _, want := range []string{"tc-talos monitoring resumes in 30m", "Extend at <https://monitor.example.test/admin|", "<@U01ABCDEF12>"} {
			if !strings.Contains(reminder, want) {
				t.Errorf("%s reminder: missing %q in %s", ch, want, reminder)
			}
		}
		if got := p.text(t, ch, 3); !strings.Contains(got, "tc-talos monitoring resumed*") {
			t.Errorf("%s expired: no label in %s", ch, got)
		}
	}
}

func TestMaintenanceAnnouncer_resumedIsBroadcastReply(t *testing.T) {
	p := &fakeAnnouncePoster{}
	w := maintWindow()
	th := &fakeThreads{rows: []store.MaintenanceAnnouncement{{WindowID: w.ID, ChannelSlug: "ops", SlackChannelID: "C-ops", TS: "100.1"}}}
	announce := threadedAnnouncer(p, th, nil, maintT0, "ops")
	ended := maintT0.Add(time.Hour)
	w.EndedAt, w.EndKind = &ended, maintenance.EndResumed
	if _, err := announce(context.Background(), maintenance.Event{Kind: maintenance.EventResumed, Window: w}); err != nil {
		t.Fatalf("resumed: %v", err)
	}
	if got, want := p.thread("ops", 0), (announceThread{ChannelID: "C-ops", TS: "100.1", Broadcast: true}); got != want {
		t.Errorf("thread: %+v, want %+v", got, want)
	}
}

func TestMaintenanceAnnouncer_noStoredThreadFallsBackToTopLevel(t *testing.T) {
	w := maintWindow()
	t.Run("missing row for one channel", func(t *testing.T) {
		p := &fakeAnnouncePoster{}
		th := &fakeThreads{rows: []store.MaintenanceAnnouncement{{WindowID: w.ID, ChannelSlug: "ops", SlackChannelID: "C-ops", TS: "100.1"}}}
		announce := threadedAnnouncer(p, th, nil, maintT0, "ops", "infra")
		if _, err := announce(context.Background(), maintenance.Event{Kind: maintenance.EventExtended, Window: w}); err != nil {
			t.Fatalf("extended: %v", err)
		}
		if p.thread("ops", 0).TS != "100.1" {
			t.Errorf("ops: want a reply, got %+v", p.thread("ops", 0))
		}
		if p.thread("infra", 0) != (announceThread{}) {
			t.Errorf("infra: want top level, got %+v", p.thread("infra", 0))
		}
	})
	t.Run("thread read fails", func(t *testing.T) {
		p := &fakeAnnouncePoster{}
		th := &fakeThreads{readErr: errors.New("db down")}
		announce := threadedAnnouncer(p, th, nil, maintT0, "ops")
		_, err := announce(context.Background(), maintenance.Event{Kind: maintenance.EventExtended, Window: w})
		if err == nil || !strings.Contains(err.Error(), "db down") {
			t.Errorf("want the read error reported, got %v", err)
		}
		if p.count("ops") != 1 || p.thread("ops", 0) != (announceThread{}) {
			t.Errorf("ops: want one top-level post, got %d %+v", p.count("ops"), p.thread("ops", 0))
		}
	})
}

func TestMaintenanceAnnouncer_staleReminderIsDropped(t *testing.T) {
	w := maintWindow()
	now := w.Until.Add(-20 * time.Minute)
	moved := w
	moved.Until = w.Until.Add(time.Hour)
	cases := map[string]activeWindow{
		"window ended":       fakeActive{},
		"another window":     fakeActive{w: maintenance.Window{ID: w.ID + 1, Until: w.Until}, ok: true},
		"until moved since":  fakeActive{w: moved, ok: true},
		"until already past": fakeActive{w: maintenance.Window{ID: w.ID, Until: now.Add(-time.Second)}, ok: true},
	}
	for name, gate := range cases {
		t.Run(name, func(t *testing.T) {
			p := &fakeAnnouncePoster{}
			ww := w
			if name == "until already past" {
				ww.Until = now.Add(-time.Second)
			}
			announce := threadedAnnouncer(p, &fakeThreads{}, gate, now, "ops")
			if _, err := announce(context.Background(), maintenance.Event{Kind: maintenance.EventReminder, Window: ww}); err != nil {
				t.Fatalf("reminder: %v", err)
			}
			if n := p.count("ops"); n != 0 {
				t.Errorf("stale reminder posted %d time(s)", n)
			}
		})
	}
}

// rawText is text without JSON's HTML escaping, so Slack markup such
// as <@U…> reads as sent.
func (p *fakeAnnouncePoster) rawText(t *testing.T, channel string, i int) string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(p.posts[channel][i].Blocks); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// wireSlack is a fake Slack Web API that records chat.postMessage
// bodies.
type wireSlack struct {
	mu    sync.Mutex
	posts []map[string]any
}

func (s *wireSlack) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	s.posts = append(s.posts, body)
	n := len(s.posts)
	s.mu.Unlock()
	ch, _ := body["channel"].(string)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": ch, "ts": "1700000000.00000" + string(rune('0'+n))})
}

func (s *wireSlack) post(i int) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.posts[i]
}

// The announcer drives the real Slack client: thread_ts and
// reply_broadcast reach chat.postMessage as the event kind requires.
func TestMaintenanceAnnouncer_wireThreadTSAndReplyBroadcast(t *testing.T) {
	fake := &wireSlack{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	client := slack.NewClient(slack.WithBaseURL(srv.URL), slack.WithRetryBudget(0))
	channels := map[string]slack.ChannelInfo{"ops": {ID: "C0OPS00001", Token: "xoxb-test"}}
	poster := &digestPoster{client: client, channels: func(s string) (slack.ChannelInfo, bool) {
		info, ok := channels[s]
		return info, ok
	}}

	w := maintWindow()
	th := &fakeThreads{}
	announce := threadedAnnouncer(poster, th, fakeActive{w: w, ok: true}, w.Until.Add(-30*time.Minute), "ops")
	ctx := context.Background()
	for _, k := range []maintenance.EventKind{maintenance.EventStarted, maintenance.EventReminder, maintenance.EventExtended} {
		if _, err := announce(ctx, maintenance.Event{Kind: k, Window: w}); err != nil {
			t.Fatalf("%s: %v", k, err)
		}
	}
	ended := w.Until
	w.EndedAt, w.EndKind = &ended, maintenance.EndResumed
	if _, err := announce(ctx, maintenance.Event{Kind: maintenance.EventResumed, Window: w}); err != nil {
		t.Fatalf("resumed: %v", err)
	}

	if _, threaded := fake.post(0)["thread_ts"]; threaded {
		t.Errorf("started: posted as a reply: %v", fake.post(0))
	}
	if len(th.rows) != 1 || th.rows[0].SlackChannelID != "C0OPS00001" || th.rows[0].TS != "1700000000.000001" {
		t.Fatalf("stored thread: %+v", th.rows)
	}
	cases := []struct {
		i         int
		broadcast bool
	}{{1, false}, {2, false}, {3, true}}
	for _, c := range cases {
		post := fake.post(c.i)
		if post["thread_ts"] != "1700000000.000001" {
			t.Errorf("post %d: thread_ts = %v", c.i, post["thread_ts"])
		}
		got, _ := post["reply_broadcast"].(bool)
		if got != c.broadcast {
			t.Errorf("post %d: reply_broadcast = %v, want %v", c.i, post["reply_broadcast"], c.broadcast)
		}
	}

	// The slug now maps to another channel: the old thread is not
	// there, so the message goes top level.
	channels["ops"] = slack.ChannelInfo{ID: "C0OPS00002", Token: "xoxb-test"}
	if _, err := announce(ctx, maintenance.Event{Kind: maintenance.EventExpired, Window: w}); err != nil {
		t.Fatalf("expired: %v", err)
	}
	if post := fake.post(4); post["channel"] != "C0OPS00002" || post["thread_ts"] != nil || post["reply_broadcast"] != nil {
		t.Errorf("moved channel: want a top-level post, got %v", post)
	}
}
