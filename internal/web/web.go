// Package web serves the read-only UI, k8s probe endpoints, and the
// Prometheus metrics endpoint. Templates (templ-generated Go), static
// assets, and Tailwind output CSS are embedded via embed.FS.
package web

import (
	"context"
	"embed"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	networkingv1 "k8s.io/api/networking/v1"

	"github.com/toggle-corp/toggle-monitor/internal/config"
	"github.com/toggle-corp/toggle-monitor/internal/merger"
	"github.com/toggle-corp/toggle-monitor/internal/store"
	"github.com/toggle-corp/toggle-monitor/internal/web/templates"
)

// StaticAssets holds the embedded static asset tree (CSS and any other
// small static files). Tailwind compiles into static/css/app.css.
//
//go:embed all:static
var StaticAssets embed.FS

// PageSizes carries the per-listing default + the per_page cap.
// Production wires these from config.UI; tests pass small defaults.
type PageSizes struct {
	HomepageAlerts   int
	MonitorListing   int
	MonitorHistory   int
	DiscoveryListing int
	MaxPerPage       int
}

// DefaultPageSizes is used when a Server is constructed without an
// explicit PageSizes (tests, mostly). Mirrors the schema's
// suggested values.
var DefaultPageSizes = PageSizes{
	HomepageAlerts:   20,
	MonitorListing:   50,
	MonitorHistory:   50,
	DiscoveryListing: 50,
	MaxPerPage:       200,
}

// Server wires the HTTP surface for the read-only UI plus the
// k8s probe endpoints.
type Server struct {
	repo             *store.Repo
	log              *slog.Logger
	metrics          http.Handler // /metrics handler; nil → endpoint is omitted
	pageSizes        PageSizes
	mapping          MappingHealthReader
	missingParents   MissingParentReader
	configLookup     ConfigLookup
	cascadeSource    CascadeSource
	annotationIssues AnnotationIssueReader
	statusConfigs    []*templates.StatusConfig
	statusBySlug     map[string]*templates.StatusConfig
	discoveryStatus  templates.DiscoveryStatus
	customRoutes     []customRoute
	ready            atomic.Bool

	// maint is the global maintenance pause; nil hides every trace of
	// it and disables /admin.
	maint MaintenanceManager
	// maintLabel names what a pause stops in the banner; empty means
	// the default.
	maintLabel string
	// admin holds the /admin Basic Auth digests; zero disables /admin.
	admin adminAuth
	// csrfKey signs /admin form tokens; random per process.
	csrfKey     []byte
	crossOrigin *http.CrossOriginProtection
	now         func() time.Time
}

// customRoute is an externally-registered handler installed on the mux
// at Routes() build time. Patterns follow go 1.22 ServeMux syntax
// (e.g. "POST /webhooks/alertmanager"), so a route may be method- or
// host-scoped without web.Server knowing what the caller is mounting.
type customRoute struct {
	Pattern string
	Handler http.Handler
}

// RegisterRoute installs an external handler onto the mux. Must be
// called before Routes() so the registration lands on the mux that
// the HTTP listener serves. Patterns follow go 1.22 ServeMux syntax
// — most callers will want the explicit method gate ("POST /…") so
// the handler doesn't catch GETs by mistake.
//
// The seam exists so lifecycle wiring (e.g. internal/alertmanager,
// ADR-0005) can plumb its own handler in without web.Server needing
// to import the consumer package.
func (s *Server) RegisterRoute(pattern string, h http.Handler) {
	s.customRoutes = append(s.customRoutes, customRoute{Pattern: pattern, Handler: h})
}

// ConfigLookup returns the effective runtime config for a monitor (the
// fields that aren't carried on store.MonitorRow — interval, timeout,
// retries, mentions, etc.). Production wires the live scheduler plan
// source so static + kube monitors render identically; tests can
// supply a fake or omit it entirely (the detail page falls back to
// just the store-side spec).
type ConfigLookup interface {
	ConfigFor(slug string) (templates.MonitorConfig, bool)
}

// MappingHealthReader exposes the userMapping validator's current
// snapshot to the UI. Production wires slack.UserMappingValidator;
// tests can pass nil or a fake.
type MappingHealthReader interface {
	Snapshot() (entries []MappingEntry, lastRun time.Time)
}

