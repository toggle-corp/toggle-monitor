package web_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/config"
	"github.com/toggle-corp/toggle-monitor/internal/maintenance"
	"github.com/toggle-corp/toggle-monitor/internal/secret"
	"github.com/toggle-corp/toggle-monitor/internal/web"
)

const (
	adminUser = "ops"
	adminPass = "correct-horse-battery"
	adminHost = "monitor.example.test"
)

var adminNow = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// fakeMaint is an in-memory MaintenanceManager that records calls and
// returns the error set for each method.
type fakeMaint struct {
	active *maintenance.Window
	recent []maintenance.Window

	pauseErr, extendErr, resumeErr, recentErr error

	pauseCalls  int
	pauseD      time.Duration
	pauseReason string
	pauseHoldAM bool
	extendCalls int
	extendD     time.Duration
	resumeCalls int
}

func (f *fakeMaint) Active() (maintenance.Window, bool) {
	if f.active == nil {
		return maintenance.Window{}, false
	}
	return *f.active, true
}

func (f *fakeMaint) Paused(now time.Time) bool {
	return f.active != nil && now.Before(f.active.Until)
}

func (f *fakeMaint) Pause(_ context.Context, d time.Duration, reason string, holdAM bool) (maintenance.Window, error) {
	f.pauseCalls++
	f.pauseD, f.pauseReason, f.pauseHoldAM = d, reason, holdAM
	if f.pauseErr != nil {
		return maintenance.Window{}, f.pauseErr
	}
	return maintenance.Window{ID: 1, Reason: reason, HoldAM: holdAM}, nil
}

func (f *fakeMaint) Extend(_ context.Context, id int64, d time.Duration) (maintenance.Window, error) {
	f.extendCalls++
	f.extendD = d
	if f.extendErr != nil {
		return maintenance.Window{}, f.extendErr
	}
	if err := f.checkID(id); err != nil {
		return maintenance.Window{}, err
	}
	return maintenance.Window{ID: id}, nil
}

func (f *fakeMaint) Resume(_ context.Context, id int64) (maintenance.Window, error) {
	f.resumeCalls++
	if f.resumeErr != nil {
		return maintenance.Window{}, f.resumeErr
	}
	if err := f.checkID(id); err != nil {
		return maintenance.Window{}, err
	}
	return maintenance.Window{ID: id}, nil
}

// checkID refuses an id that does not name the active window, as the
// manager does under its lock.
func (f *fakeMaint) checkID(id int64) error {
	if f.active == nil {
		return maintenance.ErrNotPaused
	}
	if f.active.ID != id {
		return maintenance.ErrWindowChanged
	}
	return nil
}

func (f *fakeMaint) Recent(context.Context, int) ([]maintenance.Window, error) {
	return f.recent, f.recentErr
}

func adminCreds() config.AdminCredentials {
	return config.AdminCredentials{Username: adminUser, Password: secret.SecretString(adminPass)}
}

// newAdminServer returns a Server with admin enabled over m, its clock
// pinned to adminNow. The repo is nil: /admin and an empty /status
// never touch it.
func newAdminServer(m web.MaintenanceManager) (*web.Server, http.Handler) {
	srv := web.New(nil, nil)
	srv.SetClock(func() time.Time { return adminNow })
	srv.SetAdminCredentials(adminCreds())
	if m != nil {
		srv.SetMaintenance(m)
	}
	return srv, srv.Routes()
}

func pausedWindow() *maintenance.Window {
	return &maintenance.Window{
		ID:        7,
		StartedAt: adminNow.Add(-30 * time.Minute),
		Until:     adminNow.Add(90 * time.Minute),
		Reason:    "cluster upgrade to 1.31",
		HoldAM:    true,
	}
}

func adminGet(h http.Handler, path string, auth bool) (*http.Response, string) {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = adminHost
	if auth {
		req.SetBasicAuth(adminUser, adminPass)
	}
	return serve(h, req)
}

// adminPost submits form as a same-origin browser would.
func adminPost(h http.Handler, path string, form url.Values) (*http.Response, string) {
	req := newAdminPost(path, form)
	return serve(h, req)
}

func newAdminPost(path string, form url.Values) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Host = adminHost
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Origin", "https://"+adminHost)
	req.SetBasicAuth(adminUser, adminPass)
	return req
}

func serve(h http.Handler, req *http.Request) (*http.Response, string) {
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	body, _ := io.ReadAll(rr.Result().Body)
	return rr.Result(), string(body)
}

