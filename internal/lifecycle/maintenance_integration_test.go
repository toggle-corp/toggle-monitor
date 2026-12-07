//go:build integration

package lifecycle_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/toggle-corp/toggle-monitor/internal/alert"
	"github.com/toggle-corp/toggle-monitor/internal/config"
	"github.com/toggle-corp/toggle-monitor/internal/store"
)

// Slack channel IDs of the maintenance simulations. Announcements go to
// their own channel so the monitor channels can be asserted silent.
const (
	maintOpsChannel      = "C0MOPS0001"
	maintLateChannel     = "C0MLATE001"
	maintAnnounceChannel = "C0MANNOUNC"

	maintAdminUser = "ops-admin"
	maintAdminPass = "correct-horse-battery"
)

// maintMonitor is one monitor of a maintenance simulation config.
type maintMonitor struct {
	slug    string
	url     string
	channel string // slug: ops-alerts | late-alerts
}

// maintConfig renders the maintenance simulation config: an admin block
// announcing to maint-announce, the given monitors, and an optional
// alertmanager block routing every alert to ops-alerts.
//
// Monitors probe every 4s against a 1s pendingWait: the interval is
// several times the pendingWait, as the outage rig requires.
func (s *outageSim) maintConfig(t *testing.T, mons []maintMonitor, withAM bool) config.Config {
	t.Helper()
	return s.maintConfigWith(t, mons, withAM, "")
}

// maintConfigWith is maintConfig with extra admin keys, indented two
// spaces, and a userMapping of reminder-user (U0REMIND01).
func (s *outageSim) maintConfigWith(t *testing.T, mons []maintMonitor, withAM bool, adminExtra string) config.Config {
	t.Helper()
	var b strings.Builder
	for _, m := range mons {
		fmt.Fprintf(&b, `
  - slug: %s
    friendlyName: %s
    url: %s
    tags: [prod]
    httpMethod: GET
    acceptedStatusCodes: [200]
    interval: 4s
    timeout: 300ms
    retries: 0
    retryBackoff: 1s
    followRedirects: false
    reminderInterval: 3s
    slack: %s
`, m.slug, m.slug, m.url, m.channel)
	}
	am := ""
	if withAM {
		am = `
alertmanager:
  endpoint:
    path: /webhooks/alertmanager
    tokenEnv: ALERTMANAGER_WEBHOOK_TOKEN
  retentionDays: 180
  rateLimit:
    perChannel: 1000
    window: 30m
    noticeEvery: 1d
  match:
    - config:
        slack: ops-alerts
`
	}
	raw := fmt.Sprintf(`
displayTimezone: UTC
publicBaseURL: https://monitor.example.test
dbBodyMaxChars: 4000
database:
  host: %s
  port: %d
  user: %s
  name: %s
  sslMode: %s
  passwordEnv: TOGGLE_DB_PASSWORD
ui:
  pageSize: { homepageAlerts: 20, monitorListing: 50, monitorHistory: 50, discoveryListing: 50 }
  maxPerPage: 200
httpClient: { userAgent: "toggle-monitor/maintenance-sim" }
slack:
  bodyMaxChars: 200
  channels:
    - { slug: ops-alerts, channelId: %s, tokenEnv: TOGGLE_SLACK_TOKEN }
    - { slug: late-alerts, channelId: %s, tokenEnv: TOGGLE_SLACK_TOKEN }
    - { slug: maint-announce, channelId: %s, tokenEnv: TOGGLE_SLACK_TOKEN }
  coalesce:
    pendingWait: 1s
    burstThreshold: 5
    groupInterval: 3s
    repeatInterval: 1h
  userMapping:
    reminder-user: U0REMIND01
admin:
  usernameEnv: TOGGLE_ADMIN_USERNAME
  passwordEnv: TOGGLE_ADMIN_PASSWORD
  announceChannels: [maint-announce]
%s
%s
monitors:%s
`,
		s.dbCfg.Host, s.dbCfg.Port, s.dbCfg.User, s.dbCfg.Name, s.dbCfg.SSLMode,
		maintOpsChannel, maintLateChannel, maintAnnounceChannel, adminExtra, am, b.String(),
	)
	cfg, err := config.Load([]byte(raw))
	if err != nil {
		t.Fatalf("config.Load: %v\n%s", err, raw)
	}
	t.Setenv("TOGGLE_DB_PASSWORD", s.dbCfg.Password)
	t.Setenv("TOGGLE_SLACK_TOKEN", "xoxb-test")
	t.Setenv("TOGGLE_ADMIN_USERNAME", maintAdminUser)
	t.Setenv("TOGGLE_ADMIN_PASSWORD", maintAdminPass)
	t.Setenv("ALERTMANAGER_WEBHOOK_TOKEN", "am-bearer-token")
	return cfg
}

