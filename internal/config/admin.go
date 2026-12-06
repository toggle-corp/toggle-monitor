package config

import (
	"os"

	"github.com/toggle-corp/toggle-monitor/internal/secret"
)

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
// required and match the env var regex, and every announceChannels
// entry names a configured Slack channel exactly once.
func (c *checker) validateAdmin(a Admin, channels map[string]struct{}) {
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
}
