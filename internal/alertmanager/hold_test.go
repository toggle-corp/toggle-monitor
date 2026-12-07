//go:build integration

package alertmanager_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/alertmanager"
	"github.com/toggle-corp/toggle-monitor/internal/config"
	"github.com/toggle-corp/toggle-monitor/internal/maintenance"
	"github.com/toggle-corp/toggle-monitor/internal/store"
)

// fakeGate is a HoldGate the test flips by hand.
type fakeGate struct{ held atomic.Bool }

func (g *fakeGate) HoldAM(time.Time) bool { return g.held.Load() }

// newHeldHandler builds a handler behind a gate that starts held.
func newHeldHandler(t *testing.T, am *config.AlertmanagerConfig) (*harness, *fakeGate) {
	t.Helper()
	g := &fakeGate{}
	g.held.Store(true)
	h := newHandlerWith(t, am, func(o *alertmanager.HandlerOptions) { o.Hold = g })
	return h, g
}

func (h *harness) post(t *testing.T, body []byte) {
	t.Helper()
	resp := h.do(t, http.MethodPost, "/webhooks/alertmanager", body, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("webhook status: got %d, want 200", resp.StatusCode)
	}
}

func (h *harness) incident(t *testing.T, fp string) store.AMIncident {
	t.Helper()
	incs, err := h.repo.ListAMIncidentsByFingerprint(context.Background(), fp, 10)
	if err != nil {
		t.Fatalf("list %s: %v", fp, err)
	}
	if len(incs) != 1 {
		t.Fatalf("%s: expected 1 incident, got %d", fp, len(incs))
	}
	return incs[0]
}

func blocksJSON(t *testing.T, r recordedSlackReq) string {
	t.Helper()
	raw, err := json.Marshal(r.Body["blocks"])
	if err != nil {
		t.Fatalf("marshal blocks: %v", err)
	}
	return string(raw)
}

func TestHold_firing_storesHeldRowWithoutPosting(t *testing.T) {
	h, _ := newHeldHandler(t, defaultAMConfig())
	h.post(t, firingWebhook("fp-h"))
	h.post(t, firingWebhook("fp-h")) // repeat-firing while held

	if n := h.slack.reqCount(); n != 0 {
		t.Fatalf("expected no Slack calls while held, got %d", n)
	}
	inc := h.incident(t, "fp-h")
	if !inc.HeldAt.Valid || inc.SlackTS != "" || inc.EndedAt.Valid {
		t.Errorf("want open held row without slack_ts, got held=%v ts=%q ended=%v",
			inc.HeldAt.Valid, inc.SlackTS, inc.EndedAt.Valid)
	}
}

