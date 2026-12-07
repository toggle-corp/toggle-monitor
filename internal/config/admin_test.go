package config_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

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

// adminConfigWithMapping is adminConfig with a userMapping of alice
// (user) and ops-team (subteam).
func adminConfigWithMapping(block string) string {
	return strings.Replace(adminConfig(block), "monitors:\n", `  userMapping:
    alice: U01ABCDEF12
    ops-team: S02GHIJKL34
monitors:
`, 1)
}

func TestLoad_admin_labelAndReminderDefaults(t *testing.T) {
	cfg, err := config.Load([]byte(adminConfig(`
admin:
  usernameEnv: ADMIN_USERNAME
  passwordEnv: ADMIN_PASSWORD
`)))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := cfg.Admin.EffectiveLabel(); got != config.DefaultAdminLabel {
		t.Errorf("EffectiveLabel: got %q", got)
	}
	if got := cfg.Admin.ResumeReminderBefore(); got != config.DefaultResumeReminderBefore {
		t.Errorf("ResumeReminderBefore: got %s", got)
	}
	if got := cfg.Admin.ResumeReminderNotify(); got != nil {
		t.Errorf("ResumeReminderNotify: got %v", got)
	}
	var nilAdmin *config.Admin
	if nilAdmin.EffectiveLabel() != config.DefaultAdminLabel || nilAdmin.ResumeReminderBefore() != config.DefaultResumeReminderBefore {
		t.Error("nil Admin must yield the defaults")
	}
}

func TestLoad_admin_labelAndReminderSet(t *testing.T) {
	cfg, err := config.Load([]byte(adminConfigWithMapping(`
admin:
  usernameEnv: ADMIN_USERNAME
  passwordEnv: ADMIN_PASSWORD
  label: "  tc-talos monitoring "
  resumeReminder:
    before: 45m
    notify: [alice, ops-team, "<!here>"]
`)))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := cfg.Admin.EffectiveLabel(); got != "tc-talos monitoring" {
		t.Errorf("EffectiveLabel: got %q, want it trimmed", got)
	}
	if got := cfg.Admin.ResumeReminderBefore(); got != 45*time.Minute {
		t.Errorf("ResumeReminderBefore: got %s", got)
	}
	if got := cfg.Admin.ResumeReminderNotify(); !reflect.DeepEqual(got, []string{"alice", "ops-team", "<!here>"}) {
		t.Errorf("ResumeReminderNotify: got %v", got)
	}
}

func TestLoad_admin_reminderZeroDisables(t *testing.T) {
	cfg, err := config.Load([]byte(adminConfig(`
admin:
  usernameEnv: ADMIN_USERNAME
  passwordEnv: ADMIN_PASSWORD
  resumeReminder:
    before: 0s
`)))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := cfg.Admin.ResumeReminderBefore(); got != 0 {
		t.Errorf("ResumeReminderBefore: got %s, want 0", got)
	}
}

func TestLoad_admin_rejectsBadLabelAndReminder(t *testing.T) {
	cases := map[string]struct {
		block, want string
	}{
		"blank label":          {"  label: \"   \"\n", "admin.label"},
		"label too long":       {"  label: " + strings.Repeat("x", config.MaxAdminLabelLength+1) + "\n", "at most 60"},
		"label with a newline": {"  label: \"tc-talos\\nmonitoring\"\n", "control characters"},
		"negative before":      {"  resumeReminder:\n    before: -5m\n", "admin.resumeReminder.before"},
		"unknown notify slug":  {"  resumeReminder:\n    notify: [bob]\n", "admin.resumeReminder.notify"},
		"unknown reminder key": {"  resumeReminder:\n    after: 5m\n", `unknown key "after"`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := config.Load([]byte(adminConfigWithMapping(
				"\nadmin:\n  usernameEnv: ADMIN_USERNAME\n  passwordEnv: ADMIN_PASSWORD\n" + tc.block)))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want an error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestLoad_admin_labelAtMaxLengthPasses(t *testing.T) {
	label := strings.Repeat("é", config.MaxAdminLabelLength)
	cfg, err := config.Load([]byte(adminConfig("\nadmin:\n  usernameEnv: ADMIN_USERNAME\n  passwordEnv: ADMIN_PASSWORD\n  label: " + label + "\n")))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Admin.EffectiveLabel() != label {
		t.Errorf("EffectiveLabel: got %q", cfg.Admin.EffectiveLabel())
	}
}
