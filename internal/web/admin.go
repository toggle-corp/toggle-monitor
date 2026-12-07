package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/config"
	"github.com/toggle-corp/toggle-monitor/internal/maintenance"
	"github.com/toggle-corp/toggle-monitor/internal/web/templates"
)

// MaintenanceManager is the seam over the global maintenance pause
// (ADR-0020). Production wires *maintenance.Manager; tests pass a fake.
type MaintenanceManager interface {
	Active() (maintenance.Window, bool)
	Paused(now time.Time) bool
	Pause(ctx context.Context, d time.Duration, reason string, holdAM bool) (maintenance.Window, error)
	Extend(ctx context.Context, id int64, d time.Duration) (maintenance.Window, error)
	Resume(ctx context.Context, id int64) (maintenance.Window, error)
	Recent(ctx context.Context, n int) ([]maintenance.Window, error)
}

// SetMaintenance plugs in the maintenance pause. When nil, no page
// shows the maintenance banner or state and /admin returns 404. Pass an
// untyped nil, not a nil *maintenance.Manager.
func (s *Server) SetMaintenance(m MaintenanceManager) { s.maint = m }

// SetMaintenanceLabel sets what the maintenance banner says is paused
// ("tc-talos monitoring paused"). Empty means "Monitoring".
func (s *Server) SetMaintenanceLabel(label string) { s.maintLabel = label }

// SetAdminCredentials sets the HTTP Basic Auth pair for /admin. When
// the pair is not Enabled, every /admin route returns 404 and the nav
// hides the Admin link. Only SHA-256 digests of the pair are kept.
func (s *Server) SetAdminCredentials(c config.AdminCredentials) {
	if !c.Enabled() {
		s.admin = adminAuth{}
		return
	}
	s.admin = adminAuth{
		enabled:  true,
		userHash: sha256.Sum256([]byte(c.Username)),
		passHash: sha256.Sum256([]byte(c.Password.Reveal())),
	}
}

// adminRealm is the Basic Auth realm browsers show in the login prompt.
const adminRealm = `Basic realm="toggle-monitor admin", charset="UTF-8"`

// adminHistoryLimit is how many pauses the /admin history table lists.
const adminHistoryLimit = 20

// csrfTTL is how long a form token issued with the /admin page stays
// valid.
const csrfTTL = 12 * time.Hour

// csrfClockSkew tolerates a token issued slightly in the future.
const csrfClockSkew = time.Minute

// lastMaintenanceShownFor is how long the homepage mentions the last
// pause after it ended.
const lastMaintenanceShownFor = 7 * 24 * time.Hour

// adminAuth holds SHA-256 digests of the /admin credentials. Comparing
// fixed-length digests keeps the compare constant-time whatever the
// length of the submitted or configured values.
type adminAuth struct {
	enabled  bool
	userHash [sha256.Size]byte
	passHash [sha256.Size]byte
}

// check reports whether user and pass match. Both digests are always
// compared, so a wrong username takes as long as a wrong password.
func (a adminAuth) check(user, pass string) bool {
	u := sha256.Sum256([]byte(user))
	p := sha256.Sum256([]byte(pass))
	userOK := subtle.ConstantTimeCompare(u[:], a.userHash[:])
	passOK := subtle.ConstantTimeCompare(p[:], a.passHash[:])
	return userOK&passOK == 1
}

// adminEnabled reports whether /admin is served: credentials are set
// and a maintenance manager is wired.
func (s *Server) adminEnabled() bool { return s.admin.enabled && s.maint != nil }

// newCSRFKey returns the random per-process key CSRF tokens are signed
// with. Tokens do not survive a restart, which a 12h form lifetime
// already accepts.
func newCSRFKey() []byte {
	k := make([]byte, 32)
	_, _ = rand.Read(k) // crypto/rand.Read never returns an error
	return k
}

