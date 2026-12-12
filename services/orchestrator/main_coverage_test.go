package main

import (
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestRunLoadsConfiguredStoreBeforeFailingFastOnMissingTemporalAddress(t *testing.T) {
	blobstore := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/list/workflows" {
			t.Errorf("unexpected blob request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, `{"directories":[],"objects":[]}`); err != nil {
			t.Error(err)
		}
	}))
	defer blobstore.Close()
	t.Setenv("BLOB_URL", blobstore.URL+"/blobs")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", blobstore.URL+"/v1/traces")
	t.Setenv("TEMPORAL_ADDRESS", "")
	oldArgs, oldFlags := os.Args, flag.CommandLine
	os.Args = []string{"orchestrator", "-config", "../../infra/kubernetes/base/orchestrator/config.yaml", "-addr", "127.0.0.1:0"}
	flag.CommandLine = flag.NewFlagSet("orchestrator-test", flag.ContinueOnError)
	t.Cleanup(func() {
		os.Args = oldArgs
		flag.CommandLine = oldFlags
	})
	if err := run(); err == nil || !strings.Contains(err.Error(), "TEMPORAL_ADDRESS") {
		t.Fatalf("run error = %v", err)
	}
}
