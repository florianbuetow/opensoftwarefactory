package main

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
)

const (
	configKindAgent    = "agent"
	configKindFunction = "function"
	configKindRun      = "run"
	configKindWorkflow = "workflow"
	configStateActive  = "active"
)

// ConfigIdentity is one exact source or target key in the reference index.
type ConfigIdentity struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ConfigReference is one durable source-to-target configuration edge.
type ConfigReference struct {
	Source ConfigIdentity `json:"source"`
	Target ConfigIdentity `json:"target"`
}

type configReferencesRequest struct {
	Source  ConfigIdentity   `json:"source"`
	Targets []ConfigIdentity `json:"targets"`
}

func validConfigIdentity(id ConfigIdentity) bool {
	if strings.TrimSpace(id.Name) == "" || strings.TrimSpace(id.Version) == "" {
		return false
	}
	switch id.Kind {
	case configKindAgent, configKindFunction, "binding", "policy", configKindRun, "schedule", "skill", configKindWorkflow:
		return true
	default:
		return false
	}
}

func immutableConfigKind(kind string) bool {
	switch kind {
	case configKindAgent, configKindFunction, "policy", "skill", configKindWorkflow:
		return true
	default:
		return false
	}
}

func (s *service) putConfigReferences(w http.ResponseWriter, r *http.Request) {
	var body configReferencesRequest
	if err := s.decodeJSON(r, &body); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	if !validConfigIdentity(body.Source) {
		s.fail(w, http.StatusBadRequest, errors.New("source kind, name and version are required"))
		return
	}
	seen := map[ConfigIdentity]bool{}
	for _, target := range body.Targets {
		if !validConfigIdentity(target) || !immutableConfigKind(target.Kind) {
			s.fail(w, http.StatusBadRequest, errors.New("every target kind, name and version is required"))
			return
		}
		if target == body.Source {
			s.fail(w, http.StatusBadRequest, errors.New("a configuration cannot reference itself"))
			return
		}
		seen[target] = true
	}
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			s.log.Warn("rolling back config reference transaction failed", "error", rollbackErr)
		}
	}()
	if immutableConfigKind(body.Source.Kind) {
		var sourceState string
		if err = tx.QueryRowContext(r.Context(), `SELECT state FROM config_versions WHERE kind = ? AND name = ? AND version = ?`, body.Source.Kind, body.Source.Name, body.Source.Version).Scan(&sourceState); errors.Is(err, sql.ErrNoRows) || sourceState != configStateActive {
			s.fail(w, http.StatusConflict, errors.New("reference source is not an active configuration version"))
			return
		} else if err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
	}
	for target := range seen {
		var targetState string
		if err = tx.QueryRowContext(r.Context(), `SELECT state FROM config_versions WHERE kind = ? AND name = ? AND version = ?`, target.Kind, target.Name, target.Version).Scan(&targetState); errors.Is(err, sql.ErrNoRows) || targetState != configStateActive {
			s.fail(w, http.StatusConflict, errors.New("reference target is not an active configuration version"))
			return
		} else if err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
	}
	if _, err = tx.ExecContext(r.Context(), `DELETE FROM config_references WHERE source_kind = ? AND source_name = ? AND source_version = ?`, body.Source.Kind, body.Source.Name, body.Source.Version); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	for target := range seen {
		if _, err = tx.ExecContext(r.Context(), `INSERT INTO config_references (source_kind, source_name, source_version, target_kind, target_name, target_version) VALUES (?, ?, ?, ?, ?, ?)`, body.Source.Kind, body.Source.Name, body.Source.Version, target.Kind, target.Name, target.Version); err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
	}
	if err = tx.Commit(); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"source": body.Source, "targets": len(seen)})
}

func (s *service) getConfigDependents(w http.ResponseWriter, r *http.Request) {
	target := ConfigIdentity{
		Kind:    strings.TrimSpace(r.URL.Query().Get("kind")),
		Name:    strings.TrimSpace(r.URL.Query().Get("name")),
		Version: strings.TrimSpace(r.URL.Query().Get("version")),
	}
	if !validConfigIdentity(target) {
		s.fail(w, http.StatusBadRequest, errors.New("kind, name and version are required"))
		return
	}
	rows, err := s.db.QueryContext(r.Context(), `
		SELECT source_kind, source_name, source_version
		FROM config_references
		WHERE target_kind = ? AND target_name = ? AND target_version = ?
		ORDER BY source_kind, source_name, source_version
	`, target.Kind, target.Name, target.Version)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	defer closeLogged(s.log, "closing config dependent rows", rows)
	references := []ConfigReference{}
	for rows.Next() {
		var source ConfigIdentity
		if err = rows.Scan(&source.Kind, &source.Name, &source.Version); err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
		references = append(references, ConfigReference{Source: source, Target: target})
	}
	if err = rows.Err(); err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"references": references})
}

func (s *service) getConfigDependencies(w http.ResponseWriter, r *http.Request) {
	source := ConfigIdentity{
		Kind:    strings.TrimSpace(r.URL.Query().Get("kind")),
		Name:    strings.TrimSpace(r.URL.Query().Get("name")),
		Version: strings.TrimSpace(r.URL.Query().Get("version")),
	}
	if !validConfigIdentity(source) {
		s.fail(w, http.StatusBadRequest, errors.New("kind, name and version are required"))
		return
	}
	rows, err := s.db.QueryContext(r.Context(), `
		SELECT target_kind, target_name, target_version
		FROM config_references
		WHERE source_kind = ? AND source_name = ? AND source_version = ?
		ORDER BY target_kind, target_name, target_version
	`, source.Kind, source.Name, source.Version)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	defer closeLogged(s.log, "closing config dependency rows", rows)
	references := []ConfigReference{}
	for rows.Next() {
		var target ConfigIdentity
		if err = rows.Scan(&target.Kind, &target.Name, &target.Version); err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
		references = append(references, ConfigReference{Source: source, Target: target})
	}
	if err = rows.Err(); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"references": references})
}
