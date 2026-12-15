package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	functionsPrefix  = "functions"
	functionWASMFile = "function.wasm"
	defaultFnCreator = "unknown"
)

var functionTextFiles = []string{
	"function.yaml",
	"main.go",
	"go.mod",
	"go.sum",
	"tests.json",
	"build.json",
}

func newFunctionsRegistry(parent *registry) *registry {
	return &registry{
		registryLimits: parent.registryLimits,
		prefix:         functionsPrefix,
		files:          append([]string(nil), functionTextFiles...),
		blobs:          parent.blobs,
		sqldbURL:       parent.sqldbURL,
		registryKey:    parent.registryKey,
		http:           parent.http,
		logger:         parent.logger,
	}
}

func (r *registry) mountFunctionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /"+functionsPrefix, r.listEntries)
	mux.HandleFunc("GET /"+functionsPrefix+"/{path...}", r.getFunctionPath)
	mux.HandleFunc("POST /"+functionsPrefix+"/{name...}", r.createFunctionVersion)
	mux.HandleFunc("PATCH /"+functionsPrefix+"/{path...}", r.patchFunctionDescription)
	mux.HandleFunc("DELETE /"+functionsPrefix+"/{name...}", r.deleteEntry)
}

func (r *registry) getFunctionPath(w http.ResponseWriter, req *http.Request) {
	path := strings.Trim(req.PathValue("path"), "/")
	if before, ok := strings.CutSuffix(path, "/wasm"); ok {
		r.getFunctionWASM(w, req, before)
		return
	}
	if before, ok := strings.CutSuffix(path, "/dependents"); ok {
		r.getFunctionDependents(w, req, before)
		return
	}
	r.getPath(w, req)
}

