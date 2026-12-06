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

const validServerConfigYAML = `server:
  read_header_timeout_seconds: 10
  idle_timeout_seconds: 60
  shutdown_timeout_seconds: 10
  telemetry_shutdown_timeout_seconds: 5
  http_client_timeout_seconds: 30
  kube_timeout_seconds: 30
  max_request_body_bytes: 4194304
  blob_max_bytes: 67108864
  blob_list_max_bytes: 16777216
  kube_max_response_bytes: 16777216
  git_host_max_response_bytes: 8388608
  skill_error_max_bytes: 2000
  retry_interval_seconds: 2
  stream_wait_interval_seconds: 1
  command_rules_cache_ttl_seconds: 30
`

const validEventViewerExtraYAML = `  session_ttl_seconds: 600
  cleanup_interval_seconds: 60
  fetch_wait_seconds: 0.15
`

const validDevPodLimitsYAML = `  bind_host: "0.0.0.0"
  max_body_bytes: 33554432
  work_uid: 1000
  guard_uid: 2000
  work_gid: 1000
  git_timeout_seconds: 300
  git_view_limit: 400000
  output_limit: 20000
  command_default_timeout_seconds: 120
  command_max_timeout_seconds: 600
  search_max_matches: 100
  list_max_entries: 1000
  read_limit: 100000
  match_text_limit: 500
  search_timeout_seconds: 30
  poll_interval_seconds: 1
  max_response_bytes: 67108864
  op_timeout_seconds: 660
  helper_timeout_seconds: 900
  save_timeout_seconds: 15
  create_wait_grace_seconds: 900
  discard_timeout_seconds: 30
  health_timeout_seconds: 3
  stale_creation_grace_seconds: 1800
`

