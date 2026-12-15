package main

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

type columnSpec struct {
	name        string
	defaultExpr string
	isText      bool
}

type tableSpec struct {
	name    string
	bodySQL string
	indexes []string
	columns []columnSpec
}

var schemaTables = []tableSpec{
	{
		name: "runs",
		bodySQL: `
	trace_id         TEXT PRIMARY KEY CHECK(length(trace_id) <= 128),
	workflow         TEXT NOT NULL DEFAULT '' CHECK(length(workflow) <= 128),
	workflow_version INTEGER NOT NULL DEFAULT 0,
	started_at       TEXT NOT NULL DEFAULT '' CHECK(length(started_at) <= 128),
	finished_at      TEXT NOT NULL DEFAULT '' CHECK(length(finished_at) <= 128),
	status           TEXT NOT NULL DEFAULT 'Running' CHECK(length(status) <= 128),
	started_by       TEXT NOT NULL DEFAULT '' CHECK(length(started_by) <= 128),
	input_artifact   TEXT NOT NULL DEFAULT '' CHECK(length(input_artifact) <= 128),
	source           TEXT NOT NULL DEFAULT '' CHECK(length(source) <= 128),
	removed          INTEGER NOT NULL DEFAULT 0
`,
		indexes: []string{
			`CREATE INDEX IF NOT EXISTS idx_runs_started_at ON runs(started_at DESC);`,
			`CREATE INDEX IF NOT EXISTS idx_runs_status ON runs(status);`,
			`CREATE INDEX IF NOT EXISTS idx_runs_source_started ON runs(source, started_at DESC);`,
		},
		columns: []columnSpec{
			{name: "trace_id", isText: true, defaultExpr: "''"},
			{name: "workflow", isText: true, defaultExpr: "''"},
			{name: "workflow_version", defaultExpr: "0"},
			{name: "started_at", isText: true, defaultExpr: "''"},
			{name: "finished_at", isText: true, defaultExpr: "''"},
			{name: "status", isText: true, defaultExpr: "'Running'"},
			{name: "started_by", isText: true, defaultExpr: "''"},
			{name: "input_artifact", isText: true, defaultExpr: "''"},
			{name: "source", isText: true, defaultExpr: "''"},
			{name: "removed", defaultExpr: "0"},
		},
	},
	{
		name: "measurements",
		bodySQL: `
	id                    TEXT PRIMARY KEY CHECK(length(id) <= 128),
	kind                  TEXT NOT NULL CHECK(length(kind) <= 128),
	trace_id              TEXT NOT NULL DEFAULT '' CHECK(length(trace_id) <= 128),
	execution_id          TEXT NOT NULL DEFAULT '' CHECK(length(execution_id) <= 128),
	workflow              TEXT NOT NULL DEFAULT '' CHECK(length(workflow) <= 128),
	agent                 TEXT NOT NULL DEFAULT '' CHECK(length(agent) <= 128),
	vendor                TEXT NOT NULL DEFAULT '' CHECK(length(vendor) <= 128),
	model                 TEXT NOT NULL DEFAULT '' CHECK(length(model) <= 128),
	effort                TEXT NOT NULL DEFAULT '' CHECK(length(effort) <= 128),
	occurred_at           TEXT NOT NULL DEFAULT '' CHECK(length(occurred_at) <= 128),
	input_tokens          INTEGER,
	output_tokens         INTEGER,
	cached_input_tokens   INTEGER,
	uncached_input_tokens INTEGER,
	reasoning_tokens      INTEGER,
	duration_ms           INTEGER,
	metric_name           TEXT NOT NULL DEFAULT '' CHECK(length(metric_name) <= 128),
	number_value          REAL,
	has_text              INTEGER NOT NULL DEFAULT 0,
	bool_value            INTEGER,
	producer_trace_id     TEXT NOT NULL DEFAULT '' CHECK(length(producer_trace_id) <= 128),
	target_trace_id       TEXT NOT NULL DEFAULT '' CHECK(length(target_trace_id) <= 128),
	artifact_id           TEXT NOT NULL DEFAULT '' CHECK(length(artifact_id) <= 128),
	status                TEXT NOT NULL DEFAULT '' CHECK(length(status) <= 128)
`,
		indexes: []string{
			`CREATE INDEX IF NOT EXISTS idx_measurements_kind_occurred ON measurements(kind, occurred_at);`,
			`CREATE INDEX IF NOT EXISTS idx_measurements_trace_id ON measurements(trace_id);`,
		},
		columns: []columnSpec{
			{name: "id", isText: true, defaultExpr: "''"},
			{name: "kind", isText: true, defaultExpr: "''"},
			{name: "trace_id", isText: true, defaultExpr: "''"},
			{name: "execution_id", isText: true, defaultExpr: "''"},
			{name: "workflow", isText: true, defaultExpr: "''"},
			{name: "agent", isText: true, defaultExpr: "''"},
			{name: "vendor", isText: true, defaultExpr: "''"},
			{name: "model", isText: true, defaultExpr: "''"},
			{name: "effort", isText: true, defaultExpr: "''"},
			{name: "occurred_at", isText: true, defaultExpr: "''"},
			{name: "input_tokens", defaultExpr: "NULL"},
			{name: "output_tokens", defaultExpr: "NULL"},
			{name: "cached_input_tokens", defaultExpr: "NULL"},
			{name: "uncached_input_tokens", defaultExpr: "NULL"},
			{name: "reasoning_tokens", defaultExpr: "NULL"},
			{name: "duration_ms", defaultExpr: "NULL"},
			{name: "metric_name", isText: true, defaultExpr: "''"},
			{name: "number_value", defaultExpr: "NULL"},
			{name: "has_text", defaultExpr: "0"},
			{name: "bool_value", defaultExpr: "NULL"},
			{name: "producer_trace_id", isText: true, defaultExpr: "''"},
			{name: "target_trace_id", isText: true, defaultExpr: "''"},
			{name: "artifact_id", isText: true, defaultExpr: "''"},
			{name: "status", isText: true, defaultExpr: "''"},
		},
	},
	{
		name: "evaluation_sets",
		bodySQL: `
	id   TEXT PRIMARY KEY CHECK(length(id) <= 128),
	name TEXT NOT NULL CHECK(length(name) <= 128)
`,
		columns: []columnSpec{
			{name: "id", isText: true, defaultExpr: "''"},
			{name: "name", isText: true, defaultExpr: "''"},
		},
	},
	{
		name: "evaluation_set_runs",
		bodySQL: `
	set_id   TEXT NOT NULL CHECK(length(set_id) <= 128),
	trace_id TEXT NOT NULL CHECK(length(trace_id) <= 128),
	PRIMARY KEY(set_id, trace_id),
	FOREIGN KEY(set_id) REFERENCES evaluation_sets(id) ON DELETE CASCADE
`,
		indexes: []string{
			`CREATE INDEX IF NOT EXISTS idx_evaluation_set_runs_trace ON evaluation_set_runs(trace_id);`,
		},
		columns: []columnSpec{
			{name: "set_id", isText: true, defaultExpr: "''"},
			{name: "trace_id", isText: true, defaultExpr: "''"},
		},
	},
	{
		name: "costs",
		bodySQL: `
	usage_id           TEXT PRIMARY KEY CHECK(length(usage_id) <= 128),
	amount_numerator   TEXT NOT NULL DEFAULT '' CHECK(length(amount_numerator) <= 128),
	amount_denominator TEXT NOT NULL DEFAULT '' CHECK(length(amount_denominator) <= 128),
	currency           TEXT NOT NULL DEFAULT '' CHECK(length(currency) <= 128),
	status             TEXT NOT NULL DEFAULT '' CHECK(length(status) <= 128),
	generation         INTEGER NOT NULL DEFAULT 0
`,
		columns: []columnSpec{
			{name: "usage_id", isText: true, defaultExpr: "''"},
			{name: "amount_numerator", isText: true, defaultExpr: "''"},
			{name: "amount_denominator", isText: true, defaultExpr: "''"},
			{name: "currency", isText: true, defaultExpr: "''"},
			{name: "status", isText: true, defaultExpr: "''"},
			{name: "generation", defaultExpr: "0"},
		},
	},
	{
		name: "conversions",
		bodySQL: `
	from_currency TEXT NOT NULL CHECK(length(from_currency) <= 128),
	to_currency   TEXT NOT NULL CHECK(length(to_currency) <= 128),
	rate          TEXT NOT NULL CHECK(length(rate) <= 128),
	PRIMARY KEY (from_currency, to_currency)
`,
		columns: []columnSpec{
			{name: "from_currency", isText: true, defaultExpr: "''"},
			{name: "to_currency", isText: true, defaultExpr: "''"},
			{name: "rate", isText: true, defaultExpr: "''"},
		},
	},
	{
		name: "config_references",
		bodySQL: `
	source_kind    TEXT NOT NULL CHECK(length(source_kind) <= 128),
	source_name    TEXT NOT NULL CHECK(length(source_name) <= 128),
	source_version TEXT NOT NULL CHECK(length(source_version) <= 128),
	target_kind    TEXT NOT NULL CHECK(length(target_kind) <= 128),
	target_name    TEXT NOT NULL CHECK(length(target_name) <= 128),
	target_version TEXT NOT NULL CHECK(length(target_version) <= 128),
	PRIMARY KEY (source_kind, source_name, source_version, target_kind, target_name, target_version)
`,
		indexes: []string{
			`CREATE INDEX IF NOT EXISTS idx_config_references_target ON config_references(target_kind, target_name, target_version);`,
		},
		columns: []columnSpec{
			{name: "source_kind", isText: true, defaultExpr: "''"},
			{name: "source_name", isText: true, defaultExpr: "''"},
			{name: "source_version", isText: true, defaultExpr: "''"},
			{name: "target_kind", isText: true, defaultExpr: "''"},
			{name: "target_name", isText: true, defaultExpr: "''"},
			{name: "target_version", isText: true, defaultExpr: "''"},
		},
	},
	{
		name: "config_versions",
		bodySQL: `
	kind          TEXT NOT NULL CHECK(length(kind) <= 128),
	name          TEXT NOT NULL CHECK(length(name) <= 128),
	version       TEXT NOT NULL CHECK(length(version) <= 128),
	created_at    TEXT NOT NULL DEFAULT '' CHECK(length(created_at) <= 128),
	creator       TEXT NOT NULL DEFAULT '' CHECK(length(creator) <= 128),
	state         TEXT NOT NULL DEFAULT 'active' CHECK(length(state) <= 128),
	retirement_id TEXT NOT NULL DEFAULT '' CHECK(length(retirement_id) <= 128),
	PRIMARY KEY (kind, name, version)
`,
		indexes: []string{
			`CREATE INDEX IF NOT EXISTS idx_config_versions_kind_name ON config_versions(kind, name, version);`,
		},
		columns: []columnSpec{
			{name: "kind", isText: true, defaultExpr: "''"},
			{name: "name", isText: true, defaultExpr: "''"},
			{name: "version", isText: true, defaultExpr: "''"},
			{name: "created_at", isText: true, defaultExpr: "''"},
			{name: "creator", isText: true, defaultExpr: "''"},
			{name: "state", isText: true, defaultExpr: "'active'"},
			{name: "retirement_id", isText: true, defaultExpr: "''"},
		},
	},
	{
		name: "function_builds",
		bodySQL: `
	build_id           TEXT PRIMARY KEY CHECK(length(build_id) <= 128),
	creator            TEXT NOT NULL DEFAULT '' CHECK(length(creator) <= 128),
	draft_fingerprint  TEXT NOT NULL DEFAULT '' CHECK(length(draft_fingerprint) <= 128),
	object_id          TEXT NOT NULL DEFAULT '' CHECK(length(object_id) <= 128),
	wasm_sha256        TEXT NOT NULL DEFAULT '' CHECK(length(wasm_sha256) <= 128),
	wasm_size          INTEGER NOT NULL DEFAULT 0,
	metadata_object_id TEXT NOT NULL DEFAULT '' CHECK(length(metadata_object_id) <= 128),
	created_at         TEXT NOT NULL DEFAULT '' CHECK(length(created_at) <= 128),
	expires_at         TEXT NOT NULL DEFAULT '' CHECK(length(expires_at) <= 128)
`,
		indexes: []string{
			`CREATE INDEX IF NOT EXISTS idx_function_builds_expires_at ON function_builds(expires_at);`,
		},
		columns: []columnSpec{
			{name: "build_id", isText: true, defaultExpr: "''"},
			{name: "creator", isText: true, defaultExpr: "''"},
			{name: "draft_fingerprint", isText: true, defaultExpr: "''"},
			{name: "object_id", isText: true, defaultExpr: "''"},
			{name: "wasm_sha256", isText: true, defaultExpr: "''"},
			{name: "wasm_size", defaultExpr: "0"},
			{name: "metadata_object_id", isText: true, defaultExpr: "''"},
			{name: "created_at", isText: true, defaultExpr: "''"},
			{name: "expires_at", isText: true, defaultExpr: "''"},
		},
	},
	{
		name: "function_diagnostics",
		bodySQL: `
	operation_id      TEXT PRIMARY KEY CHECK(length(operation_id) <= 128),
	timestamp         TEXT NOT NULL DEFAULT '' CHECK(length(timestamp) <= 128),
	severity          TEXT NOT NULL DEFAULT '' CHECK(length(severity) <= 128),
	phase             TEXT NOT NULL DEFAULT '' CHECK(length(phase) <= 128),
	error_code        TEXT NOT NULL DEFAULT '' CHECK(length(error_code) <= 128),
	source_location   TEXT NOT NULL DEFAULT '' CHECK(length(source_location) <= 128),
	actor             TEXT NOT NULL DEFAULT '' CHECK(length(actor) <= 128),
	function_ref      TEXT NOT NULL DEFAULT '' CHECK(length(function_ref) <= 128),
	draft_fingerprint TEXT NOT NULL DEFAULT '' CHECK(length(draft_fingerprint) <= 128),
	wasm_sha256       TEXT NOT NULL DEFAULT '' CHECK(length(wasm_sha256) <= 128),
	outcome           TEXT NOT NULL DEFAULT '' CHECK(length(outcome) <= 128),
	workflow_version  TEXT NOT NULL DEFAULT '' CHECK(length(workflow_version) <= 128),
	trace_id          TEXT NOT NULL DEFAULT '' CHECK(length(trace_id) <= 128),
	execution_id      TEXT NOT NULL DEFAULT '' CHECK(length(execution_id) <= 128),
	step_id           TEXT NOT NULL DEFAULT '' CHECK(length(step_id) <= 128),
	round             INTEGER NOT NULL DEFAULT 0,
	attempt           INTEGER NOT NULL DEFAULT 0,
	duration_ms       INTEGER NOT NULL DEFAULT 0,
	load_duration_ms  INTEGER NOT NULL DEFAULT 0,
	exec_duration_ms  INTEGER NOT NULL DEFAULT 0,
	input_bytes       INTEGER NOT NULL DEFAULT 0,
	output_bytes      INTEGER NOT NULL DEFAULT 0,
	memory_bytes      INTEGER NOT NULL DEFAULT 0,
	truncated         INTEGER NOT NULL DEFAULT 0,
	object_id         TEXT NOT NULL DEFAULT '' CHECK(length(object_id) <= 128)
`,
		indexes: []string{
			`CREATE INDEX IF NOT EXISTS idx_function_diagnostics_trace_id ON function_diagnostics(trace_id);`,
		},
		columns: []columnSpec{
			{name: "operation_id", isText: true, defaultExpr: "''"},
			{name: "timestamp", isText: true, defaultExpr: "''"},
			{name: "severity", isText: true, defaultExpr: "''"},
			{name: "phase", isText: true, defaultExpr: "''"},
			{name: "error_code", isText: true, defaultExpr: "''"},
			{name: "source_location", isText: true, defaultExpr: "''"},
			{name: "actor", isText: true, defaultExpr: "''"},
			{name: "function_ref", isText: true, defaultExpr: "''"},
			{name: "draft_fingerprint", isText: true, defaultExpr: "''"},
			{name: "wasm_sha256", isText: true, defaultExpr: "''"},
			{name: "outcome", isText: true, defaultExpr: "''"},
			{name: "workflow_version", isText: true, defaultExpr: "''"},
			{name: "trace_id", isText: true, defaultExpr: "''"},
			{name: "execution_id", isText: true, defaultExpr: "''"},
			{name: "step_id", isText: true, defaultExpr: "''"},
			{name: "round", defaultExpr: "0"},
			{name: "attempt", defaultExpr: "0"},
			{name: "duration_ms", defaultExpr: "0"},
			{name: "load_duration_ms", defaultExpr: "0"},
			{name: "exec_duration_ms", defaultExpr: "0"},
			{name: "input_bytes", defaultExpr: "0"},
			{name: "output_bytes", defaultExpr: "0"},
			{name: "memory_bytes", defaultExpr: "0"},
			{name: "truncated", defaultExpr: "0"},
			{name: "object_id", isText: true, defaultExpr: "''"},
		},
	},
	{
		name: "run_artifacts",
		bodySQL: `
	object_id    TEXT PRIMARY KEY CHECK(length(object_id) <= 128),
	trace_id     TEXT NOT NULL CHECK(length(trace_id) <= 128),
	execution_id TEXT NOT NULL DEFAULT '' CHECK(length(execution_id) <= 128),
	step_id      TEXT NOT NULL DEFAULT '' CHECK(length(step_id) <= 128),
	round        INTEGER NOT NULL DEFAULT 0,
	creator      TEXT NOT NULL DEFAULT '' CHECK(length(creator) <= 128),
	created_at   TEXT NOT NULL DEFAULT '' CHECK(length(created_at) <= 128)
`,
		indexes: []string{
			`CREATE INDEX IF NOT EXISTS idx_run_artifacts_trace ON run_artifacts(trace_id, object_id);`,
		},
		columns: []columnSpec{
			{name: "object_id", isText: true, defaultExpr: "''"},
			{name: "trace_id", isText: true, defaultExpr: "''"},
			{name: "execution_id", isText: true, defaultExpr: "''"},
			{name: "step_id", isText: true, defaultExpr: "''"},
			{name: "round", defaultExpr: "0"},
			{name: "creator", isText: true, defaultExpr: "''"},
			{name: "created_at", isText: true, defaultExpr: "''"},
		},
	},
}