// repo opens a store over the simulation's database.
func (s *outageSim) repo(t *testing.T) *store.Repo {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), s.dbCfg.DSN())
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	return store.New(pool)
}

// slackMsg is one chat.postMessage or chat.update the fake Slack saw.
type slackMsg struct {
	update    bool
	channel   string
	thread    bool
	text      string
	ts        string // the ts the fake returned for a post
	threadTS  string
	broadcast bool
}

// messages returns every post and edit in arrival order within each
// kind: posts first, then edits.
func (s *outageSim) messages() []slackMsg {
	s.slack.mu.Lock()
	defer s.slack.mu.Unlock()
	var out []slackMsg
	for i, batch := range [][]map[string]any{s.slack.postMessages, s.slack.updateMessages} {
		for _, p := range batch {
			ch, _ := p["channel"].(string)
			threadTS, threaded := p["thread_ts"].(string)
			ts, _ := p["_ts"].(string)
			broadcast, _ := p["reply_broadcast"].(bool)
			text := flatten(p["blocks"])
			if atts, ok := p["attachments"].([]any); ok {
				for _, a := range atts {
					if am, ok := a.(map[string]any); ok {
						text += " " + flatten(am["blocks"])
					}
				}
			}
			out = append(out, slackMsg{
				update: i == 1, channel: ch, thread: threaded, text: text,
				ts: ts, threadTS: threadTS, broadcast: broadcast,
			})
		}
	}
	return out
}

// countWhere counts the messages matching keep.
func (s *outageSim) countWhere(keep func(slackMsg) bool) int {
	n := 0
	for _, m := range s.messages() {
		if keep(m) {
			n++
		}
	}
	return n
}

// notAnnounce matches every message outside the announcement channel.
func notAnnounce(m slackMsg) bool { return m.channel != maintAnnounceChannel }

// announcements returns the text of every announcement post.
func (s *outageSim) announcements() []string {
	var out []string
	for _, m := range s.messages() {
		if m.channel == maintAnnounceChannel && !m.update {
			out = append(out, m.text)
		}
	}
	return out
}

// dumpMessages logs every message, for a failing assertion.
func (s *outageSim) dumpMessages(t *testing.T, label string) {
	t.Helper()
	msgs := s.messages()
	t.Logf("=== %s: %d message(s) ===", label, len(msgs))
	for i, m := range msgs {
		kind := "post  "
		switch {
		case m.update:
			kind = "update"
		case m.thread:
			kind = "reply "
		}
		t.Logf("  [%02d] %s %s | %s", i, kind, m.channel, firstN(m.text, 200))
	}
}

// waitFor polls cond every 50ms until it holds or timeout passes.
func waitFor(t *testing.T, timeout time.Duration, label string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, label)
}

// monitorStatus reads one monitor's status.
func monitorStatus(t *testing.T, repo *store.Repo, slug string) alert.Status {
	t.Helper()
	row, err := repo.GetMonitor(context.Background(), slug)
	if err != nil {
		t.Fatalf("GetMonitor(%s): %v", slug, err)
	}
	return row.Status
}

