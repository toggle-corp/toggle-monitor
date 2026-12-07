package config

import (
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/toggle-corp/toggle-monitor/internal/secret"
)

// DefaultAdminLabel names what a maintenance pause stops when
// admin.label is unset.
const DefaultAdminLabel = "Monitoring"

// MaxAdminLabelLength caps admin.label, in characters after trimming.
const MaxAdminLabelLength = 60

// DefaultResumeReminderBefore is admin.resumeReminder.before when
// unset.
const DefaultResumeReminderBefore = 30 * time.Minute

// Admin is the optional top-level block that configures the
// authenticated /admin page and its maintenance pause (ADR-0020).
// UsernameEnv and PasswordEnv name the env vars holding the HTTP Basic
// Auth credentials. When the block is absent, or either env var
// resolves empty, /admin is disabled.
type Admin struct {
	UsernameEnv string `yaml:"usernameEnv"`
	PasswordEnv string `yaml:"passwordEnv"`
	// AnnounceChannels lists the Slack channel slugs that receive
	// pause, extend, resume and expiry announcements. Empty means
	// every configured channel.
	AnnounceChannels []string `yaml:"announceChannels,omitempty"`
	// Label names what a pause stops, as the subject of every
	// announcement title and of the UI banner ("tc-talos monitoring
	// paused"). Empty means DefaultAdminLabel.
	Label string `yaml:"label,omitempty"`
	// ResumeReminder configures the thread reply posted before a pause
	// ends. Absent means the defaults.
	ResumeReminder *ResumeReminder `yaml:"resumeReminder,omitempty"`
}

// ResumeReminder configures the resume reminder (ADR-0020).
type ResumeReminder struct {
	// Before is how long before the pause ends the reminder is posted.
	// Unset means DefaultResumeReminderBefore; 0 disables the reminder.
	Before *Duration `yaml:"before,omitempty"`
	// Notify lists who the reminder mentions: userMapping slugs or raw
	// Slack markup, as a monitor's notify.
	Notify []string `yaml:"notify,omitempty"`
}

// EffectiveLabel returns the trimmed admin.label, or DefaultAdminLabel
// when it is unset or the block is absent.
func (a *Admin) EffectiveLabel() string {
	if a == nil {
		return DefaultAdminLabel
	}
	if l := strings.TrimSpace(a.Label); l != "" {
		return l
	}
	return DefaultAdminLabel
}

// ResumeReminderBefore returns the reminder lead time: the configured
// before, or DefaultResumeReminderBefore when unset. 0 means no
// reminder.
func (a *Admin) ResumeReminderBefore() time.Duration {
	if a == nil || a.ResumeReminder == nil || a.ResumeReminder.Before == nil {
		return DefaultResumeReminderBefore
	}
	return a.ResumeReminder.Before.AsDuration()
}

// ResumeReminderNotify returns the notify entries the reminder
// mentions, nil when none are configured.
func (a *Admin) ResumeReminderNotify() []string {
	if a == nil || a.ResumeReminder == nil {
		return nil
	}
	return append([]string(nil), a.ResumeReminder.Notify...)
}

// AdminCredentials is the resolved Basic Auth pair for /admin.
type AdminCredentials struct {
	Username string
	Password secret.SecretString
}

// Enabled reports whether /admin is served: both resolved values are
// non-empty.
func (c AdminCredentials) Enabled() bool {
	return c.Username != "" && c.Password != ""
}

// Credentials resolves UsernameEnv and PasswordEnv from the process
// environment. A nil Admin yields zero (disabled) credentials.
func (a *Admin) Credentials() AdminCredentials {
	if a == nil {
		return AdminCredentials{}
	}
	return AdminCredentials{
		Username: os.Getenv(a.UsernameEnv),
		Password: secret.SecretString(os.Getenv(a.PasswordEnv)),
	}
}

// AdminAnnounceChannels returns the Slack channel slugs that receive
// maintenance announcements: admin.announceChannels when set, otherwise
// every slack.channels slug in config order, each once.
func (c Config) AdminAnnounceChannels() []string {
	if c.Admin != nil && len(c.Admin.AnnounceChannels) > 0 {
		return append([]string(nil), c.Admin.AnnounceChannels...)
	}
	seen := make(map[string]struct{}, len(c.Slack.Channels))
	out := make([]string, 0, len(c.Slack.Channels))
	for _, ch := range c.Slack.Channels {
		if _, dup := seen[ch.Slug]; dup {
			continue
		}
		seen[ch.Slug] = struct{}{}
		out = append(out, ch.Slug)
	}
	return out
}

// validateAdmin checks the admin block: both env var names are
// required and match the env var regex, every announceChannels entry
// names a configured Slack channel exactly once, a set label is not
// blank, at most MaxAdminLabelLength characters and free of control
// characters, resumeReminder.before is not negative, and every
// resumeReminder.notify entry is a userMapping slug or raw Slack
// markup.
func (c *checker) validateAdmin(a Admin, channels map[string]struct{}, userMapping map[string]string) {
	base := []any{"admin"}
	for _, f := range []struct {
		key, val string
	}{
		{"usernameEnv", a.UsernameEnv},
		{"passwordEnv", a.PasswordEnv},
	} {
		if f.val == "" {
			c.errf(append(base, f.key), "required when admin block is set")
			continue
		}
		if !envVarNamePattern.MatchString(f.val) {
			c.errf(append(base, f.key),
				"%q must match ^[A-Z][A-Z0-9_]*$ (do not interpolate ${...} into this field)", f.val)
		}
	}
	seen := map[string]struct{}{}
	for i, s := range a.AnnounceChannels {
		path := append(append([]any{}, base...), "announceChannels", i)
		if _, ok := channels[s]; !ok {
			c.errf(path, "unknown channel slug %q", s)
		}
		if _, dup := seen[s]; dup {
			c.errf(path, "duplicate channel slug %q", s)
		}
		seen[s] = struct{}{}
	}
	if a.Label != "" {
		path := append(append([]any{}, base...), "label")
		label := strings.TrimSpace(a.Label)
		switch {
		case label == "":
			c.errf(path, "must not be blank; omit it for the default %q", DefaultAdminLabel)
		case utf8.RuneCountInString(label) > MaxAdminLabelLength:
			c.errf(path, "must be at most %d characters", MaxAdminLabelLength)
		case strings.IndexFunc(label, unicode.IsControl) >= 0:
			c.errf(path, "must not contain control characters such as newlines")
		}
	}
	if r := a.ResumeReminder; r != nil {
		rbase := append(append([]any{}, base...), "resumeReminder")
		if r.Before != nil && r.Before.AsDuration() < 0 {
			c.errf(append(append([]any{}, rbase...), "before"), "must not be negative; 0 disables the reminder")
		}
		for i, n := range r.Notify {
			if !c.isValidNotifyEntry(userMapping, n) {
				c.errf(append(append([]any{}, rbase...), "notify", i),
					"%q must be a userMapping slug or raw Slack markup wrapped in <…>", n)
			}
		}
	}
}
