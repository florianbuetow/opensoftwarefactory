package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConnectorConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestConnectorConfig(t *testing.T) {
	raw, err := loadConnectorConfig("../../infra/kubernetes/base/connectors/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := raw.resolve()
	if err != nil {
		t.Fatal(err)
	}
	if resolved != testConnectorRuntime {
		t.Fatalf("configuration = %+v", resolved)
	}
	for _, test := range []struct {
		name, body, missing string
	}{
		{"missing viewer rows", "event_viewer:\n  max_bytes: 10\ndevpod:\n  work_port: 1001\n  helper_port: 1002\n  idle_minutes: 30\n", "event_viewer.max_rows"},
		{"missing viewer bytes", "event_viewer:\n  max_rows: 10\ndevpod:\n  work_port: 1001\n  helper_port: 1002\n  idle_minutes: 30\n", "event_viewer.max_bytes"},
		{"missing work port", "event_viewer:\n  max_rows: 10\n  max_bytes: 10\ndevpod:\n  helper_port: 1002\n  idle_minutes: 30\n", "devpod.work_port"},
		{"missing helper port", "event_viewer:\n  max_rows: 10\n  max_bytes: 10\ndevpod:\n  work_port: 1001\n  idle_minutes: 30\n", "devpod.helper_port"},
		{"missing idle minutes", "event_viewer:\n  max_rows: 10\n  max_bytes: 10\ndevpod:\n  work_port: 1001\n  helper_port: 1002\n", "devpod.idle_minutes"},
		{"zero viewer rows", "event_viewer:\n  max_rows: 0\n  max_bytes: 10\ndevpod:\n  work_port: 1001\n  helper_port: 1002\n  idle_minutes: 30\n", ""},
		{"zero viewer bytes", "event_viewer:\n  max_rows: 10\n  max_bytes: 0\ndevpod:\n  work_port: 1001\n  helper_port: 1002\n  idle_minutes: 30\n", ""},
		{"zero idle minutes", "event_viewer:\n  max_rows: 10\n  max_bytes: 10\ndevpod:\n  work_port: 1001\n  helper_port: 1002\n  idle_minutes: 0\n", ""},
		{"invalid work port", "event_viewer:\n  max_rows: 10\n  max_bytes: 10\ndevpod:\n  work_port: 65536\n  helper_port: 1002\n  idle_minutes: 30\n", ""},
		{"invalid helper port", "event_viewer:\n  max_rows: 10\n  max_bytes: 10\ndevpod:\n  work_port: 1001\n  helper_port: 65536\n  idle_minutes: 30\n", ""},
		{"same ports", "event_viewer:\n  max_rows: 10\n  max_bytes: 10\ndevpod:\n  work_port: 1001\n  helper_port: 1001\n  idle_minutes: 30\n", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, err := loadConnectorConfig(writeConnectorConfig(t, test.body))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = raw.resolve(); err == nil {
				t.Fatal("resolve unexpectedly succeeded")
			} else if test.missing != "" && !strings.Contains(err.Error(), test.missing) {
				t.Fatalf("error %q does not name %s", err, test.missing)
			}
		})
	}
	if _, err := loadConnectorConfig(writeConnectorConfig(t, "event_viewer:\n  max_rows: 10\n  max_bytes: 10\n  extra: true\ndevpod:\n  work_port: 1001\n  helper_port: 1002\n  idle_minutes: 30\n")); err == nil {
		t.Fatal("unknown field unexpectedly accepted")
	}
}

func TestNondefaultConnectorPortsAndRows(t *testing.T) {
	runtime := connectorRuntimeConfig{ViewerMaxRows: 2, ViewerMaxBytes: 64, WorkPort: 19080, HelperPort: 19081}
	cfg := config{podNamespace: "pods", factoryNamespace: "factory", image: "devpod", pullPolicy: "Never", viewerMaxRows: runtime.ViewerMaxRows, viewerMaxBytes: runtime.ViewerMaxBytes, workPort: runtime.WorkPort, helperPort: runtime.HelperPort}
	s := &service{cfg: cfg}
	pod, err := json.Marshal(s.podSpec(&devPod{ID: "p1"}, &repository{Name: "repo", Credential: credentialNone}))
	if err != nil {
		t.Fatal(err)
	}
	policy, err := json.Marshal(s.networkPolicy("p1", &repository{Name: "repo", URL: "https://127.0.0.1/repo"}))
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{`"containerPort":19080`, `"containerPort":19081`, `"value":"19080"`, `"value":"19081"`} {
		if !strings.Contains(string(pod), value) {
			t.Fatalf("pod spec missing %s: %s", value, pod)
		}
	}
	for _, value := range []string{`"port":19080`, `"port":19081`} {
		if !strings.Contains(string(policy), value) {
			t.Fatalf("network policy missing %s: %s", value, policy)
		}
	}
	if got := viewerStartSequence(10, 19, 10, runtime.ViewerMaxRows); got != 18 {
		t.Fatalf("nondefault viewer start = %d", got)
	}
}
