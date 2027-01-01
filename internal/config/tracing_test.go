package config_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/shellghostt/eventrelay/internal/config"
)

func TestTracingConfigurationIsExplicitFiniteAndRedacted(t *testing.T) {
	pairs := validEnv()
	defaults, err := config.Load(env(pairs))
	if err != nil || defaults.OTELExporter != "none" || defaults.OTELEndpoint != "" || defaults.OTELSampleRatio != 0.1 {
		t.Fatalf("tracing defaults=%+v err=%v", defaults.Redacted(), err)
	}
	pairs["EVENTRELAY_OTEL_EXPORTER"] = "otlp-http"
	pairs["EVENTRELAY_OTEL_ENDPOINT"] = "https://private-collector.example/v1/traces"
	pairs["EVENTRELAY_OTEL_SAMPLE_RATIO"] = "1"
	cfg, err := config.Load(env(pairs))
	if err != nil || cfg.OTELSampleRatio != 1 {
		t.Fatal(err)
	}
	logged, err := json.Marshal(cfg.Redacted())
	if err != nil || strings.Contains(string(logged), "private-collector") {
		t.Fatalf("trace endpoint exposed in logs: %s err=%v", logged, err)
	}
	for _, ratio := range []string{"NaN", "Inf", "-0.1", "1.1", "oops"} {
		pairs["EVENTRELAY_OTEL_SAMPLE_RATIO"] = ratio
		if _, err = config.Load(env(pairs)); err == nil {
			t.Fatalf("accepted ratio %s", ratio)
		}
	}
	pairs["EVENTRELAY_OTEL_SAMPLE_RATIO"] = "0"
	if _, err = config.Load(env(pairs)); err != nil {
		t.Fatal("zero sampling ratio must be valid", err)
	}
	for _, endpoint := range []string{"", "https://secret:password@collector/v1/traces", "https://collector/v1/traces?token=password", "https://collector/v1/traces#password", "https://collector", "file:///v1/traces", "http://collector:0/v1/traces", "http://collector:70000/v1/traces", "http://collector:/v1/traces"} {
		pairs["EVENTRELAY_OTEL_ENDPOINT"] = endpoint
		if _, err = config.Load(env(pairs)); err == nil || strings.Contains(err.Error(), "password") {
			t.Fatalf("invalid or secret-bearing endpoint error: %v", err)
		}
	}
	pairs["EVENTRELAY_OTEL_ENDPOINT"] = "http://localhost:4318/v1/traces"
	pairs["EVENTRELAY_OTEL_EXPORTER"] = "none"
	if _, err = config.Load(env(pairs)); err == nil {
		t.Fatal("endpoint silently ignored while tracing disabled")
	}
}