// MissingParentReader exposes the scheduler's in-memory record of
// dependsOn references that didn't resolve to a known monitor.
// Production wires *scheduler.Scheduler; tests can pass nil or a
// fake.
type MissingParentReader interface {
	MissingParents() []MissingParent
}

// MissingParent mirrors scheduler.MissingParent — web doesn't import
// scheduler to keep the dependency arrow pointing the right way.
type MissingParent struct {
	Parent   string
	Children []string
	LastSeen time.Time
}

// MappingEntry is the slim shape the homepage panel renders. Mirrors
// slack.MappingEntryState; web doesn't import slack to keep the
// dependency arrow pointing the right way.
type MappingEntry struct {
	Slug    string
	ID      string
	OK      bool
	Reason  string
	Checked time.Time
}

// SetMappingReader plugs in the userMapping validator. When nil
// (tests), the homepage panel is suppressed.
func (s *Server) SetMappingReader(r MappingHealthReader) { s.mapping = r }

// AnnotationIssue is one rejected annotation value, flattened from the
// merger's per-monitor record so /issues can list them one line each.
// The monitor is still probing — a bad annotation degrades to the
// cascade value and never costs availability monitoring — so this is a
// misconfiguration to fix, not an outage.
type AnnotationIssue struct {
	Slug        string
	Namespace   string
	IngressName string
	Host        string
	Field       string
	Key         string
	Scope       string
	Value       string
	Reason      string
}

// AnnotationIssueReader is the seam the merger fills. Nil when kube
// auto-discovery is disabled.
type AnnotationIssueReader interface {
	AnnotationIssues() []AnnotationIssue
}

// SetAnnotationIssueReader plugs in the materializer so /issues and the
// nav badge can surface rejected annotation values.
func (s *Server) SetAnnotationIssueReader(r AnnotationIssueReader) { s.annotationIssues = r }

// SetMissingParentReader plugs in the scheduler so /issues can list
// dependsOn references that didn't resolve to a known monitor.
func (s *Server) SetMissingParentReader(r MissingParentReader) { s.missingParents = r }

// SetStatusConfigs wires the public status pages' selector configs.
// Empty (or nil) keeps /status at the empty placeholder. Callers
// must ensure slugs are unique; lifecycle relies on config-load
// validation for that.
func (s *Server) SetStatusConfigs(cs []*templates.StatusConfig) {
	s.statusConfigs = cs
	s.statusBySlug = make(map[string]*templates.StatusConfig, len(cs))
	for _, c := range cs {
		s.statusBySlug[c.Slug] = c
	}
}

// SetPageSizes overrides the per-listing default page sizes (called
// by lifecycle after the config is loaded).
func (s *Server) SetPageSizes(ps PageSizes) { s.pageSizes = ps }

// SetDiscoveryStatus tells the /discovery page whether kube
// auto-discovery is enabled (and at what cadence) so the empty state
// can explain why no rows are showing.
func (s *Server) SetDiscoveryStatus(d templates.DiscoveryStatus) { s.discoveryStatus = d }

// SetConfigLookup plugs in the runtime-config view (the live
// scheduler.Plan, shaped for the UI). When nil, the monitor detail
// page renders the store-side spec only.
func (s *Server) SetConfigLookup(c ConfigLookup) { s.configLookup = c }

// CascadeSource is the seam the discovery detail page uses to
// re-run the kube.match cascade live against the current informer
// cache + loaded config. Two methods:
//
//   - GetIngress fetches one Ingress from the kube informer cache.
//     Returns ErrIngressNotInCascadeSource when the cache has no row
//     for (ns, name) — typical when the Ingress has been deleted but
//     the discovery_snapshot row hasn't been pruned yet, in which
//     case the handler renders the persisted-only fallback banner.
//   - MatchRules returns the currently-loaded kube.match[] tree.
//     stakater/reloader restarts the pod on ConfigMap change, so
//     this value is effectively immutable at process lifetime; the
//     interface returns by value so a future hot-reload could swap
//     without locking on the read path.
//
// Wired only when cfg.Kube != nil. nil = kube disabled; the handler
// falls through to the existing "auto-discovery is disabled" path.
//   - ResolveEnv returns the annotation environment for a namespace —
//     the Namespace annotations plus the rosters an annotation value is
//     validated against — so the live recompute sees exactly the inputs
//     the daemon's materializer would.
type CascadeSource interface {
	GetIngress(namespace, name string) (*networkingv1.Ingress, error)
	MatchRules() []config.KubeMatchRule
	ResolveEnv(namespace string) merger.Env
}