func TestHold_crashRowFiringWhileHeld_isHeldNotPosted(t *testing.T) {
	h, _ := newHeldHandler(t, defaultAMConfig())
	// A row left without slack_ts by a crash before the pause.
	if _, _, err := h.repo.InsertOpenAMIncident(context.Background(), store.AMIncidentInsert{
		Fingerprint: "fp-orphan",
		Alertname:   "HighCPU",
		Labels:      map[string]string{"alertname": "HighCPU", "severity": "critical"},
		StartedAt:   time.Now(),
		ChannelSlug: "ops-critical",
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	h.post(t, firingWebhook("fp-orphan"))

	if n := h.slack.reqCount(); n != 0 {
		t.Fatalf("crash-recovery path must not post while held, got %d calls", n)
	}
	if inc := h.incident(t, "fp-orphan"); !inc.HeldAt.Valid {
		t.Error("crash row should be marked held")
	}
}

func TestHold_resolveOfPostedAlert_holdsTheEdit(t *testing.T) {
	h, g := newHeldHandler(t, defaultAMConfig())
	g.held.Store(false)
	h.post(t, firingWebhook("fp-p"))
	g.held.Store(true)
	h.post(t, resolvedWebhook("fp-p"))

	if n := len(h.slack.reqsOf("chat.update")); n != 0 {
		t.Errorf("expected no chat.update while held, got %d", n)
	}
	if n := len(h.slack.reqsOf("chat.postMessage")); n != 1 {
		t.Errorf("expected only the pre-pause parent post, got %d", n)
	}
	inc := h.incident(t, "fp-p")
	if !inc.EndedAt.Valid || !inc.ResolveHeldAt.Valid {
		t.Errorf("want resolved row with resolve_held_at, got ended=%v resolveHeld=%v",
			inc.EndedAt.Valid, inc.ResolveHeldAt.Valid)
	}
}

func TestHold_resolveOfHeldAlert_marksResolvedOnly(t *testing.T) {
	h, _ := newHeldHandler(t, defaultAMConfig())
	h.post(t, firingWebhook("fp-hr"))
	h.post(t, resolvedWebhook("fp-hr"))

	if n := h.slack.reqCount(); n != 0 {
		t.Fatalf("expected no Slack calls, got %d", n)
	}
	inc := h.incident(t, "fp-hr")
	if !inc.EndedAt.Valid || inc.ResolveHeldAt.Valid {
		t.Errorf("want resolved row without resolve_held_at, got ended=%v resolveHeld=%v",
			inc.EndedAt.Valid, inc.ResolveHeldAt.Valid)
	}
}

func TestHold_lateResolve_isDropped(t *testing.T) {
	h, _ := newHeldHandler(t, defaultAMConfig())
	h.post(t, resolvedWebhook("fp-late"))

	if n := h.slack.reqCount(); n != 0 {
		t.Errorf("late resolve while held must not post, got %d calls", n)
	}
	h.observer.mu.Lock()
	late := h.observer.late
	h.observer.mu.Unlock()
	if late != 0 {
		t.Errorf("late-resolve counter: got %d, want 0", late)
	}
}

func TestHold_heldDeliveriesDoNotSpendRateLimit(t *testing.T) {
	cfg := defaultAMConfig()
	cfg.RateLimit = config.AlertmanagerRateLimit{
		PerChannel:  2,
		Window:      config.Duration(time.Hour),
		NoticeEvery: config.Duration(24 * time.Hour),
	}
	h, g := newHeldHandler(t, cfg)
	for i := 0; i < 5; i++ {
		h.post(t, firingWebhook(fmt.Sprintf("fp-held-%d", i)))
	}
	g.held.Store(false)
	h.post(t, firingWebhook("fp-live-1"))
	h.post(t, firingWebhook("fp-live-2"))

	if n := len(h.slack.reqsOf("chat.postMessage")); n != 2 {
		t.Errorf("expected both live alerts posted, got %d posts", n)
	}
}

func TestFlush_postsStillFiringEditsHeldResolvesSkipsResolvedInWindow(t *testing.T) {
	ctx := context.Background()
	h, g := newHeldHandler(t, defaultAMConfig())

	// Posted before the pause, resolved during it.
	g.held.Store(false)
	h.post(t, firingWebhook("fp-pre"))
	g.held.Store(true)
	h.post(t, resolvedWebhook("fp-pre"))
	// Fired during the pause, still firing.
	h.post(t, firingWebhook("fp-open"))
	// Fired and resolved inside the window.
	h.post(t, firingWebhook("fp-gone"))
	h.post(t, resolvedWebhook("fp-gone"))

	g.held.Store(false)
	summary, err := h.handler.Flush(ctx)
	if err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if want := "AM: 1 held alert posted, 2 resolved during maintenance"; summary != want {
		t.Errorf("summary: got %q, want %q", summary, want)
	}

	posts := h.slack.reqsOf("chat.postMessage")
	// pre-pause parent + held parent + thread reply for fp-pre
	if len(posts) != 3 {
		t.Fatalf("expected 3 chat.postMessage, got %d", len(posts))
	}
	var parents, replies int
	for _, p := range posts[1:] {
		if ts, _ := p.Body["thread_ts"].(string); ts != "" {
			replies++
			continue
		}
		parents++
		if b := blocksJSON(t, p); !strings.Contains(b, "Fired during maintenance at") {
			t.Errorf("held parent missing maintenance note: %s", b)
		}
	}
	if parents != 1 || replies != 1 {
		t.Errorf("want 1 held parent + 1 reply, got %d parents, %d replies", parents, replies)
	}
	if n := len(h.slack.reqsOf("chat.update")); n != 1 {
		t.Errorf("expected 1 chat.update for the held resolve, got %d", n)
	}

	for _, fp := range []string{"fp-pre", "fp-open", "fp-gone"} {
		if inc := h.incident(t, fp); !inc.ReleasedAt.Valid {
			t.Errorf("%s: released_at should be set", fp)
		}
	}
	if inc := h.incident(t, "fp-open"); inc.SlackTS == "" {
		t.Error("fp-open: slack_ts should be recorded")
	}

	// A second flush finds nothing.
	before := h.slack.reqCount()
	summary, err = h.handler.Flush(ctx)
	if err != nil || summary != "" {
		t.Errorf("second Flush: got (%q, %v), want (\"\", nil)", summary, err)
	}
	if h.slack.reqCount() != before {
		t.Error("second Flush must not call Slack")
	}
}

func TestFlush_whileStillHeld_isNoop(t *testing.T) {
	h, _ := newHeldHandler(t, defaultAMConfig())
	h.post(t, firingWebhook("fp-h"))
	summary, err := h.handler.Flush(context.Background())
	if err != nil || summary != "" {
		t.Errorf("Flush while held: got (%q, %v), want (\"\", nil)", summary, err)
	}
	if n := h.slack.reqCount(); n != 0 {
		t.Errorf("expected no Slack calls, got %d", n)
	}
	if inc := h.incident(t, "fp-h"); inc.ReleasedAt.Valid {
		t.Error("row must stay unreleased")
	}
}

func TestFlush_overRateLimit_postsThrottleNoticeAndReleases(t *testing.T) {
	cfg := defaultAMConfig()
	cfg.RateLimit = config.AlertmanagerRateLimit{
		PerChannel:  2,
		Window:      config.Duration(time.Hour),
		NoticeEvery: config.Duration(24 * time.Hour),
	}
	h, g := newHeldHandler(t, cfg)
	for i := 0; i < 4; i++ {
		h.post(t, firingWebhook(fmt.Sprintf("fp-rl-%d", i)))
	}
	g.held.Store(false)
	summary, err := h.handler.Flush(context.Background())
	if err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if want := "AM: 2 held alerts posted, 0 resolved during maintenance, 2 throttled"; summary != want {
		t.Errorf("summary: got %q, want %q", summary, want)
	}
	posts := h.slack.reqsOf("chat.postMessage")
	// 2 parents + 1 throttle notice
	if len(posts) != 3 {
		t.Fatalf("expected 3 posts, got %d", len(posts))
	}
	var notices int
	for _, p := range posts {
		if strings.Contains(blocksJSON(t, p), "throttle engaged") {
			notices++
		}
	}
	if notices != 1 {
		t.Errorf("expected 1 throttle notice, got %d", notices)
	}
	for i := 0; i < 4; i++ {
		if inc := h.incident(t, fmt.Sprintf("fp-rl-%d", i)); !inc.ReleasedAt.Valid {
			t.Errorf("fp-rl-%d: should be released", i)
		}
	}
}

func TestFlush_exhaustedRateLimit_landsHeldResolveThrottlesHeldFiring(t *testing.T) {
	cfg := defaultAMConfig()
	cfg.RateLimit = config.AlertmanagerRateLimit{
		PerChannel:  1,
		Window:      config.Duration(time.Hour),
		NoticeEvery: config.Duration(24 * time.Hour),
	}
	h, g := newHeldHandler(t, cfg)
	g.held.Store(false)
	h.post(t, firingWebhook("fp-pre")) // spends the budget
	g.held.Store(true)
	h.post(t, resolvedWebhook("fp-pre"))
	h.post(t, firingWebhook("fp-open"))

	g.held.Store(false)
	summary, err := h.handler.Flush(context.Background())
	if err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if want := "AM: 0 held alerts posted, 1 resolved during maintenance, 1 throttled"; summary != want {
		t.Errorf("summary: got %q, want %q", summary, want)
	}
	if n := len(h.slack.reqsOf("chat.update")); n != 1 {
		t.Errorf("chat.update: got %d, want 1 (held resolve edit)", n)
	}
	var parents, replies, notices int
	for _, p := range h.slack.reqsOf("chat.postMessage") {
		switch {
		case strings.Contains(blocksJSON(t, p), "throttle engaged"):
			notices++
		case p.Body["thread_ts"] != nil && p.Body["thread_ts"] != "":
			replies++
		default:
			parents++
		}
	}
	if parents != 1 || replies != 1 || notices != 1 {
		t.Errorf("got %d parents, %d replies, %d notices; want 1, 1, 1", parents, replies, notices)
	}
	if inc := h.incident(t, "fp-open"); inc.SlackTS != "" || !inc.ReleasedAt.Valid {
		t.Errorf("fp-open: want throttled and released, got ts=%q released=%v", inc.SlackTS, inc.ReleasedAt.Valid)
	}
}

func TestFlush_slackFailure_leavesRowForRetry(t *testing.T) {
	ctx := context.Background()
	h, g := newHeldHandler(t, defaultAMConfig())
	h.post(t, firingWebhook("fp-f"))
	g.held.Store(false)

	ok := h.slack.respond
	h.slack.respond = func(method string) (int, string) {
		return 200, `{"ok": false, "error": "invalid_auth"}`
	}
	summary, err := h.handler.Flush(ctx)
	if err == nil {
		t.Error("Flush should report the failed post")
	}
	if want := "AM: 0 held alerts posted, 0 resolved during maintenance, 1 failed to post"; summary != want {
		t.Errorf("summary: got %q, want %q", summary, want)
	}
	if inc := h.incident(t, "fp-f"); inc.ReleasedAt.Valid {
		t.Fatal("a failed post must leave the row unreleased")
	}

	h.slack.respond = ok
	summary, err = h.handler.Flush(ctx)
	if err != nil {
		t.Fatalf("retry Flush: %v", err)
	}
	if want := "AM: 1 held alert posted, 0 resolved during maintenance"; summary != want {
		t.Errorf("retry summary: got %q, want %q", summary, want)
	}
	if inc := h.incident(t, "fp-f"); !inc.ReleasedAt.Valid || inc.SlackTS == "" {
		t.Error("retry should post and release the row")
	}
}

func TestHold_repeatFiringAfterPauseBeforeFlush_postsOnceWithNote(t *testing.T) {
	h, g := newHeldHandler(t, defaultAMConfig())
	h.post(t, firingWebhook("fp-x"))
	g.held.Store(false)
	h.post(t, firingWebhook("fp-x"))

	posts := h.slack.reqsOf("chat.postMessage")
	if len(posts) != 1 {
		t.Fatalf("expected 1 post, got %d", len(posts))
	}
	if b := blocksJSON(t, posts[0]); !strings.Contains(b, "Fired during maintenance at") {
		t.Errorf("post missing maintenance note: %s", b)
	}
	if inc := h.incident(t, "fp-x"); !inc.ReleasedAt.Valid {
		t.Error("row posted by the delivery should be released")
	}

	summary, err := h.handler.Flush(context.Background())
	if err != nil || summary != "" {
		t.Errorf("Flush: got (%q, %v), want (\"\", nil)", summary, err)
	}
	if n := len(h.slack.reqsOf("chat.postMessage")); n != 1 {
		t.Errorf("Flush must not re-post, got %d posts", n)
	}
}

func TestHold_resolveAfterPauseBeforeFlush_postsNothing(t *testing.T) {
	h, g := newHeldHandler(t, defaultAMConfig())
	h.post(t, firingWebhook("fp-y"))
	g.held.Store(false)
	h.post(t, resolvedWebhook("fp-y"))

	if n := h.slack.reqCount(); n != 0 {
		t.Errorf("expected no Slack calls, got %d", n)
	}
	inc := h.incident(t, "fp-y")
	if !inc.EndedAt.Valid || !inc.ReleasedAt.Valid {
		t.Errorf("want resolved and released, got ended=%v released=%v", inc.EndedAt.Valid, inc.ReleasedAt.Valid)
	}
}

func TestFlush_racingRepeatFirings_postEachAlertOnce(t *testing.T) {
	const n = 20
	h, g := newHeldHandler(t, defaultAMConfig())
	fps := make([]string, n)
	for i := range fps {
		fps[i] = fmt.Sprintf("fp-race-%d", i)
	}
	h.post(t, firingWebhook(fps...))
	g.held.Store(false)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = h.handler.Flush(context.Background())
	}()
	go func() {
		defer wg.Done()
		h.post(t, firingWebhook(fps...))
	}()
	wg.Wait()

	if got := len(h.slack.reqsOf("chat.postMessage")); got != n {
		t.Errorf("expected %d posts (one per alert), got %d", n, got)
	}
}

func TestMaintenanceSubscriber_flushesOnlyWhenAHoldingWindowEnds(t *testing.T) {
	ctx := context.Background()
	h, g := newHeldHandler(t, defaultAMConfig())
	h.post(t, firingWebhook("fp-s"))
	g.held.Store(false)
	sub := h.handler.MaintenanceSubscriber()

	for _, ev := range []maintenance.Event{
		{Kind: maintenance.EventStarted, Window: maintenance.Window{HoldAM: true}},
		{Kind: maintenance.EventExtended, Window: maintenance.Window{HoldAM: true}},
		{Kind: maintenance.EventResumed, Window: maintenance.Window{HoldAM: false}},
	} {
		if s, err := sub(ctx, ev); s != "" || err != nil {
			t.Errorf("%s hold=%v: got (%q, %v), want no flush", ev.Kind, ev.Window.HoldAM, s, err)
		}
	}
	if n := h.slack.reqCount(); n != 0 {
		t.Fatalf("expected no Slack calls before the holding window ends, got %d", n)
	}

	s, err := sub(ctx, maintenance.Event{Kind: maintenance.EventExpired, Window: maintenance.Window{HoldAM: true}})
	if err != nil {
		t.Fatalf("subscriber: %v", err)
	}
	if want := "AM: 1 held alert posted, 0 resolved during maintenance"; s != want {
		t.Errorf("summary: got %q, want %q", s, want)
	}
}

// hookGate is a HoldGate that runs hook once, inside the first HoldAM
// call made while armed, and then answers with the state read before
// the hook ran. It lets a test act between a delivery's hold check and
// the delivery's next step.
type hookGate struct {
	held  atomic.Bool
	armed atomic.Bool
	hook  func()
}

func (g *hookGate) HoldAM(time.Time) bool {
	held := g.held.Load()
	if g.armed.CompareAndSwap(true, false) {
		g.hook()
	}
	return held
}

func TestFlush_resolveRacingHoldEnd_isFlushed(t *testing.T) {
	g := &hookGate{}
	h := newHandlerWith(t, defaultAMConfig(), func(o *alertmanager.HandlerOptions) { o.Hold = g })
	h.post(t, firingWebhook("fp-gap")) // posted before the pause

	// The resolve passes its hold check; the gate then opens and a Flush
	// starts before the resolve writes its held marker.
	flushed := make(chan string, 1)
	g.hook = func() {
		g.held.Store(false)
		go func() {
			s, _ := h.handler.Flush(context.Background())
			flushed <- s
		}()
		time.Sleep(300 * time.Millisecond)
	}
	g.held.Store(true)
	g.armed.Store(true)
	h.post(t, resolvedWebhook("fp-gap"))

	select {
	case s := <-flushed:
		if want := "AM: 0 held alerts posted, 1 resolved during maintenance"; s != want {
			t.Errorf("summary: got %q, want %q", s, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Flush did not finish")
	}
	if n := len(h.slack.reqsOf("chat.update")); n != 1 {
		t.Errorf("a resolve held in the gap must be flushed: got %d chat.update, want 1", n)
	}
	if inc := h.incident(t, "fp-gap"); !inc.ReleasedAt.Valid {
		t.Error("row should be released by the flush")
	}
}

func TestMaintenanceSubscriber_holdStartWaitsForInFlightDeliveries(t *testing.T) {
	h, g := newHeldHandler(t, defaultAMConfig())
	g.held.Store(false)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	// Runs before the fake server's Close, which waits on this handler.
	t.Cleanup(unblock)
	ok := h.slack.respond
	h.slack.respond = func(method string) (int, string) {
		<-release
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
	select {
	case <-drained:
		t.Fatal("the hold-start subscriber returned while a delivery was still posting")
	case <-time.After(200 * time.Millisecond):
	}
	unblock()
	select {
	case <-drained:
	case <-time.After(5 * time.Second):
		t.Fatal("the hold-start subscriber did not return after the delivery finished")
	}
	<-delivered
}

func TestFlush_permanentSlackFailure_releasesRow(t *testing.T) {
	ctx := context.Background()
	h, g := newHeldHandler(t, defaultAMConfig())
	// fp-pre: posted before the pause, resolve held; fp-new: held firing.
	g.held.Store(false)
	h.post(t, firingWebhook("fp-pre"))
	g.held.Store(true)
	h.post(t, resolvedWebhook("fp-pre"))
	h.post(t, firingWebhook("fp-new"))
	g.held.Store(false)

	h.slack.respond = func(method string) (int, string) {
		if method == "chat.update" {
			return 200, `{"ok": false, "error": "message_not_found"}`
		}
		return 200, `{"ok": false, "error": "channel_not_found"}`
	}
	before := h.slack.reqCount()
	summary, err := h.handler.Flush(ctx)
	if err == nil {
		t.Error("Flush should report the failed calls")
	}
	if want := "AM: 0 held alerts posted, 1 resolved during maintenance, 2 failed to post"; summary != want {
		t.Errorf("summary: got %q, want %q", summary, want)
	}
	for _, fp := range []string{"fp-pre", "fp-new"} {
		if inc := h.incident(t, fp); !inc.ReleasedAt.Valid {
			t.Errorf("%s: a permanent failure must release the row", fp)
		}
	}
	if got := h.slack.reqCount() - before; got != 2 {
		t.Errorf("expected one post and one edit, got %d Slack calls", got)
	}

	before = h.slack.reqCount()
	if summary, err := h.handler.Flush(ctx); err != nil || summary != "" {
		t.Errorf("second Flush: got (%q, %v), want (\"\", nil)", summary, err)
	}
	if h.slack.reqCount() != before {
		t.Error("a released row must not be retried")
	}
}

func TestRunFlushRetry_retriesFailedRowsOnceTheGateIsOpen(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, g := newHeldHandler(t, defaultAMConfig())
	h.handler.SetFlushRetryInterval(10 * time.Millisecond)
	h.post(t, firingWebhook("fp-retry"))
	g.held.Store(false)

	ok := h.slack.respond
	h.slack.respond = func(string) (int, string) {
		return 200, `{"ok": false, "error": "invalid_auth"}`
	}
	if _, err := h.handler.Flush(ctx); err == nil {
		t.Fatal("first Flush should fail")
	}
	h.slack.respond = ok
	g.held.Store(true) // a new hold: no retry while it applies
	calls := h.slack.reqCount()

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.handler.RunFlushRetry(ctx)
	}()
	time.Sleep(100 * time.Millisecond)
	if h.slack.reqCount() != calls {
		t.Fatal("RunFlushRetry must not flush while the gate holds")
	}

	g.held.Store(false)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if inc := h.incident(t, "fp-retry"); inc.ReleasedAt.Valid && inc.SlackTS != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("RunFlushRetry did not post the failed row")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(h.slack.reqsOf("chat.postMessage")); n != 2 {
		t.Errorf("expected the failed post and one retry, got %d posts", n)
	}
	cancel()
	<-done
}

func TestHold_resolveRedeliveryAfterResume_postsNothing(t *testing.T) {
	h, g := newHeldHandler(t, defaultAMConfig())
	// fp-in: fired and resolved inside the window.
	h.post(t, firingWebhook("fp-in"))
	h.post(t, resolvedWebhook("fp-in"))
	// fp-pre: posted before the pause, resolve held.
	g.held.Store(false)
	h.post(t, firingWebhook("fp-pre"))
	g.held.Store(true)
	h.post(t, resolvedWebhook("fp-pre"))
	g.held.Store(false)

	// AM redelivers both resolves before and after the flush.
	h.post(t, resolvedWebhook("fp-in", "fp-pre"))
	if _, err := h.handler.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	h.post(t, resolvedWebhook("fp-in", "fp-pre"))

	// pre-pause parent + the flush's thread reply for fp-pre.
	if n := len(h.slack.reqsOf("chat.postMessage")); n != 2 {
		t.Errorf("expected 2 posts, got %d", n)
	}
	if n := len(h.slack.reqsOf("chat.update")); n != 1 {
		t.Errorf("expected only the flush's edit, got %d chat.update", n)
	}
	h.observer.mu.Lock()
	late := h.observer.late
	h.observer.mu.Unlock()
	if late != 0 {
		t.Errorf("late-resolve counter: got %d, want 0", late)
	}
}
