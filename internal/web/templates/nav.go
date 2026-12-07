package templates

import (
	"context"
	"strings"
	"time"
)

// NavMeta is the per-request nav-bar state: the total count of open
// issues, which top-level section the request lands in, whether the
// admin link shows, and the active maintenance pause. The web Server
// stuffs it into ctx for operator routes; Layout reads it back out when
// rendering the nav and the maintenance banner.
type NavMeta struct {
	IssueCount int
	// Active is the href of the current section ("/monitors"), matched
	// against the nav links to mark one current. Empty for requests
	// outside the operator nav.
	Active string
	// AdminEnabled shows the Admin nav link.
	AdminEnabled bool
	// Maintenance is the active pause, nil when monitoring runs.
	Maintenance *MaintenanceNotice
}

// MaintenanceNotice is what the maintenance banner shows while a pause
// is active (ADR-0020).
type MaintenanceNotice struct {
	// Label names what is paused ("tc-talos monitoring"). Empty means
	// DefaultMaintenanceLabel.
	Label  string
	Until  time.Time
	Reason string
	HoldAM bool
}

// DefaultMaintenanceLabel is the banner's subject when no label is
// configured.
const DefaultMaintenanceLabel = "Monitoring"

// DisplayLabel returns the trimmed label, or DefaultMaintenanceLabel
// when it is blank.
func (m MaintenanceNotice) DisplayLabel() string {
	if l := strings.TrimSpace(m.Label); l != "" {
		return l
	}
	return DefaultMaintenanceLabel
}

// NavSection maps a request path onto the nav link that owns it, so
// /monitor/<slug> lights up "Monitors" and /alert/<id> lights up
// "Alerts". The Server's nav middleware calls it once per request.
func NavSection(path string) string {
	switch {
	case path == "/":
		return "/"
	case strings.HasPrefix(path, "/monitors"), strings.HasPrefix(path, "/monitor/"):
		return "/monitors"
	case strings.HasPrefix(path, "/status"):
		return "/status"
	case strings.HasPrefix(path, "/discovery"):
		return "/discovery"
	case strings.HasPrefix(path, "/alerts"), strings.HasPrefix(path, "/alert/"):
		return "/alerts"
	case strings.HasPrefix(path, "/issues"):
		return "/issues"
	case path == "/admin", strings.HasPrefix(path, "/admin/"):
		return "/admin"
	default:
		return ""
	}
}

type navCtxKey struct{}

// WithNav returns ctx with the given NavMeta attached. Operator
// routes call this in a middleware so every Layout-using template
// sees the same metadata.
func WithNav(ctx context.Context, m NavMeta) context.Context {
	return context.WithValue(ctx, navCtxKey{}, m)
}

// NavFromCtx fetches the NavMeta out of ctx, returning a zero
// value when none was attached (the public /status page and tests
// that bypass the middleware).
func NavFromCtx(ctx context.Context) NavMeta {
	if v, ok := ctx.Value(navCtxKey{}).(NavMeta); ok {
		return v
	}
	return NavMeta{}
}
