//go:build integration

package alertmanager_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/alertmanager"
	"github.com/toggle-corp/toggle-monitor/internal/config"
	"github.com/toggle-corp/toggle-monitor/internal/maintenance"
)

const criticalNote = "Critical: posted during maintenance"

// criticalAMConfig is defaultAMConfig plus a `critical: true` rule for
// UPS* alerts.
func criticalAMConfig() *config.AlertmanagerConfig {
	cfg := defaultAMConfig()
	critical := true
	cfg.Match = append(cfg.Match, config.AlertmanagerMatchRule{
		When:     &config.AlertmanagerMatchWhen{Alertname: "UPS*"},
		Critical: &critical,
	})
	return cfg
}

// upsWebhook builds a one-alert UPSOnBattery envelope in the given
// status.
func upsWebhook(status, fp string) []byte {
	endsAt := "0001-01-01T00:00:00Z"
	if status == "resolved" {
		endsAt = "2026-06-04T12:00:00Z"
	}
	body := map[string]any{
		"version":     "4",
		"groupKey":    "{}:{}",
		"status":      status,
		"receiver":    "toggle_monitor",
		"externalURL": "https://am.prod.example.test",
		"alerts": []map[string]any{{
			"status":      status,
			"labels":      map[string]string{"alertname": "UPSOnBattery", "instance": "ups-1"},
			"annotations": map[string]string{"summary": "UPS on battery"},
			"startsAt":    "2026-06-04T11:55:00Z",
			"endsAt":      endsAt,
			"fingerprint": fp,
		}},
	}
	raw, _ := json.Marshal(body)
	return raw
}

func TestCritical_duringHold_postsAndResolvesLiveWithNote(t *testing.T) {
	h, g := newHeldHandler(t, criticalAMConfig())
	h.post(t, upsWebhook("firing", "fp-ups"))

	posts := h.slack.reqsOf("chat.postMessage")
	if len(posts) != 1 {
		t.Fatalf("critical alert during a hold: got %d posts, want 1", len(posts))
	}
	if b := blocksJSON(t, posts[0]); !strings.Contains(b, criticalNote) {
		t.Errorf("parent missing the critical note: %s", b)
	}
	inc := h.incident(t, "fp-ups")
	if inc.HeldAt.Valid || inc.SlackTS == "" || !inc.HoldBypassedAt.Valid {
		t.Errorf("want posted row without held_at and with hold_bypassed_at, got held=%v ts=%q bypassed=%v",
			inc.HeldAt.Valid, inc.SlackTS, inc.HoldBypassedAt.Valid)
	}
	if !strings.Contains(inc.RuleChain, "[critical]") {
		t.Errorf("rule_chain %q should mark the critical rule", inc.RuleChain)
	}

	h.post(t, upsWebhook("resolved", "fp-ups"))
	updates := h.slack.reqsOf("chat.update")
	if len(updates) != 1 {
		t.Fatalf("critical resolve during a hold: got %d chat.update, want 1", len(updates))
	}
	if b := blocksJSON(t, updates[0]); !strings.Contains(b, criticalNote) {
		t.Errorf("resolve edit lost the critical note: %s", b)
	}
	if n := len(h.slack.reqsOf("chat.postMessage")); n != 2 {
		t.Errorf("want parent + thread reply, got %d posts", n)
	}
	inc = h.incident(t, "fp-ups")
	if !inc.EndedAt.Valid || inc.ResolveHeldAt.Valid {
		t.Errorf("want resolved row without resolve_held_at, got ended=%v resolveHeld=%v",
			inc.EndedAt.Valid, inc.ResolveHeldAt.Valid)
	}

	// The flush has nothing left to do for it.
	g.held.Store(false)
	before := h.slack.reqCount()
	summary, err := h.handler.Flush(context.Background())
	if err != nil || summary != "" {
		t.Errorf("Flush: got (%q, %v), want (\"\", nil)", summary, err)
	}
	if h.slack.reqCount() != before {
		t.Error("Flush must not touch a critical alert")
	}
}

func TestCritical_resolveAfterHold_keepsTheNote(t *testing.T) {
	h, g := newHeldHandler(t, criticalAMConfig())
	h.post(t, upsWebhook("firing", "fp-ups"))
	g.held.Store(false)
	h.post(t, upsWebhook("resolved", "fp-ups"))

	updates := h.slack.reqsOf("chat.update")
	if len(updates) != 1 {
		t.Fatalf("got %d chat.update, want 1", len(updates))
	}
	if b := blocksJSON(t, updates[0]); !strings.Contains(b, criticalNote) {
		t.Errorf("resolve edit after the hold lost the critical note: %s", b)
	}
}