const validGitHubConfigYAML = `github:
  poll_interval_seconds: 60
  api_timeout_seconds: 30
  token_refresh_skew_seconds: 300
  sync_lookback_seconds: 300
  intent_ttl_seconds: 600
  mention_handle: "@factory"
  max_active_intents: 1000
  max_upload_pack_probe_bytes: 262144
  max_mcp_body_bytes: 8388608
  jwt_clock_skew_seconds: 60
  jwt_ttl_seconds: 540
  token_default_ttl_seconds: 3600
  event_dedupe_window_seconds: 86400
  rate_limit_default_wait_seconds: 60
  max_api_response_bytes: 8388608
  max_repo_metadata_bytes: 4194304
  max_branch_response_bytes: 1048576
  max_webhook_body_bytes: 4194304
  max_mcp_error_bytes: 1048576
`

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
		{"missing server section", "event_viewer:\n  max_rows: 10\n  max_bytes: 10\n" + validEventViewerExtraYAML + "devpod:\n  work_port: 1001\n  helper_port: 1002\n  default_timeout_seconds: 1800\n  default_timeout_mode: since_last_usage\n" + validDevPodLimitsYAML + validGitHubConfigYAML, "server.read_header_timeout_seconds"},
		{"missing viewer rows", validServerConfigYAML + "event_viewer:\n  max_bytes: 10\n" + validEventViewerExtraYAML + "devpod:\n  work_port: 1001\n  helper_port: 1002\n  default_timeout_seconds: 1800\n  default_timeout_mode: since_last_usage\n" + validDevPodLimitsYAML + validGitHubConfigYAML, "event_viewer.max_rows"},
		{"missing viewer bytes", validServerConfigYAML + "event_viewer:\n  max_rows: 10\n" + validEventViewerExtraYAML + "devpod:\n  work_port: 1001\n  helper_port: 1002\n  default_timeout_seconds: 1800\n  default_timeout_mode: since_last_usage\n" + validDevPodLimitsYAML + validGitHubConfigYAML, "event_viewer.max_bytes"},
		{"missing work port", validServerConfigYAML + "event_viewer:\n  max_rows: 10\n  max_bytes: 10\n" + validEventViewerExtraYAML + "devpod:\n  helper_port: 1002\n  default_timeout_seconds: 1800\n  default_timeout_mode: since_last_usage\n" + validDevPodLimitsYAML + validGitHubConfigYAML, "devpod.work_port"},
		{"missing helper port", validServerConfigYAML + "event_viewer:\n  max_rows: 10\n  max_bytes: 10\n" + validEventViewerExtraYAML + "devpod:\n  work_port: 1001\n  default_timeout_seconds: 1800\n  default_timeout_mode: since_last_usage\n" + validDevPodLimitsYAML + validGitHubConfigYAML, "devpod.helper_port"},
		{"missing default timeout seconds", validServerConfigYAML + "event_viewer:\n  max_rows: 10\n  max_bytes: 10\n" + validEventViewerExtraYAML + "devpod:\n  work_port: 1001\n  helper_port: 1002\n  default_timeout_mode: since_last_usage\n" + validDevPodLimitsYAML + validGitHubConfigYAML, "devpod.default_timeout_seconds"},
		{"missing default timeout mode", validServerConfigYAML + "event_viewer:\n  max_rows: 10\n  max_bytes: 10\n" + validEventViewerExtraYAML + "devpod:\n  work_port: 1001\n  helper_port: 1002\n  default_timeout_seconds: 1800\n" + validDevPodLimitsYAML + validGitHubConfigYAML, "devpod.default_timeout_mode"},
		{"missing devpod bind host", validServerConfigYAML + "event_viewer:\n  max_rows: 10\n  max_bytes: 10\n" + validEventViewerExtraYAML + "devpod:\n  work_port: 1001\n  helper_port: 1002\n  default_timeout_seconds: 1800\n  default_timeout_mode: since_last_usage\n" + validGitHubConfigYAML, "devpod.bind_host"},
		{"missing github poll interval", validServerConfigYAML + "event_viewer:\n  max_rows: 10\n  max_bytes: 10\n" + validEventViewerExtraYAML + "devpod:\n  work_port: 1001\n  helper_port: 1002\n  default_timeout_seconds: 1800\n  default_timeout_mode: since_last_usage\n" + validDevPodLimitsYAML, "github.poll_interval_seconds"},
		{"zero viewer rows", validServerConfigYAML + "event_viewer:\n  max_rows: 0\n  max_bytes: 10\n" + validEventViewerExtraYAML + "devpod:\n  work_port: 1001\n  helper_port: 1002\n  default_timeout_seconds: 1800\n  default_timeout_mode: since_last_usage\n" + validDevPodLimitsYAML + validGitHubConfigYAML, ""},
		{"zero viewer bytes", validServerConfigYAML + "event_viewer:\n  max_rows: 10\n  max_bytes: 0\n" + validEventViewerExtraYAML + "devpod:\n  work_port: 1001\n  helper_port: 1002\n  default_timeout_seconds: 1800\n  default_timeout_mode: since_last_usage\n" + validDevPodLimitsYAML + validGitHubConfigYAML, ""},
		{"zero default timeout seconds", validServerConfigYAML + "event_viewer:\n  max_rows: 10\n  max_bytes: 10\n" + validEventViewerExtraYAML + "devpod:\n  work_port: 1001\n  helper_port: 1002\n  default_timeout_seconds: 0\n  default_timeout_mode: since_last_usage\n" + validDevPodLimitsYAML + validGitHubConfigYAML, ""},
		{"invalid default timeout mode", validServerConfigYAML + "event_viewer:\n  max_rows: 10\n  max_bytes: 10\n" + validEventViewerExtraYAML + "devpod:\n  work_port: 1001\n  helper_port: 1002\n  default_timeout_seconds: 1800\n  default_timeout_mode: forever\n" + validDevPodLimitsYAML + validGitHubConfigYAML, ""},
		{"zero github poll interval", validServerConfigYAML + "event_viewer:\n  max_rows: 10\n  max_bytes: 10\n" + validEventViewerExtraYAML + "devpod:\n  work_port: 1001\n  helper_port: 1002\n  default_timeout_seconds: 1800\n  default_timeout_mode: since_last_usage\n" + validDevPodLimitsYAML + strings.Replace(validGitHubConfigYAML, "poll_interval_seconds: 60", "poll_interval_seconds: 0", 1), ""},
		{"invalid mention handle", validServerConfigYAML + "event_viewer:\n  max_rows: 10\n  max_bytes: 10\n" + validEventViewerExtraYAML + "devpod:\n  work_port: 1001\n  helper_port: 1002\n  default_timeout_seconds: 1800\n  default_timeout_mode: since_last_usage\n" + validDevPodLimitsYAML + strings.Replace(validGitHubConfigYAML, `mention_handle: "@factory"`, `mention_handle: "factory"`, 1), ""},
		{"invalid work port", validServerConfigYAML + "event_viewer:\n  max_rows: 10\n  max_bytes: 10\n" + validEventViewerExtraYAML + "devpod:\n  work_port: 65536\n  helper_port: 1002\n  default_timeout_seconds: 1800\n  default_timeout_mode: since_last_usage\n" + validDevPodLimitsYAML + validGitHubConfigYAML, ""},
		{"invalid helper port", validServerConfigYAML + "event_viewer:\n  max_rows: 10\n  max_bytes: 10\n" + validEventViewerExtraYAML + "devpod:\n  work_port: 1001\n  helper_port: 65536\n  default_timeout_seconds: 1800\n  default_timeout_mode: since_last_usage\n" + validDevPodLimitsYAML + validGitHubConfigYAML, ""},
		{"same ports", validServerConfigYAML + "event_viewer:\n  max_rows: 10\n  max_bytes: 10\n" + validEventViewerExtraYAML + "devpod:\n  work_port: 1001\n  helper_port: 1001\n  default_timeout_seconds: 1800\n  default_timeout_mode: since_last_usage\n" + validDevPodLimitsYAML + validGitHubConfigYAML, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, cfgErr := loadConnectorConfig(writeConnectorConfig(t, test.body))
			if cfgErr != nil {
				t.Fatal(cfgErr)
			}
			if _, err = raw.resolve(); err == nil {
				t.Fatal("resolve unexpectedly succeeded")
			} else if test.missing != "" && !strings.Contains(err.Error(), test.missing) {
				t.Fatalf("error %q does not name %s", err, test.missing)
			}
		})
	}
	if _, extraErr := loadConnectorConfig(writeConnectorConfig(t, validServerConfigYAML+"event_viewer:\n  max_rows: 10\n  max_bytes: 10\n"+validEventViewerExtraYAML+"  extra: true\ndevpod:\n  work_port: 1001\n  helper_port: 1002\n  default_timeout_seconds: 1800\n  default_timeout_mode: after_start\n"+validDevPodLimitsYAML+validGitHubConfigYAML)); extraErr == nil {
		t.Fatal("unknown field unexpectedly accepted")
	}
	resolvedAfterStart, err := loadConnectorConfig(writeConnectorConfig(t, validServerConfigYAML+"event_viewer:\n  max_rows: 10\n  max_bytes: 10\n"+validEventViewerExtraYAML+"devpod:\n  work_port: 1001\n  helper_port: 1002\n  default_timeout_seconds: 900\n  default_timeout_mode: after_start\n"+validDevPodLimitsYAML+validGitHubConfigYAML))
	if err != nil {
		t.Fatal(err)
	}
	if r, err := resolvedAfterStart.resolve(); err != nil || r.DevPodDefaultTimeoutSeconds != 900 || r.DevPodDefaultTimeoutMode != timeoutModeAfterStart {
		t.Fatalf("after_start config = %+v, err = %v", r, err)
	}
}

