package main

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// ConfigVersionRow is one immutable configuration version in the catalog index.
type ConfigVersionRow struct {
	ConfigIdentity
	Created string `json:"created,omitempty"`
	Creator string `json:"creator,omitempty"`
}

// ConfigEntry groups the active versions of one named configuration.
type ConfigEntry struct {
	Name     string             `json:"name"`
	Latest   string             `json:"latest"`
	Versions []ConfigVersionRow `json:"versions"`
}

func (s *service) getConfigVersions(w http.ResponseWriter, r *http.Request) {
	kind, name := strings.TrimSpace(r.URL.Query().Get("kind")), strings.TrimSpace(r.URL.Query().Get("name"))
	if !validConfigIdentity(ConfigIdentity{Kind: kind, Name: name, Version: "_"}) || !immutableConfigKind(kind) {
		s.fail(w, http.StatusBadRequest, errors.New("configuration kind and name are required"))
		return
	}
	rows, err := s.db.QueryContext(r.Context(), `SELECT version, created_at, creator FROM config_versions WHERE kind = ? AND name = ? AND state = 'active' ORDER BY CAST(SUBSTR(version, 2) AS INTEGER), version`, kind, name)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	defer closeLogged(s.log, "closing config version rows", rows)
	versions := []ConfigVersionRow{}
	for rows.Next() {
		row := ConfigVersionRow{ConfigIdentity: ConfigIdentity{Kind: kind, Name: name}}
		if err = rows.Scan(&row.Version, &row.Created, &row.Creator); err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
		versions = append(versions, row)
	}
	if err = rows.Err(); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"kind": kind, "name": name, "versions": versions})
}

func (s *service) putConfigVersion(w http.ResponseWriter, r *http.Request) {
	var row ConfigVersionRow
	if err := s.decodeJSON(r, &row); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	if !validConfigIdentity(row.ConfigIdentity) || !immutableConfigKind(row.Kind) {
		s.fail(w, http.StatusBadRequest, errors.New("configuration kind, name and version are required"))
		return
	}
	result, err := s.db.ExecContext(r.Context(), `
		INSERT INTO config_versions (kind, name, version, created_at, creator)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(kind, name, version) DO UPDATE SET
			created_at = CASE WHEN excluded.created_at != '' THEN excluded.created_at ELSE config_versions.created_at END,
			creator = CASE WHEN excluded.creator != '' THEN excluded.creator ELSE config_versions.creator END
		WHERE config_versions.state = 'active'
	`, row.Kind, row.Name, row.Version, row.Created, row.Creator)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	changed, err := result.RowsAffected()
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	if changed == 0 {
		s.fail(w, http.StatusConflict, errors.New("configuration version is retired"))
		return
	}
	writeJSON(w, http.StatusOK, row)
}

func configIdentityFromQuery(values url.Values) ConfigIdentity {
	return ConfigIdentity{
		Kind:    strings.TrimSpace(values.Get("kind")),
		Name:    strings.TrimSpace(values.Get("name")),
		Version: strings.TrimSpace(values.Get("version")),
	}
}

