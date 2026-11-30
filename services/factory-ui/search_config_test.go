package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadSearchConfig(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"unlimited_search_days: 3\n", "search_seconds is missing"},
		{"search_seconds: 4\n", "unlimited_search_days is missing"},
		{"search_seconds: 0\nunlimited_search_days: 3\n", "search_seconds must be positive"},
		{"search_seconds: 4\nunlimited_search_days: 3\n", "hour_search_seconds is missing"},
		{"search_seconds: 4\nunlimited_search_days: 3\nhour_search_seconds: 2\n", "hour_search_budget is missing"},
		{"search_seconds: 4\nunlimited_search_days: 3\nhour_search_seconds: 2\nhour_search_budget: 5s\n", "chat_timeout is missing"},
		{"search_seconds: 4\nunlimited_search_days: 3\nhour_search_seconds: 2\nhour_search_budget: 5s\nchat_timeout: 7s\n", "trace_search_margin is missing"},
		{"search_seconds: 4\nunlimited_search_days: 3\nhour_search_seconds: 2\nhour_search_budget: 5s\nchat_timeout: 7s\ntrace_search_margin: 0s\n", ""},
	} {
		path := filepath.Join(t.TempDir(), "search.yaml")
		if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := loadSearchConfig(path)
		if tc.want != "" {
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if c.searchSeconds != 4 || c.unlimitedSearchDays != 3 || c.hourSearchSeconds != 2 || c.hourSearchBudget != 5*time.Second || c.chatTimeout != 7*time.Second || c.traceSearchMargin != 0 {
			t.Fatalf("unexpected limits: %+v", c)
		}
	}
}
