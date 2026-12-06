package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const validSearchConfig = `search_seconds: 4
unlimited_search_days: 3
hour_search_seconds: 2
hour_search_budget: 5s
hour_search_slice: 1h
trace_search_margin: 0s
log_timestamp_margin: 1s
log_search_margin: 1m
chat_timeout: 7s
http_read_header_timeout: 10s
http_idle_timeout: 60s
http_shutdown_timeout: 10s
cluster_timeout: 30s
cluster_tls_handshake_timeout: 10s
cluster_max_idle_conns_per_host: 4
cluster_max_error_bytes: 1048576
observability_http_timeout: 15s
observability_max_error_bytes: 1048576
observability_max_search_bytes: 8388608
observability_max_health_bytes: 1048576
seed_timeout: 2m
seed_retry_interval: 2s
`

func TestLoadSearchConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "search.yaml")
	if err := os.WriteFile(path, []byte(validSearchConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := loadSearchConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.searchSeconds != 4 || c.unlimitedSearchDays != 3 || c.hourSearchSeconds != 2 ||
		c.hourSearchBudget != 5*time.Second || c.hourSearchSlice != time.Hour ||
		c.chatTimeout != 7*time.Second || c.traceSearchMargin != 0 ||
		c.logTimestampMargin != time.Second || c.logSearchMargin != time.Minute ||
		c.httpReadHeaderTimeout != 10*time.Second || c.httpIdleTimeout != 60*time.Second ||
		c.httpShutdownTimeout != 10*time.Second || c.clusterTimeout != 30*time.Second ||
		c.clusterTLSHandshakeTimeout != 10*time.Second || c.clusterMaxIdleConnsPerHost != 4 ||
		c.clusterMaxErrorBytes != 1<<20 || c.observabilityHTTPTimeout != 15*time.Second ||
		c.observabilityMaxErrorBytes != 1<<20 || c.observabilityMaxSearchBytes != 8<<20 ||
		c.observabilityMaxHealthBytes != 1<<20 || c.seedTimeout != 2*time.Minute ||
		c.seedRetryInterval != 2*time.Second {
		t.Fatalf("unexpected limits: %+v", c)
	}

	for _, line := range strings.Split(strings.TrimSpace(validSearchConfig), "\n") {
		key, _, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		missing := strings.Replace(validSearchConfig, line+"\n", "", 1)
		if err := os.WriteFile(path, []byte(missing), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadSearchConfig(path); err == nil || !strings.Contains(err.Error(), key+" is missing") {
			t.Fatalf("missing %s: got %v", key, err)
		}
	}

	nonPositive := strings.Replace(validSearchConfig, "search_seconds: 4\n", "search_seconds: 0\n", 1)
	if err := os.WriteFile(path, []byte(nonPositive), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSearchConfig(path); err == nil || !strings.Contains(err.Error(), "search_seconds must be positive") {
		t.Fatalf("non-positive search_seconds: got %v", err)
	}
}