// adminClient drives /admin with Basic Auth. It does not follow
// redirects, so a successful POST reads as its 303.
type adminClient struct {
	base string
	http *http.Client
}

func newAdminClient(addr string) *adminClient {
	return &adminClient{
		base: "http://" + addr,
		http: &http.Client{
			Timeout:       30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

var (
	csrfInput     = regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)
	windowIDInput = regexp.MustCompile(`name="window_id" value="([^"]+)"`)
)

// csrf loads /admin and returns the form token it carries.
func (c *adminClient) csrf(t *testing.T) string {
	t.Helper()
	token, _ := c.page(t)
	return token
}

// page loads /admin and returns the form token and the active pause's
// window ID, "" when the page carries none.
func (c *adminClient) page(t *testing.T) (token, windowID string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, c.base+"/admin", nil)
	req.SetBasicAuth(maintAdminUser, maintAdminPass)
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatalf("GET /admin: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin: status %d", resp.StatusCode)
	}
	m := csrfInput.FindSubmatch(body)
	if m == nil {
		t.Fatalf("GET /admin: no csrf_token field in page")
	}
	if w := windowIDInput.FindSubmatch(body); w != nil {
		windowID = string(w[1])
	}
	return string(m[1]), windowID
}

// post submits form to path, as a same-origin browser form would, with
// Basic Auth when auth is set, and returns the status.
func (c *adminClient) post(t *testing.T, path string, form url.Values, auth bool) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, c.base+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if auth {
		req.SetBasicAuth(maintAdminUser, maintAdminPass)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

// pause starts a pause of hours through POST /admin/pause.
func (c *adminClient) pause(t *testing.T, hours, reason string, holdAM bool) {
	t.Helper()
	form := url.Values{
		"csrf_token":   {c.csrf(t)},
		"custom_hours": {hours},
		"reason":       {reason},
	}
	if holdAM {
		form.Set("hold_am", "1")
	}
	if got := c.post(t, "/admin/pause", form, true); got != http.StatusSeeOther {
		t.Fatalf("POST /admin/pause: status %d, want 303", got)
	}
}

// resume ends the pause through POST /admin/resume, naming the pause
// the page shows.
func (c *adminClient) resume(t *testing.T) {
	t.Helper()
	token, windowID := c.page(t)
	if windowID == "" {
		t.Fatal("GET /admin: no window_id field; is a pause active?")
	}
	form := url.Values{"csrf_token": {token}, "window_id": {windowID}}
	if got := c.post(t, "/admin/resume", form, true); got != http.StatusSeeOther {
		t.Fatalf("POST /admin/resume: status %d, want 303", got)
	}
}

// inFlightSettle is how long after a pause starts deliveries of checks
// committed before it may still land. The pause discards probes in
// flight; a check committed just before it still delivers.
const inFlightSettle = 300 * time.Millisecond

// TestMaintenance_pauseDuringOutage_silencesThenResumes pauses
// monitoring during an outage and resumes it early:
//
//   - While paused, the monitor channels receive nothing (no reminders
//     for the announced monitors, no announcement of the monitor that
//     was still pending), and no monitor row is written even though
//     targets recover inside the window. Only the announcement channel
//     gets the pause message.
//   - On resume, the recovered monitors resolve in their threads, and
//     the monitor whose pending Open the pause dropped is announced
//     exactly once.
func TestMaintenance_pauseDuringOutage_silencesThenResumes(t *testing.T) {
	sim := newOutageSim(t)
	repo := sim.repo(t)
	cfg := sim.maintConfig(t, []maintMonitor{
		{slug: "ext-1", url: "http://svc1.outage.test:" + sim.upstreamPort + "/", channel: "ops-alerts"},
		{slug: "ext-2", url: "http://svc2.outage.test:" + sim.upstreamPort + "/", channel: "ops-alerts"},
		{slug: "late-1", url: "http://late1.outage.test:" + sim.rootPort + "/", channel: "late-alerts"},
	}, false)
	stop := sim.run(t, cfg)
	defer stop()
	admin := newAdminClient(sim.addr)

	// 1. Healthy: every monitor has checked once and nothing posted.
	waitFor(t, 10*time.Second, "first checks", func() bool {
		for _, s := range []string{"ext-1", "ext-2", "late-1"} {
			if monitorStatus(t, repo, s) != alert.StatusUp {
				return false
			}
		}
		return true
	})
	if n := sim.countWhere(func(slackMsg) bool { return true }); n != 0 {
		sim.dumpMessages(t, "healthy")
		t.Fatalf("healthy phase posted %d message(s)", n)
	}

	// 2. ext-1 and ext-2 go down and are announced individually.
	t.Log("--- leaves DOWN ---")
	sim.setLeavesDown(true)
	waitFor(t, 15*time.Second, "two DOWN parents on ops-alerts", func() bool {
		return sim.countWhere(func(m slackMsg) bool {
			return m.channel == maintOpsChannel && !m.update && !m.thread && strings.Contains(m.text, "DOWN")
		}) == 2
	})

	// 3. late-1 goes down; pause while its Open is still pending.
	t.Log("--- late-1 DOWN, then pause ---")
	sim.setRootDown(true)
	waitFor(t, 10*time.Second, "late-1 down", func() bool {
		return monitorStatus(t, repo, "late-1") == alert.StatusDown
	})
	admin.pause(t, "1", "cluster upgrade", false)
	time.Sleep(inFlightSettle)
	base := sim.countWhere(notAnnounce)
	waitFor(t, 5*time.Second, "pause announcement", func() bool { return len(sim.announcements()) == 1 })
	if got := sim.announcements(); len(got) != 1 || !strings.Contains(got[0], "Monitoring paused") ||
		!strings.Contains(got[0], "cluster upgrade") {
		sim.dumpMessages(t, "after pause")
		t.Fatalf("pause announcement: got %q", got)
	}

	// 4. While paused the targets recover. Nothing is posted and no row
	// changes.
	t.Log("--- leaves UP during the pause ---")
	sim.setLeavesDown(false)
	time.Sleep(10 * time.Second)
	if n := sim.countWhere(notAnnounce); n != base {
		sim.dumpMessages(t, "during pause")
		t.Fatalf("monitor channels got %d message(s) during the pause; want 0", n-base)
	}
	for _, s := range []string{"ext-1", "ext-2", "late-1"} {
		if st := monitorStatus(t, repo, s); st != alert.StatusDown {
			t.Errorf("%s during pause: status %q, want frozen at down", s, st)
		}
	}

	// 5. Resume early.
	t.Log("--- resume ---")
	admin.resume(t)
	waitFor(t, 5*time.Second, "resume announcement", func() bool {
		a := sim.announcements()
		return len(a) == 2 && strings.Contains(a[1], "Monitoring resumed early")
	})

	// 6. The recovered monitors resolve in their threads; late-1 is
	// announced once.
	waitFor(t, 15*time.Second, "ext-1/ext-2 resolved and late-1 announced", func() bool {
		up := monitorStatus(t, repo, "ext-1") == alert.StatusUp && monitorStatus(t, repo, "ext-2") == alert.StatusUp
		return up && sim.editedToUp() == 2 && sim.countWhere(func(m slackMsg) bool {
			return m.channel == maintLateChannel && !m.update && !m.thread
		}) == 1
	})
	// Two more intervals: still exactly one announcement for late-1.
	time.Sleep(9 * time.Second)
	sim.dumpMessages(t, "after resume")

	if n := sim.countWhere(func(m slackMsg) bool {
		return m.channel == maintLateChannel && !m.update && !m.thread
	}); n != 1 {
		t.Errorf("late-1: got %d parent posts, want exactly 1", n)
	}
	if n := sim.countWhere(func(m slackMsg) bool {
		return m.channel == maintLateChannel && !m.update && !m.thread && strings.Contains(m.text, "late-1 is DOWN")
	}); n != 1 {
		t.Errorf("late-1: want its single parent to announce it DOWN")
	}
	if n := sim.countWhere(func(m slackMsg) bool {
		return m.channel == maintOpsChannel && m.thread && strings.Contains(m.text, "Resolved")
	}); n != 2 {
		t.Errorf("ops-alerts: got %d resolve replies, want 2", n)
	}
	if n := sim.countWhere(func(m slackMsg) bool {
		return m.channel == maintOpsChannel && !m.update && !m.thread
	}); n != 2 {
		t.Errorf("ops-alerts: got %d parent posts, want the 2 from before the pause", n)
	}
}

// TestMaintenance_alertmanagerHold_flushesAtResume pauses with the
// Alertmanager hold. Deliveries during the window post nothing. On
// resume the flush posts the alert still firing with the maintenance
// note, applies the held resolve of an alert posted before the pause,
// skips the alert that fired and resolved inside the window, and the
// end announcement carries the counts.
func TestMaintenance_alertmanagerHold_flushesAtResume(t *testing.T) {
	sim := newOutageSim(t)
	cfg := sim.maintConfig(t, []maintMonitor{
		{slug: "int-1", url: "http://127.0.0.1:" + sim.internalPort + "/", channel: "ops-alerts"},
	}, true)
	stop := sim.run(t, cfg)
	defer stop()
	admin := newAdminClient(sim.addr)
	hook := "http://" + sim.addr + "/webhooks/alertmanager"
	const token = "am-bearer-token"
	start := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	const firingEnd = "0001-01-01T00:00:00Z"

	amPosts := func() int {
		return sim.countWhere(func(m slackMsg) bool { return m.channel == maintOpsChannel && !m.update })
	}
	deliver := func(fp, status string) {
		t.Helper()
		end := firingEnd
		if status == "resolved" {
			end = time.Now().UTC().Format(time.RFC3339)
		}
		if resp := postAMWebhook(t, hook, token, webhookBody(fp, status, start, end)); resp.StatusCode != http.StatusOK {
			t.Fatalf("webhook %s %s: status %d", fp, status, resp.StatusCode)
		}
	}

	// Before the pause: fp-pre posts its parent.
	deliver("fp-pre", "firing")
	waitFor(t, 10*time.Second, "fp-pre parent", func() bool { return amPosts() == 1 })

	admin.pause(t, "1", "database migration", true)
	waitFor(t, 5*time.Second, "pause announcement", func() bool { return len(sim.announcements()) == 1 })
	if a := sim.announcements(); len(a) != 1 || !strings.Contains(a[0], "Alertmanager notifications held") {
		sim.dumpMessages(t, "after pause")
		t.Fatalf("pause announcement: got %q, want the AM hold noted", a)
	}
	base := sim.countWhere(notAnnounce)

	deliver("fp-held", "firing")
	deliver("fp-held", "firing") // repeat-firing while held
	deliver("fp-window", "firing")
	deliver("fp-window", "resolved")
	deliver("fp-pre", "resolved")
	time.Sleep(time.Second)
	if n := sim.countWhere(notAnnounce); n != base {
		sim.dumpMessages(t, "during hold")
		t.Fatalf("ops-alerts got %d message(s) during the hold; want 0", n-base)
	}

	admin.resume(t)
	// The flush runs on the event worker after the resume returns, and
	// before the announcement, which carries its counts.
	waitFor(t, 10*time.Second, "resume announcement", func() bool { return len(sim.announcements()) == 2 })
	sim.dumpMessages(t, "after resume")
	a := sim.announcements()
	if len(a) != 2 || !strings.Contains(a[1], "Monitoring resumed early") ||
		!strings.Contains(a[1], "AM: 1 held alert posted, 2 resolved during maintenance") {
		t.Fatalf("resume announcement: got %q", a)
	}
	var heldPosts, preReplies, preEdits int
	for _, m := range sim.messages() {
		if m.channel != maintOpsChannel {
			continue
		}
		switch {
		case !m.update && !m.thread && strings.Contains(m.text, "Fired during maintenance"):
			heldPosts++
		case m.update:
			preEdits++
		case m.thread:
			preReplies++
		}
	}
	if heldPosts != 1 {
		t.Errorf("held still-firing alert: got %d posts with the maintenance note, want 1", heldPosts)
	}
	if preEdits != 1 || preReplies != 1 {
		t.Errorf("held resolve of fp-pre: got %d edits and %d replies, want 1 and 1", preEdits, preReplies)
	}
	if n := amPosts(); n != 3 {
		t.Errorf("ops-alerts: got %d posts in all, want 3 (fp-pre parent, fp-held parent, fp-pre resolve reply)", n)
	}
}

// TestMaintenance_restartWithOverdueWindow_closesAsExpiredAndAnnounces
// starts the process with a window whose Until passed while it was
// down. Startup ends it as expired at its Until and announces it.
func TestMaintenance_restartWithOverdueWindow_closesAsExpiredAndAnnounces(t *testing.T) {
	sim := newOutageSim(t)
	repo := sim.repo(t)
	ctx := context.Background()
	until := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	started := until.Add(-2 * time.Hour)
	if _, err := repo.StartMaintenanceWindow(ctx, started, until, "node pool rotation", false); err != nil {
		t.Fatalf("seed window: %v", err)
	}

	cfg := sim.maintConfig(t, []maintMonitor{
		{slug: "int-1", url: "http://127.0.0.1:" + sim.internalPort + "/", channel: "ops-alerts"},
	}, false)
	stop := sim.run(t, cfg)
	defer stop()

	// Load ends the window before the listener serves; the event worker
	// announces it once it starts.
	waitFor(t, 10*time.Second, "expiry announcement", func() bool { return len(sim.announcements()) == 1 })
	a := sim.announcements()[0]
	for _, want := range []string{"Monitoring resumed", "maintenance window ended", "paused for 2h", "node pool rotation"} {
		if !strings.Contains(a, want) {
			t.Errorf("announcement %q: missing %q", a, want)
		}
	}

	wins, err := repo.RecentMaintenanceWindows(ctx, 5)
	if err != nil || len(wins) != 1 {
		t.Fatalf("windows: got %+v, %v", wins, err)
	}
	w := wins[0]
	if w.EndKind != store.MaintenanceEndExpired || w.EndedAt == nil || !w.EndedAt.Equal(until) {
		t.Errorf("window: got end_kind=%q ended_at=%v, want expired at %v", w.EndKind, w.EndedAt, until)
	}

	// Monitoring runs: the monitor checks.
	waitFor(t, 10*time.Second, "int-1 checked", func() bool {
		row, err := repo.GetMonitor(ctx, "int-1")
		return err == nil && row.LastCheckedAt != nil
	})
}

// TestMaintenance_adminPause_stopsProbes drives /admin over HTTP against
// a real RunServe: the write needs Basic Auth and the page's CSRF
// token, and once the pause is in, the monitored target stops being
// probed.
func TestMaintenance_adminPause_stopsProbes(t *testing.T) {
	sim := newOutageSim(t)
	var hits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	cfg := sim.maintConfig(t, []maintMonitor{
		{slug: "counted", url: target.URL + "/", channel: "ops-alerts"},
	}, false)
	stop := sim.run(t, cfg)
	defer stop()
	admin := newAdminClient(sim.addr)

	waitFor(t, 10*time.Second, "first probe", func() bool { return hits.Load() > 0 })

	form := url.Values{"custom_hours": {"1"}, "reason": {"maintenance"}}
	if got := admin.post(t, "/admin/pause", form, false); got != http.StatusUnauthorized {
		t.Errorf("pause without Basic Auth: status %d, want 401", got)
	}
	if got := admin.post(t, "/admin/pause", form, true); got != http.StatusForbidden {
		t.Errorf("pause without CSRF token: status %d, want 403", got)
	}
	time.Sleep(4500 * time.Millisecond) // one more interval: still probing
	if hits.Load() < 2 {
		t.Fatalf("target probed %d time(s) before the pause; the rejected POSTs must not pause", hits.Load())
	}

	admin.pause(t, "1", "maintenance", false)
	time.Sleep(inFlightSettle)
	before := hits.Load()
	time.Sleep(9 * time.Second) // two intervals
	if got := hits.Load(); got != before {
		t.Errorf("target probed %d time(s) during the pause; want 0", got-before)
	}
	if a := sim.announcements(); len(a) != 1 {
		t.Errorf("announcements: got %q, want the one pause message", a)
	}
}

// TestMaintenance_resumeReminder_threadsOnThePausedMessage pauses
// through /admin with a reminder lead time that leaves a few seconds
// of the window before it is due. The reminder replies in the "paused"
// message's thread, mentions the configured user and links /admin, and
// is not sent to the channel; it goes out once. Resuming early replies
// in the same thread and is also sent to the channel. Every title uses
// the configured label.
func TestMaintenance_resumeReminder_threadsOnThePausedMessage(t *testing.T) {
	sim := newOutageSim(t)
	cfg := sim.maintConfigWith(t, []maintMonitor{
		{slug: "int-1", url: "http://127.0.0.1:" + sim.internalPort + "/", channel: "ops-alerts"},
	}, false, `  label: tc-talos monitoring
  resumeReminder:
    before: 59m57s
    notify: [reminder-user]`)
	stop := sim.run(t, cfg)
	defer stop()
	admin := newAdminClient(sim.addr)

	announce := func() []slackMsg {
		var out []slackMsg
		for _, m := range sim.messages() {
			if m.channel == maintAnnounceChannel && !m.update {
				out = append(out, m)
			}
		}
		return out
	}

	admin.pause(t, "1", "cluster upgrade", false)
	waitFor(t, 5*time.Second, "pause announcement", func() bool { return len(announce()) == 1 })
	parent := announce()[0]
	if parent.thread || !strings.Contains(parent.text, "tc-talos monitoring paused") || parent.ts == "" {
		sim.dumpMessages(t, "after pause")
		t.Fatalf("pause announcement: %+v", parent)
	}

	// Due 3s after the start; the manager checks every 5s.
	waitFor(t, 15*time.Second, "resume reminder", func() bool { return len(announce()) == 2 })
	reminder := announce()[1]
	if !reminder.thread || reminder.threadTS != parent.ts || reminder.broadcast {
		sim.dumpMessages(t, "after reminder")
		t.Fatalf("reminder: want a plain reply in the paused thread, got %+v", reminder)
	}
	for _, want := range []string{"tc-talos monitoring resumes in", "<@U0REMIND01>", "https://monitor.example.test/admin"} {
		if !strings.Contains(reminder.text, want) {
			t.Errorf("reminder %q: missing %q", reminder.text, want)
		}
	}

	// Two more manager ticks: still one reminder.
	time.Sleep(11 * time.Second)
	if n := len(announce()); n != 2 {
		sim.dumpMessages(t, "after waiting")
		t.Fatalf("announcement channel: got %d posts, want the pause and one reminder", n)
	}

	admin.resume(t)
	waitFor(t, 5*time.Second, "resume announcement", func() bool { return len(announce()) == 3 })
	resumed := announce()[2]
	if !resumed.thread || resumed.threadTS != parent.ts || !resumed.broadcast ||
		!strings.Contains(resumed.text, "tc-talos monitoring resumed early") {
		sim.dumpMessages(t, "after resume")
		t.Fatalf("resume: want a broadcast reply in the paused thread, got %+v", resumed)
	}
}