func openDB(path string) (*sql.DB, error) {
	if path != ":memory:" {
		clean := filepath.Clean(path)
		if err := os.MkdirAll(filepath.Dir(clean), 0o750); err != nil {
			return nil, fmt.Errorf("creating db directory: %w", err)
		}
		path = clean
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("opening sqlite %s: %w", path, err)
	}
	// Single connection serializes all SQLite writes safely and prevents SQLITE_BUSY races.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	for _, pragma := range []string{
		"PRAGMA temp_store=MEMORY;",
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA foreign_keys=ON;",
	} {
		if _, err := db.Exec(pragma); err != nil {
			return nil, closeAfter(fmt.Errorf("applying %s: %w", pragma, err), db)
		}
	}
	if err := initSchema(db); err != nil {
		return nil, closeAfter(err, db)
	}
	if err := migrateSchema(db); err != nil {
		return nil, closeAfter(err, db)
	}
	return db, nil
}

func initSchema(db *sql.DB) error {
	for _, spec := range schemaTables {
		ddl := fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (%s) STRICT;", spec.name, spec.bodySQL)
		if _, err := db.Exec(ddl); err != nil {
			return fmt.Errorf("initializing table %s: %w", spec.name, err)
		}
		for _, idx := range spec.indexes {
			if _, err := db.Exec(idx); err != nil {
				return fmt.Errorf("initializing index for %s: %w", spec.name, err)
			}
		}
	}
	return nil
}