func TestNondefaultConnectorPortsAndRows(t *testing.T) {
	runtime := connectorRuntimeConfig{ViewerMaxRows: 2, ViewerMaxBytes: 64, WorkPort: 19080, HelperPort: 19081, DevPodLimits: testConnectorRuntime.DevPodLimits}
	cfg := config{podNamespace: "pods", factoryNamespace: "factory", image: "devpod", pullPolicy: "Never", viewerMaxRows: runtime.ViewerMaxRows, viewerMaxBytes: runtime.ViewerMaxBytes, workPort: runtime.WorkPort, helperPort: runtime.HelperPort, devPodLimits: runtime.DevPodLimits}
	s := &service{cfg: cfg}
	pod, err := json.Marshal(s.podSpec(&devPod{ID: "p1"}, &repository{Name: "repo", Credential: credentialNone}))
	if err != nil {
		t.Fatal(err)
	}
	policy, err := json.Marshal(s.networkPolicy("p1", &repository{Name: "repo", URL: "https://127.0.0.1/repo"}))
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{`"containerPort":19080`, `"containerPort":19081`, `"value":"19080"`, `"value":"19081"`, `"DEVPOD_WORKSPACE"`, `"DEVPOD_CREDENTIAL_FILE"`, `"GITHELPER_STATE_DIR"`, `"GITHELPER_HOME"`} {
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
