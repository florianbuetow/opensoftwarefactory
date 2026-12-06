package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"go.yaml.in/yaml/v3"
)

// searchConfig holds the required runtime settings for factory-ui.
type searchConfig struct {
	ChatTimeout                 *time.Duration `yaml:"chat_timeout"`
	TraceSearchMargin           *time.Duration `yaml:"trace_search_margin"`
	LogTimestampMargin          *time.Duration `yaml:"log_timestamp_margin"`
	LogSearchMargin             *time.Duration `yaml:"log_search_margin"`
	HourSearchSeconds           *int           `yaml:"hour_search_seconds"`
	HourSearchBudget            *time.Duration `yaml:"hour_search_budget"`
	HourSearchSlice             *time.Duration `yaml:"hour_search_slice"`
	SearchSeconds               *int           `yaml:"search_seconds"`
	UnlimitedSearchDays         *int           `yaml:"unlimited_search_days"`
	HTTPReadHeaderTimeout       *time.Duration `yaml:"http_read_header_timeout"`
	HTTPIdleTimeout             *time.Duration `yaml:"http_idle_timeout"`
	HTTPShutdownTimeout         *time.Duration `yaml:"http_shutdown_timeout"`
	ClusterTimeout              *time.Duration `yaml:"cluster_timeout"`
	ClusterTLSHandshakeTimeout  *time.Duration `yaml:"cluster_tls_handshake_timeout"`
	ClusterMaxIdleConnsPerHost  *int           `yaml:"cluster_max_idle_conns_per_host"`
	ClusterMaxErrorBytes        *int64         `yaml:"cluster_max_error_bytes"`
	ObservabilityHTTPTimeout    *time.Duration `yaml:"observability_http_timeout"`
	ObservabilityMaxErrorBytes  *int64         `yaml:"observability_max_error_bytes"`
	ObservabilityMaxSearchBytes *int64         `yaml:"observability_max_search_bytes"`
	ObservabilityMaxHealthBytes *int64         `yaml:"observability_max_health_bytes"`
	SeedTimeout                 *time.Duration `yaml:"seed_timeout"`
	SeedRetryInterval           *time.Duration `yaml:"seed_retry_interval"`
}

func positiveSetting[T ~int | ~int64](key string, value *T) (T, error) {
	if value == nil {
		return 0, fmt.Errorf("required configuration key %s is missing", key)
	}
	if *value <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return *value, nil
}

func (c *searchConfig) GetSearchSeconds() (int, error) {
	return positiveSetting("search_seconds", c.SearchSeconds)
}

func (c *searchConfig) GetUnlimitedSearchDays() (int, error) {
	return positiveSetting("unlimited_search_days", c.UnlimitedSearchDays)
}

func (c *searchConfig) GetHourSearchSeconds() (int, error) {
	return positiveSetting("hour_search_seconds", c.HourSearchSeconds)
}

func (c *searchConfig) GetHourSearchBudget() (time.Duration, error) {
	return requiredDuration("hour_search_budget", c.HourSearchBudget)
}

func (c *searchConfig) GetHourSearchSlice() (time.Duration, error) {
	return requiredDuration("hour_search_slice", c.HourSearchSlice)
}

func (c *searchConfig) GetChatTimeout() (time.Duration, error) {
	return requiredDuration("chat_timeout", c.ChatTimeout)
}

func (c *searchConfig) GetTraceSearchMargin() (time.Duration, error) {
	return nonNegativeDuration("trace_search_margin", c.TraceSearchMargin)
}

func (c *searchConfig) GetLogTimestampMargin() (time.Duration, error) {
	return nonNegativeDuration("log_timestamp_margin", c.LogTimestampMargin)
}

func (c *searchConfig) GetLogSearchMargin() (time.Duration, error) {
	return nonNegativeDuration("log_search_margin", c.LogSearchMargin)
}

func (c *searchConfig) GetHTTPReadHeaderTimeout() (time.Duration, error) {
	return requiredDuration("http_read_header_timeout", c.HTTPReadHeaderTimeout)
}

func (c *searchConfig) GetHTTPIdleTimeout() (time.Duration, error) {
	return requiredDuration("http_idle_timeout", c.HTTPIdleTimeout)
}

func (c *searchConfig) GetHTTPShutdownTimeout() (time.Duration, error) {
	return requiredDuration("http_shutdown_timeout", c.HTTPShutdownTimeout)
}

func (c *searchConfig) GetClusterTimeout() (time.Duration, error) {
	return requiredDuration("cluster_timeout", c.ClusterTimeout)
}

func (c *searchConfig) GetClusterTLSHandshakeTimeout() (time.Duration, error) {
	return requiredDuration("cluster_tls_handshake_timeout", c.ClusterTLSHandshakeTimeout)
}

func (c *searchConfig) GetClusterMaxIdleConnsPerHost() (int, error) {
	return positiveSetting("cluster_max_idle_conns_per_host", c.ClusterMaxIdleConnsPerHost)
}

func (c *searchConfig) GetClusterMaxErrorBytes() (int64, error) {
	return positiveSetting("cluster_max_error_bytes", c.ClusterMaxErrorBytes)
}

func (c *searchConfig) GetObservabilityHTTPTimeout() (time.Duration, error) {
	return requiredDuration("observability_http_timeout", c.ObservabilityHTTPTimeout)
}