func migrateSchema(db *sql.DB) (err error) {
	var toMigrate []*tableSpec
	for i := range schemaTables {
		spec := &schemaTables[i]
		needs, checkErr := tableNeedsMigration(db, spec)
		if checkErr != nil {
			return checkErr
		}
		if needs {
			toMigrate = append(toMigrate, spec)
		}
	}
	if len(toMigrate) == 0 {
		return nil
	}

	if _, err = db.Exec(`PRAGMA foreign_keys = OFF;`); err != nil {
		return fmt.Errorf("disabling foreign keys for schema migration: %w", err)
	}
	defer func() {
		if _, fkErr := db.Exec(`PRAGMA foreign_keys = ON;`); fkErr != nil {
			err = errors.Join(err, fmt.Errorf("re-enabling foreign keys after schema migration: %w", fkErr))
		}
	}()

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("starting schema migration transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, fmt.Errorf("rolling back schema migration: %w", rollbackErr))
		}
	}()

	for _, spec := range toMigrate {
		if err = migrateTable(tx, spec); err != nil {
			return fmt.Errorf("migrating table %s: %w", spec.name, err)
		}
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("committing schema migration: %w", err)
	}
	return nil
}

func tableNeedsMigration(db *sql.DB, spec *tableSpec) (bool, error) {
	var ddl string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, spec.name).Scan(&ddl); err != nil {
		return false, fmt.Errorf("reading sqlite_master for %s: %w", spec.name, err)
	}
	if !strings.HasSuffix(strings.TrimSpace(strings.ToUpper(ddl)), "STRICT") {
		return true, nil
	}
	existing, err := tableColumns(db, spec.name)
	if err != nil {
		return false, err
	}
	if len(existing) != len(spec.columns) {
		return true, nil
	}
	lowerDDL := strings.ToLower(ddl)
	for _, col := range spec.columns {
		if !existing[col.name] {
			return true, nil
		}
		if col.isText && !strings.Contains(lowerDDL, "check(length("+col.name+") <= 128)") {
			return true, nil
		}
	}
	return false, nil
}