// ErrIngressNotInCascadeSource signals "the live cache has no Ingress
// at (ns, name)" — either the ingress has been deleted from the
// cluster or the informer hasn't seen it yet. The discovery detail
// handler turns this into a persisted-only fallback render.
var ErrIngressNotInCascadeSource = errors.New("ingress not in cascade source")

// SetCascadeSource plugs in the kube-side live recompute seam. When
// nil (kube disabled, or tests), the discovery detail page renders
// only the persisted snapshot row + monitor link.
func (s *Server) SetCascadeSource(c CascadeSource) { s.cascadeSource = c }

// New constructs a Server. Call MarkReady once the DB is connected and
// the config has loaded so /readyz starts returning 200.
func New(repo *store.Repo, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{
		repo:        repo,
		log:         log,
		pageSizes:   DefaultPageSizes,
		csrfKey:     newCSRFKey(),
		crossOrigin: http.NewCrossOriginProtection(),
		now:         time.Now,
	}
}

// SetMetricsHandler wires the Prometheus exposition handler. When set,
// /metrics is exposed; when nil (the default in tests that don't care
// about metrics), the endpoint is omitted.
func (s *Server) SetMetricsHandler(h http.Handler) { s.metrics = h }

// MarkReady flips /readyz from 503 to 200. Idempotent.
func (s *Server) MarkReady() { s.ready.Store(true) }

// Routes returns the http.Handler exposing the documented routes.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !s.ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("not ready"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready"))
	})

	staticFS, _ := fs.Sub(StaticAssets, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))
	// Browsers request /favicon.ico on their own, regardless of the
	// <link> tags, so the root path serves the same embedded file
	// instead of logging a 404 per tab.
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, staticFS, "favicon.ico")
	})

	if s.metrics != nil {
		mux.Handle("GET /metrics", s.metrics)
	}

	mux.HandleFunc("GET /{$}", s.navWrap(s.handleHomepage))
	mux.HandleFunc("GET /monitors", s.navWrap(s.handleMonitorsListing))
	mux.HandleFunc("GET /monitor/{slug}", s.navWrap(s.handleMonitorDetail))
	mux.HandleFunc("GET /issues", s.navWrap(s.handleIssues))
	mux.HandleFunc("GET /status", s.navWrap(s.handleStatusIndex))
	mux.HandleFunc("GET /status/{slug}", s.navWrap(s.handleStatusBySlug))
	mux.HandleFunc("GET /discovery", s.navWrap(s.handleDiscoveryListing))
	mux.HandleFunc("GET /discovery/{ns}/{name}/{host}", s.navWrap(s.handleDiscoveryDetail))
	mux.HandleFunc("GET /alerts", s.navWrap(s.handleAMAlertsListing))
	mux.HandleFunc("GET /alert/{id}", s.navWrap(s.handleAMAlertDetail))

	// /admin (ADR-0020). Every /admin path goes through adminGate, so
	// with admin disabled each one is a 404, whatever the method.
	mux.Handle("GET /admin", s.adminGate(s.navWrap(s.handleAdmin)))
	mux.Handle("POST /admin/pause", s.adminWrite(s.handleAdminPause))
	mux.Handle("POST /admin/extend", s.adminWrite(s.handleAdminExtend))
	mux.Handle("POST /admin/resume", s.adminWrite(s.handleAdminResume))
	mux.Handle("/admin", s.adminGate(http.NotFoundHandler()))
	mux.Handle("/admin/", s.adminGate(http.NotFoundHandler()))

	// Externally-registered routes (e.g. the Alertmanager webhook
	// handler wired in by lifecycle). Registered last so any future
	// built-in route always wins on a pattern collision — the operator
	// gets a clear runtime panic ("multiple registrations for …") at
	// boot rather than a silent override.
	for _, r := range s.customRoutes {
		mux.Handle(r.Pattern, r.Handler)
	}

	return mux
}