func (c *searchConfig) GetObservabilityMaxErrorBytes() (int64, error) {
	return positiveSetting("observability_max_error_bytes", c.ObservabilityMaxErrorBytes)
}

func (c *searchConfig) GetObservabilityMaxSearchBytes() (int64, error) {
	return positiveSetting("observability_max_search_bytes", c.ObservabilityMaxSearchBytes)
}

func (c *searchConfig) GetObservabilityMaxHealthBytes() (int64, error) {
	return positiveSetting("observability_max_health_bytes", c.ObservabilityMaxHealthBytes)
}

func (c *searchConfig) GetSeedTimeout() (time.Duration, error) {
	return requiredDuration("seed_timeout", c.SeedTimeout)
}

func (c *searchConfig) GetSeedRetryInterval() (time.Duration, error) {
	return requiredDuration("seed_retry_interval", c.SeedRetryInterval)
}

func nonNegativeDuration(key string, value *time.Duration) (time.Duration, error) {
	if value == nil {
		return 0, fmt.Errorf("required configuration key %s is missing", key)
	}
	if *value < 0 {
		return 0, fmt.Errorf("%s cannot be negative", key)
	}
	return *value, nil
}

func requiredDuration(key string, value *time.Duration) (time.Duration, error) {
	if value == nil {
		return 0, fmt.Errorf("required configuration key %s is missing", key)
	}
	if *value <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return *value, nil
}

type searchLimits struct {
	chatTimeout, traceSearchMargin, logTimestampMargin, logSearchMargin time.Duration
	searchSeconds, unlimitedSearchDays, hourSearchSeconds               int
	hourSearchBudget, hourSearchSlice                                   time.Duration
	httpReadHeaderTimeout, httpIdleTimeout, httpShutdownTimeout         time.Duration
	clusterTimeout, clusterTLSHandshakeTimeout                          time.Duration
	clusterMaxIdleConnsPerHost                                          int
	clusterMaxErrorBytes                                                int64
	observabilityHTTPTimeout                                            time.Duration
	observabilityMaxErrorBytes                                          int64
	observabilityMaxSearchBytes                                         int64
	observabilityMaxHealthBytes                                         int64
	seedTimeout, seedRetryInterval                                      time.Duration
}

func (c *searchConfig) limits() (l searchLimits, err error) {
	if l.searchSeconds, err = c.GetSearchSeconds(); err != nil {
		return l, err
	}
	if l.unlimitedSearchDays, err = c.GetUnlimitedSearchDays(); err != nil {
		return l, err
	}
	if l.hourSearchSeconds, err = c.GetHourSearchSeconds(); err != nil {
		return l, err
	}
	if l.hourSearchBudget, err = c.GetHourSearchBudget(); err != nil {
		return l, err
	}
	if l.hourSearchSlice, err = c.GetHourSearchSlice(); err != nil {
		return l, err
	}
	if l.chatTimeout, err = c.GetChatTimeout(); err != nil {
		return l, err
	}
	if l.traceSearchMargin, err = c.GetTraceSearchMargin(); err != nil {
		return l, err
	}
	if l.logTimestampMargin, err = c.GetLogTimestampMargin(); err != nil {
		return l, err
	}
	if l.logSearchMargin, err = c.GetLogSearchMargin(); err != nil {
		return l, err
	}
	if l.httpReadHeaderTimeout, err = c.GetHTTPReadHeaderTimeout(); err != nil {
		return l, err
	}
	if l.httpIdleTimeout, err = c.GetHTTPIdleTimeout(); err != nil {
		return l, err
	}
	if l.httpShutdownTimeout, err = c.GetHTTPShutdownTimeout(); err != nil {
		return l, err
	}
	if l.clusterTimeout, err = c.GetClusterTimeout(); err != nil {
		return l, err
	}
	if l.clusterTLSHandshakeTimeout, err = c.GetClusterTLSHandshakeTimeout(); err != nil {
		return l, err
	}
	if l.clusterMaxIdleConnsPerHost, err = c.GetClusterMaxIdleConnsPerHost(); err != nil {
		return l, err
	}
	if l.clusterMaxErrorBytes, err = c.GetClusterMaxErrorBytes(); err != nil {
		return l, err
	}
	if l.observabilityHTTPTimeout, err = c.GetObservabilityHTTPTimeout(); err != nil {
		return l, err
	}
	if l.observabilityMaxErrorBytes, err = c.GetObservabilityMaxErrorBytes(); err != nil {
		return l, err
	}
	if l.observabilityMaxSearchBytes, err = c.GetObservabilityMaxSearchBytes(); err != nil {
		return l, err
	}
	if l.observabilityMaxHealthBytes, err = c.GetObservabilityMaxHealthBytes(); err != nil {
		return l, err
	}
	if l.seedTimeout, err = c.GetSeedTimeout(); err != nil {
		return l, err
	}
	l.seedRetryInterval, err = c.GetSeedRetryInterval()
	return l, err
}

func loadSearchConfig(path string) (_ searchLimits, err error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return searchLimits{}, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	var c searchConfig
	d := yaml.NewDecoder(f)
	d.KnownFields(true)
	if err := d.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return searchLimits{}, err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return searchLimits{}, errors.New("expected one YAML document in search configuration")
	}
	return c.limits()
}