// csrfToken issues a form token: the issue time (Unix seconds, 8
// bytes) followed by its HMAC-SHA256 under the process key, base64url
// encoded.
func (s *Server) csrfToken(issued time.Time) string {
	var buf [8 + sha256.Size]byte
	secs := issued.Unix()
	if secs < 0 {
		secs = 0
	}
	binary.BigEndian.PutUint64(buf[:8], uint64(secs))
	mac := hmac.New(sha256.New, s.csrfKey)
	mac.Write(buf[:8])
	copy(buf[8:], mac.Sum(nil))
	return base64.RawURLEncoding.EncodeToString(buf[:])
}

// validCSRF reports whether tok was issued by this process within
// csrfTTL of now.
func (s *Server) validCSRF(tok string, now time.Time) bool {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(tok)
	if err != nil || len(raw) != 8+sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, s.csrfKey)
	mac.Write(raw[:8])
	if !hmac.Equal(raw[8:], mac.Sum(nil)) {
		return false
	}
	secs := binary.BigEndian.Uint64(raw[:8])
	if secs > math.MaxInt64 {
		return false
	}
	age := now.Sub(time.Unix(int64(secs), 0))
	return age >= -csrfClockSkew && age <= csrfTTL
}

// adminGate serves h only when admin is enabled and the request
// carries the right Basic Auth credentials. Disabled admin is a 404 so
// the route's existence is not advertised. Responses are never cached
// or framed.
func (s *Server) adminGate(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.adminEnabled() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		user, pass, ok := r.BasicAuth()
		if !ok || !s.admin.check(user, pass) {
			if ok {
				s.log.Warn("admin: authentication failed", "remote_addr", r.RemoteAddr)
			}
			w.Header().Set("WWW-Authenticate", adminRealm)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// adminWrite guards a state-changing /admin POST: Basic Auth, a
// same-origin request, and a valid CSRF token. Cross-origin and token
// failures are 403.
func (s *Server) adminWrite(h http.HandlerFunc) http.Handler {
	return s.adminGate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !sameOrigin(s.crossOrigin, r) {
			http.Error(w, "forbidden: cross-origin request", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if !s.validCSRF(r.PostFormValue(templates.CSRFFieldName), s.now()) {
			http.Error(w, "forbidden: the form has expired or is invalid; reload /admin and try again", http.StatusForbidden)
			return
		}
		s.navWrap(h)(w, r)
	}))
}

// sameOrigin reports whether r provably comes from the page's own
// origin: Sec-Fetch-Site, else Origin against Host, as checked by cop.
// cop lets through a request carrying neither header, which every
// browser form POST does carry, so that request is refused here.
func sameOrigin(cop *http.CrossOriginProtection, r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Site") == "" && r.Header.Get("Origin") == "" {
		return false
	}
	return cop.Check(r) == nil
}

// adminNotices maps the ?done= flag a successful POST redirects with
// onto the confirmation the page shows. Unknown values show nothing.
var adminNotices = map[string]string{
	"paused":   "Pause started. Monitoring is paused.",
	"extended": "Pause extended.",
	"resumed":  "Monitoring resumed.",
}

func (s *Server) handleAdmin(w http.ResponseWriter, r *http.Request) {
	s.renderAdmin(w, r, http.StatusOK, adminNotices[r.URL.Query().Get("done")], "", templates.AdminForm{})
}

func (s *Server) handleAdminPause(w http.ResponseWriter, r *http.Request) {
	form := adminFormFrom(r)
	d, msg := parseHours(form)
	if msg != "" {
		s.renderAdmin(w, r, http.StatusUnprocessableEntity, "", msg, form)
		return
	}
	if _, err := s.maint.Pause(r.Context(), d, form.Reason, form.HoldAM); err != nil {
		s.renderAdminError(w, r, err, form)
		return
	}
	http.Redirect(w, r, "/admin?done=paused", http.StatusSeeOther)
}

func (s *Server) handleAdminExtend(w http.ResponseWriter, r *http.Request) {
	form := adminFormFrom(r)
	id, ok := formWindowID(r)
	if !ok {
		s.renderAdmin(w, r, http.StatusConflict, "", pauseChangedMessage, form)
		return
	}
	d, msg := parseHours(form)
	if msg != "" {
		s.renderAdmin(w, r, http.StatusUnprocessableEntity, "", msg, form)
		return
	}
	if _, err := s.maint.Extend(r.Context(), id, d); err != nil {
		s.renderAdminError(w, r, err, form)
		return
	}
	http.Redirect(w, r, "/admin?done=extended", http.StatusSeeOther)
}

