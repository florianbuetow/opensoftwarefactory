package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMigrateBlobDirEndToEndAndIdempotent(t *testing.T) {
	dir := t.TempDir()
	uuidRun := "01a21af1-810e-7509-811f-19e321fba21c"
	hexRun := "01a21af1810e7509811f19e321fba21c"

	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write("objects/workflows/demo/dev/v1/workflow.json", `{"name":"demo/dev","version":1,"steps":[{"id":"pod","service":"devpod","work_branch":"agent/work-{run}"}]}`)
	write("objects/runs/"+uuidRun+"/run.json", `{"run_id":"`+uuidRun+`","distributed_trace_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","input_artifact":"runs/`+uuidRun+`/input"}`)
	write("meta/runs/"+uuidRun+"/run.json.json", `{"id":"runs/`+uuidRun+`/run.json","trace_id":"`+uuidRun+`","size":1}`)
	write("objects/teams/"+uuidRun+"/team/team.json", `{"lead":"lead"}`)
	write("meta/teams/"+uuidRun+"/team/team.json.json", `{"id":"teams/`+uuidRun+`/team/team.json","trace_id":"`+uuidRun+`","size":15}`)
	write("objects/user-sessions/"+uuidRun+"/chat/session.json", `{"run_id":"`+uuidRun+`"}`)
	write("objects/workflow-executions/exec-1.json", `{"execution_id":"exec-1","run_id":"`+uuidRun+`","artifact_prefix":"runs/`+uuidRun+`"}`)
	write("objects/workflow-events-open/exec-1.json", `{"workflow_id":"`+uuidRun+`","execution_id":"exec-1","run_id":"`+uuidRun+`","artifact_prefix":"runs/`+uuidRun+`"}`)
	write("objects/workflow-event-publications/evt-1.json", `{"event":{"id":"evt-1","run_id":"`+uuidRun+`"}}`)
	write("objects/intake-claims/claim-1.json", `{"run_id":"`+uuidRun+`","binding_id":"b1","event_id":"e1"}`)
	write("objects/measurements/usage/m1.json", `{"id":"m1","kind":"usage","run_id":"`+uuidRun+`","trace_id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","target_run_id":"`+uuidRun+`","producer_run_id":"`+uuidRun+`","artifact_id":"runs/`+uuidRun+`/step","missing":["run_id/legacy"]}`)
	write("objects/evaluation-sets/set-1.json", `{"id":"set-1","runs":[{"trace_id":"`+uuidRun+`","input_artifact":"runs/`+uuidRun+`/input"}]}`)
	write("objects/measurement-projections/factory_measurements/20261121T20.json", `{"stream":"factory_measurements","phase":"complete"}`)
	write("objects/measurement-projections/factory_measurements/20261126T23.json", `{"stream":"factory_measurements","phase":"replay_ready","snapshot_id":"snap-1"}`)
	write("objects/measurement-projection-snapshots/factory_measurements/20261126T23/snap-1/000000.json", `{"snapshot_id":"snap-1","records":[{"replacement":{"run_id":"`+uuidRun+`"}},{"replacement":{"run_id":"`+uuidRun+`"}}]}`)

	evalCfg := filepath.Join(t.TempDir(), "eval.yaml")
	if err := os.WriteFile(evalCfg, []byte("projection:\n  snapshot_chunk_size: 500\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var dryOut bytes.Buffer
	if err := run([]string{"-blob-dir", dir, "-evaluation-config", evalCfg, "-dry-run"}, &dryOut); err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "objects", "runs", uuidRun)); err != nil {
		t.Fatal("dry-run modified disk")
	}

	var out bytes.Buffer
	if err := run([]string{"-blob-dir", dir, "-evaluation-config", evalCfg}, &out); err != nil {
		t.Fatalf("migration failed: %v", err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	readJSON := func(rel string) map[string]any {
		t.Helper()
		raw, readErr := root.ReadFile(rel)
		if readErr != nil {
			t.Fatalf("reading %s: %v", rel, readErr)
		}
		var m map[string]any
		if unmarshalErr := json.Unmarshal(raw, &m); unmarshalErr != nil {
			t.Fatalf("decoding %s: %v", rel, unmarshalErr)
		}
		return m
	}

	wf := readJSON("objects/workflows/demo/dev/v1/workflow.json")
	steps, ok := wf["steps"].([]any)
	if !ok || len(steps) == 0 {
		t.Fatalf("steps = %+v", wf["steps"])
	}
	step, ok := steps[0].(map[string]any)
	if !ok || step["work_branch"] != "agent/work-{trace_id}" {
		t.Fatalf("step = %+v", steps[0])
	}

	runDoc := readJSON("objects/runs/" + hexRun + "/run.json")
	if runDoc["trace_id"] != hexRun || runDoc["run_id"] != nil || runDoc["distributed_trace_id"] != nil || runDoc["input_artifact"] != "runs/"+hexRun+"/input" {
		t.Fatalf("run.json = %+v", runDoc)
	}

	metaDoc := readJSON("meta/runs/" + hexRun + "/run.json.json")
	if metaDoc["id"] != "runs/"+hexRun+"/run.json" || metaDoc["trace_id"] != hexRun {
		t.Fatalf("meta = %+v", metaDoc)
	}

	execDoc := readJSON("objects/workflow-executions/exec-1.json")
	if execDoc["trace_id"] != hexRun || execDoc["run_id"] != nil || execDoc["artifact_prefix"] != "runs/"+hexRun {
		t.Fatalf("exec = %+v", execDoc)
	}

	openDoc := readJSON("objects/workflow-events-open/exec-1.json")
	if openDoc["workflow_id"] != hexRun || openDoc["trace_id"] != hexRun {
		t.Fatalf("open = %+v", openDoc)
	}

	measDoc := readJSON("objects/measurements/usage/m1.json")
	if measDoc["trace_id"] != hexRun || measDoc["target_trace_id"] != hexRun || measDoc["producer_trace_id"] != hexRun || measDoc["artifact_id"] != "runs/"+hexRun+"/step" {
		t.Fatalf("measurement = %+v", measDoc)
	}
	missing, ok := measDoc["missing"].([]any)
	if !ok || len(missing) == 0 || missing[0] != "trace_id/legacy" {
		t.Fatalf("missing = %+v", measDoc["missing"])
	}

	mComplete := readJSON("objects/measurement-projections/factory_measurements/20261121T20.json")
	if mComplete["snapshot_chunk_size"] != float64(500) {
		t.Fatalf("complete manifest chunk size = %v", mComplete["snapshot_chunk_size"])
	}
	mSnap := readJSON("objects/measurement-projections/factory_measurements/20261126T23.json")
	if mSnap["snapshot_chunk_size"] != float64(2) {
		t.Fatalf("snapshot manifest chunk size = %v", mSnap["snapshot_chunk_size"])
	}

	// Second run must be a no-op.
	stats, err := migrateBlobDir(dir, 500, false)
	if err != nil {
		t.Fatalf("second run failed: %v", err)
	}
	if stats != (migrationStats{}) {
		t.Fatalf("second run was not idempotent: %+v", stats)
	}
}

func TestRunRequiresFlagsAndValidConfig(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"-unknown"}, &out); err == nil {
		t.Fatal("unknown flag unexpectedly succeeded")
	}
	if err := run(nil, &out); err == nil || !strings.Contains(err.Error(), "-blob-dir") {
		t.Fatalf("missing blob-dir error = %v", err)
	}
	if err := run([]string{"-blob-dir", t.TempDir()}, &out); err == nil || !strings.Contains(err.Error(), "-evaluation-config") {
		t.Fatalf("missing eval-config error = %v", err)
	}
	badCfg := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(badCfg, []byte("projection:\n  snapshot_chunk_size: 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"-blob-dir", t.TempDir(), "-evaluation-config", badCfg}, &out); err == nil || !strings.Contains(err.Error(), "snapshot_chunk_size") {
		t.Fatalf("bad config error = %v", err)
	}
	invalidCfg := filepath.Join(t.TempDir(), "invalid.yaml")
	if err := os.WriteFile(invalidCfg, []byte("projection: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"-blob-dir", t.TempDir(), "-evaluation-config", invalidCfg}, &out); err == nil || !strings.Contains(err.Error(), "invalid evaluation config") {
		t.Fatalf("invalid config error = %v", err)
	}
	if err := run([]string{"-blob-dir", t.TempDir(), "-evaluation-config", filepath.Join(t.TempDir(), "missing.yaml")}, &out); err == nil {
		t.Fatal("missing config unexpectedly succeeded")
	}
}

func TestMigrationRejectsMalformedStoredDataAndRenameCollisions(t *testing.T) {
	uuidRun := "01a21af1-810e-7509-811f-19e321fba21c"
	hexRun := "01a21af1810e7509811f19e321fba21c"
	tests := []struct {
		name string
		rel  string
		body string
	}{
		{"workflow", "objects/workflows/demo/v1/workflow.json", "{"},
		{"run object", "objects/runs/current/run.json", "{"},
		{"projection manifest", "objects/measurement-projections/stream/hour.json", "{"},
		{"metadata", "meta/runs/current/run.json.json", "{"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, test.rel)
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(test.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := migrateBlobDir(dir, 500, false); err == nil || !strings.Contains(err.Error(), "parsing") {
				t.Fatalf("migration error = %v", err)
			}
		})
	}

	dir := t.TempDir()
	for _, id := range []string{uuidRun, hexRun} {
		if err := os.MkdirAll(filepath.Join(dir, "objects", "runs", id), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := migrateBlobDir(dir, 500, false); err == nil || !strings.Contains(err.Error(), "target already exists") {
		t.Fatalf("rename collision error = %v", err)
	}
}

func TestInferChunkSizeRejectsIncompleteAndInvalidSnapshots(t *testing.T) {
	dir := t.TempDir()
	manifest := map[string]any{"stream": "usage", "snapshot_id": "snap"}
	if got := inferChunkSizeFromSnapshot(dir, "usage/hour.json", manifest); got != 0 {
		t.Fatalf("missing snapshot chunk size = %d", got)
	}
	path := filepath.Join(dir, "measurement-projection-snapshots", "usage", "hour", "snap", "000000.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := inferChunkSizeFromSnapshot(dir, "usage/hour.json", manifest); got != 0 {
		t.Fatalf("invalid snapshot chunk size = %d", got)
	}
	if got := inferChunkSizeFromSnapshot(dir, "usage/hour.json", map[string]any{}); got != 0 {
		t.Fatalf("incomplete manifest chunk size = %d", got)
	}
}
