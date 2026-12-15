package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// tableBlobManifest documents the blobstore source of truth backing every SQLite metadata table.
// Any new table added to sqldb fails CI unless explicitly registered here as blob-backed metadata.
var tableBlobManifest = map[string]string{
	"runs":                 "runs/<trace_id>/run.json, runs/<trace_id>/metadata.json, workflow-executions/",
	"measurements":         "measurements/<kind>/<id>.json",
	"evaluation_sets":      "evaluation-sets/<id>.json",
	"evaluation_set_runs":  "evaluation-sets/<id>.json (run membership index)",
	"costs":                "measurement-costs/<usage_id>.json",
	"conversions":          "measurement-config/conversions/<from>-<to>.json",
	"config_references":    "immutable config manifests in blobstore (dependency graph index)",
	"config_versions":      "immutable config version blobs in blobstore (catalog index)",
	"function_builds":      "_function_builds/<build_id>.wasm and metadata_object_id in blobstore",
	"function_diagnostics": "diagnostic payload blobs referenced by object_id in blobstore",
	"run_artifacts":        "runs/<trace_id>/... artifact blobs in blobstore (authorization index)",
}

var forbiddenColumnNames = map[string]bool{
	"payload":    true,
	"body":       true,
	"content":    true,
	"data":       true,
	"raw":        true,
	"blob":       true,
	"error":      true,
	"message":    true,
	"text_value": true,
}

const sqlTypeText = "TEXT"

type tableColumnInfo struct {
	name     string
	dataType string
}