func (r *registry) getFunctionWASM(w http.ResponseWriter, req *http.Request, nameVer string) {
	idx := strings.LastIndex(nameVer, "/")
	if idx <= 0 || idx >= len(nameVer)-1 {
		writeError(w, http.StatusBadRequest, "expected /functions/<name>/<version>/wasm")
		return
	}
	name, version := nameVer[:idx], nameVer[idx+1:]
	if !r.validName(name) {
		writeError(w, http.StatusBadRequest, r.badName())
		return
	}
	if _, ok := versionNumber(version); !ok {
		writeError(w, http.StatusBadRequest, "version must look like v1")
		return
	}
	data, _, err := r.blobs.get(req.Context(), r.prefix+"/"+name+"/"+version+"/"+functionWASMFile)
	if err != nil {
		if errors.Is(err, errNotFound) {
			writeError(w, http.StatusNotFound, fmt.Sprintf("function wasm %s@%s not found", name, version))
			return
		}
		r.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/wasm")
	w.WriteHeader(http.StatusOK)
	if _, writeErr := io.Copy(w, bytes.NewReader(data)); writeErr != nil {
		r.logger.Warn("writing function wasm response failed", "name", name, "version", version, "error", writeErr)
	}
}

func (r *registry) getFunctionDependents(w http.ResponseWriter, req *http.Request, nameVer string) {
	idx := strings.LastIndex(nameVer, "/")
	if idx <= 0 || idx >= len(nameVer)-1 {
		writeError(w, http.StatusBadRequest, "expected /functions/<name>/<version>/dependents")
		return
	}
	name, version := nameVer[:idx], nameVer[idx+1:]
	if !r.validName(name) {
		writeError(w, http.StatusBadRequest, r.badName())
		return
	}
	if r.sqldbURL == "" {
		writeJSON(w, http.StatusOK, map[string]any{"dependents": []ConfigReference{}})
		return
	}
	var payload struct {
		References []ConfigReference `json:"references"`
	}
	q := fmt.Sprintf("/api/config-dependents?kind=function&name=%s&version=%s", name, version)
	if err := r.readIndexJSON(req.Context(), q, &payload); err != nil {
		r.fail(w, err)
		return
	}
	if payload.References == nil {
		payload.References = []ConfigReference{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"dependents": payload.References})
}

func (r *registry) createFunctionVersion(w http.ResponseWriter, req *http.Request) {
	name := strings.Trim(req.PathValue("name"), "/")
	if !r.validName(name) {
		writeError(w, http.StatusBadRequest, r.badName())
		return
	}

	var body struct {
		Files       map[string]json.RawMessage `json:"files"`
		BaseVersion string                     `json:"base_version,omitempty"`
		OperationID string                     `json:"operation_id,omitempty"`
		WASMBase64  string                     `json:"wasm_base64"`
	}
	d := json.NewDecoder(req.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(body.WASMBase64) == "" {
		writeError(w, http.StatusUnprocessableEntity, "wasm_base64 is required")
		return
	}
	wasmBytes, err := base64.StdEncoding.DecodeString(body.WASMBase64)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, fmt.Sprintf("invalid wasm_base64: %v", err))
		return
	}
	if len(wasmBytes) < 4 || string(wasmBytes[:4]) != "\x00asm" {
		writeError(w, http.StatusUnprocessableEntity, "wasm_base64 does not contain a valid WASM binary")
		return
	}

	files, err := r.encodeFiles(body.Files)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	creator := strings.TrimSpace(req.Header.Get("X-Factory-Creator"))
	if creator == "" {
		creator = strings.TrimSpace(req.Header.Get("X-Creator"))
	}
	if creator == "" {
		creator = defaultFnCreator
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	versions, err := r.activeVersions(req.Context(), name)
	if err != nil {
		r.fail(w, err)
		return
	}
	if body.BaseVersion != "" {
		if len(versions) == 0 {
			writeError(w, http.StatusNotFound, fmt.Sprintf("%s %q does not exist", r.prefix, name))
			return
		}
		if latest := versions[len(versions)-1].Version; latest != body.BaseVersion {
			writeError(w, http.StatusConflict, fmt.Sprintf("%s %q is at %s, not %s", r.prefix, name, latest, body.BaseVersion))
			return
		}
	}
	if len(versions) == 0 {
		conflict, conflictErr := r.folderConflict(req.Context(), name)
		if conflictErr != nil {
			r.fail(w, conflictErr)
			return
		}
		if conflict != "" {
			writeError(w, http.StatusConflict, conflict)
			return
		}
	}

	var last int
	if len(versions) > 0 {
		n, valid := versionNumber(versions[len(versions)-1].Version)
		if !valid {
			r.fail(w, fmt.Errorf("invalid stored version %q", versions[len(versions)-1].Version))
			return
		}
		last = n
	}
	indexedHead, err := r.indexedVersionHead(req.Context(), name)
	if err != nil {
		r.fail(w, err)
		return
	}
	last = max(last, indexedHead)
	if last == math.MaxInt {
		writeError(w, http.StatusConflict, "no version numbers remain for this entry")
		return
	}
	version := "v" + strconv.Itoa(last+1)

	// Write function.wasm and non-manifest files first, then build.json last so no partial version is selectable.
	written := make([]string, 0, len(files)+1)
	rollback := func() error {
		return r.deleteFiles(req.Context(), name, version, written)
	}

	if err := r.blobs.put(req.Context(), r.prefix+"/"+name+"/"+version+"/"+functionWASMFile, wasmBytes, creator); err != nil {
		r.fail(w, err)
		return
	}
	written = append(written, functionWASMFile)

	for _, f := range functionTextFiles {
		if f == "build.json" {
			continue
		}
		if err := r.blobs.put(req.Context(), r.prefix+"/"+name+"/"+version+"/"+f, files[f], creator); err != nil {
			r.fail(w, errors.Join(err, rollback()))
			return
		}
		written = append(written, f)
	}
	if err := r.blobs.put(req.Context(), r.prefix+"/"+name+"/"+version+"/build.json", files["build.json"], creator); err != nil {
		r.fail(w, errors.Join(err, rollback()))
		return
	}
	written = append(written, "build.json")

	if r.sqldbURL != "" {
		if err := r.indexVersion(req.Context(), name, version, time.Now().UTC(), creator); err != nil {
			rbErr := rollback()
			r.fail(w, errors.Join(fmt.Errorf("indexing function version: %w", err), rbErr))
			return
		}
	}

	r.logger.Info("function version stored", "name", name, "version", version, "creator", creator, "wasm_bytes", len(wasmBytes))
	writeJSON(w, http.StatusCreated, map[string]string{
		"name":    name,
		"version": version,
		"creator": creator,
	})
}

func (r *registry) patchFunctionDescription(w http.ResponseWriter, req *http.Request) {
	path := strings.Trim(req.PathValue("path"), "/")
	before, ok := strings.CutSuffix(path, "/description")
	if !ok {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	idx := strings.LastIndex(before, "/")
	if idx <= 0 || idx >= len(before)-1 {
		writeError(w, http.StatusBadRequest, "expected /functions/<name>/<version>/description")
		return
	}
	name, version := before[:idx], before[idx+1:]
	if !r.validName(name) {
		writeError(w, http.StatusBadRequest, r.badName())
		return
	}
	if _, valid := versionNumber(version); !valid {
		writeError(w, http.StatusBadRequest, "version must look like v1")
		return
	}
	var body struct {
		Description string `json:"description"`
	}
	if err := json.NewDecoder(io.LimitReader(req.Body, r.maxBodyBytes)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	key := r.prefix + "/" + name + "/" + version + "/function.yaml"
	raw, meta, err := r.blobs.get(req.Context(), key)
	if err != nil {
		if errors.Is(err, errNotFound) {
			writeError(w, http.StatusNotFound, fmt.Sprintf("function %s@%s not found", name, version))
			return
		}
		r.fail(w, err)
		return
	}
	doc := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if unmarshalErr := yaml.Unmarshal(raw, &doc); unmarshalErr != nil {
			writeError(w, http.StatusUnprocessableEntity, fmt.Sprintf("invalid function.yaml: %v", unmarshalErr))
			return
		}
	}
	doc["description"] = strings.TrimSpace(body.Description)
	updated, err := yaml.Marshal(doc)
	if err != nil {
		r.fail(w, err)
		return
	}
	creator := meta.Creator
	if creator == "" {
		creator = strings.TrimSpace(req.Header.Get("X-Factory-Creator"))
	}
	if err := r.blobs.put(req.Context(), key, updated, creator); err != nil {
		r.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"name":        name,
		"version":     version,
		"description": strings.TrimSpace(body.Description),
	})
}
