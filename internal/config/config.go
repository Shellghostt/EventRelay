// Package config loads EventRelay configuration from the environment.
//
// There is no configuration file. Every setting is an environment variable
// prefixed with EVENTRELAY_, documented in docs/PLAN.md section 11.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Config is the fully resolved runtime configuration.
type Config struct {
	HTTPAddr            string
	PostgresDSN         string
	RedisURL            string
	AdminToken          string
	DashboardOrigin     string
	MaxPayloadBytes     int64
	SignatureTolerance  time.Duration
	HTTPTimeout         time.Duration
	ShutdownTimeout     time.Duration
	SweepInterval       time.Duration
	RetentionDays       int
	MigrateOnStart      bool
	LogLevel            slog.Level
	LogFormat           string
	Workers             int
	LeaseDuration       time.Duration
	AllowPrivateTargets bool
	TrustedProxies      []netip.Prefix
	OTELExporter        string
	OTELEndpoint        string
	OTELSampleRatio     float64
}

// Defaults are the values used when an optional variable is unset.
const (
	DefaultHTTPAddr           = ":8080"
	DefaultMaxPayloadBytes    = 256 << 10 // 256 KiB
	DefaultSignatureTolerance = 5 * time.Minute
	DefaultHTTPTimeout        = 10 * time.Second
	DefaultShutdownTimeout    = 15 * time.Second
	DefaultSweepInterval      = 5 * time.Second
	DefaultRetentionDays      = 30
)

// Load builds a Config from getenv. It reports every invalid value at once
// rather than failing on the first one.
func Load(getenv func(string) string) (Config, error) {
	cfg := Config{
		HTTPAddr:           valueOr(getenv, "EVENTRELAY_HTTP_ADDR", DefaultHTTPAddr),
		PostgresDSN:        strings.TrimSpace(getenv("EVENTRELAY_POSTGRES_DSN")),
		RedisURL:           strings.TrimSpace(getenv("EVENTRELAY_REDIS_URL")),
		AdminToken:         strings.TrimSpace(getenv("EVENTRELAY_ADMIN_TOKEN")),
		DashboardOrigin:    strings.TrimSpace(getenv("EVENTRELAY_DASHBOARD_ORIGIN")),
		MaxPayloadBytes:    DefaultMaxPayloadBytes,
		SignatureTolerance: DefaultSignatureTolerance,
		HTTPTimeout:        DefaultHTTPTimeout,
		ShutdownTimeout:    DefaultShutdownTimeout,
		SweepInterval:      DefaultSweepInterval,
		RetentionDays:      DefaultRetentionDays,
		MigrateOnStart:     true,
		LogLevel:           slog.LevelInfo,
		LogFormat:          "json",
		Workers:            8,
		LeaseDuration:      60 * time.Second,
	}

	var problems []error
	invalid := func(name, value, want string) {
		problems = append(problems, fmt.Errorf("%s=%q is invalid: expected %s", name, value, want))
	}
	if cfg.DashboardOrigin != "" {
		origin, err := ValidateDashboardOrigin(cfg.DashboardOrigin)
		if err != nil {
			problems = append(problems, fmt.Errorf("EVENTRELAY_DASHBOARD_ORIGIN: %w", err))
		} else {
			cfg.DashboardOrigin = origin
		}
	}
	if v := getenv("EVENTRELAY_WORKERS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 256 {
			invalid("EVENTRELAY_WORKERS", v, "an integer between 1 and 256")
		} else {
			cfg.Workers = n
		}
	}
	if v := getenv("EVENTRELAY_LEASE_SECONDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 2 || n > 3600 {
			invalid("EVENTRELAY_LEASE_SECONDS", v, "an integer between 2 and 3600")
		} else {
			cfg.LeaseDuration = time.Duration(n) * time.Second
		}
	}
	if v := getenv("EVENTRELAY_ALLOW_PRIVATE_TARGETS"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			invalid("EVENTRELAY_ALLOW_PRIVATE_TARGETS", v, "a boolean")
		} else {
			cfg.AllowPrivateTargets = b
		}
	}
	if v := getenv("EVENTRELAY_TRUSTED_PROXIES"); strings.TrimSpace(v) != "" {
		for _, raw := range strings.Split(v, ",") {
			p, err := netip.ParsePrefix(strings.TrimSpace(raw))
			if err != nil {
				invalid("EVENTRELAY_TRUSTED_PROXIES", v, "comma separated CIDRs")
				break
			}
			cfg.TrustedProxies = append(cfg.TrustedProxies, p)
		}
	}

	if v := getenv("EVENTRELAY_MAX_PAYLOAD_BYTES"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 || n > 64<<20 {
			invalid("EVENTRELAY_MAX_PAYLOAD_BYTES", v, "a positive integer no greater than 67108864")
		} else {
			cfg.MaxPayloadBytes = n
		}
	}

	if v := getenv("EVENTRELAY_SIGNATURE_TOLERANCE_SECONDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || n > 3600 {
			invalid("EVENTRELAY_SIGNATURE_TOLERANCE_SECONDS", v, "an integer between 1 and 3600")
		} else {
			cfg.SignatureTolerance = time.Duration(n) * time.Second
		}
	}

	if v := getenv("EVENTRELAY_HTTP_TIMEOUT_SECONDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || n > 300 {
			invalid("EVENTRELAY_HTTP_TIMEOUT_SECONDS", v, "an integer between 1 and 300")
		} else {
			cfg.HTTPTimeout = time.Duration(n) * time.Second
		}
	}

	if v := getenv("EVENTRELAY_SHUTDOWN_TIMEOUT_SECONDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || n > 300 {
			invalid("EVENTRELAY_SHUTDOWN_TIMEOUT_SECONDS", v, "an integer between 1 and 300")
		} else {
			cfg.ShutdownTimeout = time.Duration(n) * time.Second
		}
	}

	if v := getenv("EVENTRELAY_SWEEP_INTERVAL_SECONDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || n > 3600 {
			invalid("EVENTRELAY_SWEEP_INTERVAL_SECONDS", v, "an integer between 1 and 3600")
		} else {
			cfg.SweepInterval = time.Duration(n) * time.Second
		}
	}

	if v := getenv("EVENTRELAY_RETENTION_DAYS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || n > 3650 {
			invalid("EVENTRELAY_RETENTION_DAYS", v, "an integer between 1 and 3650")
		} else {
			cfg.RetentionDays = n
		}
	}

	if v := getenv("EVENTRELAY_MIGRATE_ON_START"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			invalid("EVENTRELAY_MIGRATE_ON_START", v, "true or false")
		} else {
			cfg.MigrateOnStart = b
		}
	}

	if v := strings.ToLower(strings.TrimSpace(getenv("EVENTRELAY_LOG_LEVEL"))); v != "" {
		switch v {
		case "debug":
			cfg.LogLevel = slog.LevelDebug
		case "info":
			cfg.LogLevel = slog.LevelInfo
		case "warn":
			cfg.LogLevel = slog.LevelWarn
		case "error":
			cfg.LogLevel = slog.LevelError
		default:
			invalid("EVENTRELAY_LOG_LEVEL", v, "one of debug, info, warn, error")
		}
	}

	if v := strings.ToLower(strings.TrimSpace(getenv("EVENTRELAY_LOG_FORMAT"))); v != "" {
		if v != "json" && v != "text" {
			invalid("EVENTRELAY_LOG_FORMAT", v, "json or text")
		} else {
			cfg.LogFormat = v
		}
	}

	if cfg.PostgresDSN == "" {
		problems = append(problems, errors.New("EVENTRELAY_POSTGRES_DSN is required"))
	}
	if cfg.RedisURL == "" {
		problems = append(problems, errors.New("EVENTRELAY_REDIS_URL is required"))
	}
	if len(cfg.AdminToken) < 16 {
		problems = append(problems, errors.New("EVENTRELAY_ADMIN_TOKEN is required and must be at least 16 characters"))
	}
	if strings.HasPrefix(cfg.AdminToken, "er_") {
		problems = append(problems, errors.New("EVENTRELAY_ADMIN_TOKEN cannot use the API-key namespace"))
	}

	if cfg.HTTPTimeout >= cfg.LeaseDuration {
		problems = append(problems, errors.New("EVENTRELAY_HTTP_TIMEOUT_SECONDS must be less than EVENTRELAY_LEASE_SECONDS"))
	}
	if err := cfg.loadTracing(getenv); err != nil {
		problems = append(problems, err)
	}
	if len(problems) > 0 {
		return Config{}, errors.Join(problems...)
	}
	return cfg, nil
}