func (s *Server) handleHomepage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	stats, err := s.repo.HomepageStats(ctx)
	if err != nil {
		s.renderDBUnavailable(ctx, w, err)
		return
	}
	page, perPage := s.pagination(r, s.pageSizes.HomepageAlerts)
	alerts, err := s.repo.ListLatestAlerts(ctx, perPage, (page-1)*perPage)
	if err != nil {
		s.renderDBUnavailable(ctx, w, err)
		return
	}
	var mapping templates.MappingHealth
	if s.mapping != nil {
		entries, lastRun := s.mapping.Snapshot()
		mapping.LastRun = lastRun
		for _, e := range entries {
			if !e.OK {
				mapping.Invalid = append(mapping.Invalid, templates.MappingEntry{
					Slug: e.Slug, ID: e.ID, Reason: e.Reason, Checked: e.Checked,
				})
			}
		}
	}
	last := s.lastMaintenance(ctx, s.now())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = templates.Homepage(stats, alerts, page, perPage, mapping, last).Render(ctx, w)
}

func (s *Server) handleMonitorsListing(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	page, perPage := s.pagination(r, s.pageSizes.MonitorListing)
	archived := normalizeArchivedFilter(r.URL.Query().Get("archived"))
	pageSlug := r.URL.Query().Get("status_page")
	sectionIdx := -1
	if pageSlug != "" {
		if v := r.URL.Query().Get("section"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				sectionIdx = n
			}
		}
	}
	tags := nonEmpty(r.URL.Query()["tag"])
	filter := templates.MonitorsFilter{
		Search:   r.URL.Query().Get("q"),
		Status:   r.URL.Query().Get("status"),
		SSL:      r.URL.Query().Get("ssl"),
		Page:     pageSlug,
		Section:  sectionIdx,
		Sort:     normalizeSortKey(r.URL.Query().Get("sort")),
		SortDesc: r.URL.Query().Get("dir") == "desc",
		Archived: archived,
		Tags:     tags,
	}
	distinctTags, err := s.repo.DistinctTags(ctx)
	if err != nil {
		s.renderDBUnavailable(ctx, w, err)
		return
	}
	// Page/section filter: resolve to a slug whitelist by evaluating
	// predicates against active monitors, then pass to the DB as a
	// slug-IN filter so the rest of the listing (status / search / SSL
	// / pagination / sort) keeps working.
	var slugFilter []string
	if pageSlug != "" {
		cfg, ok := s.statusBySlug[pageSlug]
		if !ok {
			http.NotFound(w, r)
			return
		}
		active, err := s.repo.ListActiveMonitors(ctx)
		if err != nil {
			s.renderDBUnavailable(ctx, w, err)
			return
		}
		slugFilter = collectMonitorSlugsForPage(cfg, active, sectionIdx)
		if len(slugFilter) == 0 {
			// No monitor matches the page/section — short-circuit to an
			// empty listing without touching the DB again.
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_ = templates.MonitorsPage(store.MonitorListing{}, filter, s.statusConfigs, distinctTags, page, perPage).Render(ctx, w)
			return
		}
	}
	listing, err := s.repo.ListMonitors(ctx, store.ListMonitorsOpts{
		Search:   filter.Search,
		Status:   filter.Status,
		SSL:      filter.SSL,
		Slugs:    slugFilter,
		Tags:     filter.Tags,
		Archived: archived,
		Sort:     filter.Sort,
		SortDesc: filter.SortDesc,
		Limit:    perPage,
		Offset:   (page - 1) * perPage,
	})
	if err != nil {
		s.renderDBUnavailable(ctx, w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = templates.MonitorsPage(listing, filter, s.statusConfigs, distinctTags, page, perPage).Render(ctx, w)
}

// collectMonitorSlugsForPage evaluates pageCfg's section predicates
// against the active-monitors set and returns the deduped slug list.
// When sectionIdx is in range, only that section is considered;
// otherwise every section on the page contributes.
func collectMonitorSlugsForPage(pageCfg *templates.StatusConfig, active []store.MonitorRow, sectionIdx int) []string {
	if pageCfg == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(active))
	for _, m := range active {
		tagSet := templates.StatusTagSet(m.Tags)
		host := monitorHost(m.URL)
		if sectionIdx >= 0 && sectionIdx < len(pageCfg.Sections) {
			if pageCfg.Sections[sectionIdx].Match.Matches(tagSet, host) {
				seen[m.Slug] = struct{}{}
			}
			continue
		}
		for _, sec := range pageCfg.Sections {
			if sec.Match.Matches(tagSet, host) {
				seen[m.Slug] = struct{}{}
				break
			}
		}
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	return out
}

// computeStatusPageStats produces one StatusPageStats per configured
// status page — Total/Up/Down/Paused/SSL-expiring/SSL-skipped (deduped
// across the page's sections). Delegates per-page computation to
// statsForPage so the /status/<slug> detail handler can call the
// single-page form directly.
func computeStatusPageStats(cfgs []*templates.StatusConfig, active []store.MonitorRow) []templates.StatusPageStats {
	out := make([]templates.StatusPageStats, 0, len(cfgs))
	for _, cfg := range cfgs {
		out = append(out, statsForPage(cfg, active))
	}
	return out
}

// monitorHost extracts the bare host from a monitor URL — no scheme,
// no port, no path. Mirrors the hostFromURL helper inside templates so
// the web layer can build a tag-set + host pair without touching the
// templates package's helpers (which aren't exported here).
func monitorHost(s string) string {
	// Strip scheme if present.
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	if i := strings.LastIndex(s, ":"); i >= 0 {
		s = s[:i]
	}
	return s
}

// navWrap injects per-request NavMeta (the issue count, the active
// nav section, the admin link and the active maintenance pause) into
// ctx so the Layout can render the nav and the maintenance banner
// without each handler having to compute them. Every UI route goes
// through it, including /status, which renders inside the same
// operator layout.
func (s *Server) navWrap(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		meta := templates.NavMeta{
			IssueCount:   s.issueCount(r.Context()),
			Active:       templates.NavSection(r.URL.Path),
			AdminEnabled: s.adminEnabled(),
			Maintenance:  s.maintenanceNotice(s.now()),
		}
		h(w, r.WithContext(templates.WithNav(r.Context(), meta)))
	}
}