func withToken(srv *web.Server, form url.Values) url.Values {
	if form == nil {
		form = url.Values{}
	}
	form.Set("csrf_token", srv.CSRFToken(adminNow))
	return form
}

// forWindow pins an extend or resume form to the pause with id, as the
// page renders it.
func forWindow(form url.Values, id int64) url.Values {
	if form == nil {
		form = url.Values{}
	}
	form.Set("window_id", strconv.FormatInt(id, 10))
	return form
}

func TestAdmin_disabledIs404Everywhere(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*web.Server)
	}{
		{"no credentials", func(s *web.Server) { s.SetMaintenance(&fakeMaint{}) }},
		{"password empty", func(s *web.Server) {
			s.SetMaintenance(&fakeMaint{})
			s.SetAdminCredentials(config.AdminCredentials{Username: adminUser})
		}},
		{"no maintenance manager", func(s *web.Server) { s.SetAdminCredentials(adminCreds()) }},
	}
	reqs := []struct{ method, path string }{
		{http.MethodGet, "/admin"},
		{http.MethodPost, "/admin"},
		{http.MethodPost, "/admin/pause"},
		{http.MethodPost, "/admin/extend"},
		{http.MethodPost, "/admin/resume"},
		{http.MethodGet, "/admin/pause"},
		{http.MethodGet, "/admin/anything"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := web.New(nil, nil)
			tc.setup(srv)
			h := srv.Routes()
			for _, rq := range reqs {
				req := httptest.NewRequest(rq.method, rq.path, nil)
				req.SetBasicAuth(adminUser, adminPass)
				resp, _ := serve(h, req)
				if resp.StatusCode != http.StatusNotFound {
					t.Errorf("%s %s: got %d, want 404", rq.method, rq.path, resp.StatusCode)
				}
				if resp.Header.Get("WWW-Authenticate") != "" {
					t.Errorf("%s %s: disabled admin must not challenge", rq.method, rq.path)
				}
			}
		})
	}
}

func TestAdmin_navLinkOnlyWhenEnabled(t *testing.T) {
	_, h := newAdminServer(&fakeMaint{})
	_, body := adminGet(h, "/status", false)
	if !strings.Contains(body, `href="/admin"`) {
		t.Error("enabled admin: nav should link /admin")
	}

	disabled := web.New(nil, nil)
	disabled.SetMaintenance(&fakeMaint{})
	_, body = adminGet(disabled.Routes(), "/status", false)
	if strings.Contains(body, `href="/admin"`) {
		t.Error("disabled admin: nav must not link /admin")
	}
}

func TestAdmin_basicAuth(t *testing.T) {
	_, h := newAdminServer(&fakeMaint{})
	cases := []struct {
		name       string
		user, pass string
		send       bool
		want       int
	}{
		{"missing", "", "", false, http.StatusUnauthorized},
		{"wrong password", adminUser, "wrong", true, http.StatusUnauthorized},
		{"wrong username", "root", adminPass, true, http.StatusUnauthorized},
		{"password prefix", adminUser, adminPass[:5], true, http.StatusUnauthorized},
		{"password with suffix", adminUser, adminPass + "x", true, http.StatusUnauthorized},
		{"empty pair", "", "", true, http.StatusUnauthorized},
		{"right", adminUser, adminPass, true, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/admin", nil)
			if tc.send {
				req.SetBasicAuth(tc.user, tc.pass)
			}
			resp, _ := serve(h, req)
			if resp.StatusCode != tc.want {
				t.Fatalf("status: got %d, want %d", resp.StatusCode, tc.want)
			}
			if tc.want == http.StatusUnauthorized {
				want := `Basic realm="toggle-monitor admin", charset="UTF-8"`
				if got := resp.Header.Get("WWW-Authenticate"); got != want {
					t.Errorf("WWW-Authenticate: got %q, want %q", got, want)
				}
			}
			if got := resp.Header.Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control: got %q, want no-store", got)
			}
		})
	}
}

func TestAdmin_postsRequireAuth(t *testing.T) {
	srv, h := newAdminServer(&fakeMaint{})
	req := newAdminPost("/admin/resume", withToken(srv, nil))
	req.Header.Del("Authorization")
	resp, _ := serve(h, req)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST: got %d, want 401", resp.StatusCode)
	}
}