func TestCritical_outsideHold_noNote(t *testing.T) {
	g := &fakeGate{}
	h := newHandlerWith(t, criticalAMConfig(), func(o *alertmanager.HandlerOptions) { o.Hold = g })
	h.post(t, upsWebhook("firing", "fp-ups"))

	posts := h.slack.reqsOf("chat.postMessage")
	if len(posts) != 1 {
		t.Fatalf("got %d posts, want 1", len(posts))
	}
	if b := blocksJSON(t, posts[0]); strings.Contains(b, "maintenance") {
		t.Errorf("parent outside a hold must carry no maintenance note: %s", b)
	}
	if inc := h.incident(t, "fp-ups"); inc.HoldBypassedAt.Valid {
		t.Error("hold_bypassed_at must stay unset outside a hold")
	}
}

func TestCritical_bypassesExhaustedRateLimitWithoutSpendingBudget(t *testing.T) {
	cfg := criticalAMConfig()
	cfg.RateLimit = config.AlertmanagerRateLimit{
		PerChannel:  1,
		Window:      config.Duration(time.Hour),
		NoticeEvery: config.Duration(24 * time.Hour),
	}
	h := newHandler(t, cfg)

	// Critical alerts first: none of them may spend the one-alert budget.
	for i := 0; i < 3; i++ {
		h.post(t, upsWebhook("firing", fmt.Sprintf("fp-ups-%d", i)))
	}
	h.post(t, firingWebhook("fp-plain-1")) // spends the budget
	h.post(t, firingWebhook("fp-plain-2")) // dropped, throttle notice
	// The limiter is now engaged; critical alerts still post.
	h.post(t, upsWebhook("firing", "fp-ups-late"))
	h.post(t, upsWebhook("resolved", "fp-ups-late"))

	posts := h.slack.reqsOf("chat.postMessage")
	var critical, plain, notices, replies int
	for _, p := range posts {
		b := blocksJSON(t, p)
		switch {
		case strings.Contains(b, "throttle engaged"):
			notices++
		case p.Body["thread_ts"] != nil && p.Body["thread_ts"] != "":
			replies++
		case strings.Contains(b, "UPSOnBattery"):
			critical++
		case strings.Contains(b, "HighCPU"):
			plain++
		}
	}
	if critical != 4 || plain != 1 || notices != 1 || replies != 1 {
		t.Errorf("got %d critical, %d plain, %d notices, %d replies; want 4, 1, 1, 1",
			critical, plain, notices, replies)
	}
	if n := len(h.slack.reqsOf("chat.update")); n != 1 {
		t.Errorf("critical resolve over the limit: got %d chat.update, want 1", n)
	}
	h.observer.mu.Lock()
	drops := len(h.observer.drops)
	h.observer.mu.Unlock()
	if drops != 1 {
		t.Errorf("rate-limit drops: got %d, want 1 (fp-plain-2 only)", drops)
	}
	for i := 0; i < 3; i++ {
		if inc := h.incident(t, fmt.Sprintf("fp-ups-%d", i)); inc.HoldBypassedAt.Valid {
			t.Errorf("fp-ups-%d: hold_bypassed_at must stay unset outside a hold", i)
		}
	}
}

func TestCritical_ignoreWins(t *testing.T) {
	cfg := criticalAMConfig()
	ignore := true
	cfg.Match[len(cfg.Match)-1].Nested = []config.AlertmanagerMatchRule{
		{When: &config.AlertmanagerMatchWhen{Labels: map[string]string{"instance": "ups-1"}}, Ignore: &ignore},
	}
	h, _ := newHeldHandler(t, cfg)
	h.post(t, upsWebhook("firing", "fp-ups"))

	if n := h.slack.reqCount(); n != 0 {
		t.Errorf("an ignored critical alert must not post, got %d Slack calls", n)
	}
	incs, err := h.repo.ListAMIncidentsByFingerprint(context.Background(), "fp-ups", 10)
	if err != nil || len(incs) != 0 {
		t.Errorf("ignored alert: got %d rows (err %v), want none", len(incs), err)
	}
}

