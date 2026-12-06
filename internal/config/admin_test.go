package config_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/toggle-corp/toggle-monitor/internal/config"
)

// adminConfig returns validMinimal with a second Slack channel
// (infra-alerts) plus the given admin block.
func adminConfig(block string) string {
	return strings.Replace(validMinimal, `      tokenEnv: SLACK_BOT_TOKEN
`, `      tokenEnv: SLACK_BOT_TOKEN
    - slug: infra-alerts
      channelId: C0456EFGH
      tokenEnv: SLACK_BOT_TOKEN
`, 1) + block
}

func TestLoad_admin_valid_succeeds(t *testing.T) {
	cfg, err := config.Load([]byte(adminConfig(`
admin:
  usernameEnv: ADMIN_USERNAME
  passwordEnv: ADMIN_PASSWORD
  announceChannels: [infra-alerts]
`)))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Admin == nil {
		t.Fatal("expected cfg.Admin to be non-nil")
	}
	if cfg.Admin.UsernameEnv != "ADMIN_USERNAME" || cfg.Admin.PasswordEnv != "ADMIN_PASSWORD" {
		t.Errorf("env names: got %+v", cfg.Admin)
	}
	if got := cfg.AdminAnnounceChannels(); !reflect.DeepEqual(got, []string{"infra-alerts"}) {
		t.Errorf("AdminAnnounceChannels: got %v", got)
	}
}

func TestLoad_admin_absentBlock_isNilAndDisabled(t *testing.T) {
	cfg, err := config.Load([]byte(adminConfig("")))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Admin != nil {
		t.Fatalf("expected nil Admin, got %+v", cfg.Admin)
	}
	if cfg.Admin.Credentials().Enabled() {
		t.Error("nil Admin must resolve to disabled credentials")
	}
	if got := cfg.AdminAnnounceChannels(); !reflect.DeepEqual(got, []string{"ops-alerts", "infra-alerts"}) {
		t.Errorf("AdminAnnounceChannels default: got %v, want every channel", got)
	}
}

func TestLoad_admin_rejectsBadEnvNames(t *testing.T) {
	cases := map[string]string{
		"missing username": "admin:\n  passwordEnv: ADMIN_PASSWORD\n",
		"missing password": "admin:\n  usernameEnv: ADMIN_USERNAME\n",
		"lowercase":        "admin:\n  usernameEnv: admin_user\n  passwordEnv: ADMIN_PASSWORD\n",
		"interpolated":     "admin:\n  usernameEnv: ADMIN_USERNAME\n  passwordEnv: ${ADMIN_PASSWORD:-hunter22}\n",
	}
	for name, block := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := config.Load([]byte(adminConfig("\n" + block)))
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), "admin.") {
				t.Errorf("error should name the admin field: %v", err)
			}
		})
	}
}

func TestLoad_admin_rejectsUnknownAnnounceChannel(t *testing.T) {
	_, err := config.Load([]byte(adminConfig(`
admin:
  usernameEnv: ADMIN_USERNAME
  passwordEnv: ADMIN_PASSWORD
  announceChannels: [infra-alerts, nope-not-real]
`)))
	if err == nil {
		t.Fatal("expected error for unknown announceChannels slug")
	}
	if !strings.Contains(err.Error(), "announceChannels") || !strings.Contains(err.Error(), "nope-not-real") {
		t.Errorf("error should name announceChannels and the slug: %v", err)
	}
}

func TestLoad_admin_rejectsDuplicateAnnounceChannel(t *testing.T) {
	_, err := config.Load([]byte(adminConfig(`
admin:
  usernameEnv: ADMIN_USERNAME
  passwordEnv: ADMIN_PASSWORD
  announceChannels: [ops-alerts, ops-alerts]
`)))
	if err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate slug error, got %v", err)
	}
}

func TestLoad_admin_rejectsUnknownKey(t *testing.T) {
	_, err := config.Load([]byte(adminConfig(`
admin:
  usernameEnv: ADMIN_USERNAME
  passwordEnv: ADMIN_PASSWORD
  password: hunter22
`)))
	if err == nil || !strings.Contains(err.Error(), `unknown key "password"`) {
		t.Fatalf("expected unknown key error, got %v", err)
	}
}

func TestAdminCredentials_enabledOnlyWhenBothResolve(t *testing.T) {
	a := &config.Admin{UsernameEnv: "TM_TEST_ADMIN_USERNAME", PasswordEnv: "TM_TEST_ADMIN_PASSWORD"}

	cases := []struct {
		name, user, pass string
		want             bool
	}{
		{"both set", "ops", "correct-horse-battery", true},
		{"username empty", "", "correct-horse-battery", false},
		{"password empty", "ops", "", false},
		{"both empty", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TM_TEST_ADMIN_USERNAME", tc.user)
			t.Setenv("TM_TEST_ADMIN_PASSWORD", tc.pass)
			creds := a.Credentials()
			if creds.Enabled() != tc.want {
				t.Errorf("Enabled: got %v, want %v", creds.Enabled(), tc.want)
			}
			if creds.Username != tc.user || creds.Password.Reveal() != tc.pass {
				t.Errorf("resolved values: got %q / %q", creds.Username, creds.Password.Reveal())
			}
		})
	}
}

func TestAdminCredentials_passwordMaskedWhenPrinted(t *testing.T) {
	t.Setenv("TM_TEST_ADMIN_USERNAME", "ops")
	t.Setenv("TM_TEST_ADMIN_PASSWORD", "correct-horse-battery")
	a := &config.Admin{UsernameEnv: "TM_TEST_ADMIN_USERNAME", PasswordEnv: "TM_TEST_ADMIN_PASSWORD"}
	if got := a.Credentials().Password.String(); strings.Contains(got, "horse") {
		t.Errorf("password leaked through String(): %q", got)
	}
}