// issueCount sums every issue source the /issues page surfaces: failed
// Slack mapping entries, kube-invalid discovery rows (one COUNT query),
// unresolved dependsOn parents, and rejected annotation values. All but
// the discovery rows are in-memory and free. DB errors are swallowed so
// the nav still renders the in-memory counts when Postgres is sick.
func (s *Server) issueCount(ctx context.Context) int {
	count := 0
	if s.mapping != nil {
		entries, _ := s.mapping.Snapshot()
		for _, e := range entries {
			if !e.OK {
				count++
			}
		}
	}
	if s.repo != nil {
		if n, err := s.repo.CountKubeInvalid(ctx); err == nil {
			count += n
		}
	}
	if s.missingParents != nil {
		count += len(s.missingParents.MissingParents())
	}
	if s.annotationIssues != nil {
		count += len(s.annotationIssues.AnnotationIssues())
	}
	return count
}

// handleStatusIndex renders /status — a directory tile per
// configured status page, in config-file order (operators control the
// surface by ordering the YAML), each carrying the page's at-a-glance
// rollup.
func (s *Server) handleStatusIndex(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var entries []templates.StatusPageStats
	if len(s.statusConfigs) > 0 {
		monitors, err := s.repo.ListActiveMonitors(ctx)
		if err != nil {
			s.renderDBUnavailable(ctx, w, err)
			return
		}
		entries = computeStatusPageStats(s.statusConfigs, monitors)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = templates.StatusIndexPage(entries, s.maintenanceUntil(s.now())).Render(ctx, w)
}

// handleStatusBySlug renders one configured status page at
// /status/<slug>. Unknown slugs 404 (no DB hit).
func (s *Server) handleStatusBySlug(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	slug := r.PathValue("slug")
	if !validSlugForURL(slug) {
		http.NotFound(w, r)
		return
	}
	cfg, ok := s.statusBySlug[slug]
	if !ok {
		http.NotFound(w, r)
		return
	}
	monitors, err := s.repo.ListActiveMonitors(ctx)
	if err != nil {
		s.renderDBUnavailable(ctx, w, err)
		return
	}
	sections := templates.BuildStatusSections(cfg, monitors)
	stats := statsForPage(cfg, monitors)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = templates.StatusPage(cfg, sections, stats, s.maintenanceUntil(s.now())).Render(ctx, w)
}

// statsForPage computes a single StatusPageStats for cfg — same metric
// vocabulary as computeStatusPageStats but for one page only.
func statsForPage(cfg *templates.StatusConfig, active []store.MonitorRow) templates.StatusPageStats {
	stat := templates.StatusPageStats{
		Slug:         cfg.Slug,
		FriendlyName: cfg.FriendlyName,
		Description:  cfg.Description,
		LogoURL:      cfg.LogoURL,
		Color:        cfg.Color,
	}
	seen := make(map[string]struct{})
	for _, m := range active {
		tagSet := templates.StatusTagSet(m.Tags)
		host := monitorHost(m.URL)
		if !cfg.PageMatches(tagSet, host) {
			continue
		}
		if _, dup := seen[m.Slug]; dup {
			continue
		}
		seen[m.Slug] = struct{}{}
		stat.Total++
		switch string(m.Status) {
		case "up":
			stat.Up++
		case "down":
			stat.Down++
		case "temporary-paused":
			stat.TemporaryPaused++
		}
		if m.SSLStatus != nil {
			switch string(*m.SSLStatus) {
			case "ssl-expiring":
				stat.SSLExpiring++
				if m.SSLExpiresAt != nil && m.SSLExpiresAt.Before(time.Now()) {
					stat.SSLExpired++
				}
			case "ssl-skipped":
				stat.SSLSkipped++
			}
		}
	}
	return stat
}

func (s *Server) handleIssues(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rows, err := s.repo.ListDiscoverySnapshot(ctx)
	if err != nil {
		s.renderDBUnavailable(ctx, w, err)
		return
	}
	var invalidDiscovery, ignoredDiscovery []store.DiscoverySnapshotRow
	for _, row := range rows {
		switch row.Status {
		case "kube-invalid":
			invalidDiscovery = append(invalidDiscovery, row)
		case "kube-ignored":
			ignoredDiscovery = append(ignoredDiscovery, row)
		}
	}
	ignoredTotal := len(ignoredDiscovery)
	if ignoredTotal > templates.IgnoredPreviewMax {
		ignoredDiscovery = ignoredDiscovery[:templates.IgnoredPreviewMax]
	}
	var mapping templates.MappingHealth
	if s.mapping != nil {
		entries, lastRun := s.mapping.Snapshot()
		mapping.LastRun = lastRun
		for _, e := range entries {
			if !e.OK {
				mapping.Invalid = append(mapping.Invalid, templates.MappingEntry{
					Slug: e.Slug, ID: e.ID, Reason: e.Reason, Checked: e.Checked,
				})
			}
		}
	}
	var missing []templates.MissingParent
	if s.missingParents != nil {
		for _, mp := range s.missingParents.MissingParents() {
			missing = append(missing, templates.MissingParent{
				Parent: mp.Parent, Children: mp.Children, LastSeen: mp.LastSeen,
			})
		}
	}
	var annotations []templates.AnnotationIssue
	if s.annotationIssues != nil {
		for _, ai := range s.annotationIssues.AnnotationIssues() {
			annotations = append(annotations, templates.AnnotationIssue{
				Slug: ai.Slug, Namespace: ai.Namespace, IngressName: ai.IngressName,
				Host: ai.Host, Field: ai.Field, Key: ai.Key, Scope: ai.Scope,
				Value: ai.Value, Reason: ai.Reason,
			})
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = templates.IssuesPage(templates.IssuesView{
		Mapping:          mapping,
		InvalidDiscovery: invalidDiscovery,
		IgnoredDiscovery: ignoredDiscovery,
		IgnoredTotal:     ignoredTotal,
		MissingParents:   missing,
		Annotations:      annotations,
	}).Render(ctx, w)
}

func (s *Server) handleDiscoveryListing(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rows, err := s.repo.ListDiscoverySnapshot(ctx)
	if err != nil {
		s.renderDBUnavailable(ctx, w, err)
		return
	}
	filter := templates.DiscoveryFilter{
		Namespace: strings.TrimSpace(r.URL.Query().Get("ns")),
		Status:    strings.TrimSpace(r.URL.Query().Get("status")),
	}
	rows = filterDiscoveryRows(rows, filter)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = templates.DiscoveryListing(rows, filter, s.discoveryStatus).Render(ctx, w)
}

// filterDiscoveryRows keeps the snapshot rows the operator asked for.
// Namespace supports the same path.Match-style globs as
// kube.match[].when.namespace; empty values mean "any".
func filterDiscoveryRows(rows []store.DiscoverySnapshotRow, f templates.DiscoveryFilter) []store.DiscoverySnapshotRow {
	if f.Namespace == "" && f.Status == "" {
		return rows
	}
	out := rows[:0:0]
	for _, r := range rows {
		if f.Status != "" && r.Status != f.Status {
			continue
		}
		if f.Namespace != "" && !matchNamespaceGlob(f.Namespace, r.Namespace) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// matchNamespaceGlob mirrors the merger.matchGlob semantics so the
// /discovery filter behaves identically to the kube.match[] rules:
// `*` matches any run of non-`/` characters via path.Match.
func matchNamespaceGlob(pattern, value string) bool {
	if pattern == value {
		return true
	}
	ok, err := path.Match(pattern, value)
	if err != nil {
		return false
	}
	return ok
}

func (s *Server) handleDiscoveryDetail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ns := r.PathValue("ns")
	name := r.PathValue("name")
	host := r.PathValue("host")
	rows, err := s.repo.ListDiscoverySnapshot(ctx)
	if err != nil {
		s.renderDBUnavailable(ctx, w, err)
		return
	}
	var row *store.DiscoverySnapshotRow
	for i := range rows {
		if rows[i].Namespace == ns && rows[i].IngressName == name && rows[i].Host == host {
			row = &rows[i]
			break
		}
	}
	if row == nil {
		http.NotFound(w, r)
		return
	}

	view := templates.DiscoveryDetailView{Row: *row, Outcome: templates.DiscoveryOutcomeDisabled}
	if s.cascadeSource != nil {
		ing, ierr := s.cascadeSource.GetIngress(ns, name)
		switch {
		case errors.Is(ierr, ErrIngressNotInCascadeSource):
			view.Outcome = templates.DiscoveryOutcomeStale
		case ierr != nil:
			s.log.Warn("cascade ingress lookup", "ns", ns, "name", name, "error", ierr)
			view.Outcome = templates.DiscoveryOutcomeStale
		default:
			templates.PopulateCascadeView(&view, s.cascadeSource.MatchRules(), ing, host, s.cascadeSource.ResolveEnv(ns))
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = templates.DiscoveryDetail(view).Render(ctx, w)
}

// pagination resolves the requested page + per-page from the URL,
// clamping per_page to [1, MaxPerPage].
func (s *Server) pagination(r *http.Request, defPer int) (page, perPage int) {
	page = 1
	if v := r.URL.Query().Get("page"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			page = n
		}
	}
	perPage = defPer
	if v := r.URL.Query().Get("per_page"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			perPage = n
		}
	}
	if limit := s.pageSizes.MaxPerPage; limit > 0 && perPage > limit {
		perPage = limit
	}
	return page, perPage
}

func (s *Server) handleMonitorDetail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	slug := r.PathValue("slug")
	if !validSlugForURL(slug) {
		http.NotFound(w, r)
		return
	}

	m, err := s.repo.GetMonitor(ctx, slug)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		s.renderDBUnavailable(ctx, w, err)
		return
	}

	// When the monitor is temporary-paused, surface which parent(s)
	// are currently keeping it gated.
	var gatingParents []string
	if m.Status == "temporary-paused" && len(m.DependsOn) > 0 {
		for _, dep := range m.DependsOn {
			p, perr := s.repo.GetMonitor(ctx, dep)
			if perr == nil && p.Status.HoldsChildren() {
				gatingParents = append(gatingParents, dep)
			}
		}
	}

	page, perPage := s.pagination(r, s.pageSizes.MonitorHistory)
	events, err := s.repo.ListAlertsForMonitor(ctx, slug, perPage, (page-1)*perPage)
	if err != nil {
		s.renderDBUnavailable(ctx, w, err)
		return
	}
	history := templates.AlertHistory{
		Items:   events.Items,
		Page:    page,
		PerPage: perPage,
		Total:   events.Total,
	}
	var cfg *templates.MonitorConfig
	if s.configLookup != nil {
		if c, ok := s.configLookup.ConfigFor(slug); ok {
			cfg = &c
		}
	}
	// "Appears on" backlinks — evaluate every status page's match tree
	// against this monitor's tag set + host. Config order is preserved
	// so the page header order on / matches the order shown here.
	// Archived monitors don't appear on any status page (the listing
	// query filters them out), so skip the evaluation entirely; the
	// match tree would otherwise still return true on tags/host alone.
	var appearsOn []templates.AppearsOnEntry
	if !m.Archived && len(s.statusConfigs) > 0 {
		tagSet := templates.StatusTagSet(m.Tags)
		host := monitorHost(m.URL)
		for _, cfgPage := range s.statusConfigs {
			if cfgPage.PageMatches(tagSet, host) {
				appearsOn = append(appearsOn, templates.AppearsOnEntry{
					FriendlyName: cfgPage.FriendlyName,
					Slug:         cfgPage.Slug,
					Color:        cfgPage.Color,
				})
			}
		}
	}
	// Kube-source monitors carry a backlink to their discovery detail
	// page (`/discovery/{ns}/{name}/{host}`) so the operator can ask
	// "why does this monitor have these settings?" without grepping
	// the discovery listing. Static monitors skip the lookup entirely.
	var discoveredFrom *templates.DiscoveredFrom
	if m.Source == store.SourceKube {
		row, derr := s.repo.FindDiscoveryByMonitorSlug(ctx, slug)
		if derr == nil {
			discoveredFrom = &templates.DiscoveredFrom{
				Namespace:   row.Namespace,
				IngressName: row.IngressName,
				Host:        row.Host,
			}
		} else if !errors.Is(derr, store.ErrNotFound) {
			s.log.Warn("discovery backlink lookup", "slug", slug, "error", derr)
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = templates.MonitorDetail(m, cfg, gatingParents, history, appearsOn, discoveredFrom).Render(ctx, w)
}

// renderDBUnavailable serves a 503 with the friendly fallback page.
func (s *Server) renderDBUnavailable(ctx context.Context, w http.ResponseWriter, err error) {
	s.log.Warn("db unavailable during UI request", "error", err)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = templates.DBUnavailable().Render(ctx, w)
}

// normalizeSortKey filters the `?sort=` query parameter against the
// store's whitelist. Unknown keys collapse to "" so the listing falls
// back to the default order rather than 500-ing or running an
// attacker-supplied ORDER BY.
func normalizeSortKey(raw string) string {
	if raw == "" {
		return ""
	}
	for _, k := range store.ListSortKeys {
		if raw == k {
			return raw
		}
	}
	return ""
}

// nonEmpty returns vals with empty strings removed, preserving order.
// Used to filter repeated query-string values (e.g., ?tag=&tag=foo)
// down to the actual selections.
func nonEmpty(vals []string) []string {
	if len(vals) == 0 {
		return nil
	}
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// normalizeArchivedFilter coerces the `?archived=` query parameter to
// one of the values store.ListMonitorsOpts.Archived understands. Empty
// and unknown values collapse to "" (active-only) so a typo never
// silently exposes archived rows.
func normalizeArchivedFilter(raw string) string {
	switch raw {
	case "active", "archived", "any":
		return raw
	default:
		return ""
	}
}

// validSlugForURL is a defensive sanity check on the slug arriving via
// the URL path. It's not the canonical validator (slug.Validate has
// that role), but it cheaply rejects obviously malformed URLs without
// touching the DB.
func validSlugForURL(s string) bool {
	if s == "" || len(s) > 255 {
		return false
	}
	// No directory traversal or other path-like characters.
	if strings.ContainsAny(s, "/\\?#") {
		return false
	}
	return true
}