// A row held before a rule change made its alert critical keeps the
// flush's usual treatment: posted through the rate limiter with the
// held note and no critical note.
func TestCritical_rowHeldBeforeRuleChange_flushesAsUsual(t *testing.T) {
	cfg := defaultAMConfig()
	h, g := newHeldHandler(t, cfg)
	h.post(t, upsWebhook("firing", "fp-ups"))
	if inc := h.incident(t, "fp-ups"); !inc.HeldAt.Valid {
		t.Fatal("non-critical alert should be held")
	}

	critical := true
	cfg.Match = append(cfg.Match, config.AlertmanagerMatchRule{
		When:     &config.AlertmanagerMatchWhen{Alertname: "UPS*"},
		Critical: &critical,
	})
	g.held.Store(false)
	summary, err := h.handler.Flush(context.Background())
	if err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if want := "AM: 1 held alert posted, 0 resolved during maintenance"; summary != want {
		t.Errorf("summary: got %q, want %q", summary, want)
	}
	posts := h.slack.reqsOf("chat.postMessage")
	if len(posts) != 1 {
		t.Fatalf("got %d posts, want 1", len(posts))
	}
	b := blocksJSON(t, posts[0])
	if !strings.Contains(b, "Fired during maintenance at") || strings.Contains(b, criticalNote) {
		t.Errorf("flushed parent should carry the held note only: %s", b)
	}
}

// A repeat-firing of a held row, delivered during the hold after a rule
// change made the alert critical, posts it live with both notes and
// releases it, so the flush skips it.
func TestCritical_heldRowRepeatFiringAfterRuleChange_postsLive(t *testing.T) {
	cfg := defaultAMConfig()
	h, g := newHeldHandler(t, cfg)
	h.post(t, upsWebhook("firing", "fp-ups"))

	critical := true
	cfg.Match = append(cfg.Match, config.AlertmanagerMatchRule{
		When:     &config.AlertmanagerMatchWhen{Alertname: "UPS*"},
		Critical: &critical,
	})
	h.post(t, upsWebhook("firing", "fp-ups"))

	posts := h.slack.reqsOf("chat.postMessage")
	if len(posts) != 1 {
		t.Fatalf("got %d posts, want 1", len(posts))
	}
	b := blocksJSON(t, posts[0])
	if !strings.Contains(b, "Fired during maintenance at") || !strings.Contains(b, criticalNote) {
		t.Errorf("parent should carry both notes: %s", b)
	}
	if inc := h.incident(t, "fp-ups"); !inc.ReleasedAt.Valid {
		t.Error("row posted live should be released")
	}
	g.held.Store(false)
	if summary, err := h.handler.Flush(context.Background()); err != nil || summary != "" {
		t.Errorf("Flush: got (%q, %v), want (\"\", nil)", summary, err)
	}
	if n := len(h.slack.reqsOf("chat.postMessage")); n != 1 {
		t.Errorf("Flush must not post the row again, got %d posts", n)
	}
}

// A critical delivery does not wait on a hold start that is draining
// in-flight deliveries: it takes no holdMu.
func TestCritical_doesNotWaitOnHoldStartDrain(t *testing.T) {
	h, g := newHeldHandler(t, criticalAMConfig())
	g.held.Store(false)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	ok := h.slack.respond
	var blockedOnce sync.Once
	h.slack.respond = func(method string) (int, string) {
		// Only the first call (the in-flight non-critical post) blocks.
		first := false
		blockedOnce.Do(func() { first = true })
		if first {
			<-release
		}
		return ok(method)
	}

	delivered := make(chan struct{})
	go func() {
		defer close(delivered)
		h.do(t, http.MethodPost, "/webhooks/alertmanager", firingWebhook("fp-inflight"), true)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for h.slack.reqCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("delivery never reached Slack")
		}
		time.Sleep(5 * time.Millisecond)
	}

	g.held.Store(true)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		_, _ = h.handler.MaintenanceSubscriber()(context.Background(),
			maintenance.Event{Kind: maintenance.EventStarted, Window: maintenance.Window{HoldAM: true}})
	}()
	time.Sleep(100 * time.Millisecond) // let the drain queue for the write lock

	critDone := make(chan struct{})
	go func() {
		defer close(critDone)
		h.do(t, http.MethodPost, "/webhooks/alertmanager", upsWebhook("firing", "fp-ups"), true)
	}()
	select {
	case <-critDone:
	case <-time.After(5 * time.Second):
		t.Fatal("critical delivery blocked behind the hold-start drain")
	}
	select {
	case <-drained:
		t.Fatal("the drain returned while the in-flight delivery was still posting")
	default:
	}
	unblock()
	<-drained
	<-delivered

	var found bool
	for _, p := range h.slack.reqsOf("chat.postMessage") {
		if b := blocksJSON(t, p); strings.Contains(b, "UPSOnBattery") {
			found = true
			if !strings.Contains(b, criticalNote) {
				t.Errorf("critical post during the hold missing the note: %s", b)
			}
		}
	}
	if !found {
		t.Error("critical alert was not posted")
	}
}
