// Package config loads and validates the settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Mode selects which messages are moved.
type Mode string

const (
	ModeAll             Mode = "all"
	ModeDomainWhitelist Mode = "domain_whitelist"
)

// Config holds the validated settings. Required settings have no default.
type Config struct {
	Host          string
	Port          int
	Username      string
	Password      string
	SourceMailbox string
	TargetMailbox string

	Mode    Mode
	Domains []string // lowercase, only set in ModeDomainWhitelist

	// AuthServers are the lowercase names of the servers whose
	// Authentication-Results are trusted. If empty, senders are not verified.
	AuthServers []string
	// CheckForwardedDMARC also skips messages for which a server before the
	// trusted ones, such as an alias service, reported dmarc=fail.
	CheckForwardedDMARC bool

	// Lookback is how far before startup already present messages are checked.
	// It is negative when only messages received after startup are wanted.
	Lookback time.Duration
	// MaxAge is the age beyond which messages are never moved. It is also how
	// long moved messages are remembered.
	MaxAge time.Duration

	HealthUpURL   string
	HealthDownURL string

	Warnings []string
}

// Load reads the settings through getenv and reports every problem at once.
func Load(getenv func(string) string) (*Config, error) {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	get := func(name string) string { return strings.TrimSpace(getenv(name)) }
	require := func(name string) string {
		v := get(name)
		if v == "" {
			fail("%s is required", name)
		}
		return v
	}

	c := &Config{
		Host:          require("IMAP_HOST"),
		Username:      require("IMAP_USERNAME"),
		SourceMailbox: require("SOURCE_MAILBOX"),
		TargetMailbox: require("TARGET_MAILBOX"),
		HealthUpURL:   get("HEALTHCHECK_UP_URL"),
		HealthDownURL: get("HEALTHCHECK_DOWN_URL"),
	}

	if v := require("IMAP_PORT"); v != "" {
		port, err := strconv.Atoi(v)
		if err != nil || port < 1 || port > 65535 {
			fail("IMAP_PORT must be a number between 1 and 65535")
		}
		c.Port = port
	}

	if path := require("IMAP_PASSWORD_FILE"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			// The value may be the password itself by mistake, so it must not
			// appear in the error.
			if pe, ok := errors.AsType[*os.PathError](err); ok {
				err = pe.Err
			}
			fail("IMAP_PASSWORD_FILE cannot be read: %w", err)
		} else if c.Password = strings.TrimSpace(string(data)); c.Password == "" {
			fail("IMAP_PASSWORD_FILE is empty")
		}
	}

	if c.SourceMailbox != "" && SameMailbox(c.SourceMailbox, c.TargetMailbox) {
		fail("SOURCE_MAILBOX and TARGET_MAILBOX must be different")
	}

	switch c.Mode = Mode(require("MODE")); c.Mode {
	case "", ModeAll:
	case ModeDomainWhitelist:
		for d := range strings.SplitSeq(getenv("DOMAIN_WHITELIST"), ",") {
			d = strings.ToLower(strings.TrimSpace(d))
			if d == "" {
				continue
			}
			if strings.ContainsAny(d, "@*/<> \t") || strings.HasPrefix(d, ".") || strings.HasSuffix(d, ".") {
				fail("DOMAIN_WHITELIST has an invalid domain %q (expected a form like example.com)", d)
				continue
			}
			c.Domains = append(c.Domains, d)
		}
		if len(c.Domains) == 0 {
			fail("DOMAIN_WHITELIST needs at least one valid domain when MODE is %s", ModeDomainWhitelist)
		}
	default:
		fail("MODE must be %s or %s", ModeAll, ModeDomainWhitelist)
	}

	if v := get("TRUSTED_AUTH_SERVERS"); v != "" {
		for s := range strings.SplitSeq(v, ",") {
			s = strings.ToLower(strings.TrimSpace(s))
			if s == "" {
				continue
			}
			if strings.ContainsAny(s, "@*;=()<>\" \t") {
				fail("TRUSTED_AUTH_SERVERS has an invalid name %q (expected a form like mx.example.com)", s)
				continue
			}
			c.AuthServers = append(c.AuthServers, s)
		}
		if len(c.AuthServers) == 0 {
			fail("TRUSTED_AUTH_SERVERS needs at least one valid name when it is set")
		}
	} else if c.Mode == ModeDomainWhitelist {
		c.Warnings = append(c.Warnings, "TRUSTED_AUTH_SERVERS is not set; messages with a forged From address may be moved")
	}

	switch get("CHECK_FORWARDED_DMARC") {
	case "", "false":
	case "true":
		c.CheckForwardedDMARC = true
		if get("TRUSTED_AUTH_SERVERS") == "" {
			fail("TRUSTED_AUTH_SERVERS is required when CHECK_FORWARDED_DMARC is true")
		}
	default:
		fail("CHECK_FORWARDED_DMARC must be true or false")
	}

	const maxMinutes = math.MaxInt64 / int64(time.Minute) / 2
	minutes := func(name string) (int64, bool) {
		v := require(name)
		if v == "" {
			return 0, false
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n > maxMinutes {
			fail("%s must be a whole number of minutes", name)
			return 0, false
		}
		return n, true
	}
	maxAge, maxAgeOK := minutes("MAX_AGE_MINUTES")
	if maxAgeOK && maxAge < 1 {
		fail("MAX_AGE_MINUTES must be 1 or greater")
		maxAgeOK = false
	}
	lookback, lookbackOK := minutes("LOOKBACK_MINUTES")
	if maxAgeOK && lookbackOK {
		if lookback > maxAge {
			c.Warnings = append(c.Warnings, "LOOKBACK_MINUTES is greater than MAX_AGE_MINUTES; using MAX_AGE_MINUTES instead")
			lookback = maxAge
		}
		c.MaxAge = time.Duration(maxAge) * time.Minute
		c.Lookback = time.Duration(max(lookback, -1)) * time.Minute
	}

	checkURL := func(name, v string) {
		if v == "" {
			return
		}
		// The value may hold a token, so it must not appear in the error.
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			fail("%s must be an http or https URL", name)
		}
	}
	checkURL("HEALTHCHECK_UP_URL", c.HealthUpURL)
	checkURL("HEALTHCHECK_DOWN_URL", c.HealthDownURL)
	if c.HealthUpURL == "" {
		if c.HealthDownURL != "" {
			fail("HEALTHCHECK_UP_URL is required when HEALTHCHECK_DOWN_URL is set")
		} else {
			c.Warnings = append(c.Warnings, "HEALTHCHECK_UP_URL is not set; health reporting is disabled")
		}
	}

	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return c, nil
}

// SameMailbox compares mailbox names. Only INBOX is case-insensitive in IMAP.
func SameMailbox(a, b string) bool {
	return a == b || (strings.EqualFold(a, "INBOX") && strings.EqualFold(b, "INBOX"))
}
