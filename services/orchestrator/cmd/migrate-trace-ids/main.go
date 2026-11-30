// Command migrate-trace-ids migrates legacy blobstore data in place to match the
// canonical 32-hex trace ID schema, {trace_id} work branch placeholders, and explicit
// projection snapshot chunk sizes:
//
//	go run ./cmd/migrate-trace-ids -blob-dir ../../blobstore/data -evaluation-config ../../../infra/kubernetes/base/evaluation/config.yaml
//
// Running the command again on already-migrated data makes no changes.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

var (
	hyphenatedUUIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	runScopedPrefixRegex  = regexp.MustCompile(`^(runs|teams|user-sessions)/([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})(/.*)?$`)
)

type migrationStats struct {
	RenamedDirs      int
	UpdatedWorkflows int
	UpdatedObjects   int
	UpdatedManifests int
	UpdatedMeta      int
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	fsFlags := flag.NewFlagSet("migrate-trace-ids", flag.ContinueOnError)
	blobDir := fsFlags.String("blob-dir", "", "blobstore data directory containing objects/ and meta/")
	evalConfig := fsFlags.String("evaluation-config", "", "evaluation service config YAML containing projection.snapshot_chunk_size")
	dryRun := fsFlags.Bool("dry-run", false, "report planned changes without modifying files")
	if err := fsFlags.Parse(args); err != nil {
		return err
	}
	if *blobDir == "" {
		return errors.New("-blob-dir is required")
	}
	if *evalConfig == "" {
		return errors.New("-evaluation-config is required")
	}
	chunkSize, err := loadEvaluationSnapshotChunkSize(*evalConfig)
	if err != nil {
		return err
	}
	stats, err := migrateBlobDir(*blobDir, chunkSize, *dryRun)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(
		out,
		"renamed_dirs=%d updated_workflows=%d updated_objects=%d updated_manifests=%d updated_meta=%d dry_run=%v\n",
		stats.RenamedDirs, stats.UpdatedWorkflows, stats.UpdatedObjects, stats.UpdatedManifests, stats.UpdatedMeta, *dryRun,
	)
	return err
}

func loadEvaluationSnapshotChunkSize(path string) (_ int, err error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	var cfg struct {
		Projection struct {
			SnapshotChunkSize *int `yaml:"snapshot_chunk_size"`
		} `yaml:"projection"`
	}
	decoder := yaml.NewDecoder(f)
	if decodeErr := decoder.Decode(&cfg); decodeErr != nil {
		return 0, fmt.Errorf("invalid evaluation config: %w", decodeErr)
	}
	if cfg.Projection.SnapshotChunkSize == nil || *cfg.Projection.SnapshotChunkSize <= 0 {
		return 0, errors.New("projection.snapshot_chunk_size is required and must be greater than zero")
	}
	return *cfg.Projection.SnapshotChunkSize, nil
}

func normalizeTraceID(value string) (string, bool) {
	if !hyphenatedUUIDPattern.MatchString(value) {
		return value, false
	}
	return strings.ToLower(strings.ReplaceAll(value, "-", "")), true
}

func canonicalTraceID(value string) string {
	normalized, ok := normalizeTraceID(value)
	if ok {
		return normalized
	}
	return value
}

func normalizeRunScopedPath(value string) (string, bool) {
	match := runScopedPrefixRegex.FindStringSubmatch(value)
	if match == nil {
		return value, false
	}
	normalized := strings.ToLower(strings.ReplaceAll(match[2], "-", ""))
	return match[1] + "/" + normalized + match[3], true
}

func migrateBlobDir(blobDir string, defaultSnapshotChunkSize int, dryRun bool) (migrationStats, error) {
	var stats migrationStats
	objectsDir := filepath.Join(blobDir, "objects")
	metaDir := filepath.Join(blobDir, "meta")

	if err := migrateWorkflows(objectsDir, dryRun, &stats); err != nil {
		return stats, err
	}
	for _, root := range []string{objectsDir, metaDir} {
		for _, ns := range []string{"runs", "teams", "user-sessions"} {
			if err := renameRunDirs(filepath.Join(root, ns), dryRun, &stats); err != nil {
				return stats, err
			}
		}
	}
	for _, ns := range []string{
		"runs",
		"teams",
		"user-sessions",
		"workflow-executions",
		"workflow-event-publications",
		"workflow-events-open",
		"intake-claims",
		"measurements",
		"gateway-measurements",
		"measurement-operations",
		"measurement-projection-snapshots",
		"evaluation-sets",
	} {
		if err := migrateJSONNamespace(filepath.Join(objectsDir, ns), ns == "workflow-events-open", dryRun, &stats); err != nil {
			return stats, err
		}
	}
	if err := migrateProjectionManifests(objectsDir, defaultSnapshotChunkSize, dryRun, &stats); err != nil {
		return stats, err
	}
	if err := migrateMetaDir(objectsDir, metaDir, dryRun, &stats); err != nil {
		return stats, err
	}
	return stats, nil
}

