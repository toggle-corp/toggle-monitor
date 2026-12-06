//go:build integration

package web_test

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/maintenance"
	"github.com/toggle-corp/toggle-monitor/internal/store"
	"github.com/toggle-corp/toggle-monitor/internal/web/templates"
)

func TestHomepage_lastMaintenanceLineFor7Days(t *testing.T) {
	srv, _ := newServer(t)
	now := time.Now()
	ended := func(ago time.Duration) []maintenance.Window {
		e := now.Add(-ago)
		return []maintenance.Window{{
			ID: 1, StartedAt: e.Add(-2 * time.Hour), Until: e, EndedAt: &e,
			EndKind: maintenance.EndResumed, Reason: "storage migration",
		}}
	}

	srv.SetMaintenance(&fakeMaint{recent: ended(6 * 24 * time.Hour)})
	resp, body := get(t, srv.Routes(), "/")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("homepage status: got %d", resp.StatusCode)
	}
	for _, want := range []string{"data-last-maintenance", "Last maintenance:", "2h", "storage migration"} {
		if !strings.Contains(body, want) {
			t.Errorf("6d after the end: homepage missing %q", want)
		}
	}

	srv.SetMaintenance(&fakeMaint{recent: ended(8 * 24 * time.Hour)})
	_, body = get(t, srv.Routes(), "/")
	if strings.Contains(body, "data-last-maintenance") {
		t.Error("8d after the end: the line should be gone")
	}

	srv.SetMaintenance(nil)
	_, body = get(t, srv.Routes(), "/")
	if strings.Contains(body, "data-last-maintenance") {
		t.Error("no maintenance manager: no line")
	}
}

func TestOperatorPages_maintenanceBanner(t *testing.T) {
	srv, _ := newServer(t)
	now := time.Now()
	paused := &maintenance.Window{ID: 2, StartedAt: now, Until: now.Add(4 * time.Hour), Reason: "k8s upgrade"}
	srv.SetMaintenance(&fakeMaint{active: paused})
	h := srv.Routes()
	for _, path := range []string{"/", "/monitors", "/issues", "/discovery", "/alerts"} {
		_, body := get(t, h, path)
		if !strings.Contains(body, "data-maintenance-banner") || !strings.Contains(body, "k8s upgrade") {
			t.Errorf("%s: banner missing while paused", path)
		}
		if strings.Contains(body, "Alertmanager held") {
			t.Errorf("%s: AM is forwarding, banner must not say held", path)
		}
	}

	srv.SetMaintenance(&fakeMaint{})
	_, body := get(t, h, "/monitors")
	if strings.Contains(body, "data-maintenance-banner") {
		t.Error("banner shown while monitoring runs")
	}
}

func TestStatusPages_maintenanceState(t *testing.T) {
	srv, repo := newServer(t)
	ctx := context.Background()
	if err := repo.ReconcileMonitor(ctx, store.MonitorSpec{
		Slug: "api", FriendlyName: "API", URL: "https://api.example.test/health",
		Source: store.SourceStatic, Tags: []string{"public"},
	}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	srv.SetStatusConfigs([]*templates.StatusConfig{{
		Slug: "public", FriendlyName: "Public status",
		Sections: []templates.StatusConfigSection{{
			Title: "Public",
			Match: templates.StatusMatch{HostRegex: regexp.MustCompile(`.*\.example\.test`)},
		}},
	}})
	until := time.Now().Add(3 * time.Hour).UTC()
	srv.SetMaintenance(&fakeMaint{active: &maintenance.Window{
		ID: 3, StartedAt: time.Now(), Until: until, Reason: "secret internal reason", HoldAM: true,
	}})
	h := srv.Routes()

	for _, path := range []string{"/status/public", "/status"} {
		resp, body := get(t, h, path)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", path, resp.StatusCode)
		}
		if !strings.Contains(body, "Maintenance until") || !strings.Contains(body, until.Format("2006-01-02 15:04 UTC")) {
			t.Errorf("%s: state should read Maintenance until <time>", path)
		}
		if strings.Contains(body, "Operational") {
			t.Errorf("%s: maintenance outranks Operational", path)
		}
		if strings.Contains(body, "secret internal reason") {
			t.Errorf("%s: the pause reason must not show", path)
		}
		if strings.Contains(body, "data-maintenance-banner") {
			t.Errorf("%s: status pages carry no banner", path)
		}
	}

	srv.SetMaintenance(&fakeMaint{})
	_, body := get(t, h, "/status/public")
	if strings.Contains(body, "Maintenance until") || !strings.Contains(body, "Operational") {
		t.Error("running: status page reads Operational")
	}
}