func TestAdmin_csrf(t *testing.T) {
	other := web.New(nil, nil)
	cases := []struct {
		name  string
		token func(*web.Server) string
		want  int
	}{
		{"missing", func(*web.Server) string { return "" }, http.StatusForbidden},
		{"garbage", func(*web.Server) string { return "not-a-token" }, http.StatusForbidden},
		{"tampered", func(s *web.Server) string {
			// Flip a character inside the MAC; the last character also
			// carries base64 padding bits a lenient decoder ignores.
			tok := []byte(s.CSRFToken(adminNow))
			i := len(tok) / 2
			if tok[i] == 'A' {
				tok[i] = 'B'
			} else {
				tok[i] = 'A'
			}
			return string(tok)
		}, http.StatusForbidden},
		{"other process key", func(*web.Server) string { return other.CSRFToken(adminNow) }, http.StatusForbidden},
		{"expired", func(s *web.Server) string { return s.CSRFToken(adminNow.Add(-12*time.Hour - time.Second)) }, http.StatusForbidden},
		{"issued in the future", func(s *web.Server) string { return s.CSRFToken(adminNow.Add(time.Hour)) }, http.StatusForbidden},
		{"11h old", func(s *web.Server) string { return s.CSRFToken(adminNow.Add(-11 * time.Hour)) }, http.StatusSeeOther},
		{"fresh", func(s *web.Server) string { return s.CSRFToken(adminNow) }, http.StatusSeeOther},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fm := &fakeMaint{active: pausedWindow()}
			srv, h := newAdminServer(fm)
			resp, _ := adminPost(h, "/admin/resume", url.Values{"csrf_token": {tc.token(srv)}, "window_id": {"7"}})
			if resp.StatusCode != tc.want {
				t.Fatalf("status: got %d, want %d", resp.StatusCode, tc.want)
			}
			if tc.want == http.StatusForbidden && fm.resumeCalls != 0 {
				t.Error("rejected POST must not reach the manager")
			}
		})
	}
}

func TestAdmin_pageTokenIsAccepted(t *testing.T) {
	fm := &fakeMaint{active: pausedWindow()}
	_, h := newAdminServer(fm)
	_, body := adminGet(h, "/admin", true)
	m := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("page carries no csrf_token field")
	}
	id := regexp.MustCompile(`name="window_id" value="([^"]+)"`).FindStringSubmatch(body)
	if id == nil {
		t.Fatal("page carries no window_id field")
	}
	resp, _ := adminPost(h, "/admin/resume", url.Values{"csrf_token": {m[1]}, "window_id": {id[1]}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST with the page's token: got %d, want 303", resp.StatusCode)
	}
}

func TestAdmin_sameOrigin(t *testing.T) {
	cases := []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"sec-fetch-site cross-site", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example.test"}, http.StatusForbidden},
		{"sec-fetch-site same-site", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "https://other." + adminHost}, http.StatusForbidden},
		{"origin mismatch, no sec-fetch-site", map[string]string{"Origin": "https://evil.example.test"}, http.StatusForbidden},
		{"origin null", map[string]string{"Origin": "null"}, http.StatusForbidden},
		{"neither sec-fetch-site nor origin", map[string]string{}, http.StatusForbidden},
		{"sec-fetch-site same-origin", map[string]string{"Sec-Fetch-Site": "same-origin"}, http.StatusSeeOther},
		{"sec-fetch-site none", map[string]string{"Sec-Fetch-Site": "none"}, http.StatusSeeOther},
		{"origin matches host", map[string]string{"Origin": "https://" + adminHost}, http.StatusSeeOther},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fm := &fakeMaint{active: pausedWindow()}
			srv, h := newAdminServer(fm)
			req := newAdminPost("/admin/resume", forWindow(withToken(srv, nil), 7))
			req.Header.Del("Sec-Fetch-Site")
			req.Header.Del("Origin")
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			resp, _ := serve(h, req)
			if resp.StatusCode != tc.want {
				t.Fatalf("status: got %d, want %d", resp.StatusCode, tc.want)
			}
			if tc.want == http.StatusForbidden && fm.resumeCalls != 0 {
				t.Error("cross-origin POST must not reach the manager")
			}
		})
	}
}