func migrateWorkflows(objectsDir string, dryRun bool, stats *migrationStats) (err error) {
	rootPath := filepath.Join(objectsDir, "workflows")
	root, err := os.OpenRoot(rootPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	return fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || d.Name() != "workflow.json" {
			return walkErr
		}
		raw, err := root.ReadFile(rel)
		if err != nil {
			return err
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("parsing %s: %w", rel, err)
		}
		steps, ok := doc["steps"].([]any)
		if !ok {
			return nil
		}
		changed := false
		for _, rawStep := range steps {
			step, ok := rawStep.(map[string]any)
			if !ok {
				continue
			}
			wb, ok := step["work_branch"].(string)
			if !ok || !strings.Contains(wb, "{run}") {
				continue
			}
			step["work_branch"] = strings.ReplaceAll(wb, "{run}", "{trace_id}")
			changed = true
		}
		if !changed {
			return nil
		}
		stats.UpdatedWorkflows++
		if dryRun {
			return nil
		}
		return writeJSONRoot(root, rel, doc, true)
	})
}

func renameRunDirs(nsDir string, dryRun bool, stats *migrationStats) error {
	entries, err := os.ReadDir(nsDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		normalized, changed := normalizeTraceID(entry.Name())
		if !changed {
			continue
		}
		src := filepath.Join(nsDir, entry.Name())
		dst := filepath.Join(nsDir, normalized)
		if _, err := os.Stat(dst); err == nil {
			return fmt.Errorf("cannot rename %s to %s: target already exists", src, dst)
		}
		stats.RenamedDirs++
		if !dryRun {
			if err := os.Rename(src, dst); err != nil {
				return fmt.Errorf("renaming %s to %s: %w", src, dst, err)
			}
		}
	}
	return nil
}

func migrateJSONNamespace(nsDir string, rewriteWorkflowID, dryRun bool, stats *migrationStats) (err error) {
	root, err := os.OpenRoot(nsDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	return fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".json") {
			return walkErr
		}
		raw, err := root.ReadFile(rel)
		if err != nil {
			return err
		}
		var doc any
		if unmarshalErr := json.Unmarshal(raw, &doc); unmarshalErr != nil {
			return fmt.Errorf("parsing %s: %w", rel, unmarshalErr)
		}
		if !rewriteValue(doc, rewriteWorkflowID) {
			return nil
		}
		stats.UpdatedObjects++
		if dryRun {
			return nil
		}
		return writeJSONRoot(root, rel, doc, bytes.Contains(raw, []byte("\n")))
	})
}

func rewriteValue(v any, rewriteWorkflowID bool) bool {
	changed := false
	switch node := v.(type) {
	case map[string]any:
		if rewriteObject(node, rewriteWorkflowID) {
			changed = true
		}
		for _, child := range node {
			if rewriteValue(child, rewriteWorkflowID) {
				changed = true
			}
		}
	case []any:
		for _, child := range node {
			if rewriteValue(child, rewriteWorkflowID) {
				changed = true
			}
		}
	}
	return changed
}

func rewriteObject(obj map[string]any, rewriteWorkflowID bool) bool {
	changed := false
	if rawRunID, ok := obj["run_id"].(string); ok {
		obj["trace_id"] = canonicalTraceID(rawRunID)
		delete(obj, "run_id")
		changed = true
	} else if rawTraceID, ok := obj["trace_id"].(string); ok {
		if normalized, ok := normalizeTraceID(rawTraceID); ok {
			obj["trace_id"] = normalized
			changed = true
		}
	}
	if rawTarget, ok := obj["target_run_id"].(string); ok {
		obj["target_trace_id"] = canonicalTraceID(rawTarget)
		delete(obj, "target_run_id")
		changed = true
	}
	if rawProducer, ok := obj["producer_run_id"].(string); ok {
		obj["producer_trace_id"] = canonicalTraceID(rawProducer)
		delete(obj, "producer_run_id")
		changed = true
	}
	if _, exists := obj["distributed_trace_id"]; exists {
		delete(obj, "distributed_trace_id")
		changed = true
	}
	if rewriteWorkflowID {
		if rawWorkflowID, ok := obj["workflow_id"].(string); ok {
			if normalized, ok := normalizeTraceID(rawWorkflowID); ok {
				obj["workflow_id"] = normalized
				changed = true
			}
		}
	}
	for _, key := range []string{"input_artifact", "artifact_prefix", "artifact_id"} {
		if val, ok := obj[key].(string); ok {
			if normalized, ok := normalizeRunScopedPath(val); ok {
				obj[key] = normalized
				changed = true
			}
		}
	}
	if missing, ok := obj["missing"].([]any); ok {
		for i, item := range missing {
			s, ok := item.(string)
			if !ok {
				continue
			}
			if rest, hasPrefix := strings.CutPrefix(s, "run_id/"); hasPrefix {
				missing[i] = "trace_id/" + rest
				changed = true
			}
		}
	}
	return changed
}

