package web

import (
	"strings"
	"testing"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/config"
	"github.com/toggle-corp/toggle-monitor/internal/maintenance"
	"github.com/toggle-corp/toggle-monitor/internal/secret"
)

// The compare runs over fixed-length digests, so inputs of any length,
// including ones longer than or prefixes of the configured values, go
// through the same path and fail cleanly.
func TestAdminAuthCheck_comparesDigests(t *testing.T) {
	s := New(nil, nil)
	s.SetAdminCredentials(config.AdminCredentials{Username: "ops", Password: secret.SecretString("s3cret-value")})
	a := s.admin
	if !a.enabled {
		t.Fatal("credentials should enable admin")
	}
	cases := []struct {
		user, pass string
		want       bool
	}{
		{"ops", "s3cret-value", true},
		{"ops", "s3cret", false},
		{"ops", "s3cret-value-and-more", false},
		{"op", "s3cret-value", false},
		{"", "", false},
		{strings.Repeat("o", 10000), strings.Repeat("s", 10000), false},
	}
	for _, tc := range cases {
		if got := a.check(tc.user, tc.pass); got != tc.want {
			t.Errorf("check(%d-byte user, %d-byte pass): got %v, want %v", len(tc.user), len(tc.pass), got, tc.want)
		}
	}
}

func TestSetAdminCredentials_disabledClears(t *testing.T) {
	s := New(nil, nil)
	s.SetAdminCredentials(config.AdminCredentials{Username: "ops", Password: secret.SecretString("pw")})
	s.SetAdminCredentials(config.AdminCredentials{})
	if s.admin.enabled {
		t.Fatal("empty credentials must disable admin")
	}
	if s.admin.check("", "") {
		t.Fatal("disabled admin must reject every pair")
	}
}

func TestRecentEndedMaintenance(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	ended := func(ago time.Duration) maintenance.Window {
		e := now.Add(-ago)
		return maintenance.Window{StartedAt: e.Add(-time.Hour), Until: e, EndedAt: &e, Reason: "r"}
	}
	active := maintenance.Window{StartedAt: now.Add(-time.Minute), Until: now.Add(time.Hour), Reason: "live"}

	if got := recentEndedMaintenance([]maintenance.Window{ended(6 * 24 * time.Hour)}, now); got == nil {
		t.Error("6d after the end: line should show")
	}
	if got := recentEndedMaintenance([]maintenance.Window{ended(8 * 24 * time.Hour)}, now); got != nil {
		t.Error("8d after the end: line should be gone")
	}
	got := recentEndedMaintenance([]maintenance.Window{active, ended(time.Hour)}, now)
	if got == nil || got.Reason != "r" {
		t.Errorf("an active window is skipped for the last ended one: got %+v", got)
	}
	if got := recentEndedMaintenance([]maintenance.Window{active}, now); got != nil {
		t.Error("no ended window: no line")
	}
}