func (s *service) deleteConfigVersion(w http.ResponseWriter, r *http.Request) {
	id := configIdentityFromQuery(r.URL.Query())
	if !validConfigIdentity(id) || !immutableConfigKind(id.Kind) {
		s.fail(w, http.StatusBadRequest, errors.New("configuration kind, name and version are required"))
		return
	}
	result, err := s.db.ExecContext(r.Context(), `
		DELETE FROM config_versions
		WHERE kind = ? AND name = ? AND version = ? AND state = 'active'
		  AND NOT EXISTS (
			SELECT 1 FROM config_references
			WHERE target_kind = ? AND target_name = ? AND target_version = ?
		  )
	`, id.Kind, id.Name, id.Version, id.Kind, id.Name, id.Version)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	removed, err := result.RowsAffected()
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	if removed == 0 {
		var exists int
		if err := s.db.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM config_versions WHERE kind = ? AND name = ? AND version = ?)`, id.Kind, id.Name, id.Version).Scan(&exists); err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
		if exists != 0 {
			s.fail(w, http.StatusConflict, errors.New("configuration version is referenced or not active"))
			return
		}
		s.fail(w, http.StatusNotFound, errors.New("configuration version not found"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *service) getConfigEntries(w http.ResponseWriter, r *http.Request) {
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	if !validConfigIdentity(ConfigIdentity{Kind: kind, Name: "_", Version: "_"}) || !immutableConfigKind(kind) {
		s.fail(w, http.StatusBadRequest, errors.New("configuration kind is required"))
		return
	}
	cursor := strings.TrimSpace(r.URL.Query().Get("cursor"))
	limit := s.config.Configurations.DefaultPageSize
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > s.config.Configurations.MaxPageSize {
			s.fail(w, http.StatusBadRequest, errors.New("limit is outside the configured range"))
			return
		}
		limit = parsed
	}
	rows, err := s.db.QueryContext(r.Context(), `
		WITH page_names AS (
			SELECT DISTINCT name FROM config_versions
			WHERE kind = ? AND state = 'active' AND name > ? ORDER BY name LIMIT ?
		)
		SELECT v.name, v.version, v.created_at, v.creator
		FROM config_versions v JOIN page_names p ON p.name = v.name
		WHERE v.kind = ? AND v.state = 'active' ORDER BY v.name, CAST(SUBSTR(v.version, 2) AS INTEGER), v.version
	`, kind, cursor, limit+1, kind)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	defer closeLogged(s.log, "closing config entry rows", rows)
	entries := []ConfigEntry{}
	for rows.Next() {
		var name string
		var version ConfigVersionRow
		version.Kind = kind
		if err = rows.Scan(&name, &version.Version, &version.Created, &version.Creator); err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
		version.Name = name
		if len(entries) == 0 || entries[len(entries)-1].Name != name {
			entries = append(entries, ConfigEntry{Name: name, Versions: []ConfigVersionRow{}})
		}
		entry := &entries[len(entries)-1]
		entry.Versions = append(entry.Versions, version)
		entry.Latest = version.Version
	}
	if err = rows.Err(); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	nextCursor := ""
	if len(entries) > limit {
		nextCursor = entries[limit-1].Name
		entries = entries[:limit]
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "next_cursor": nextCursor, "query_complete": nextCursor == ""})
}

func (s *service) getConfigVersionHead(w http.ResponseWriter, r *http.Request) {
	kind, name := strings.TrimSpace(r.URL.Query().Get("kind")), strings.TrimSpace(r.URL.Query().Get("name"))
	if !validConfigIdentity(ConfigIdentity{Kind: kind, Name: name, Version: "_"}) || !immutableConfigKind(kind) {
		s.fail(w, http.StatusBadRequest, errors.New("configuration kind and name are required"))
		return
	}
	var head int
	if err := s.db.QueryRowContext(r.Context(), `SELECT COALESCE(MAX(CAST(SUBSTR(version, 2) AS INTEGER)), 0) FROM config_versions WHERE kind = ? AND name = ?`, kind, name).Scan(&head); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"kind": kind, "name": name, "head": head})
}

func (s *service) getConfigVersionState(w http.ResponseWriter, r *http.Request) {
	id := configIdentityFromQuery(r.URL.Query())
	if !validConfigIdentity(id) || !immutableConfigKind(id.Kind) {
		s.fail(w, http.StatusBadRequest, errors.New("configuration kind, name and version are required"))
		return
	}
	var state string
	if err := s.db.QueryRowContext(r.Context(), `SELECT state FROM config_versions WHERE kind = ? AND name = ? AND version = ?`, id.Kind, id.Name, id.Version).Scan(&state); errors.Is(err, sql.ErrNoRows) {
		s.fail(w, http.StatusNotFound, errors.New("configuration version not found"))
		return
	} else if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"kind": id.Kind, "name": id.Name, "version": id.Version, "state": state})
}