func migrateProjectionManifests(objectsDir string, defaultChunkSize int, dryRun bool, stats *migrationStats) (err error) {
	root, err := os.OpenRoot(filepath.Join(objectsDir, "measurement-projections"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	return fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".json") {
			return walkErr
		}
		raw, err := root.ReadFile(rel)
		if err != nil {
			return err
		}
		var manifest map[string]any
		if err := json.Unmarshal(raw, &manifest); err != nil {
			return fmt.Errorf("parsing %s: %w", rel, err)
		}
		if existing, ok := manifest["snapshot_chunk_size"].(float64); ok && existing > 0 {
			return nil
		}
		chunkSize := defaultChunkSize
		if inferred := inferChunkSizeFromSnapshot(objectsDir, rel, manifest); inferred > 0 {
			chunkSize = inferred
		}
		manifest["snapshot_chunk_size"] = chunkSize
		stats.UpdatedManifests++
		if dryRun {
			return nil
		}
		return writeJSONRoot(root, rel, manifest, bytes.Contains(raw, []byte("\n")))
	})
}

func inferChunkSizeFromSnapshot(objectsDir, manifestPath string, manifest map[string]any) int {
	snapshotID, _ := manifest["snapshot_id"].(string)
	stream, _ := manifest["stream"].(string)
	if snapshotID == "" || stream == "" {
		return 0
	}
	hourTag := strings.TrimSuffix(filepath.Base(manifestPath), ".json")
	chunkPath := filepath.Join(objectsDir, "measurement-projection-snapshots", stream, hourTag, snapshotID, "000000.json")
	raw, err := os.ReadFile(filepath.Clean(chunkPath))
	if err != nil {
		return 0
	}
	var chunk struct {
		Records []json.RawMessage `json:"records"`
	}
	if json.Unmarshal(raw, &chunk) != nil {
		return 0
	}
	return len(chunk.Records)
}

func migrateMetaDir(objectsDir, metaDir string, dryRun bool, stats *migrationStats) (err error) {
	metaRoot, err := os.OpenRoot(metaDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, metaRoot.Close()) }()
	objRoot, objErr := os.OpenRoot(objectsDir)
	if objErr == nil {
		defer func() { err = errors.Join(err, objRoot.Close()) }()
	}
	return fs.WalkDir(metaRoot.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".json") {
			return walkErr
		}
		raw, err := metaRoot.ReadFile(rel)
		if err != nil {
			return err
		}
		var meta map[string]any
		if unmarshalErr := json.Unmarshal(raw, &meta); unmarshalErr != nil {
			return fmt.Errorf("parsing meta %s: %w", rel, unmarshalErr)
		}
		changed := false
		if id, ok := meta["id"].(string); ok {
			if normalized, ok := normalizeRunScopedPath(id); ok {
				meta["id"] = normalized
				changed = true
			}
		}
		if traceID, ok := meta["trace_id"].(string); ok {
			if normalized, ok := normalizeTraceID(traceID); ok {
				meta["trace_id"] = normalized
				changed = true
			}
		}
		if objRoot != nil {
			objRel := strings.TrimSuffix(rel, ".json")
			if info, statErr := objRoot.Stat(objRel); statErr == nil && !info.IsDir() {
				if curSize, ok := meta["size"].(float64); !ok || int64(curSize) != info.Size() {
					meta["size"] = info.Size()
					changed = true
				}
			}
		}
		if !changed {
			return nil
		}
		stats.UpdatedMeta++
		if dryRun {
			return nil
		}
		return writeJSONRoot(metaRoot, rel, meta, false)
	})
}

func writeJSONRoot(root *os.Root, rel string, doc any, indent bool) error {
	var data []byte
	var err error
	if indent {
		data, err = json.MarshalIndent(doc, "", "  ")
	} else {
		data, err = json.Marshal(doc)
	}
	if err != nil {
		return err
	}
	return root.WriteFile(rel, append(data, '\n'), 0o600)
}
