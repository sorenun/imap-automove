package config

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func env(t *testing.T, overrides map[string]string) func(string) string {
	t.Helper()
	pw := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(pw, []byte("test-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := map[string]string{
		"IMAP_HOST": "imap.example.com", "IMAP_PORT": "993", "IMAP_USERNAME": "user",
		"IMAP_PASSWORD_FILE": pw, "SOURCE_MAILBOX": "Junk", "TARGET_MAILBOX": "INBOX",
		"MODE": "domain_whitelist", "DOMAIN_WHITELIST": "Alias.example, example.org ,",
		"TRUSTED_AUTH_SERVERS": "MX.example.com, dkim.example.com,",
		"LOOKBACK_MINUTES":     "10", "MAX_AGE_MINUTES": "1440",
		"HEALTHCHECK_UP_URL": "https://kuma.example.com/api/push/tok?status=up",
	}
	maps.Copy(m, overrides)
	return func(k string) string { return m[k] }
}

func TestLoad(t *testing.T) {
	c, err := Load(env(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.Password != "test-password" || c.Port != 993 || c.Lookback != 10*time.Minute || c.MaxAge != 24*time.Hour {
		t.Errorf("unexpected config: %+v", c)
	}
	if !slices.Equal(c.Domains, []string{"alias.example", "example.org"}) {
		t.Errorf("domains = %v", c.Domains)
	}
	if !slices.Equal(c.AuthServers, []string{"mx.example.com", "dkim.example.com"}) {
		t.Errorf("auth servers = %v", c.AuthServers)
	}
	if len(c.Warnings) != 0 {
		t.Errorf("warnings = %v", c.Warnings)
	}
}

func TestLoadReportsEveryMissingSetting(t *testing.T) {
	_, err := Load(func(string) string { return "" })
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, name := range []string{"IMAP_HOST", "IMAP_PORT", "IMAP_USERNAME", "IMAP_PASSWORD_FILE",
		"SOURCE_MAILBOX", "TARGET_MAILBOX", "MODE", "LOOKBACK_MINUTES", "MAX_AGE_MINUTES"} {
		if !strings.Contains(err.Error(), name+" is required") {
			t.Errorf("error does not mention %s: %v", name, err)
		}
	}
}

func TestLoadRejects(t *testing.T) {
	for name, o := range map[string]map[string]string{
		"port":             {"IMAP_PORT": "70000"},
		"password as path": {"IMAP_PASSWORD_FILE": "secret-token"},
		"same mailbox":     {"SOURCE_MAILBOX": "inbox"},
		"mode":             {"MODE": "alias"},
		"empty whitelist":  {"DOMAIN_WHITELIST": " , "},
		"address in list":  {"DOMAIN_WHITELIST": "@alias.example"},
		"auth server":      {"TRUSTED_AUTH_SERVERS": "mx.example.com; dmarc=pass"},
		"no auth server":   {"TRUSTED_AUTH_SERVERS": ","},
		"forwarded value":  {"CHECK_FORWARDED_DMARC": "yes"},
		"forwarded alone":  {"CHECK_FORWARDED_DMARC": "true", "TRUSTED_AUTH_SERVERS": ""},
		"lookback text":    {"LOOKBACK_MINUTES": "ten"},
		"max age zero":     {"MAX_AGE_MINUTES": "0"},
		"max age overflow": {"MAX_AGE_MINUTES": "9000000000000000"},
		"url scheme":       {"HEALTHCHECK_UP_URL": "ftp://example.com/secret-token"},
		"down without up":  {"HEALTHCHECK_UP_URL": "", "HEALTHCHECK_DOWN_URL": "https://example.com/x"},
		"unparseable url":  {"HEALTHCHECK_UP_URL": "http://exa mple.com/secret-token"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Load(env(t, o))
			if err == nil {
				t.Fatal("expected an error")
			}
			if strings.Contains(err.Error(), "secret-token") {
				t.Errorf("error leaks the value: %v", err)
			}
		})
	}
}

func TestLoadLookback(t *testing.T) {
	c, err := Load(env(t, map[string]string{"LOOKBACK_MINUTES": "5000"}))
	if err != nil || c.Lookback != c.MaxAge || len(c.Warnings) != 1 {
		t.Errorf("lookback should be limited to the max age with a warning: %+v, %v", c, err)
	}
	c, err = Load(env(t, map[string]string{"LOOKBACK_MINUTES": "-30"}))
	if err != nil || c.Lookback >= 0 {
		t.Errorf("negative lookback should stay negative: %+v, %v", c, err)
	}
}

func TestLoadWarnsWithoutSenderVerification(t *testing.T) {
	for mode, want := range map[string]int{"domain_whitelist": 1, "all": 0} {
		c, err := Load(env(t, map[string]string{"MODE": mode, "TRUSTED_AUTH_SERVERS": ""}))
		if err != nil || len(c.AuthServers) != 0 || len(c.Warnings) != want {
			t.Errorf("mode %s: got %+v, %v", mode, c, err)
		}
	}
}

func TestLoadCheckForwardedDMARC(t *testing.T) {
	for v, want := range map[string]bool{"": false, "false": false, " true ": true} {
		c, err := Load(env(t, map[string]string{"CHECK_FORWARDED_DMARC": v}))
		if err != nil || c.CheckForwardedDMARC != want {
			t.Errorf("%q: got %+v, %v, want %v", v, c, err, want)
		}
	}
}

func TestLoadAllModeIgnoresWhitelist(t *testing.T) {
	c, err := Load(env(t, map[string]string{"MODE": "all", "DOMAIN_WHITELIST": ""}))
	if err != nil || c.Mode != ModeAll {
		t.Errorf("got %+v, %v", c, err)
	}
}