func TestAdmin_pause(t *testing.T) {
	cases := []struct {
		name     string
		form     url.Values
		mgrErr   error
		wantCode int
		wantD    time.Duration
		wantHold bool
		wantMsg  string
		called   bool
	}{
		{
			name:     "preset",
			form:     url.Values{"hours": {"4"}, "reason": {"db migration"}},
			wantCode: http.StatusSeeOther, wantD: 4 * time.Hour, called: true,
		},
		{
			name:     "custom wins over preset, with AM hold",
			form:     url.Values{"hours": {"1"}, "custom_hours": {"1.5"}, "reason": {"db migration"}, "hold_am": {"1"}},
			wantCode: http.StatusSeeOther, wantD: 90 * time.Minute, wantHold: true, called: true,
		},
		{
			name:     "72h is allowed",
			form:     url.Values{"custom_hours": {"72"}, "reason": {"long one"}},
			wantCode: http.StatusSeeOther, wantD: 72 * time.Hour, called: true,
		},
		{
			name:     "not a number",
			form:     url.Values{"custom_hours": {"abc"}, "reason": {"x"}},
			wantCode: http.StatusUnprocessableEntity, wantMsg: "Hours must be a number.",
		},
		{
			name:     "over 72h",
			form:     url.Values{"custom_hours": {"73"}, "reason": {"x"}},
			wantCode: http.StatusUnprocessableEntity, wantMsg: "at most 72 hours",
		},
		{
			name:     "zero",
			form:     url.Values{"custom_hours": {"0"}, "reason": {"x"}},
			wantCode: http.StatusUnprocessableEntity, wantMsg: "at most 72 hours",
		},
		{
			name:     "no duration",
			form:     url.Values{"reason": {"x"}},
			wantCode: http.StatusUnprocessableEntity, wantMsg: "Choose a duration.",
		},
		{
			name:     "empty reason",
			form:     url.Values{"hours": {"1"}, "reason": {"   "}},
			mgrErr:   maintenance.ErrReasonRequired,
			wantCode: http.StatusUnprocessableEntity, wantMsg: "A reason is required.", wantD: time.Hour, called: true,
		},
		{
			name:     "reason too long",
			form:     url.Values{"hours": {"1"}, "reason": {strings.Repeat("é", 501)}},
			mgrErr:   maintenance.ErrReasonTooLong,
			wantCode: http.StatusUnprocessableEntity, wantMsg: "at most 500 characters", wantD: time.Hour, called: true,
		},
		{
			name:     "already paused",
			form:     url.Values{"hours": {"1"}, "reason": {"again"}},
			mgrErr:   maintenance.ErrAlreadyPaused,
			wantCode: http.StatusUnprocessableEntity, wantMsg: "A pause is already active.", wantD: time.Hour, called: true,
		},
		{
			name:     "store failure",
			form:     url.Values{"hours": {"1"}, "reason": {"db down"}},
			mgrErr:   errors.New("connection refused"),
			wantCode: http.StatusInternalServerError, wantMsg: "could not be saved", wantD: time.Hour, called: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fm := &fakeMaint{pauseErr: tc.mgrErr}
			srv, h := newAdminServer(fm)
			resp, body := adminPost(h, "/admin/pause", withToken(srv, tc.form))
			if resp.StatusCode != tc.wantCode {
				t.Fatalf("status: got %d, want %d\n%s", resp.StatusCode, tc.wantCode, body)
			}
			if (fm.pauseCalls == 1) != tc.called {
				t.Fatalf("manager Pause calls: got %d, want called=%v", fm.pauseCalls, tc.called)
			}
			if tc.called && fm.pauseD != tc.wantD {
				t.Errorf("duration: got %s, want %s", fm.pauseD, tc.wantD)
			}
			if tc.called && fm.pauseHoldAM != tc.wantHold {
				t.Errorf("holdAM: got %v, want %v", fm.pauseHoldAM, tc.wantHold)
			}
			if tc.wantCode == http.StatusSeeOther {
				if got := resp.Header.Get("Location"); got != "/admin?done=paused" {
					t.Errorf("Location: got %q", got)
				}
				return
			}
			if !strings.Contains(body, "data-admin-error") || !strings.Contains(body, tc.wantMsg) {
				t.Errorf("page should show error %q", tc.wantMsg)
			}
			if r := tc.form.Get("reason"); strings.TrimSpace(r) != "" && !strings.Contains(body, r) {
				t.Errorf("re-rendered form should keep the reason %q", r)
			}
		})
	}
}