func (s *Server) handleAdminResume(w http.ResponseWriter, r *http.Request) {
	id, ok := formWindowID(r)
	if !ok {
		s.renderAdmin(w, r, http.StatusConflict, "", pauseChangedMessage, templates.AdminForm{})
		return
	}
	if _, err := s.maint.Resume(r.Context(), id); err != nil {
		s.renderAdminError(w, r, err, templates.AdminForm{})
		return
	}
	http.Redirect(w, r, "/admin?done=resumed", http.StatusSeeOther)
}

// pauseChangedMessage explains a 409: the extend or resume form was
// rendered for a pause that is no longer the active one.
const pauseChangedMessage = "The pause changed since this page loaded. Check the current state and try again."

// formWindowID reads the window ID the extend and resume forms carry:
// the pause they were rendered for. The manager acts only when it names
// the active pause (maintenance.ErrWindowChanged otherwise), so a form
// left open across an end and a new start does not act on the new
// pause. ok is false for a missing or malformed ID.
func formWindowID(r *http.Request) (id int64, ok bool) {
	id, err := strconv.ParseInt(r.PostFormValue(templates.WindowIDFieldName), 10, 64)
	return id, err == nil
}

// adminFormFrom reads the pause/extend form fields.
func adminFormFrom(r *http.Request) templates.AdminForm {
	return templates.AdminForm{
		Hours:       strings.TrimSpace(r.PostFormValue("hours")),
		CustomHours: strings.TrimSpace(r.PostFormValue("custom_hours")),
		Reason:      r.PostFormValue("reason"),
		HoldAM:      r.PostFormValue("hold_am") != "",
	}
}

// parseHours turns the form's duration into a time.Duration: the
// custom hours when set, otherwise the checked preset. Fractional
// hours are allowed. A non-empty message is the validation error to
// show.
func parseHours(f templates.AdminForm) (time.Duration, string) {
	raw := f.CustomHours
	if raw == "" {
		raw = f.Hours
	}
	if raw == "" {
		return 0, "Choose a duration."
	}
	h, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(h) || math.IsInf(h, 0) {
		return 0, "Hours must be a number."
	}
	if h <= 0 || h > maintenance.MaxDuration.Hours() {
		return 0, invalidDurationMessage
	}
	return time.Duration(h * float64(time.Hour)).Round(time.Second), ""
}

var invalidDurationMessage = "Duration must be more than 0 and at most " +
	strconv.Itoa(int(maintenance.MaxDuration.Hours())) + " hours."

// renderAdminError shows a manager error on the page: 422 for the
// validation and state errors an operator can act on, 500 otherwise.
func (s *Server) renderAdminError(w http.ResponseWriter, r *http.Request, err error, form templates.AdminForm) {
	maxH := strconv.Itoa(int(maintenance.MaxDuration.Hours()))
	var msg string
	switch {
	case errors.Is(err, maintenance.ErrInvalidDuration):
		msg = invalidDurationMessage
	case errors.Is(err, maintenance.ErrReasonRequired):
		msg = "A reason is required."
	case errors.Is(err, maintenance.ErrReasonTooLong):
		msg = "The reason must be at most " + strconv.Itoa(maintenance.MaxReasonLength) + " characters."
	case errors.Is(err, maintenance.ErrAlreadyPaused):
		msg = "A pause is already active. Extend or resume it instead."
	case errors.Is(err, maintenance.ErrNotPaused):
		msg = "No pause is active."
	case errors.Is(err, maintenance.ErrWindowChanged):
		s.renderAdmin(w, r, http.StatusConflict, "", pauseChangedMessage, form)
		return
	case errors.Is(err, maintenance.ErrAtCap):
		msg = "The pause already ends " + maxH + " hours from now, the furthest it can be extended."
	default:
		s.log.Error("admin: maintenance change failed", "path", r.URL.Path, "error", err)
		s.renderAdmin(w, r, http.StatusInternalServerError, "", "The change could not be saved. Check the logs and try again.", form)
		return
	}
	s.renderAdmin(w, r, http.StatusUnprocessableEntity, "", msg, form)
}

