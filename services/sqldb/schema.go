package main

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS runs (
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
CREATE INDEX IF NOT EXISTS idx_runs_started_at ON runs(started_at DESC);
CREATE INDEX IF NOT EXISTS idx_runs_status ON runs(status);
CREATE INDEX IF NOT EXISTS idx_runs_source_started ON runs(source, started_at DESC);

CREATE TABLE IF NOT EXISTS measurements (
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
CREATE INDEX IF NOT EXISTS idx_measurements_kind_occurred ON measurements(kind, occurred_at);
CREATE INDEX IF NOT EXISTS idx_measurements_trace_id ON measurements(trace_id);

CREATE TABLE IF NOT EXISTS evaluation_sets (
	id   TEXT PRIMARY KEY,
	name TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS evaluation_set_runs (
	set_id   TEXT NOT NULL,
	trace_id TEXT NOT NULL,
	PRIMARY KEY(set_id, trace_id),
	FOREIGN KEY(set_id) REFERENCES evaluation_sets(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_evaluation_set_runs_trace ON evaluation_set_runs(trace_id);

CREATE TABLE IF NOT EXISTS costs (
	usage_id           TEXT PRIMARY KEY,
	amount_numerator   TEXT NOT NULL DEFAULT '',
	amount_denominator TEXT NOT NULL DEFAULT '',
	currency           TEXT NOT NULL DEFAULT '',
	status             TEXT NOT NULL DEFAULT '',
	generation         INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS conversions (
	from_currency TEXT NOT NULL,
	to_currency   TEXT NOT NULL,
	rate          TEXT NOT NULL,
	PRIMARY KEY (from_currency, to_currency)
);

CREATE TABLE IF NOT EXISTS config_references (
	source_kind    TEXT NOT NULL,
	source_name    TEXT NOT NULL,
	source_version TEXT NOT NULL,
	target_kind    TEXT NOT NULL,
	target_name    TEXT NOT NULL,
	target_version TEXT NOT NULL,
	PRIMARY KEY (source_kind, source_name, source_version, target_kind, target_name, target_version)
);
CREATE INDEX IF NOT EXISTS idx_config_references_target
	ON config_references(target_kind, target_name, target_version);

CREATE TABLE IF NOT EXISTS config_versions (
	kind       TEXT NOT NULL,
	name       TEXT NOT NULL,
	version    TEXT NOT NULL,
	created_at TEXT NOT NULL DEFAULT '',
	creator    TEXT NOT NULL DEFAULT '',
	state      TEXT NOT NULL DEFAULT 'active',
	retirement_id TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (kind, name, version)
);
CREATE INDEX IF NOT EXISTS idx_config_versions_kind_name
	ON config_versions(kind, name, version);
`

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
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA busy_timeout=5000;",
	} {
		if _, err := db.Exec(pragma); err != nil {
			return nil, closeAfter(fmt.Errorf("applying %s: %w", pragma, err), db)
		}
	}
	if _, err := db.Exec(schemaSQL); err != nil {
		return nil, closeAfter(fmt.Errorf("initializing schema: %w", err), db)
	}
	if err := migrateConfigVersionState(db); err != nil {
		return nil, closeAfter(err, db)
	}
	return db, nil
}

func migrateConfigVersionState(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(config_versions)`)
	if err != nil {
		return fmt.Errorf("reading config_versions schema: %w", err)
	}
	columns := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, dataType string
		var notNull, primaryKey int
		var defaultValue any
		if scanErr := rows.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); scanErr != nil {
			return errors.Join(scanErr, rows.Close())
		}
		columns[name] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, migration := range []struct{ column, statement string }{
		{"state", `ALTER TABLE config_versions ADD COLUMN state TEXT NOT NULL DEFAULT 'active'`},
		{"retirement_id", `ALTER TABLE config_versions ADD COLUMN retirement_id TEXT NOT NULL DEFAULT ''`},
	} {
		if !columns[migration.column] {
			if _, err := db.Exec(migration.statement); err != nil {
				return fmt.Errorf("adding config_versions.%s: %w", migration.column, err)
			}
		}
	}
	return nil
}