// ValidateDashboardOrigin accepts a single origin, with no credentials or path.
func ValidateDashboardOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") || u.Opaque != "" {
		return "", errors.New("expected an http(s) origin without credentials, path, query or fragment")
	}
	if u.Hostname() == "" {
		return "", errors.New("origin must include a hostname")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", errors.New("origin port must be between 1 and 65535")
		}
		if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
			host := u.Hostname()
			if strings.Contains(host, ":") {
				host = "[" + host + "]"
			}
			u.Host = host
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return "", errors.New("origin must not contain an empty port")
	}
	return u.Scheme + "://" + strings.ToLower(u.Host), nil
}

// LoadWorker shares validation but requires no management credential.
func LoadWorker(getenv func(string) string) (Config, error) {
	cfg, err := Load(func(key string) string {
		if key == "EVENTRELAY_ADMIN_TOKEN" {
			return "worker-no-management"
		}
		return getenv(key)
	})
	cfg.AdminToken = ""
	return cfg, err
}

// Redacted returns the configuration safe to log.
func (c Config) Redacted() map[string]any {
	return map[string]any{
		"otel_exporter":        c.OTELExporter,
		"otel_endpoint_set":    c.OTELEndpoint != "",
		"otel_sample_ratio":    c.OTELSampleRatio,
		"http_addr":            c.HTTPAddr,
		"postgres_dsn":         redactDSN(c.PostgresDSN),
		"redis_configured":     c.RedisURL != "",
		"admin_token_set":      c.AdminToken != "",
		"dashboard_origin_set": c.DashboardOrigin != "",
		"max_payload_bytes":    c.MaxPayloadBytes,
		"signature_tolerance":  c.SignatureTolerance.String(),
		"log_level":            c.LogLevel.String(),
		"log_format":           c.LogFormat,
		"migrate_on_start":     c.MigrateOnStart,
	}
}

func valueOr(getenv func(string) string, key, fallback string) string {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		return v
	}
	return fallback
}

// redactDSN keeps only scheme and host. Usernames, paths and query parameters
// can all contain credentials and are omitted.
func redactDSN(dsn string) string {
	if dsn == "" {
		return ""
	}
	u, err := url.Parse(dsn)
	if err != nil || u.Host == "" || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return "postgres://<redacted>"
	}
	return u.Scheme + "://" + u.Host + "/<redacted>"
}
