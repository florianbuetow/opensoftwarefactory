package main

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
)

type configRetirementRequest struct {
	RetirementID string           `json:"retirement_id"`
	Versions     []ConfigIdentity `json:"versions"`
}

func validateRetirement(body configRetirementRequest) error {
	if strings.TrimSpace(body.RetirementID) == "" || len(body.Versions) == 0 {
		return errors.New("retirement_id and at least one version are required")
	}
	seen := map[ConfigIdentity]bool{}
	for _, version := range body.Versions {
		if !validConfigIdentity(version) || !immutableConfigKind(version.Kind) {
			return errors.New("every retired configuration kind, name and version is required")
		}
		if seen[version] {
			return errors.New("retirement versions must be unique")
		}
		seen[version] = true
	}
	return nil
}

func (s *service) decodeRetirement(w http.ResponseWriter, r *http.Request) (configRetirementRequest, bool) {
	var body configRetirementRequest
	if err := s.decodeJSON(r, &body); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return configRetirementRequest{}, false
	}
	if err := validateRetirement(body); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return configRetirementRequest{}, false
	}
	return body, true
}

func (s *service) prepareConfigRetirement(w http.ResponseWriter, r *http.Request) {
	body, ok := s.decodeRetirement(w, r)
	if !ok {
		return
	}
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	defer rollbackLogged(s.log, "rolling back config retirement preparation failed", tx)
	for _, version := range body.Versions {
		var state string
		if err = tx.QueryRowContext(r.Context(), `SELECT state FROM config_versions WHERE kind = ? AND name = ? AND version = ?`, version.Kind, version.Name, version.Version).Scan(&state); errors.Is(err, sql.ErrNoRows) {
			s.fail(w, http.StatusNotFound, errors.New("configuration version not found"))
			return
		} else if err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
		if state != configStateActive {
			s.fail(w, http.StatusConflict, errors.New("configuration version is not active"))
			return
		}
		var dependent int
		if err = tx.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM config_references WHERE target_kind = ? AND target_name = ? AND target_version = ?)`, version.Kind, version.Name, version.Version).Scan(&dependent); err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
		if dependent != 0 {
			s.fail(w, http.StatusConflict, errors.New("configuration version is referenced"))
			return
		}
	}
	for _, version := range body.Versions {
		if _, err = tx.ExecContext(r.Context(), `UPDATE config_versions SET state = 'retiring', retirement_id = ? WHERE kind = ? AND name = ? AND version = ? AND state = 'active'`, body.RetirementID, version.Kind, version.Name, version.Version); err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
	}
	if err = tx.Commit(); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"retirement_id": body.RetirementID, "prepared": len(body.Versions)})
}

func (s *service) commitConfigRetirement(w http.ResponseWriter, r *http.Request) {
	s.finishConfigRetirement(w, r, true)
}

func (s *service) abortConfigRetirement(w http.ResponseWriter, r *http.Request) {
	s.finishConfigRetirement(w, r, false)
}

func (s *service) finishConfigRetirement(w http.ResponseWriter, r *http.Request, commit bool) {
	body, ok := s.decodeRetirement(w, r)
	if !ok {
		return
	}
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	defer rollbackLogged(s.log, "rolling back config retirement completion failed", tx)
	for _, version := range body.Versions {
		var state, retirementID string
		if err = tx.QueryRowContext(r.Context(), `SELECT state, retirement_id FROM config_versions WHERE kind = ? AND name = ? AND version = ?`, version.Kind, version.Name, version.Version).Scan(&state, &retirementID); err != nil {
			s.fail(w, http.StatusConflict, errors.New("configuration retirement does not match"))
			return
		}
		if state != "retiring" || retirementID != body.RetirementID {
			s.fail(w, http.StatusConflict, errors.New("configuration retirement does not match"))
			return
		}
	}
	state := "active"
	if commit {
		state = "retired"
	}
	for _, version := range body.Versions {
		if _, err = tx.ExecContext(r.Context(), `UPDATE config_versions SET state = ?, retirement_id = '' WHERE kind = ? AND name = ? AND version = ?`, state, version.Kind, version.Name, version.Version); err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
		if commit {
			if _, err = tx.ExecContext(r.Context(), `DELETE FROM config_references WHERE source_kind = ? AND source_name = ? AND source_version = ?`, version.Kind, version.Name, version.Version); err != nil {
				s.fail(w, http.StatusInternalServerError, err)
				return
			}
		}
	}
	if err = tx.Commit(); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"retirement_id": body.RetirementID, "state": state})
}

func rollbackLogged(log interface{ Warn(string, ...any) }, message string, tx *sql.Tx) {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		log.Warn(message, "error", err)
	}
}
