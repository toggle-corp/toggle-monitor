package templates

import (
	"strconv"
	"time"
)

// MaintenanceWindow is the display-side mirror of maintenance.Window.
// The active window has a nil EndedAt and an empty EndKind.
type MaintenanceWindow struct {
	ID          int64
	StartedAt   time.Time
	Until       time.Time
	EndedAt     *time.Time
	EndKind     string // "" while active, else "expired" | "resumed"
	Reason      string
	ExtendCount int
	HoldAM      bool
}

// AdminForm carries the values a rejected submission re-renders with,
// so the operator does not retype the reason.
type AdminForm struct {
	Hours       string // the checked preset ("1", "2", …)
	CustomHours string
	Reason      string
	HoldAM      bool
}

// AdminView is everything the /admin page renders.
type AdminView struct {
	Now time.Time
	// Active is the running pause, nil when monitoring runs.
	Active *MaintenanceWindow
	// Recent is the newest pauses first, the active one included.
	Recent []MaintenanceWindow
	// RecentErr replaces the history table when it could not be read.
	RecentErr string
	CSRFToken string
	// Notice confirms a completed action; Error explains a rejected one.
	Notice string
	Error  string
	// Form repopulates the pause or extend form after a rejection.
	Form AdminForm
	// MaxHours is the longest pause, and the furthest an extend may
	// push the end time from now.
	MaxHours int
	// MaxReasonLength is the longest reason the pause form accepts, in
	// characters.
	MaxReasonLength int
}

// MaintenancePresetHours are the duration presets on the pause and
// extend forms.
var MaintenancePresetHours = []int{1, 2, 4, 8, 24}

// DefaultPresetHours is the preset checked on a fresh form.
const DefaultPresetHours = "1"

// CSRFFieldName is the hidden form field carrying the CSRF token.
const CSRFFieldName = "csrf_token"

// WindowIDFieldName is the hidden extend and resume form field carrying
// the ID of the pause the form was rendered for.
const WindowIDFieldName = "window_id"

// presetChecked reports whether preset h is the checked one. A custom
// value unchecks every preset.
func (f AdminForm) presetChecked(h int) bool {
	if f.CustomHours != "" {
		return false
	}
	want := f.Hours
	if want == "" {
		want = DefaultPresetHours
	}
	return want == strconv.Itoa(h)
}

// howEnded is the history table's "how ended" word.
func (w MaintenanceWindow) howEnded() string {
	if w.EndedAt == nil {
		return "active"
	}
	return w.EndKind
}

// ran is how long the window applied: until its end, or until now for
// the active one.
func (w MaintenanceWindow) ran(now time.Time) time.Duration {
	if w.EndedAt != nil {
		return w.EndedAt.Sub(w.StartedAt)
	}
	return now.Sub(w.StartedAt)
}

// adminTableTimeLayout is the compact stamp in the history table; the
// full RFC3339 form sits in title=.
const adminTableTimeLayout = "2006-01-02 15:04"

// adminHistoryCols is the column template for the pause history table:
// started, planned until, ended, how ended, duration, reason, AM held,
// extends.
const adminHistoryCols = "1fr 1fr 1fr .6fr .6fr 2fr .45fr .45fr"