// renderAdmin renders /admin with the current state, a fresh CSRF
// token, and an optional notice or error.
func (s *Server) renderAdmin(w http.ResponseWriter, r *http.Request, status int, notice, errMsg string, form templates.AdminForm) {
	ctx := r.Context()
	now := s.now()
	view := templates.AdminView{
		Now:       now,
		CSRFToken: s.csrfToken(now),
		Notice:    notice,
		Error:     errMsg,
		Form:      form,
		MaxHours:  int(maintenance.MaxDuration.Hours()),

		MaxReasonLength: maintenance.MaxReasonLength,
	}
	if win, ok := s.activeMaintenance(now); ok {
		v := toTemplateWindow(win)
		view.Active = &v
	}
	recent, err := s.maint.Recent(ctx, adminHistoryLimit)
	if err != nil {
		s.log.Warn("admin: read pause history", "error", err)
		view.RecentErr = "The pause history could not be read: the database is unavailable."
	}
	for _, win := range recent {
		view.Recent = append(view.Recent, toTemplateWindow(win))
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = templates.AdminPage(view).Render(ctx, w)
}

// activeMaintenance returns the active pause while it still applies at
// now. The manager's cache can hold a window up to one tick past its
// Until; that window no longer pauses anything, so it is not shown.
func (s *Server) activeMaintenance(now time.Time) (maintenance.Window, bool) {
	if s.maint == nil {
		return maintenance.Window{}, false
	}
	win, ok := s.maint.Active()
	if !ok || !s.maint.Paused(now) {
		return maintenance.Window{}, false
	}
	return win, true
}

// maintenanceNotice is the banner payload for the active pause, nil
// when monitoring runs.
func (s *Server) maintenanceNotice(now time.Time) *templates.MaintenanceNotice {
	win, ok := s.activeMaintenance(now)
	if !ok {
		return nil
	}
	return &templates.MaintenanceNotice{Label: s.maintLabel, Until: win.Until, Reason: win.Reason, HoldAM: win.HoldAM}
}

// maintenanceUntil is the active pause's end for the status pages, the
// zero time when monitoring runs.
func (s *Server) maintenanceUntil(now time.Time) time.Time {
	win, ok := s.activeMaintenance(now)
	if !ok {
		return time.Time{}
	}
	return win.Until
}

// lastMaintenance is the homepage note about the most recent ended
// pause, nil when there is none or it ended more than
// lastMaintenanceShownFor ago. The newest two windows suffice: at most
// one is active.
func (s *Server) lastMaintenance(ctx context.Context, now time.Time) *templates.LastMaintenance {
	if s.maint == nil {
		return nil
	}
	recent, err := s.maint.Recent(ctx, 2)
	if err != nil {
		s.log.Warn("homepage: read last maintenance", "error", err)
		return nil
	}
	return recentEndedMaintenance(recent, now)
}

// recentEndedMaintenance picks the newest ended window from recent
// (newest first) when it ended within lastMaintenanceShownFor of now.
func recentEndedMaintenance(recent []maintenance.Window, now time.Time) *templates.LastMaintenance {
	for _, win := range recent {
		if win.EndedAt == nil {
			continue
		}
		if now.Sub(*win.EndedAt) > lastMaintenanceShownFor {
			return nil
		}
		return &templates.LastMaintenance{StartedAt: win.StartedAt, EndedAt: *win.EndedAt, Reason: win.Reason}
	}
	return nil
}

func toTemplateWindow(w maintenance.Window) templates.MaintenanceWindow {
	return templates.MaintenanceWindow{
		ID:          w.ID,
		StartedAt:   w.StartedAt,
		Until:       w.Until,
		EndedAt:     w.EndedAt,
		EndKind:     string(w.EndKind),
		Reason:      w.Reason,
		ExtendCount: w.ExtendCount,
		HoldAM:      w.HoldAM,
	}
}
