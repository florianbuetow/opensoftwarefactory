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

// searchConfig holds the required settings for OpenObserve queries.
type searchConfig struct {
	ChatTimeout         *time.Duration `yaml:"chat_timeout"`
	TraceSearchMargin   *time.Duration `yaml:"trace_search_margin"`
	HourSearchSeconds   *int           `yaml:"hour_search_seconds"`
	HourSearchBudget    *time.Duration `yaml:"hour_search_budget"`
	SearchSeconds       *int           `yaml:"search_seconds"`
	UnlimitedSearchDays *int           `yaml:"unlimited_search_days"`
}

func positiveSearchSetting(key string, value *int) (int, error) {
	if value == nil {
		return 0, fmt.Errorf("required configuration key %s is missing", key)
	}
	if *value <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return *value, nil
}

func (c searchConfig) GetSearchSeconds() (int, error) {
	return positiveSearchSetting("search_seconds", c.SearchSeconds)
}

func (c searchConfig) GetUnlimitedSearchDays() (int, error) {
	return positiveSearchSetting("unlimited_search_days", c.UnlimitedSearchDays)
}

func (c searchConfig) GetHourSearchSeconds() (int, error) {
	return positiveSearchSetting("hour_search_seconds", c.HourSearchSeconds)
}

func (c searchConfig) GetHourSearchBudget() (time.Duration, error) {
	return requiredDuration("hour_search_budget", c.HourSearchBudget)
}

func (c searchConfig) GetChatTimeout() (time.Duration, error) {
	return requiredDuration("chat_timeout", c.ChatTimeout)
}

func (c searchConfig) GetTraceSearchMargin() (time.Duration, error) {
	if c.TraceSearchMargin == nil {
		return 0, errors.New("required configuration key trace_search_margin is missing")
	}
	if *c.TraceSearchMargin < 0 {
		return 0, errors.New("trace_search_margin cannot be negative")
	}
	return *c.TraceSearchMargin, nil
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
	chatTimeout, traceSearchMargin                        time.Duration
	searchSeconds, unlimitedSearchDays, hourSearchSeconds int
	hourSearchBudget                                      time.Duration
}

func (c searchConfig) limits() (l searchLimits, err error) {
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
	if l.chatTimeout, err = c.GetChatTimeout(); err != nil {
		return l, err
	}
	l.traceSearchMargin, err = c.GetTraceSearchMargin()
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
