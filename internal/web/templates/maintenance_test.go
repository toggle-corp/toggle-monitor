package templates_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/a-h/templ"

	"github.com/toggle-corp/toggle-monitor/internal/store"
	"github.com/toggle-corp/toggle-monitor/internal/web/templates"
)

func render(t *testing.T, ctx context.Context, c templ.Component) string {
	t.Helper()
	var buf bytes.Buffer
	if err := c.Render(ctx, &buf); err != nil {
		t.Fatalf("render: %v", err)
	}
	return buf.String()
}

func statusFixture() (*templates.StatusConfig, []templates.StatusSection, templates.StatusPageStats) {
	cfg := &templates.StatusConfig{
		Slug:         "public",
		FriendlyName: "Public",
		Sections:     []templates.StatusConfigSection{{Title: "Web", Match: templates.StatusMatch{Tags: []string{"web"}}}},
	}
	monitors := []store.MonitorRow{
		{MonitorSpec: store.MonitorSpec{Slug: "api", FriendlyName: "api", URL: "https://api.example.test/health", Tags: []string{"web"}}, Status: "up"},
		{MonitorSpec: store.MonitorSpec{Slug: "www", FriendlyName: "www", URL: "https://www.example.test/", Tags: []string{"web"}}, Status: "down"},
	}
	sections := templates.BuildStatusSections(cfg, monitors)
	stats := templates.StatusPageStats{Slug: "public", FriendlyName: "Public", Total: 2, Up: 1, Down: 1}
	return cfg, sections, stats
}

func TestStatusPage_maintenanceOutranksRollup(t *testing.T) {
	cfg, sections, stats := statusFixture()
	until := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)

	body := render(t, context.Background(), templates.StatusPage(cfg, sections, stats, until))
	if !strings.Contains(body, "data-status-maintenance") || !strings.Contains(body, "Maintenance until") {
		t.Fatal("paused: header should read Maintenance until <time>")
	}
	if !strings.Contains(body, "2026-12-06 18:00 UTC") {
		t.Error("paused: header should carry the end time")
	}
	if strings.Contains(body, ">Down<") {
		t.Error("paused: Down must not show as the page state")
	}

	body = render(t, context.Background(), templates.StatusPage(cfg, sections, stats, time.Time{}))
	if strings.Contains(body, "Maintenance until") {
		t.Error("running: no maintenance state")
	}
	if !strings.Contains(body, "Down") {
		t.Error("running: rollup should read Down")
	}
}

func TestStatusIndexPage_maintenanceOnTiles(t *testing.T) {
	_, _, stats := statusFixture()
	empty := templates.StatusPageStats{Slug: "empty", FriendlyName: "Empty"}
	until := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)

	body := render(t, context.Background(), templates.StatusIndexPage([]templates.StatusPageStats{stats, empty}, until))
	if got := strings.Count(body, "data-status-maintenance"); got != 1 {
		t.Errorf("maintenance tiles: got %d, want 1 (a page with no monitors keeps No monitors)", got)
	}
	if !strings.Contains(body, "No monitors") {
		t.Error("a page with no monitors keeps No monitors")
	}
}

func TestLayout_maintenanceBanner(t *testing.T) {
	notice := &templates.MaintenanceNotice{
		Until:  time.Now().Add(3 * time.Hour),
		Reason: "cluster upgrade",
		HoldAM: true,
	}
	cases := []struct {
		name       string
		meta       templates.NavMeta
		wantBanner bool
	}{
		{"operator page while paused", templates.NavMeta{Active: "/monitors", Maintenance: notice}, true},
		{"status page while paused", templates.NavMeta{Active: "/status", Maintenance: notice}, false},
		{"operator page while running", templates.NavMeta{Active: "/monitors"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := templates.WithNav(context.Background(), tc.meta)
			body := render(t, ctx, templates.DBUnavailable())
			if got := strings.Contains(body, "data-maintenance-banner"); got != tc.wantBanner {
				t.Fatalf("banner: got %v, want %v", got, tc.wantBanner)
			}
			if !tc.wantBanner {
				return
			}
			for _, want := range []string{"Monitoring paused", "until", "(in 2h)", ": <span data-maintenance-reason", "cluster upgrade", "Alertmanager held"} {
				if !strings.Contains(body, want) {
					t.Errorf("banner missing %q", want)
				}
			}
		})
	}
}

func TestLayout_maintenanceBannerWithoutAMHold(t *testing.T) {
	ctx := templates.WithNav(context.Background(), templates.NavMeta{
		Active:      "/",
		Maintenance: &templates.MaintenanceNotice{Until: time.Now().Add(time.Hour), Reason: "r"},
	})
	body := render(t, ctx, templates.DBUnavailable())
	if strings.Contains(body, "Alertmanager held") {
		t.Error("AM is forwarding: banner must not say held")
	}
}

func TestHomepage_lastMaintenanceLine(t *testing.T) {
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	last := &templates.LastMaintenance{StartedAt: started, EndedAt: started.Add(150 * time.Minute), Reason: "db failover drill"}

	body := render(t, context.Background(), templates.Homepage(store.HomepageStats{}, store.LatestAlertsListing{}, 1, 20, templates.MappingHealth{}, last))
	for _, want := range []string{"data-last-maintenance", "Last maintenance:", "2026-12-01T09:00:00Z", "2h 30m", "db failover drill"} {
		if !strings.Contains(body, want) {
			t.Errorf("homepage missing %q", want)
		}
	}

	body = render(t, context.Background(), templates.Homepage(store.HomepageStats{}, store.LatestAlertsListing{}, 1, 20, templates.MappingHealth{}, nil))
	if strings.Contains(body, "data-last-maintenance") {
		t.Error("no last maintenance: no line")
	}
}
