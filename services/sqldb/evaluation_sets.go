package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
)

type evaluationSetIndex struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	RunIDs []string `json:"run_ids"`
}

func (s *service) putEvaluationSet(w http.ResponseWriter, r *http.Request) {
	var set evaluationSetIndex
	if err := s.decodeJSON(r, &set); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	set.ID = strings.TrimSpace(r.PathValue("id"))
	set.Name = strings.TrimSpace(set.Name)
	if set.ID == "" || set.Name == "" {
		s.fail(w, http.StatusBadRequest, errors.New("evaluation set id and name are required"))
		return
	}
	for _, traceID := range set.RunIDs {
		if !measurementTraceID.MatchString(traceID) {
			s.fail(w, http.StatusBadRequest, errors.New("evaluation set run id must be a 32-character trace id"))
			return
		}
	}
	if err := s.upsertEvaluationSet(r.Context(), set); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, set)
}

func (s *service) upsertEvaluationSet(ctx context.Context, set evaluationSetIndex) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) && err == nil {
			err = rollbackErr
		}
	}()
	if _, err = tx.ExecContext(ctx, `INSERT INTO evaluation_sets(id,name) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET name=excluded.name`, set.ID, set.Name); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM evaluation_set_runs WHERE set_id=?`, set.ID); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, traceID := range set.RunIDs {
		if seen[traceID] {
			continue
		}
		seen[traceID] = true
		if _, err = tx.ExecContext(ctx, `INSERT INTO evaluation_set_runs(set_id,trace_id) VALUES(?,?)`, set.ID, traceID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *service) deleteEvaluationSet(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	result, err := s.db.ExecContext(r.Context(), `DELETE FROM evaluation_sets WHERE id=?`, id)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	if affected, affectedErr := result.RowsAffected(); affectedErr != nil {
		s.fail(w, http.StatusInternalServerError, affectedErr)
		return
	} else if affected == 0 {
		s.fail(w, http.StatusNotFound, errors.New("evaluation set not found"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *service) getRunRetention(w http.ResponseWriter, r *http.Request) {
	traceID := r.PathValue("trace_id")
	if !measurementTraceID.MatchString(traceID) {
		s.fail(w, http.StatusBadRequest, errors.New("trace id must be 32 lowercase hex characters"))
		return
	}
	rows, err := s.db.QueryContext(r.Context(), `
		SELECT s.id,s.name FROM evaluation_sets s
		JOIN evaluation_set_runs r ON r.set_id=s.id
		WHERE r.trace_id=? ORDER BY s.name,s.id`, traceID)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	defer closeLogged(s.log, "closing evaluation set retention rows", rows)
	sets := []map[string]string{}
	for rows.Next() {
		var id, name string
		if err = rows.Scan(&id, &name); err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
		sets = append(sets, map[string]string{"id": id, "name": name})
	}
	if err = rows.Err(); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"trace_id": traceID, "retained": len(sets) > 0, "evaluation_sets": sets})
}