func TestAdmin_extend(t *testing.T) {
	cases := []struct {
		name     string
		form     url.Values
		mgrErr   error
		wantCode int
		wantMsg  string
	}{
		{"happy", url.Values{"hours": {"2"}}, nil, http.StatusSeeOther, ""},
		{"at cap", url.Values{"hours": {"2"}}, maintenance.ErrAtCap, http.StatusUnprocessableEntity, "furthest it can be extended"},
		{"not paused", url.Values{"hours": {"2"}}, maintenance.ErrNotPaused, http.StatusUnprocessableEntity, "No pause is active."},
		{"bad hours", url.Values{"custom_hours": {"-3"}}, nil, http.StatusUnprocessableEntity, "at most 72 hours"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fm := &fakeMaint{active: pausedWindow(), extendErr: tc.mgrErr}
			srv, h := newAdminServer(fm)
			resp, body := adminPost(h, "/admin/extend", forWindow(withToken(srv, tc.form), 7))
			if resp.StatusCode != tc.wantCode {
				t.Fatalf("status: got %d, want %d", resp.StatusCode, tc.wantCode)
			}
			if tc.wantCode == http.StatusSeeOther {
				if fm.extendD != 2*time.Hour {
					t.Errorf("extend duration: got %s, want 2h", fm.extendD)
				}
				if got := resp.Header.Get("Location"); got != "/admin?done=extended" {
					t.Errorf("Location: got %q", got)
				}
				return
			}
			if !strings.Contains(body, tc.wantMsg) {
				t.Errorf("page should show %q", tc.wantMsg)
			}
		})
	}
}

func TestAdmin_resume(t *testing.T) {
	fm := &fakeMaint{active: pausedWindow()}
	srv, h := newAdminServer(fm)
	resp, _ := adminPost(h, "/admin/resume", forWindow(withToken(srv, nil), 7))
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin?done=resumed" {
		t.Fatalf("resume: got %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if fm.resumeCalls != 1 {
		t.Errorf("Resume calls: got %d, want 1", fm.resumeCalls)
	}

	fm = &fakeMaint{active: pausedWindow(), resumeErr: maintenance.ErrNotPaused}
	srv, h = newAdminServer(fm)
	resp, body := adminPost(h, "/admin/resume", forWindow(withToken(srv, nil), 7))
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "No pause is active.") {
		t.Fatalf("resume racing an end: got %d, want 422 with message", resp.StatusCode)
	}
}

// TestAdmin_staleFormRejected covers an extend or resume form left
// open while its pause ended and maybe another started: the form names
// the pause it was rendered for. A missing or malformed ID is a 409
// before the manager; another active pause is the manager's
// ErrWindowChanged, also a 409; no active pause is a 422.
func TestAdmin_staleFormRejected(t *testing.T) {
	newer := pausedWindow()
	newer.ID = 8
	newer.Reason = "a different pause"
	cases := []struct {
		name       string
		active     *maintenance.Window
		form       url.Values
		wantCode   int
		wantMsg    string
		wantCalled bool
	}{
		{"another pause active", newer, forWindow(url.Values{"hours": {"2"}}, 7), http.StatusConflict, "The pause changed since this page loaded", true},
		{"no pause active", nil, forWindow(url.Values{"hours": {"2"}}, 7), http.StatusUnprocessableEntity, "No pause is active.", true},
		{"window id missing", pausedWindow(), url.Values{"hours": {"2"}}, http.StatusConflict, "The pause changed since this page loaded", false},
		{"window id malformed", pausedWindow(), url.Values{"hours": {"2"}, "window_id": {"seven"}}, http.StatusConflict, "The pause changed since this page loaded", false},
	}
	for _, tc := range cases {
		for _, path := range []string{"/admin/extend", "/admin/resume"} {
			t.Run(tc.name+" "+path, func(t *testing.T) {
				fm := &fakeMaint{active: tc.active}
				srv, h := newAdminServer(fm)
				form := url.Values{}
				for k, v := range tc.form {
					form[k] = v
				}
				resp, body := adminPost(h, path, withToken(srv, form))
				if resp.StatusCode != tc.wantCode {
					t.Fatalf("status: got %d, want %d", resp.StatusCode, tc.wantCode)
				}
				if called := fm.extendCalls+fm.resumeCalls > 0; called != tc.wantCalled {
					t.Errorf("manager called: %v, want %v", called, tc.wantCalled)
				}
				if !strings.Contains(body, "data-admin-error") || !strings.Contains(body, tc.wantMsg) {
					t.Errorf("page should say %q", tc.wantMsg)
				}
				if tc.active != nil && !strings.Contains(body, `name="window_id" value="`+strconv.FormatInt(tc.active.ID, 10)+`"`) {
					t.Error("re-rendered page should carry the active pause's ID")
				}
			})
		}
	}
}

