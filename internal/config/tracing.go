package config

import (
	"errors"
	"math"
	"net/url"
	"strconv"
	"strings"
)

func (c *Config) loadTracing(getenv func(string) string) error {
	c.OTELExporter = valueOr(getenv, "EVENTRELAY_OTEL_EXPORTER", "none")
	c.OTELEndpoint = strings.TrimSpace(getenv("EVENTRELAY_OTEL_ENDPOINT"))
	c.OTELSampleRatio = 0.1
	var problems []error
	if raw := strings.TrimSpace(getenv("EVENTRELAY_OTEL_SAMPLE_RATIO")); raw != "" {
		ratio, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio < 0 || ratio > 1 {
			problems = append(problems, errors.New("EVENTRELAY_OTEL_SAMPLE_RATIO must be a finite number between 0 and 1"))
		} else {
			c.OTELSampleRatio = ratio
		}
	}
	switch c.OTELExporter {
	case "none":
		if c.OTELEndpoint != "" {
			problems = append(problems, errors.New("EVENTRELAY_OTEL_ENDPOINT requires EVENTRELAY_OTEL_EXPORTER=otlp-http"))
		}
	case "otlp-http":
		if err := ValidateTraceEndpoint(c.OTELEndpoint); err != nil {
			problems = append(problems, err)
		}
	default:
		problems = append(problems, errors.New("EVENTRELAY_OTEL_EXPORTER must be none or otlp-http"))
	}
	return errors.Join(problems...)
}

// ValidateTraceEndpoint never includes the raw endpoint in errors or logs.
func ValidateTraceEndpoint(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u == nil || (u.Scheme != "http" && u.Scheme != "https") ||
		u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		u.Path != "/v1/traces" || u.RawPath != "" || strings.HasSuffix(u.Host, ":") {
		return errors.New("EVENTRELAY_OTEL_ENDPOINT must be an explicit http(s) /v1/traces URL without credentials, query or fragment")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return errors.New("EVENTRELAY_OTEL_ENDPOINT port must be between 1 and 65535")
		}
	}
	return nil
}