func TestSchemaContractStrictBoundedMetadataOnly(t *testing.T) {
	db, err := openDB(":memory:")
	if err != nil {
		t.Fatalf("openDB(:memory:): %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	assertSchemaContract(t, db)
}

func assertSchemaContract(t *testing.T, db *sql.DB) {
	t.Helper()

	rows, err := db.Query(`SELECT name, sql FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatalf("querying sqlite_master: %v", err)
	}
	tables := map[string]string{}
	var tableNames []string
	for rows.Next() {
		var name, ddl string
		if scanErr := rows.Scan(&name, &ddl); scanErr != nil {
			_ = rows.Close()
			t.Fatalf("scanning sqlite_master: %v", scanErr)
		}
		tables[name] = ddl
		tableNames = append(tableNames, name)
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		t.Fatalf("iterating sqlite_master: %v", err)
	}
	if err = rows.Close(); err != nil {
		t.Fatalf("closing sqlite_master rows: %v", err)
	}

	if len(tables) == 0 {
		t.Fatal("expected at least one table in sqldb schema")
	}

	// Verify manifest completeness in both directions.
	for _, name := range tableNames {
		if strings.TrimSpace(tableBlobManifest[name]) == "" {
			t.Errorf("table %q is not registered in tableBlobManifest", name)
		}
	}
	for name := range tableBlobManifest {
		if _, ok := tables[name]; !ok {
			t.Errorf("tableBlobManifest contains unknown table %q", name)
		}
	}

	// Disable foreign keys only for the dynamic CHECK-constraint insert probes so every
	// rejection is guaranteed to come from the CHECK(length(col) <= 128) constraint.
	if _, err = db.Exec(`PRAGMA foreign_keys = OFF;`); err != nil {
		t.Fatalf("disabling foreign_keys for probe: %v", err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`PRAGMA foreign_keys = ON;`) })

	for _, table := range tableNames {
		ddl := tables[table]
		if !strings.HasSuffix(strings.TrimSpace(strings.ToUpper(ddl)), "STRICT") {
			t.Errorf("table %q is not declared STRICT: %s", table, ddl)
		}

		cols := readTableColumns(t, db, table)
		for _, col := range cols {
			colLower := strings.ToLower(col.name)
			if strings.HasSuffix(colLower, "_json") || forbiddenColumnNames[colLower] {
				t.Errorf("table %q has forbidden payload/JSON column %q", table, col.name)
			}

			colType := strings.ToUpper(strings.TrimSpace(col.dataType))
			switch colType {
			case sqlTypeText, "INTEGER", "REAL":
			default:
				t.Errorf("table %q column %q has disallowed type %q (only TEXT, INTEGER, REAL allowed)", table, col.name, col.dataType)
			}

			if colType == sqlTypeText {
				assertTextLengthCheckInDDL(t, table, col.name, ddl)
				assertTextLengthCheckEnforcedAtRuntime(t, db, table, cols, col.name)
			}
		}
	}
}

func readTableColumns(t *testing.T, db *sql.DB, table string) []tableColumnInfo {
	t.Helper()
	rows, err := db.Query(fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		t.Fatalf("PRAGMA table_info(%s): %v", table, err)
	}
	var cols []tableColumnInfo
	for rows.Next() {
		var cid int
		var name, dataType string
		var notNull, pk int
		var dflt any
		if scanErr := rows.Scan(&cid, &name, &dataType, &notNull, &dflt, &pk); scanErr != nil {
			_ = rows.Close()
			t.Fatalf("scanning table_info(%s): %v", table, scanErr)
		}
		cols = append(cols, tableColumnInfo{name: name, dataType: dataType})
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		t.Fatalf("table_info(%s) rows err: %v", table, err)
	}
	if err = rows.Close(); err != nil {
		t.Fatalf("closing table_info(%s): %v", table, err)
	}
	return cols
}

func assertTextLengthCheckInDDL(t *testing.T, table, col, ddl string) {
	t.Helper()
	pattern := fmt.Sprintf(`(?i)CHECK\s*\(\s*length\s*\(\s*%s\s*\)\s*<=\s*(\d+)\s*\)`, regexp.QuoteMeta(col))
	re := regexp.MustCompile(pattern)
	match := re.FindStringSubmatch(ddl)
	if match == nil {
		t.Errorf("table %q TEXT column %q is missing CHECK(length(%s) <= N) in DDL", table, col, col)
		return
	}
	limit, err := strconv.Atoi(match[1])
	if err != nil || limit < 1 || limit > 128 {
		t.Errorf("table %q TEXT column %q has length limit %q, want 1..128", table, col, match[1])
	}
}

func assertTextLengthCheckEnforcedAtRuntime(t *testing.T, db *sql.DB, table string, cols []tableColumnInfo, targetCol string) {
	t.Helper()
	colNames := make([]string, 0, len(cols))
	placeholders := make([]string, 0, len(cols))
	args := make([]any, 0, len(cols))
	tooLong := strings.Repeat("a", 129)

	for _, col := range cols {
		colNames = append(colNames, col.name)
		placeholders = append(placeholders, "?")
		if col.name == targetCol {
			args = append(args, tooLong)
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(col.dataType)) {
		case sqlTypeText:
			args = append(args, "probe")
		case "INTEGER":
			args = append(args, 0)
		case "REAL":
			args = append(args, 0.0)
		default:
			args = append(args, "probe")
		}
	}

	var queryBuilder strings.Builder
	queryBuilder.WriteString("INSERT INTO ")
	queryBuilder.WriteString(table)
	queryBuilder.WriteString(" (")
	queryBuilder.WriteString(strings.Join(colNames, ", "))
	queryBuilder.WriteString(") VALUES (")
	queryBuilder.WriteString(strings.Join(placeholders, ", "))
	queryBuilder.WriteByte(')')
	if _, err := db.Exec(queryBuilder.String(), args...); err == nil {
		t.Errorf("table %q column %q accepted a 129-character string", table, targetCol)
	} else if !strings.Contains(strings.ToLower(err.Error()), "check constraint failed") {
		t.Errorf("table %q column %q rejected 129-char insert with unexpected error (want CHECK constraint failed): %v", table, targetCol, err)
	}
}

func TestLegacyDatabaseAutomaticMigration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	legacyDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("opening legacy db: %v", err)
	}

	const legacySchema = `
CREATE TABLE runs (
	trace_id         TEXT PRIMARY KEY,
	workflow         TEXT NOT NULL DEFAULT '',
	workflow_version INTEGER NOT NULL DEFAULT 0,
	started_at       TEXT NOT NULL DEFAULT '',
	finished_at      TEXT NOT NULL DEFAULT '',
	status           TEXT NOT NULL DEFAULT 'Running',
	started_by       TEXT NOT NULL DEFAULT '',
	input_artifact   TEXT NOT NULL DEFAULT '',
	source           TEXT NOT NULL DEFAULT '',
	error            TEXT NOT NULL DEFAULT '',
	removed          INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE measurements (
	id                    TEXT PRIMARY KEY,
	kind                  TEXT NOT NULL,
	trace_id              TEXT NOT NULL DEFAULT '',
	execution_id          TEXT NOT NULL DEFAULT '',
	workflow              TEXT NOT NULL DEFAULT '',
	agent                 TEXT NOT NULL DEFAULT '',
	vendor                TEXT NOT NULL DEFAULT '',
	model                 TEXT NOT NULL DEFAULT '',
	effort                TEXT NOT NULL DEFAULT '',
	occurred_at           TEXT NOT NULL DEFAULT '',
	input_tokens          INTEGER,
	output_tokens         INTEGER,
	cached_input_tokens   INTEGER,
	uncached_input_tokens INTEGER,
	reasoning_tokens      INTEGER,
	duration_ms           INTEGER,
	metric_name           TEXT NOT NULL DEFAULT '',
	number_value          REAL,
	text_value            TEXT,
	bool_value            INTEGER,
	producer_trace_id     TEXT NOT NULL DEFAULT '',
	target_trace_id       TEXT NOT NULL DEFAULT '',
	artifact_id           TEXT NOT NULL DEFAULT '',
	status                TEXT NOT NULL DEFAULT '',
	missing_json          TEXT NOT NULL DEFAULT '[]'
);
CREATE TABLE evaluation_sets (
	id   TEXT PRIMARY KEY,
	name TEXT NOT NULL
);
CREATE TABLE evaluation_set_runs (
	set_id   TEXT NOT NULL,
	trace_id TEXT NOT NULL,
	PRIMARY KEY(set_id, trace_id),
	FOREIGN KEY(set_id) REFERENCES evaluation_sets(id) ON DELETE CASCADE
);
CREATE TABLE costs (
	usage_id           TEXT PRIMARY KEY,
	amount_numerator   TEXT NOT NULL DEFAULT '',
	amount_denominator TEXT NOT NULL DEFAULT '',
	currency           TEXT NOT NULL DEFAULT '',
	status             TEXT NOT NULL DEFAULT '',
	generation         INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE conversions (
	from_currency TEXT NOT NULL,
	to_currency   TEXT NOT NULL,
	rate          TEXT NOT NULL,
	PRIMARY KEY (from_currency, to_currency)
);
CREATE TABLE config_references (
	source_kind    TEXT NOT NULL,
	source_name    TEXT NOT NULL,
	source_version TEXT NOT NULL,
	target_kind    TEXT NOT NULL,
	target_name    TEXT NOT NULL,
	target_version TEXT NOT NULL,
	PRIMARY KEY (source_kind, source_name, source_version, target_kind, target_name, target_version)
);
CREATE TABLE config_versions (
	kind       TEXT NOT NULL,
	name       TEXT NOT NULL,
	version    TEXT NOT NULL,
	created_at TEXT NOT NULL DEFAULT '',
	creator    TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (kind, name, version)
);
CREATE TABLE function_builds (
	build_id          TEXT PRIMARY KEY,
	creator           TEXT NOT NULL DEFAULT '',
	draft_fingerprint TEXT NOT NULL DEFAULT '',
	object_id         TEXT NOT NULL DEFAULT '',
	wasm_sha256       TEXT NOT NULL DEFAULT '',
	wasm_size         INTEGER NOT NULL DEFAULT 0,
	metadata_json     TEXT NOT NULL DEFAULT '{}',
	created_at        TEXT NOT NULL DEFAULT '',
	expires_at        TEXT NOT NULL DEFAULT ''
);
CREATE TABLE function_diagnostics (
	operation_id      TEXT PRIMARY KEY,
	timestamp         TEXT NOT NULL DEFAULT '',
	severity          TEXT NOT NULL DEFAULT '',
	phase             TEXT NOT NULL DEFAULT '',
	error_code        TEXT NOT NULL DEFAULT '',
	message           TEXT NOT NULL DEFAULT '',
	source_location   TEXT NOT NULL DEFAULT '',
	actor             TEXT NOT NULL DEFAULT '',
	function_ref      TEXT NOT NULL DEFAULT '',
	draft_fingerprint TEXT NOT NULL DEFAULT '',
	wasm_sha256       TEXT NOT NULL DEFAULT '',
	outcome           TEXT NOT NULL DEFAULT '',
	workflow_version  TEXT NOT NULL DEFAULT '',
	trace_id          TEXT NOT NULL DEFAULT '',
	execution_id      TEXT NOT NULL DEFAULT '',
	step_id           TEXT NOT NULL DEFAULT '',
	round             INTEGER NOT NULL DEFAULT 0,
	attempt           INTEGER NOT NULL DEFAULT 0,
	duration_ms       INTEGER NOT NULL DEFAULT 0,
	load_duration_ms  INTEGER NOT NULL DEFAULT 0,
	exec_duration_ms  INTEGER NOT NULL DEFAULT 0,
	input_bytes       INTEGER NOT NULL DEFAULT 0,
	output_bytes      INTEGER NOT NULL DEFAULT 0,
	memory_bytes      INTEGER NOT NULL DEFAULT 0,
	truncated         INTEGER NOT NULL DEFAULT 0,
	details_json      TEXT NOT NULL DEFAULT ''
);
CREATE TABLE run_artifacts (
	object_id    TEXT PRIMARY KEY,
	trace_id     TEXT NOT NULL,
	execution_id TEXT NOT NULL DEFAULT '',
	step_id      TEXT NOT NULL DEFAULT '',
	round        INTEGER NOT NULL DEFAULT 0,
	creator      TEXT NOT NULL DEFAULT '',
	created_at   TEXT NOT NULL DEFAULT ''
);
`
	if _, err = legacyDB.Exec(legacySchema); err != nil {
		_ = legacyDB.Close()
		t.Fatalf("creating legacy schema: %v", err)
	}

	// Seed legacy rows including removed payload columns.
	seedStatements := []string{
		`INSERT INTO runs (trace_id, workflow, workflow_version, started_at, status, error) VALUES ('trace-1', 'demo/a', 2, '2026-01-01T00:00:00Z', 'Failed', 'a very long legacy error message that exceeded 128 chars ` + strings.Repeat("x", 200) + `')`,
		`INSERT INTO measurements (id, kind, trace_id, metric_name, text_value, status, missing_json) VALUES ('m-text', 'judge', 'trace-1', 'review', 'long judge narrative ` + strings.Repeat("y", 200) + `', 'reported', '["foo"]')`,
		`INSERT INTO measurements (id, kind, trace_id, metric_name, number_value, text_value, status, missing_json) VALUES ('m-num', 'judge', 'trace-1', 'score', 0.95, NULL, 'reported', '[]')`,
		`INSERT INTO evaluation_sets (id, name) VALUES ('set-1', 'Regression')`,
		`INSERT INTO evaluation_set_runs (set_id, trace_id) VALUES ('set-1', 'trace-1')`,
		`INSERT INTO config_versions (kind, name, version, created_at, creator) VALUES ('agent', 'test/a', 'v1', '2026-01-01T00:00:00Z', 'seed')`,
		`INSERT INTO function_builds (build_id, creator, object_id, wasm_sha256, wasm_size, metadata_json) VALUES ('b-1', 'alice', '_function_builds/b-1.wasm', 'sha', 42, '{"big":"payload"}')`,
		`INSERT INTO function_diagnostics (operation_id, severity, phase, error_code, message, outcome, trace_id, details_json) VALUES ('op-1', 'error', 'execute', 'panic', 'huge panic stack trace ` + strings.Repeat("z", 200) + `', 'failed', 'trace-1', '{"trace":"stack"}')`,
		`INSERT INTO run_artifacts (object_id, trace_id, step_id, round) VALUES ('runs/trace-1/out', 'trace-1', 'step-1', 1)`,
	}
	for _, stmt := range seedStatements {
		if _, err = legacyDB.Exec(stmt); err != nil {
			_ = legacyDB.Close()
			t.Fatalf("seeding legacy row: %v", err)
		}
	}
	if err = legacyDB.Close(); err != nil {
		t.Fatalf("closing legacy db: %v", err)
	}

	// Open with openDB to trigger automatic transactional migration.
	migratedDB, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB migrating legacy db: %v", err)
	}

	// Verify existing rows were preserved accurately.
	var wf, status string
	var wfVer int
	if err = migratedDB.QueryRow(`SELECT workflow, workflow_version, status FROM runs WHERE trace_id = 'trace-1'`).Scan(&wf, &wfVer, &status); err != nil {
		t.Fatalf("querying migrated run: %v", err)
	}
	if wf != "demo/a" || wfVer != 2 || status != "Failed" {
		t.Fatalf("migrated run = (%q, %d, %q), want (demo/a, 2, Failed)", wf, wfVer, status)
	}

	var hasText1, hasText2 int
	if err = migratedDB.QueryRow(`SELECT has_text FROM measurements WHERE id = 'm-text'`).Scan(&hasText1); err != nil {
		t.Fatalf("querying m-text: %v", err)
	}
	if err = migratedDB.QueryRow(`SELECT has_text FROM measurements WHERE id = 'm-num'`).Scan(&hasText2); err != nil {
		t.Fatalf("querying m-num: %v", err)
	}
	if hasText1 != 1 || hasText2 != 0 {
		t.Fatalf("migrated has_text = (%d, %d), want (1, 0)", hasText1, hasText2)
	}

	var cfgState, retirementID string
	if err = migratedDB.QueryRow(`SELECT state, retirement_id FROM config_versions WHERE kind='agent' AND name='test/a' AND version='v1'`).Scan(&cfgState, &retirementID); err != nil {
		t.Fatalf("querying migrated config_versions: %v", err)
	}
	if cfgState != configStateActive || retirementID != "" {
		t.Fatalf("migrated config_versions state = (%q, %q), want (active, '')", cfgState, retirementID)
	}

	var setTrace string
	if err = migratedDB.QueryRow(`SELECT trace_id FROM evaluation_set_runs WHERE set_id = 'set-1'`).Scan(&setTrace); err != nil || setTrace != "trace-1" {
		t.Fatalf("migrated evaluation_set_runs = (%q, %v), want trace-1", setTrace, err)
	}

	var buildObj, buildMetaObj string
	if err = migratedDB.QueryRow(`SELECT object_id, metadata_object_id FROM function_builds WHERE build_id = 'b-1'`).Scan(&buildObj, &buildMetaObj); err != nil || buildObj != "_function_builds/b-1.wasm" || buildMetaObj != "" {
		t.Fatalf("migrated function_builds = (%q, %q, %v)", buildObj, buildMetaObj, err)
	}

	var diagCode, diagObj string
	if err = migratedDB.QueryRow(`SELECT error_code, object_id FROM function_diagnostics WHERE operation_id = 'op-1'`).Scan(&diagCode, &diagObj); err != nil || diagCode != "panic" || diagObj != "" {
		t.Fatalf("migrated function_diagnostics = (%q, %q, %v)", diagCode, diagObj, err)
	}

	// Verify removed columns are gone and full schema contract (STRICT + CHECK <= 128) passes.
	assertSchemaContract(t, migratedDB)

	if err = migratedDB.Close(); err != nil {
		t.Fatalf("closing migrated db: %v", err)
	}

	// Re-opening must be idempotent and preserve data.
	reopenedDB, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("reopening migrated db: %v", err)
	}
	t.Cleanup(func() { _ = reopenedDB.Close() })
	var count int
	if err = reopenedDB.QueryRow(`SELECT COUNT(*) FROM runs WHERE trace_id = 'trace-1'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("after reopen runs count = (%d, %v), want 1", count, err)
	}
}

func TestOpenDBAndSchemaMigrationEdgeCases(t *testing.T) {
	t.Run("openDB fails when parent directory is a regular file", func(t *testing.T) {
		blocker := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := openDB(filepath.Join(blocker, "nested", "sqldb.sqlite")); err == nil || !strings.Contains(err.Error(), "creating db directory") {
			t.Fatalf("expected creating db directory error, got %v", err)
		}
	})

	t.Run("openDB fails when target path is a directory", func(t *testing.T) {
		if _, err := openDB(t.TempDir()); err == nil {
			t.Fatal("expected error opening directory as sqlite db")
		}
	})

	t.Run("initSchema fails on closed db and missing index column", func(t *testing.T) {
		closedDB, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		_ = closedDB.Close()
		if err = initSchema(closedDB); err == nil || !strings.Contains(err.Error(), "initializing table") {
			t.Fatalf("expected initializing table error, got %v", err)
		}

		badIdxDB, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = badIdxDB.Close() })
		if _, err = badIdxDB.Exec(`CREATE TABLE runs (trace_id TEXT PRIMARY KEY) STRICT;`); err != nil {
			t.Fatal(err)
		}
		if err = initSchema(badIdxDB); err == nil || !strings.Contains(err.Error(), "initializing index") {
			t.Fatalf("expected initializing index error, got %v", err)
		}
	})

	t.Run("tableNeedsMigration detects missing table, column count, column name, and missing CHECK", func(t *testing.T) {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })

		evalSpec := &tableSpec{
			name: "evaluation_sets",
			columns: []columnSpec{
				{name: "id", isText: true, defaultExpr: "''"},
				{name: "name", isText: true, defaultExpr: "''"},
			},
		}

		// Missing table in sqlite_master.
		if _, err = tableNeedsMigration(db, evalSpec); err == nil {
			t.Fatal("expected error when table does not exist")
		}

		// STRICT table with wrong column count.
		if _, err = db.Exec(`CREATE TABLE evaluation_sets (id TEXT PRIMARY KEY CHECK(length(id) <= 128)) STRICT;`); err != nil {
			t.Fatal(err)
		}
		if needs, checkErr := tableNeedsMigration(db, evalSpec); checkErr != nil || !needs {
			t.Fatalf("wrong column count: got (%v, %v), want (true, nil)", needs, checkErr)
		}

		// STRICT table with matching column count but mismatched column name.
		if _, err = db.Exec(`DROP TABLE evaluation_sets; CREATE TABLE evaluation_sets (id TEXT PRIMARY KEY CHECK(length(id) <= 128), title TEXT NOT NULL CHECK(length(title) <= 128)) STRICT;`); err != nil {
			t.Fatal(err)
		}
		if needs, checkErr := tableNeedsMigration(db, evalSpec); checkErr != nil || !needs {
			t.Fatalf("mismatched column name: got (%v, %v), want (true, nil)", needs, checkErr)
		}

		// STRICT table with matching columns but missing CHECK(length(name) <= 128).
		if _, err = db.Exec(`DROP TABLE evaluation_sets; CREATE TABLE evaluation_sets (id TEXT PRIMARY KEY CHECK(length(id) <= 128), name TEXT NOT NULL) STRICT;`); err != nil {
			t.Fatal(err)
		}
		if needs, checkErr := tableNeedsMigration(db, evalSpec); checkErr != nil || !needs {
			t.Fatalf("missing CHECK constraint: got (%v, %v), want (true, nil)", needs, checkErr)
		}

		// Closed DB returns error from tableColumns and migrateSchema.
		_ = db.Close()
		if _, err = tableColumns(db, "evaluation_sets"); err == nil {
			t.Fatal("expected tableColumns error on closed db")
		}
		if err = migrateSchema(db); err == nil {
			t.Fatal("expected migrateSchema error on closed db")
		}
	})

	t.Run("migrateTable handles measurements has_text variants", func(t *testing.T) {
		// Case 1: non-STRICT measurements table that already has has_text.
		dbPath1 := filepath.Join(t.TempDir(), "has-text.db")
		raw1, err := sql.Open("sqlite", dbPath1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = raw1.Exec(`CREATE TABLE measurements (id TEXT PRIMARY KEY, kind TEXT NOT NULL, trace_id TEXT NOT NULL DEFAULT '', occurred_at TEXT NOT NULL DEFAULT '', metric_name TEXT NOT NULL DEFAULT '', has_text INTEGER NOT NULL DEFAULT 0);`); err != nil {
			_ = raw1.Close()
			t.Fatal(err)
		}
		if _, err = raw1.Exec(`INSERT INTO measurements (id, kind, trace_id, metric_name, has_text) VALUES ('m-1', 'judge', 't-1', 'notes', 1);`); err != nil {
			_ = raw1.Close()
			t.Fatal(err)
		}
		_ = raw1.Close()

		migrated1, err := openDB(dbPath1)
		if err != nil {
			t.Fatalf("openDB migrating measurements with has_text: %v", err)
		}
		t.Cleanup(func() { _ = migrated1.Close() })
		var hasText int
		if err = migrated1.QueryRow(`SELECT has_text FROM measurements WHERE id = 'm-1'`).Scan(&hasText); err != nil || hasText != 1 {
			t.Fatalf("preserved has_text = (%d, %v), want (1, nil)", hasText, err)
		}

		// Case 2: non-STRICT measurements table with neither has_text nor text_value.
		dbPath2 := filepath.Join(t.TempDir(), "no-text.db")
		raw2, err := sql.Open("sqlite", dbPath2)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = raw2.Exec(`CREATE TABLE measurements (id TEXT PRIMARY KEY, kind TEXT NOT NULL, trace_id TEXT NOT NULL DEFAULT '', occurred_at TEXT NOT NULL DEFAULT '', metric_name TEXT NOT NULL DEFAULT '');`); err != nil {
			_ = raw2.Close()
			t.Fatal(err)
		}
		if _, err = raw2.Exec(`INSERT INTO measurements (id, kind, trace_id, metric_name) VALUES ('m-2', 'judge', 't-2', 'score');`); err != nil {
			_ = raw2.Close()
			t.Fatal(err)
		}
		_ = raw2.Close()

		migrated2, err := openDB(dbPath2)
		if err != nil {
			t.Fatalf("openDB migrating measurements without has_text/text_value: %v", err)
		}
		t.Cleanup(func() { _ = migrated2.Close() })
		if err = migrated2.QueryRow(`SELECT has_text FROM measurements WHERE id = 'm-2'`).Scan(&hasText); err != nil || hasText != 0 {
			t.Fatalf("defaulted has_text = (%d, %v), want (0, nil)", hasText, err)
		}
	})

	t.Run("openDB rolls back migration when legacy row violates CHECK constraint", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "too-long.db")
		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = raw.Exec(`CREATE TABLE evaluation_sets (id TEXT PRIMARY KEY, name TEXT NOT NULL);`); err != nil {
			_ = raw.Close()
			t.Fatal(err)
		}
		if _, err = raw.Exec(`INSERT INTO evaluation_sets (id, name) VALUES ('set-1', ?);`, strings.Repeat("x", 129)); err != nil {
			_ = raw.Close()
			t.Fatal(err)
		}
		_ = raw.Close()

		if _, err = openDB(dbPath); err == nil || !strings.Contains(err.Error(), "migrating table evaluation_sets") {
			t.Fatalf("expected migration CHECK failure, got %v", err)
		}
	})
}