func TestAdmin_pageIdle(t *testing.T) {
	ended := adminNow.Add(-48 * time.Hour)
	fm := &fakeMaint{recent: []maintenance.Window{{
		ID: 3, StartedAt: ended.Add(-2 * time.Hour), Until: ended, EndedAt: &ended,
		EndKind: maintenance.EndExpired, Reason: "node pool rotation", ExtendCount: 1,
	}}}
	_, h := newAdminServer(fm)
	resp, body := adminGet(h, "/admin?done=resumed", true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d", resp.StatusCode)
	}
	for _, want := range []string{
		`data-admin-state="running"`, `action="/admin/pause"`, `name="reason"`, `name="hold_am"`,
		`name="custom_hours"`, "Also hold Alertmanager notifications", "Monitoring resumed.",
		"node pool rotation", `data-end-kind="expired"`, ">2h<", `maxlength="500"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("idle page missing %q", want)
		}
	}
	for _, h := range []string{"1", "2", "4", "8", "24"} {
		if !strings.Contains(body, `name="hours" value="`+h+`"`) {
			t.Errorf("idle page missing %sh preset", h)
		}
	}
	if strings.Contains(body, `name="hold_am" value="1" checked`) {
		t.Error("AM hold checkbox must default to off")
	}
	if strings.Contains(body, "data-maintenance-banner") {
		t.Error("no banner while monitoring runs")
	}
	if strings.Contains(body, `action="/admin/resume"`) {
		t.Error("no resume button while monitoring runs")
	}
}

func TestAdmin_pagePaused(t *testing.T) {
	w := pausedWindow()
	fm := &fakeMaint{active: w, recent: []maintenance.Window{*w}}
	_, h := newAdminServer(fm)
	_, body := adminGet(h, "/admin", true)
	for _, want := range []string{
		`data-admin-state="paused"`, `action="/admin/extend"`, `action="/admin/resume"`,
		"data-maintenance-banner", "Alertmanager held", "cluster upgrade to 1.31",
		`data-end-kind="active"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("paused page missing %q", want)
		}
	}
	if n := strings.Count(body, `name="window_id" value="7"`); n != 2 {
		t.Errorf("extend and resume forms should each carry window_id 7; found %d", n)
	}
	if strings.Contains(body, `action="/admin/pause"`) {
		t.Error("no pause form while paused")
	}
}

func TestAdmin_historyErrorKeepsControls(t *testing.T) {
	fm := &fakeMaint{active: pausedWindow(), recentErr: errors.New("db down")}
	_, h := newAdminServer(fm)
	resp, body := adminGet(h, "/admin", true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(body, "pause history could not be read") || !strings.Contains(body, `action="/admin/resume"`) {
		t.Error("history failure should leave resume usable and say why the table is missing")
	}
}

func TestBanner_absentOnStatusPages(t *testing.T) {
	_, h := newAdminServer(&fakeMaint{active: pausedWindow()})
	_, body := adminGet(h, "/status", false)
	if strings.Contains(body, "data-maintenance-banner") {
		t.Error("/status must not carry the maintenance banner")
	}
	if strings.Contains(body, "cluster upgrade") {
		t.Error("/status must not leak the pause reason")
	}
}

func TestBanner_hiddenOncePastUntil(t *testing.T) {
	w := pausedWindow()
	w.Until = adminNow.Add(-time.Second)
	_, h := newAdminServer(&fakeMaint{active: w})
	_, body := adminGet(h, "/admin", true)
	if strings.Contains(body, "data-maintenance-banner") {
		t.Error("a window past its Until no longer pauses anything; no banner")
	}
	if !strings.Contains(body, `data-admin-state="running"`) {
		t.Error("a window past its Until should show the idle state")
	}
}

func TestBanner_usesConfiguredLabel(t *testing.T) {
	srv, h := newAdminServer(&fakeMaint{active: pausedWindow()})
	_, body := adminGet(h, "/admin", true)
	if !strings.Contains(body, "Monitoring paused</span>") {
		t.Error("without a label the banner says Monitoring paused")
	}

	srv.SetMaintenanceLabel("tc-talos <b>monitoring</b>")
	_, body = adminGet(h, "/admin", true)
	if !strings.Contains(body, "tc-talos &lt;b&gt;monitoring&lt;/b&gt; paused</span>") {
		t.Errorf("banner should carry the escaped label; body:\n%s", body)
	}
	if strings.Contains(body, "Monitoring paused") {
		t.Error("the label replaces the default subject")
	}
}