type tableInfoQuerier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

func tableColumns(q tableInfoQuerier, tableName string) (map[string]bool, error) {
	rows, err := q.Query(fmt.Sprintf(`PRAGMA table_info(%s)`, tableName))
	if err != nil {
		return nil, fmt.Errorf("reading %s table_info: %w", tableName, err)
	}
	cols := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, dataType string
		var notNull, primaryKey int
		var defaultValue any
		if scanErr := rows.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); scanErr != nil {
			return nil, errors.Join(scanErr, rows.Close())
		}
		cols[name] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return cols, nil
}

func migrateTable(tx *sql.Tx, spec *tableSpec) error {
	existing, err := tableColumns(tx, spec.name)
	if err != nil {
		return err
	}
	migratedName := spec.name + "_migrated"
	if _, err := tx.Exec(fmt.Sprintf(`DROP TABLE IF EXISTS %s;`, migratedName)); err != nil {
		return err
	}
	if _, err := tx.Exec(fmt.Sprintf(`CREATE TABLE %s (%s) STRICT;`, migratedName, spec.bodySQL)); err != nil {
		return err
	}

	destCols := make([]string, 0, len(spec.columns))
	selectExprs := make([]string, 0, len(spec.columns))
	for _, col := range spec.columns {
		destCols = append(destCols, col.name)
		switch {
		case spec.name == "measurements" && col.name == "has_text":
			switch {
			case existing["has_text"]:
				selectExprs = append(selectExprs, "has_text")
			case existing["text_value"]:
				selectExprs = append(selectExprs, "CASE WHEN text_value IS NOT NULL THEN 1 ELSE 0 END")
			default:
				selectExprs = append(selectExprs, "0")
			}
		case existing[col.name]:
			selectExprs = append(selectExprs, col.name)
		default:
			selectExprs = append(selectExprs, col.defaultExpr)
		}
	}

	var copyBuilder strings.Builder
	copyBuilder.WriteString("INSERT INTO ")
	copyBuilder.WriteString(migratedName)
	copyBuilder.WriteString(" (")
	copyBuilder.WriteString(strings.Join(destCols, ", "))
	copyBuilder.WriteString(") SELECT ")
	copyBuilder.WriteString(strings.Join(selectExprs, ", "))
	copyBuilder.WriteString(" FROM ")
	copyBuilder.WriteString(spec.name)
	copyBuilder.WriteByte(';')
	if _, err := tx.Exec(copyBuilder.String()); err != nil {
		return fmt.Errorf("copying rows: %w", err)
	}
	if _, err := tx.Exec("DROP TABLE " + spec.name + ";"); err != nil {
		return err
	}
	if _, err := tx.Exec("ALTER TABLE " + migratedName + " RENAME TO " + spec.name + ";"); err != nil {
		return err
	}
	for _, idx := range spec.indexes {
		if _, err := tx.Exec(idx); err != nil {
			return fmt.Errorf("recreating index: %w", err)
		}
	}
	return nil
}
