// Command registry is a thin, versioned catalog in front of the blobstore.
// One deployment serves agent definitions, another serves policies; only the
// prefix and the file names differ:
//
//	GET    /{prefix}                    every entry with its versions
//	GET    /{prefix}/{name}             the versions of one entry, newest last
//	GET    /{prefix}/{name}/{version}   one version's files ("latest" is accepted)
//	POST   /{prefix}/{name}             store the posted files as the next version
//	POST   /{prefix}/{name}?validate=true validate files without storing them
//	DELETE /{prefix}/{name}             delete the entry with every version
//	DELETE /{prefix}/{name}/{version}   delete that one version
//
// A name is a path of folder segments up to the configured depth, such as "translation/en-2-de":
// folders group entries. Versions are never overwritten: every change is a new
// version stored as <prefix>/<name>/v<N>/<file> in the blobstore. On startup, the
// versions found in the seed directory are stored if they do not exist yet.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.yaml.in/yaml/v3"
)

const (
	retiredSkillVersionPrefix = ".retired-"
	versionStateActive        = "active"
	versionStateRetired       = "retired"
	// latestVersion is the version name that resolves to the newest stored version.
	latestVersion = "latest"
)

// segmentPattern matches one segment of a name; a name is bounded by the configured depth.
const agentsPrefix = "agents"

var segmentPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	prefix := flag.String("prefix", agentsPrefix, "blobstore prefix and URL path of the entries, such as agents or policies")
	files := flag.String("files", "systemprompt.md,agent.json", "comma-separated files every version must contain")
	openFiles := flag.Bool("open-files", false, "allow additional text files below each version")
	seed := flag.String("seed", "", "directory with <name>/<version>/<files> to store when missing")
	addr := flag.String("addr", ":8080", "listen address")
	configPath := flag.String("config", "/config/config.yaml", "registry settings YAML")
	flag.Parse()
	limits, err := loadRegistryConfig(*configPath)
	if err != nil {
		return err
	}
	if !segmentPattern.MatchString(*prefix) {
		return fmt.Errorf("prefix %q must be lowercase letters, digits, and dashes", *prefix)
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	serviceName, err := requiredEnv("OTEL_SERVICE_NAME")
	if err != nil {
		return err
	}
	blobstoreURL, err := requiredEnv("BLOBSTORE_URL")
	if err != nil {
		return err
	}
	sqldbURL, err := requiredEnv("SQLDB_URL")
	if err != nil {
		return err
	}
	registryKey, err := requiredEnv("FACTORY_REGISTRY_KEY")
	if err != nil {
		return err
	}
	var policiesURL, skillsURL string
	if *prefix == agentsPrefix {
		policiesURL, err = requiredEnv("POLICY_REGISTRY_URL")
		if err != nil {
			return err
		}
		skillsURL, err = requiredEnv("SKILL_REGISTRY_URL")
		if err != nil {
			return err
		}
	}
	shutdownTelemetry, err := initTelemetry(context.Background(), serviceName)
	if err != nil {
		return fmt.Errorf("initializing telemetry: %w", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), limits.telemetryShutdownTimeout)
		defer cancel()
		if err := shutdownTelemetry(ctx); err != nil {
			logger.Warn("telemetry shutdown failed", "error", err)
		}
	}()
	tracedHTTP := tracedHTTPClient()
	reg := &registry{
		registryLimits: limits,
		prefix:         *prefix,
		files:          strings.Split(*files, ","),
		openFiles:      *openFiles,
		blobs:          blobClient{base: strings.TrimRight(blobstoreURL, "/"), client: tracedHTTP, key: registryKey},
		policiesURL:    strings.TrimRight(policiesURL, "/"),
		skillsURL:      strings.TrimRight(skillsURL, "/"),
		sqldbURL:       strings.TrimRight(sqldbURL, "/"),
		registryKey:    registryKey,
		http:           tracedHTTP,
		logger:         logger,
	}
	if *seed != "" {
		if err := reg.seedWithRetry(context.Background(), *seed, limits.seedTimeout); err != nil {
			return fmt.Errorf("seeding %s: %w", *prefix, err)
		}
	}
	server := &http.Server{Addr: *addr, Handler: otelhttp.NewHandler(reg.routes(), "registry"), ReadHeaderTimeout: limits.readHeaderTimeout, IdleTimeout: limits.idleTimeout}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	result := make(chan error, 1)
	go func() {
		logger.Info("registry listening", "address", server.Addr, "prefix", *prefix)
		result <- server.ListenAndServe()
	}()
	select {
	case err := <-result:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.Background(), limits.shutdownTimeout)
		defer cancel()
		return server.Shutdown(drain)
	}
	return nil
}

func tracedHTTPClient() *http.Client {
	return &http.Client{Transport: otelhttp.NewTransport(http.DefaultTransport)}
}

type registry struct {
	http        *http.Client
	logger      *slog.Logger
	blobs       blobClient
	prefix      string
	policiesURL string
	skillsURL   string
	sqldbURL    string
	registryKey string
	files       []string
	registryLimits
	mu        sync.RWMutex // serializes version allocation and publication
	openFiles bool
}

// validName reports whether name is a path of valid segments that cannot be
// mistaken for a version.
func (r *registry) validName(name string) bool {
	parts := strings.Split(name, "/")
	if len(parts) > r.maxNameDepth {
		return false
	}
	for _, p := range parts {
		if !segmentPattern.MatchString(p) || p == latestVersion {
			return false
		}
		if _, ok := versionNumber(p); ok {
			return false
		}
	}
	return true
}

func (r *registry) badName() string {
	return fmt.Sprintf("name must be up to %d lowercase segments of letters, digits, and dashes, separated by /", r.maxNameDepth)
}

// Entry summarizes one named entry and its versions.
type Entry struct {
	Name     string   `json:"name"`
	Latest   string   `json:"latest"`
	Versions []string `json:"versions"`
}

// Version describes one stored version.
type Version struct {
	Version string    `json:"version"`
	Created time.Time `json:"created"`
	Creator string    `json:"creator,omitempty"`
}

// Content is one version with its files. JSON files are returned parsed.
type Content struct {
	Name    string                     `json:"name"`
	Version string                     `json:"version"`
	Created time.Time                  `json:"created"`
	Files   map[string]json.RawMessage `json:"files"`
	Creator string                     `json:"creator,omitempty"`
}

// Dependency identifies one exact configuration used by an agent version.
type Dependency struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Version string `json:"version"`
}

func (r *registry) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /"+r.prefix, r.listEntries)
	mux.HandleFunc("POST /internal/migrate-index", r.migrateIndex)
	mux.HandleFunc("GET /"+r.prefix+"/{path...}", r.getPath)
	mux.HandleFunc("POST /"+r.prefix+"/{name...}", r.createVersion)
	mux.HandleFunc("DELETE /"+r.prefix+"/{name...}", r.deleteEntry)
	if r.prefix == agentsPrefix {
		newFunctionsRegistry(r).mountFunctionRoutes(mux)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/healthz" && r.registryKey != "" && subtle.ConstantTimeCompare([]byte(req.Header.Get("X-Factory-Registry-Key")), []byte(r.registryKey)) != 1 {
			writeError(w, http.StatusUnauthorized, "registry authorization required")
			return
		}
		mux.ServeHTTP(w, req)
	})
}

// getPath serves /{name} (the versions) and /{name}/{version} (one version):
// a last segment that is a version or "latest" names a version.
func (r *registry) getPath(w http.ResponseWriter, req *http.Request) {
	if r.openFiles {
		r.mu.RLock()
		defer r.mu.RUnlock()
	}
	path := strings.Trim(req.PathValue("path"), "/")
	if strings.HasSuffix(path, "/dependencies") {
		r.getDependencies(w, req, strings.TrimSuffix(path, "/dependencies"))
		return
	}
	if i := strings.LastIndexByte(path, '/'); i > 0 {
		last := path[i+1:]
		if _, ok := versionNumber(last); ok || last == latestVersion {
			r.getVersion(w, req, path[:i], last)
			return
		}
	}
	r.listVersions(w, req, path)
}

func (r *registry) getDependencies(w http.ResponseWriter, req *http.Request, path string) {
	if r.prefix != agentsPrefix {
		writeError(w, http.StatusNotFound, "dependencies are available only for agents")
		return
	}
	i := strings.LastIndexByte(path, '/')
	if i <= 0 {
		writeError(w, http.StatusBadRequest, "an agent version such as v1 is required")
		return
	}
	name, version := path[:i], path[i+1:]
	if !r.validName(name) {
		writeError(w, http.StatusBadRequest, r.badName())
		return
	}
	if _, ok := versionNumber(version); !ok {
		writeError(w, http.StatusBadRequest, "version must look like v1")
		return
	}
	content, err := r.read(req.Context(), name, version)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "unknown version")
		return
	}
	if err != nil {
		r.fail(w, err)
		return
	}
	dependencies, err := r.dependencies(req.Context(), &content)
	if err != nil {
		r.fail(w, fmt.Errorf("reading stored agent dependencies: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"dependencies": dependencies})
}

func (r *registry) dependencies(ctx context.Context, content *Content) ([]Dependency, error) {
	if r.sqldbURL != "" {
		q := url.Values{"kind": {"agent"}, "name": {content.Name}, "version": {content.Version}}
		queryCtx, cancel := context.WithTimeout(ctx, r.statusFetchTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(queryCtx, http.MethodGet, r.sqldbURL+"/api/config-dependencies?"+q.Encode(), http.NoBody)
		if err != nil {
			return nil, err
		}
		resp, err := r.http.Do(req)
		if err != nil {
			return nil, err
		}
		defer closeRegistryResource(r.logger, "closing config dependencies response", resp.Body)
		if resp.StatusCode/100 != 2 {
			return nil, fmt.Errorf("sqldb GET config dependencies: status %d", resp.StatusCode)
		}
		var indexed struct {
			References []ConfigReference `json:"references"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, r.statusFetchMaxBytes)).Decode(&indexed); err != nil {
			return nil, err
		}
		dependencies := make([]Dependency, 0, len(indexed.References))
		for _, reference := range indexed.References {
			dependencies = append(dependencies, Dependency{Kind: reference.Target.Kind, Name: reference.Target.Name, Version: reference.Target.Version})
		}
		return dependencies, nil
	}
	var settings struct {
		Skills []string `json:"skills"`
	}
	if err := json.Unmarshal(content.Files["agent.json"], &settings); err != nil {
		return nil, err
	}
	dependencies := make([]Dependency, 0, len(settings.Skills))
	for _, reference := range settings.Skills {
		at := strings.LastIndexByte(reference, '@')
		if at <= 0 || at == len(reference)-1 {
			return nil, fmt.Errorf("stored skill reference %q is invalid", reference)
		}
		dependencies = append(dependencies, Dependency{Kind: "skill", Name: reference[:at], Version: reference[at+1:]})
	}
	var prompt string
	if err := json.Unmarshal(content.Files["systemprompt.md"], &prompt); err != nil {
		return nil, err
	}
	tokens, err := r.parsePolicyTokens(prompt)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, token := range tokens {
		if seen[token.id] {
			continue
		}
		seen[token.id] = true
		dependencies = append(dependencies, Dependency{Kind: "policy", Name: token.id, Version: latestVersion})
	}
	sort.Slice(dependencies, func(i, j int) bool {
		if dependencies[i].Kind == dependencies[j].Kind {
			return dependencies[i].Name < dependencies[j].Name
		}
		return dependencies[i].Kind < dependencies[j].Kind
	})
	return dependencies, nil
}

func (r *registry) listEntries(w http.ResponseWriter, req *http.Request) {
	if r.sqldbURL != "" {
		r.listIndexedEntries(w, req)
		return
	}
	if r.openFiles {
		r.mu.RLock()
		defer r.mu.RUnlock()
	}
	names, err := r.names(req.Context())
	if err != nil {
		r.fail(w, err)
		return
	}
	entries := []Entry{}
	for _, name := range names {
		versions, err := r.versions(req.Context(), name)
		if err != nil {
			r.fail(w, err)
			return
		}
		if len(versions) == 0 {
			continue
		}
		e := Entry{Name: name, Versions: []string{}, Latest: versions[len(versions)-1].Version}
		for _, v := range versions {
			e.Versions = append(e.Versions, v.Version)
		}
		entries = append(entries, e)
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (r *registry) listIndexedEntries(w http.ResponseWriter, req *http.Request) {
	q := url.Values{"kind": {r.resourceKind()}}
	for _, key := range []string{"cursor", "limit"} {
		if value := strings.TrimSpace(req.URL.Query().Get(key)); value != "" {
			q.Set(key, value)
		}
	}
	ctx, cancel := context.WithTimeout(req.Context(), r.statusFetchTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, r.sqldbURL+"/api/config-entries?"+q.Encode(), http.NoBody)
	if err != nil {
		r.fail(w, err)
		return
	}
	resp, err := r.http.Do(request)
	if err != nil {
		r.fail(w, err)
		return
	}
	defer closeRegistryResource(r.logger, "closing config entries response", resp.Body)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, r.statusFetchMaxBytes))
	if err != nil {
		r.fail(w, err)
		return
	}
	if resp.StatusCode/100 != 2 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		if _, writeErr := w.Write(raw); writeErr != nil {
			r.logger.Warn("writing config entries response failed", "error", writeErr)
		}
		return
	}
	var indexed struct {
		NextCursor string `json:"next_cursor"`
		Entries    []struct {
			Name     string `json:"name"`
			Latest   string `json:"latest"`
			Versions []struct {
				Version string `json:"version"`
			} `json:"versions"`
		} `json:"entries"`
		QueryComplete bool `json:"query_complete"`
	}
	if err := json.Unmarshal(raw, &indexed); err != nil {
		r.fail(w, fmt.Errorf("invalid configuration index response: %w", err))
		return
	}
	entries := make([]Entry, 0, len(indexed.Entries))
	for _, item := range indexed.Entries {
		entry := Entry{Name: item.Name, Latest: item.Latest, Versions: []string{}}
		for _, version := range item.Versions {
			entry.Versions = append(entry.Versions, version.Version)
		}
		entries = append(entries, entry)
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "next_cursor": indexed.NextCursor, "query_complete": indexed.QueryComplete})
}

func (r *registry) migrateIndex(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	names, err := r.names(req.Context())
	if err != nil {
		r.fail(w, err)
		return
	}
	indexed := 0
	referenceWarnings := []string{}
	for _, name := range names {
		versions, err := r.versions(req.Context(), name)
		if err != nil {
			r.fail(w, err)
			return
		}
		for _, version := range versions {
			if r.sqldbURL != "" {
				state, stateErr := r.indexedVersionState(req.Context(), name, version.Version)
				if stateErr == nil && state == versionStateRetired {
					continue
				}
				if stateErr != nil && !errors.Is(stateErr, errNotFound) {
					r.fail(w, stateErr)
					return
				}
			}
			if err := r.indexVersion(req.Context(), name, version.Version, version.Created, version.Creator); err != nil {
				r.fail(w, err)
				return
			}
			if r.prefix == agentsPrefix {
				content, readErr := r.read(req.Context(), name, version.Version)
				if readErr != nil {
					r.fail(w, readErr)
					return
				}
				var prompt string
				if decodeErr := json.Unmarshal(content.Files["systemprompt.md"], &prompt); decodeErr != nil {
					r.fail(w, decodeErr)
					return
				}
				files := map[string][]byte{"agent.json": content.Files["agent.json"], "systemprompt.md": []byte(prompt)}
				if refsErr := r.registerAgentReferences(req.Context(), name, version.Version, files); refsErr != nil {
					var statusErr *indexHTTPError
					if errors.As(refsErr, &statusErr) && statusErr.status == http.StatusConflict {
						referenceWarnings = append(referenceWarnings, name+"@"+version.Version)
						r.logger.Warn("legacy agent has missing indexed references", "agent", name, "version", version.Version)
					} else {
						r.fail(w, refsErr)
						return
					}
				}
			}
			indexed++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"kind": r.resourceKind(), "versions_indexed": indexed, "reference_warnings": referenceWarnings})
}

// deleteEntry removes an entry with every version it has, or, when the path ends in a
// version (/{name}/v<N>), that one version alone.
func (r *registry) deleteEntry(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	name := strings.Trim(req.PathValue("name"), "/")
	only := ""
	if i := strings.LastIndexByte(name, '/'); i > 0 {
		if _, ok := versionNumber(name[i+1:]); ok {
			name, only = name[:i], name[i+1:]
		}
	}
	if !r.validName(name) {
		writeError(w, http.StatusBadRequest, r.badName())
		return
	}
	versions, err := r.activeVersions(req.Context(), name)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if len(versions) == 0 {
		writeError(w, http.StatusNotFound, "unknown "+r.prefix)
		return
	}
	if only != "" {
		var kept []Version
		for _, v := range versions {
			if v.Version == only {
				kept = append(kept, v)
			}
		}
		if len(kept) == 0 {
			writeError(w, http.StatusNotFound, "unknown version")
			return
		}
		versions = kept
	}
	if r.sqldbURL == "" {
		for _, v := range versions {
			files, filesErr := r.versionFiles(req.Context(), name, v.Version)
			if filesErr != nil {
				writeError(w, http.StatusBadGateway, filesErr.Error())
				return
			}
			if r.openFiles {
				if markerErr := r.blobs.put(req.Context(), r.retiredSkillVersionID(name, v.Version), nil, "skill-registry"); markerErr != nil {
					r.fail(w, markerErr)
					return
				}
			}
			if deleteErr := r.deleteFiles(req.Context(), name, v.Version, files); deleteErr != nil {
				writeError(w, http.StatusBadGateway, deleteErr.Error())
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	identities := make([]ConfigIdentity, 0, len(versions))
	for _, version := range versions {
		if _, readErr := r.read(req.Context(), name, version.Version); readErr != nil {
			writeError(w, http.StatusBadGateway, "cannot preflight all configuration versions")
			return
		}
		identities = append(identities, ConfigIdentity{Kind: r.resourceKind(), Name: name, Version: version.Version})
	}
	retirementID, err := newRetirementID()
	if err != nil {
		r.fail(w, err)
		return
	}
	status, err := r.callRetirement(req.Context(), "prepare", retirementID, identities)
	if err != nil {
		if status == http.StatusConflict || status == http.StatusNotFound {
			writeError(w, status, "configuration versions cannot be retired")
		} else {
			writeError(w, http.StatusBadGateway, "cannot prepare configuration retirement")
		}
		return
	}
	status, err = r.callRetirement(req.Context(), "commit", retirementID, identities)
	if err != nil {
		abortStatus, abortErr := r.callRetirement(req.Context(), "abort", retirementID, identities)
		if abortErr != nil {
			r.logger.Error("configuration retirement needs recovery", "retirement_id", retirementID, "commit_status", status, "abort_status", abortStatus, "error", errors.Join(err, abortErr))
		}
		writeError(w, http.StatusBadGateway, "cannot commit configuration retirement")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func newRetirementID() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

func (r *registry) callRetirement(ctx context.Context, phase, retirementID string, versions []ConfigIdentity) (int, error) {
	body, err := json.Marshal(map[string]any{"retirement_id": retirementID, "versions": versions})
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, r.statusFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.sqldbURL+"/api/config-retirements/"+phase, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer closeRegistryResource(r.logger, "closing config retirement response", resp.Body)
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, fmt.Errorf("sqldb retirement %s: status %d", phase, resp.StatusCode)
	}
	return resp.StatusCode, nil
}

func (r *registry) resourceKind() string {
	switch r.prefix {
	case "agents":
		return "agent"
	case "functions":
		return "function"
	case "policies":
		return "policy"
	case "skills":
		return "skill"
	default:
		return strings.TrimSuffix(r.prefix, "s")
	}
}

// ConfigIdentity is one immutable factory configuration key.
type ConfigIdentity struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ConfigReference is one indexed source-to-target configuration edge.
type ConfigReference struct {
	Source ConfigIdentity `json:"source"`
	Target ConfigIdentity `json:"target"`
}

type indexHTTPError struct {
	text   string
	status int
}

func (e *indexHTTPError) Error() string { return e.text }

func (r *registry) retiredSkillVersionID(name, version string) string {
	return r.prefix + "/" + name + "/" + retiredSkillVersionPrefix + version
}

func (r *registry) deleteFiles(ctx context.Context, name, version string, files []string) error {
	if r.openFiles {
		// Unpublish first so an interrupted delete does not expose a partial version.
		marker := r.files[0]
		files = append([]string{marker}, slices.DeleteFunc(files, func(file string) bool { return file == marker })...)
	}
	for _, file := range files {
		if err := r.blobs.delete(ctx, r.prefix+"/"+name+"/"+version+"/"+file); err != nil && !errors.Is(err, errNotFound) {
			return err
		}
	}
	return nil
}

func (r *registry) listVersions(w http.ResponseWriter, req *http.Request, name string) {
	if !r.validName(name) {
		writeError(w, http.StatusBadRequest, r.badName())
		return
	}
	versions, err := r.activeVersions(req.Context(), name)
	if err != nil {
		r.fail(w, err)
		return
	}
	if len(versions) == 0 {
		writeError(w, http.StatusNotFound, "unknown "+r.prefix+" entry")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "versions": versions})
}

func (r *registry) getVersion(w http.ResponseWriter, req *http.Request, name, version string) {
	if !r.validName(name) {
		writeError(w, http.StatusBadRequest, r.badName())
		return
	}
	if version == latestVersion {
		versions, err := r.activeVersions(req.Context(), name)
		if err != nil {
			r.fail(w, err)
			return
		}
		if len(versions) == 0 {
			writeError(w, http.StatusNotFound, "unknown "+r.prefix+" entry")
			return
		}
		version = versions[len(versions)-1].Version
	} else if _, ok := versionNumber(version); !ok {
		writeError(w, http.StatusBadRequest, "version must look like v1")
		return
	}
	if r.sqldbURL != "" {
		state, err := r.indexedVersionState(req.Context(), name, version)
		if errors.Is(err, errNotFound) || state != versionStateActive {
			writeError(w, http.StatusNotFound, "unknown version")
			return
		}
		if err != nil {
			r.fail(w, err)
			return
		}
	}
	content, err := r.read(req.Context(), name, version)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "unknown version")
		return
	}
	if err != nil {
		r.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, content)
}

func (r *registry) activeVersions(ctx context.Context, name string) ([]Version, error) {
	if r.sqldbURL == "" {
		return r.versions(ctx, name)
	}
	q := url.Values{"kind": {r.resourceKind()}, "name": {name}}
	var result struct {
		Versions []struct {
			Version string    `json:"version"`
			Created time.Time `json:"created"`
			Creator string    `json:"creator"`
		} `json:"versions"`
	}
	if err := r.readIndexJSON(ctx, "/api/config-versions?"+q.Encode(), &result); err != nil {
		return nil, err
	}
	versions := make([]Version, 0, len(result.Versions))
	for _, item := range result.Versions {
		versions = append(versions, Version{Version: item.Version, Created: item.Created, Creator: item.Creator})
	}
	return versions, nil
}

func (r *registry) indexedVersionState(ctx context.Context, name, version string) (string, error) {
	q := url.Values{"kind": {r.resourceKind()}, "name": {name}, "version": {version}}
	var result struct {
		State string `json:"state"`
	}
	if err := r.readIndexJSON(ctx, "/api/config-version-state?"+q.Encode(), &result); err != nil {
		return "", err
	}
	return result.State, nil
}

func (r *registry) indexedVersionHead(ctx context.Context, name string) (int, error) {
	if r.sqldbURL == "" {
		return 0, nil
	}
	q := url.Values{"kind": {r.resourceKind()}, "name": {name}}
	var result struct {
		Head int `json:"head"`
	}
	if err := r.readIndexJSON(ctx, "/api/config-version-head?"+q.Encode(), &result); err != nil {
		return 0, err
	}
	return result.Head, nil
}

func (r *registry) readIndexJSON(ctx context.Context, path string, target any) error {
	ctx, cancel := context.WithTimeout(ctx, r.statusFetchTimeout)
	defer cancel()
	base, err := url.Parse(r.sqldbURL)
	if err != nil {
		return err
	}
	rawPath, rawQuery, _ := strings.Cut(path, "?")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String(), http.NoBody)
	if err != nil {
		return err
	}
	req.URL.Path = strings.TrimRight(base.Path, "/") + rawPath
	req.URL.RawQuery = rawQuery
	resp, err := r.http.Do(req)
	if err != nil {
		return err
	}
	defer closeRegistryResource(r.logger, "closing index response", resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return errNotFound
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("sqldb GET %s: status %d", path, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, r.statusFetchMaxBytes)).Decode(target)
}

func parseVersionPreconditions(q url.Values) (createOnly bool, baseVersion string, err error) {
	if raw := q.Get("create"); raw != "" {
		switch raw {
		case "true":
			createOnly = true
		case "false":
		default:
			return false, "", errors.New("create must be true or false")
		}
	}
	baseVersion = q.Get("base_version")
	if createOnly && baseVersion != "" {
		return false, "", errors.New("create and base_version cannot be used together")
	}
	if baseVersion != "" {
		if _, ok := versionNumber(baseVersion); !ok {
			return false, "", errors.New("base_version must look like v1")
		}
	}
	return createOnly, baseVersion, nil
}

func parseValidate(q url.Values) (bool, error) {
	raw := q.Get("validate")
	switch raw {
	case "":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, errors.New("validate must be true")
	}
}

func (r *registry) decodeAndValidateFiles(w http.ResponseWriter, req *http.Request) (map[string][]byte, bool) {
	var body struct {
		Files map[string]json.RawMessage `json:"files"`
	}
	reader := io.Reader(req.Body)
	if !r.openFiles {
		reader = http.MaxBytesReader(w, req.Body, r.maxBodyBytes)
	}
	d := json.NewDecoder(reader)
	d.DisallowUnknownFields()
	if err := d.Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	files, err := r.encodeFiles(body.Files)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return nil, false
	}
	if r.openFiles {
		if skillErr := validateSkillFiles(strings.Trim(req.PathValue("name"), "/"), files); skillErr != nil {
			writeError(w, http.StatusUnprocessableEntity, skillErr.Error())
			return nil, false
		}
	}
	if r.prefix != agentsPrefix {
		return files, true
	}
	for _, validate := range []func([]byte) error{
		validateModelSettings,
		validateUnpackInputs,
		validateTimeoutSeconds,
		validateOutputContract,
	} {
		if validationErr := validate(files["agent.json"]); validationErr != nil {
			writeError(w, http.StatusUnprocessableEntity, validationErr.Error())
			return nil, false
		}
	}
	if skillsErr := r.validateSkillReferences(req.Context(), files["agent.json"]); skillsErr != nil {
		var statusErr *skillValidationError
		if errors.As(skillsErr, &statusErr) {
			writeError(w, statusErr.status, statusErr.Error())
		} else {
			writeError(w, http.StatusBadGateway, "cannot validate skills")
		}
		return nil, false
	}
	if policiesErr := r.validatePolicyReferences(req.Context(), string(files["systemprompt.md"])); policiesErr != nil {
		var statusErr *policyValidationError
		if errors.As(policiesErr, &statusErr) {
			writeError(w, statusErr.status, statusErr.Error())
		} else {
			writeError(w, http.StatusBadGateway, "cannot validate required policies")
		}
		return nil, false
	}
	return files, true
}

func (r *registry) createVersion(w http.ResponseWriter, req *http.Request) {
	name := strings.Trim(req.PathValue("name"), "/")
	if !r.validName(name) {
		writeError(w, http.StatusBadRequest, r.badName())
		return
	}
	createOnly, baseVersion, err := parseVersionPreconditions(req.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	validateOnly, err := parseValidate(req.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if validateOnly && (createOnly || baseVersion != "") {
		writeError(w, http.StatusBadRequest, "validate cannot be used with create or base_version")
		return
	}
	files, valid := r.decodeAndValidateFiles(w, req)
	if !valid {
		return
	}
	if validateOnly {
		writeJSON(w, http.StatusOK, map[string]bool{"valid": true})
		return
	}
	creator := strings.TrimSpace(req.Header.Get("X-Creator"))
	if creator == "" {
		creator = "unknown"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	versions, err := r.activeVersions(req.Context(), name)
	if err != nil {
		r.fail(w, err)
		return
	}
	if createOnly && len(versions) > 0 {
		writeError(w, http.StatusConflict, fmt.Sprintf("%s %q already exists", r.prefix, name))
		return
	}
	if baseVersion != "" {
		if len(versions) == 0 {
			writeError(w, http.StatusNotFound, fmt.Sprintf("%s %q does not exist", r.prefix, name))
			return
		}
		if latest := versions[len(versions)-1].Version; latest != baseVersion {
			writeError(w, http.StatusConflict, fmt.Sprintf("%s %q is at %s, not %s", r.prefix, name, latest, baseVersion))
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
	if r.openFiles {
		l, listErr := r.blobs.list(req.Context(), r.prefix+"/"+name)
		if listErr != nil && !errors.Is(listErr, errNotFound) {
			r.fail(w, listErr)
			return
		}
		for _, object := range l.Objects {
			version, retired := strings.CutPrefix(filepath.Base(object.ID), retiredSkillVersionPrefix)
			if n, valid := versionNumber(version); retired && valid {
				last = max(last, n)
			}
		}
	}
	if last == math.MaxInt {
		writeError(w, http.StatusConflict, "no version numbers remain for this entry")
		return
	}
	version := "v" + strconv.Itoa(last+1)
	if err = r.write(req.Context(), name, version, files, creator); err != nil {
		r.fail(w, err)
		return
	}
	if r.sqldbURL != "" {
		if err = r.indexVersion(req.Context(), name, version, time.Now().UTC(), creator); err != nil {
			rollbackErr := r.deleteFiles(req.Context(), name, version, mapsKeys(files))
			r.fail(w, errors.Join(fmt.Errorf("indexing configuration version: %w", err), rollbackErr))
			return
		}
	}
	if r.prefix == agentsPrefix && r.sqldbURL != "" {
		if err = r.registerAgentReferences(req.Context(), name, version, files); err != nil {
			rollbackErr := errors.Join(
				r.deleteFiles(req.Context(), name, version, mapsKeys(files)),
				r.deleteIndexedVersion(req.Context(), name, version),
			)
			r.fail(w, errors.Join(fmt.Errorf("registering configuration references: %w", err), rollbackErr))
			return
		}
	}
	r.logger.Info("version stored", "prefix", r.prefix, "name", name, "version", version, "creator", creator)
	writeJSON(w, http.StatusCreated, map[string]string{"name": name, "version": version})
}

func (r *registry) indexVersion(ctx context.Context, name, version string, created time.Time, creator string) error {
	body, err := json.Marshal(map[string]any{"kind": r.resourceKind(), "name": name, "version": version, "created": created.Format(time.RFC3339Nano), "creator": creator})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, r.statusFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, r.sqldbURL+"/api/config-versions", bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return err
	}
	defer closeRegistryResource(r.logger, "closing config version response", resp.Body)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("sqldb PUT config version: status %d", resp.StatusCode)
	}
	return nil
}

func (r *registry) deleteIndexedVersion(ctx context.Context, name, version string) error {
	q := url.Values{"kind": {r.resourceKind()}, "name": {name}, "version": {version}}
	ctx, cancel := context.WithTimeout(ctx, r.statusFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, r.sqldbURL+"/api/config-versions?"+q.Encode(), http.NoBody)
	if err != nil {
		return err
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return err
	}
	defer closeRegistryResource(r.logger, "closing config version delete response", resp.Body)
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("sqldb DELETE config version: status %d", resp.StatusCode)
	}
	return nil
}

func mapsKeys(values map[string][]byte) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

func (r *registry) registerAgentReferences(ctx context.Context, name, version string, files map[string][]byte) error {
	var settings struct {
		Skills []string `json:"skills"`
	}
	if err := json.Unmarshal(files["agent.json"], &settings); err != nil {
		return err
	}
	targets := make([]ConfigIdentity, 0, len(settings.Skills))
	for _, reference := range settings.Skills {
		at := strings.LastIndexByte(reference, '@')
		if at <= 0 || at == len(reference)-1 {
			return fmt.Errorf("invalid stored skill reference %q", reference)
		}
		targets = append(targets, ConfigIdentity{Kind: "skill", Name: reference[:at], Version: reference[at+1:]})
	}
	tokens, err := r.parsePolicyTokens(string(files["systemprompt.md"]))
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, token := range tokens {
		if seen[token.id] {
			continue
		}
		seen[token.id] = true
		resolved, err := r.resolvePolicyVersion(ctx, token.id)
		if err != nil {
			return err
		}
		targets = append(targets, ConfigIdentity{Kind: "policy", Name: token.id, Version: resolved})
	}
	return r.replaceReferences(ctx, ConfigIdentity{Kind: "agent", Name: name, Version: version}, targets)
}

func (r *registry) replaceReferences(ctx context.Context, source ConfigIdentity, targets []ConfigIdentity) error {
	body, err := json.Marshal(map[string]any{"source": source, "targets": targets})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, r.statusFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, r.sqldbURL+"/api/config-references", bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return err
	}
	defer closeRegistryResource(r.logger, "closing config references response", resp.Body)
	if resp.StatusCode/100 != 2 {
		return &indexHTTPError{status: resp.StatusCode, text: fmt.Sprintf("sqldb PUT config references: status %d", resp.StatusCode)}
	}
	return nil
}

func (r *registry) resolvePolicyVersion(ctx context.Context, name string) (string, error) {
	parts := strings.Split(name, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	ctx, cancel := context.WithTimeout(ctx, r.statusFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.policiesURL+"/policies/"+strings.Join(parts, "/")+"/latest", http.NoBody)
	if err != nil {
		return "", err
	}
	req.Header.Set("X-Factory-Registry-Key", r.registryKey)
	resp, err := r.http.Do(req)
	if err != nil {
		return "", err
	}
	defer closeRegistryResource(r.logger, "closing policy version response", resp.Body)
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("policy registry GET latest: status %d", resp.StatusCode)
	}
	var content struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, r.statusFetchMaxBytes)).Decode(&content); err != nil {
		return "", err
	}
	if _, ok := versionNumber(content.Version); !ok {
		return "", fmt.Errorf("policy registry returned invalid version %q", content.Version)
	}
	return content.Version, nil
}

// validateModelSettings checks the optional settings of an agent.json:
// "temperature" is a number from 0 to 2, and "commands" is a list of non-empty strings.
func validateModelSettings(agentJSON []byte) error {
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(agentJSON, &settings); err != nil {
		return fmt.Errorf("file %q must be a JSON object", "agent.json")
	}
	if raw, ok := settings["temperature"]; ok {
		var temperature *float64
		if err := json.Unmarshal(raw, &temperature); err != nil || temperature == nil || *temperature < 0 || *temperature > 2 {
			return fmt.Errorf("agent.json: temperature must be a number from 0 to 2, got %s", raw)
		}
	}
	if raw, ok := settings["commands"]; ok {
		var commands []string
		if err := json.Unmarshal(raw, &commands); err != nil || commands == nil {
			return fmt.Errorf("agent.json: commands must be a list of non-empty strings, got %s", raw)
		}
		for _, command := range commands {
			if strings.TrimSpace(command) == "" {
				return fmt.Errorf("agent.json: commands must be a list of non-empty strings, got %s", raw)
			}
		}
	}
	var pingPrompt string
	if raw, ok := settings["ping_prompt"]; ok {
		if err := json.Unmarshal(raw, &pingPrompt); err != nil {
			return fmt.Errorf("agent.json: ping_prompt must be a string, got %s", raw)
		}
	}
	if raw, ok := settings["ping_interval_seconds"]; ok {
		var interval int
		if err := json.Unmarshal(raw, &interval); err != nil || interval < 0 {
			return fmt.Errorf("agent.json: ping_interval_seconds must be a non-negative integer, got %s", raw)
		}
		if interval > 0 && strings.TrimSpace(pingPrompt) == "" {
			return fmt.Errorf("agent.json: ping_prompt is required when ping_interval_seconds is positive")
		}
	}
	if raw, ok := settings["ping_mode"]; ok {
		var mode string
		if err := json.Unmarshal(raw, &mode); err != nil {
			return fmt.Errorf("agent.json: ping_mode must be a string, got %s", raw)
		}
		switch mode {
		case "", "after_activity", "fixed":
		default:
			return fmt.Errorf("agent.json: ping_mode must be \"after_activity\" or \"fixed\", got %q", mode)
		}
	}
	return nil
}

// validateUnpackInputs checks the required setting of an agent.json:
// "unpack_inputs" is true or false.
func validateUnpackInputs(agentJSON []byte) error {
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(agentJSON, &settings); err != nil {
		return fmt.Errorf("file %q must be a JSON object", "agent.json")
	}
	raw, ok := settings["unpack_inputs"]
	if !ok {
		return fmt.Errorf("agent.json: unpack_inputs is required and must be true or false")
	}
	var unpack *bool
	if err := json.Unmarshal(raw, &unpack); err != nil || unpack == nil {
		return fmt.Errorf("agent.json: unpack_inputs must be true or false, got %s", raw)
	}
	return nil
}

// validateTimeoutSeconds checks the required setting of an agent.json:
// "timeout_seconds" is a positive integer.
func validateTimeoutSeconds(agentJSON []byte) error {
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(agentJSON, &settings); err != nil {
		return fmt.Errorf("file %q must be a JSON object", "agent.json")
	}
	raw, ok := settings["timeout_seconds"]
	if !ok {
		return fmt.Errorf("agent.json: timeout_seconds is required and must be a positive integer")
	}
	var timeout int
	if err := json.Unmarshal(raw, &timeout); err != nil || timeout <= 0 {
		return fmt.Errorf("agent.json: timeout_seconds must be a positive integer, got %s", raw)
	}
	return nil
}

type policyValidationError struct {
	text   string
	status int
}

func (e *policyValidationError) Error() string { return e.text }

type skillValidationError struct {
	text   string
	status int
}

func (e *skillValidationError) Error() string { return e.text }

func (r *registry) validateSkillReferences(ctx context.Context, agentJSON []byte) error {
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(agentJSON, &settings); err != nil {
		return &skillValidationError{status: http.StatusUnprocessableEntity, text: `file "agent.json" must be a JSON object`}
	}
	if raw, ok := settings["skill_script_timeout_seconds"]; ok {
		var timeout int
		if err := json.Unmarshal(raw, &timeout); err != nil || timeout <= 0 {
			return &skillValidationError{status: http.StatusUnprocessableEntity, text: fmt.Sprintf("agent.json: skill_script_timeout_seconds must be a positive integer, got %s", raw)}
		}
	}
	raw, ok := settings["skills"]
	if !ok {
		return nil
	}
	var references []string
	if err := json.Unmarshal(raw, &references); err != nil || references == nil {
		return &skillValidationError{status: http.StatusUnprocessableEntity, text: fmt.Sprintf("agent.json: skills must be a list of pinned skill versions, got %s", raw)}
	}
	seen := map[string]bool{}
	for _, reference := range references {
		at := strings.LastIndexByte(reference, '@')
		if at <= 0 || at == len(reference)-1 {
			return &skillValidationError{status: http.StatusUnprocessableEntity, text: fmt.Sprintf("agent.json: skill %q must include a pinned version such as @v1", reference)}
		}
		name, version := reference[:at], reference[at+1:]
		if !r.validName(name) {
			return &skillValidationError{status: http.StatusUnprocessableEntity, text: fmt.Sprintf("agent.json: skill %q has an invalid name", reference)}
		}
		if _, valid := versionNumber(version); !valid {
			return &skillValidationError{status: http.StatusUnprocessableEntity, text: fmt.Sprintf("agent.json: skill %q must use a pinned version such as v1", reference)}
		}
		if seen[name] {
			return &skillValidationError{status: http.StatusUnprocessableEntity, text: fmt.Sprintf("agent.json: skill %q is listed more than once", name)}
		}
		seen[name] = true
		parts := strings.Split(name, "/")
		for i := range parts {
			parts[i] = url.PathEscape(parts[i])
		}
		endpoint := r.skillsURL + "/skills/" + strings.Join(parts, "/") + "/" + version
		status, err := r.fetchStatus(ctx, endpoint)
		if err != nil {
			return err
		}
		if status == http.StatusNotFound {
			return &skillValidationError{status: http.StatusUnprocessableEntity, text: fmt.Sprintf("skill %q does not exist", reference)}
		}
		if status/100 != 2 {
			return fmt.Errorf("skill registry GET %s: status %d", endpoint, status)
		}
	}
	return nil
}

func (r *registry) validatePolicyReferences(ctx context.Context, prompt string) error {
	tokens, err := r.parsePolicyTokens(prompt)
	if err != nil {
		return &policyValidationError{status: http.StatusUnprocessableEntity, text: err.Error()}
	}
	seen := map[string]bool{}
	for _, token := range tokens {
		if seen[token.id] {
			continue
		}
		seen[token.id] = true
		parts := strings.Split(token.id, "/")
		for i := range parts {
			parts[i] = url.PathEscape(parts[i])
		}
		endpoint := r.policiesURL + "/policies/" + strings.Join(parts, "/") + "/latest"
		status, err := r.fetchStatus(ctx, endpoint)
		if err != nil {
			return err
		}
		if status == http.StatusNotFound {
			return &policyValidationError{status: http.StatusUnprocessableEntity, text: fmt.Sprintf("required policy %q does not exist", token.id)}
		}
		if status/100 != 2 {
			return fmt.Errorf("policy registry GET %s: status %d", endpoint, status)
		}
	}
	return nil
}

func (r *registry) fetchStatus(ctx context.Context, endpoint string) (_ int, err error) {
	fetchCtx, cancel := context.WithTimeout(ctx, r.statusFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Factory-Registry-Key", r.registryKey)
	resp, err := r.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if _, err = io.Copy(io.Discard, io.LimitReader(resp.Body, r.statusFetchMaxBytes)); err != nil {
		return 0, err
	}
	return resp.StatusCode, nil
}

// encodeFiles checks that every configured file is present and returns the
// bytes to store: JSON files are stored as given, other files as their text.
func (r *registry) encodeFiles(files map[string]json.RawMessage) (map[string][]byte, error) {
	out := map[string][]byte{}
	if r.openFiles {
		for _, file := range r.files {
			if _, ok := files[file]; !ok {
				return nil, fmt.Errorf("file %q is required", file)
			}
		}
		for file, raw := range files {
			if !utf8.Valid(raw) {
				return nil, fmt.Errorf("file %q must be UTF-8 text", file)
			}
			var text *string
			if err := json.Unmarshal(raw, &text); err != nil || text == nil {
				return nil, fmt.Errorf("file %q must be text", file)
			}
			out[file] = []byte(*text)
		}
		return out, nil
	}
	for _, f := range r.files {
		raw, ok := files[f]
		if !ok {
			return nil, fmt.Errorf("file %q is required", f)
		}
		if strings.HasSuffix(f, ".json") {
			var obj map[string]any
			if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
				return nil, fmt.Errorf("file %q must be a JSON object", f)
			}
			var buf bytes.Buffer
			if err := json.Indent(&buf, raw, "", "  "); err != nil {
				return nil, err
			}
			buf.WriteByte('\n')
			out[f] = buf.Bytes()
			continue
		}
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil, fmt.Errorf("file %q must be a string", f)
		}
		out[f] = []byte(text)
	}
	for f := range files {
		if _, ok := out[f]; !ok {
			return nil, fmt.Errorf("file %q is not part of %s entries", f, r.prefix)
		}
	}
	return out, nil
}

var (
	skillPathSegmentPattern     = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	skillFrontMatterNamePattern = regexp.MustCompile(`^[a-z0-9-]+$`)
)

func validateFilePath(path string) error {
	if path == "" || strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") {
		return fmt.Errorf("file %q must be a relative path with no empty segment", path)
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." || !skillPathSegmentPattern.MatchString(segment) {
			return fmt.Errorf("file %q has invalid path segment %q; use only letters, digits, dots, dashes, and underscores", path, segment)
		}
	}
	return nil
}

func validateSkillFiles(entry string, files map[string][]byte) error {
	for path, content := range files {
		if err := validateFilePath(path); err != nil {
			return err
		}
		if !utf8.Valid(content) || bytes.IndexByte(content, 0) >= 0 {
			return fmt.Errorf("file %q must be UTF-8 text without NUL bytes", path)
		}
		for folder := filepath.Dir(path); folder != "."; folder = filepath.Dir(folder) {
			if _, exists := files[folder]; exists {
				return fmt.Errorf("file %q cannot be stored because %q is also a file", path, folder)
			}
		}
		if filepath.Base(path) != "SKILL.md" {
			continue
		}
		expected := strings.Split(entry, "/")
		name := expected[len(expected)-1]
		if dir := filepath.ToSlash(filepath.Dir(path)); dir != "." {
			parts := strings.Split(dir, "/")
			name = parts[len(parts)-1]
		}
		if err := validateSkillFrontMatter(path, name, string(content)); err != nil {
			return err
		}
	}
	return nil
}

func validateSkillFrontMatter(path, expectedName, content string) error {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if len(lines) < 3 || lines[0] != "---" {
		return fmt.Errorf("file %q must start with YAML front matter", path)
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if lines[i] == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return fmt.Errorf("file %q has unclosed YAML front matter", path)
	}
	var frontMatter struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
	}
	if err := yaml.Unmarshal([]byte(strings.Join(lines[1:end], "\n")), &frontMatter); err != nil {
		return fmt.Errorf("file %q has invalid YAML front matter: %w", path, err)
	}
	name := frontMatter.Name
	if !skillFrontMatterNamePattern.MatchString(name) || len(name) > 64 {
		return fmt.Errorf("file %q front matter name must be lowercase letters, digits, and dashes, at most 64 characters", path)
	}
	if name != expectedName {
		return fmt.Errorf("file %q front matter name %q must equal its folder name %q", path, name, expectedName)
	}
	description := strings.TrimSpace(frontMatter.Description)
	if description == "" || utf8.RuneCountInString(frontMatter.Description) > 1024 {
		return fmt.Errorf("file %q front matter description must be non-empty and at most 1024 characters", path)
	}
	return nil
}

// names walks the folders and returns every entry name, such as "group/name".
// A directory that holds version directories is an entry; others are folders.
func (r *registry) names(ctx context.Context) ([]string, error) {
	names := []string{}
	var walk func(path string, depth int) error
	walk = func(path string, depth int) error {
		dir := r.prefix
		if path != "" {
			dir += "/" + path
		}
		l, err := r.blobs.list(ctx, dir)
		if errors.Is(err, errNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		entry := false
		for _, d := range l.Directories {
			if _, ok := versionNumber(d); ok {
				entry = true
			}
		}
		if entry && path != "" {
			names = append(names, path)
		}
		if depth == r.maxNameDepth {
			return nil
		}
		for _, d := range l.Directories {
			if _, ok := versionNumber(d); ok {
				continue
			}
			child := d
			if path != "" {
				child = path + "/" + d
			}
			if r.validName(child) {
				if err := walk(child, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk("", 0); err != nil {
		return nil, err
	}
	sort.Strings(names)
	return names, nil
}

// folderConflict explains why a new entry cannot be created at name: name is
// already a folder, or one of its parent folders is an entry.
func (r *registry) folderConflict(ctx context.Context, name string) (string, error) {
	parts := strings.Split(name, "/")
	for i := 1; i < len(parts); i++ {
		parent := strings.Join(parts[:i], "/")
		versions, err := r.versions(ctx, parent)
		if err != nil {
			return "", err
		}
		if len(versions) > 0 {
			return fmt.Sprintf("%s is an entry, not a folder", parent), nil
		}
	}
	l, err := r.blobs.list(ctx, r.prefix+"/"+name)
	if errors.Is(err, errNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for _, dir := range l.Directories {
		_, staged := versionNumber(dir)
		if !staged {
			return fmt.Sprintf("%s is a folder", name), nil
		}
	}
	return "", nil
}

// versions lists an entry's versions, oldest first, with the metadata of the
// first file stored in each version.
func (r *registry) versions(ctx context.Context, name string) ([]Version, error) {
	l, err := r.blobs.list(ctx, r.prefix+"/"+name)
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	type numberedVersion struct {
		Version
		num int
	}
	var numbered []numberedVersion
	for _, d := range l.Directories {
		num, ok := versionNumber(d)
		if !ok {
			continue
		}
		files, err := r.blobs.list(ctx, r.prefix+"/"+name+"/"+d)
		if r.openFiles && err != nil && !errors.Is(err, errNotFound) {
			return nil, err
		}
		if err != nil || len(files.Objects) == 0 {
			continue
		}
		for _, meta := range files.Objects {
			if !r.openFiles || strings.HasSuffix(meta.ID, "/"+r.files[0]) {
				numbered = append(numbered, numberedVersion{
					Version: Version{Version: d, Created: meta.Created, Creator: meta.Creator},
					num:     num,
				})
				break
			}
		}
	}
	sort.Slice(numbered, func(i, j int) bool {
		return numbered[i].num < numbered[j].num
	})
	out := make([]Version, 0, len(numbered))
	for _, v := range numbered {
		out = append(out, v.Version)
	}
	return out, nil
}

func (r *registry) read(ctx context.Context, name, version string) (Content, error) {
	c := Content{Name: name, Version: version, Files: map[string]json.RawMessage{}}
	files, err := r.versionFiles(ctx, name, version)
	if err != nil {
		return Content{}, err
	}
	if r.openFiles && !slicesContains(files, r.files[0]) {
		return Content{}, errNotFound
	}
	for _, f := range files {
		data, meta, err := r.blobs.get(ctx, r.prefix+"/"+name+"/"+version+"/"+f)
		if err != nil {
			return Content{}, err
		}
		if (!r.openFiles && c.Created.IsZero()) || (r.openFiles && f == r.files[0]) {
			c.Created, c.Creator = meta.Created, meta.Creator
		}
		if !r.openFiles && strings.HasSuffix(f, ".json") && json.Valid(data) {
			c.Files[f] = json.RawMessage(data)
			continue
		}
		text, err := json.Marshal(string(data))
		if err != nil {
			return Content{}, err
		}
		c.Files[f] = text
	}
	return c, nil
}

func (r *registry) write(ctx context.Context, name, version string, files map[string][]byte, creator string) error {
	paths := make([]string, 0, len(files))
	for f := range files {
		paths = append(paths, f)
	}
	sort.Strings(paths)
	if r.openFiles {
		staged, err := r.versionFiles(ctx, name, version)
		if err != nil && !errors.Is(err, errNotFound) {
			return err
		}
		if slicesContains(staged, r.files[0]) {
			return fmt.Errorf("skill %s@%s is already stored", name, version)
		}
		if len(staged) != 0 {
			if err := r.deleteFiles(ctx, name, version, staged); err != nil {
				return err
			}
		}
		// Write the required root last so readers cannot see a partial version.
		marker := r.files[0]
		paths = append(slices.DeleteFunc(paths, func(path string) bool { return path == marker }), marker)
	}
	for _, f := range paths {
		if err := r.blobs.put(ctx, r.prefix+"/"+name+"/"+version+"/"+f, files[f], creator); err != nil {
			return err
		}
	}
	return nil
}

func (r *registry) versionFiles(ctx context.Context, name, version string) ([]string, error) {
	if !r.openFiles {
		return append([]string(nil), r.files...), nil
	}
	root := r.prefix + "/" + name + "/" + version
	var files []string
	var walk func(string, string) error
	walk = func(id, relative string) error {
		listing, err := r.blobs.list(ctx, id)
		if err != nil {
			return err
		}
		for _, object := range listing.Objects {
			file := strings.TrimPrefix(object.ID, id+"/")
			if relative != "" {
				file = relative + "/" + file
			}
			files = append(files, file)
		}
		for _, directory := range listing.Directories {
			child := directory
			if relative != "" {
				child = relative + "/" + directory
			}
			if err := walk(id+"/"+directory, child); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(root, ""); err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

// seedWithRetry stores the seed versions that do not exist yet, waiting for
// the blobstore to become reachable.
func (r *registry) seedWithRetry(ctx context.Context, dir string, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		err := r.seed(ctx, dir)
		if err == nil || time.Now().After(deadline) {
			return err
		}
		r.logger.Warn("seeding failed, retrying", "error", err)
		time.Sleep(r.seedRetryInterval)
	}
}

// seed stores the versions found under dir that do not exist yet. A directory that
// holds version directories is an entry; other directories are folders.
func (r *registry) seed(ctx context.Context, dir string) error {
	return r.seedDir(ctx, dir, "")
}

func (r *registry) seedDir(ctx context.Context, dir, name string) error {
	children, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, c := range children {
		if !c.IsDir() {
			continue
		}
		if _, ok := versionNumber(c.Name()); ok {
			if name == "" {
				continue
			}
			if err := r.seedVersion(ctx, filepath.Join(dir, c.Name()), name, c.Name()); err != nil {
				return err
			}
			continue
		}
		child := c.Name()
		if name != "" {
			child = name + "/" + c.Name()
		}
		if r.validName(child) {
			if err := r.seedDir(ctx, filepath.Join(dir, c.Name()), child); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *registry) seedVersion(ctx context.Context, dir, name, version string) (err error) {
	if r.sqldbURL != "" {
		state, stateErr := r.indexedVersionState(ctx, name, version)
		if stateErr == nil && state == versionStateRetired {
			return nil
		}
		if stateErr != nil && !errors.Is(stateErr, errNotFound) {
			return stateErr
		}
	}
	if r.openFiles {
		_, _, retiredErr := r.blobs.get(ctx, r.retiredSkillVersionID(name, version))
		if retiredErr == nil {
			return nil
		}
		if !errors.Is(retiredErr, errNotFound) {
			return retiredErr
		}
	}
	id := r.prefix + "/" + name + "/" + version
	stored, listErr := r.blobs.list(ctx, id)
	if listErr != nil && !errors.Is(listErr, errNotFound) {
		return listErr
	}
	alreadyStored := false
	if listErr == nil {
		if !r.openFiles {
			if r.prefix != agentsPrefix || r.sqldbURL == "" {
				return nil
			}
			alreadyStored = true
		}
		for _, object := range stored.Objects {
			if object.ID == id+"/"+r.files[0] {
				return nil
			}
		}
	}
	// The files are read through a root, so a seed version cannot name a file outside its directory.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("seed %s/%s: %w", name, version, err)
	}
	defer func() { err = closeAfter(err, root) }()
	seedFiles := root.FS()
	files := map[string][]byte{}
	err = fs.WalkDir(seedFiles, ".", func(relative string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		if !r.openFiles && !slicesContains(r.files, relative) {
			return nil
		}
		data, readErr := fs.ReadFile(seedFiles, relative)
		if readErr != nil {
			return readErr
		}
		files[relative] = data
		return nil
	})
	if err != nil {
		return fmt.Errorf("seed %s/%s: %w", name, version, err)
	}
	for _, required := range r.files {
		if _, ok := files[required]; !ok {
			return fmt.Errorf("seed %s/%s: file %q is required", name, version, required)
		}
	}
	if r.openFiles {
		if skillErr := validateSkillFiles(name, files); skillErr != nil {
			return fmt.Errorf("seed %s/%s: %w", name, version, skillErr)
		}
	}
	if r.prefix == agentsPrefix {
		if timeoutErr := validateTimeoutSeconds(files["agent.json"]); timeoutErr != nil {
			return fmt.Errorf("seed %s/%s: %w", name, version, timeoutErr)
		}
		if contractErr := validateOutputContract(files["agent.json"]); contractErr != nil {
			return fmt.Errorf("seed %s/%s: %w", name, version, contractErr)
		}
	}
	if !alreadyStored {
		if writeErr := r.write(ctx, name, version, files, "seed"); writeErr != nil {
			return writeErr
		}
	}
	if r.sqldbURL != "" {
		if indexErr := r.indexVersion(ctx, name, version, time.Now().UTC(), "seed"); indexErr != nil {
			if !alreadyStored {
				indexErr = errors.Join(indexErr, r.deleteFiles(ctx, name, version, mapsKeys(files)))
			}
			return indexErr
		}
	}
	if r.prefix == agentsPrefix && r.sqldbURL != "" {
		if refsErr := r.registerAgentReferences(ctx, name, version, files); refsErr != nil {
			if !alreadyStored {
				refsErr = errors.Join(refsErr, r.deleteFiles(ctx, name, version, mapsKeys(files)), r.deleteIndexedVersion(ctx, name, version))
			}
			return refsErr
		}
	}
	r.logger.Info("seeded", "prefix", r.prefix, "name", name, "version", version)
	return nil
}

func slicesContains(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func (r *registry) fail(w http.ResponseWriter, err error) {
	r.logger.Error("request failed", "error", err)
	writeError(w, http.StatusBadGateway, "blobstore request failed")
}

// versionNumber parses "v12" into 12.
func versionNumber(v string) (int, bool) {
	if !strings.HasPrefix(v, "v") {
		return 0, false
	}
	n, err := strconv.Atoi(v[1:])
	if err != nil || n < 1 || strings.HasPrefix(v[1:], "0") {
		return 0, false
	}
	return n, true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("writing JSON response", "error", err)
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func requiredEnv(key string) (string, error) {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("%s is required", key)
}

// blobClient talks to the blobstore service.
type blobClient struct {
	key    string
	client *http.Client
	base   string
}

var errNotFound = errors.New("not found")

// objectMeta mirrors the blobstore's metadata record.
type objectMeta struct {
	ID      string    `json:"id"`
	Created time.Time `json:"created"`
	Creator string    `json:"creator,omitempty"`
	TraceID string    `json:"trace_id,omitempty"`
	Size    int64     `json:"size"`
}

type listing struct {
	Prefix      string       `json:"prefix"`
	Directories []string     `json:"directories"`
	Objects     []objectMeta `json:"objects"`
}

func (b blobClient) list(ctx context.Context, prefix string) (listing, error) {
	var out listing
	err := b.do(ctx, http.MethodGet, "/list/"+prefix, nil, "", func(resp *http.Response) error {
		return json.NewDecoder(resp.Body).Decode(&out)
	})
	return out, err
}

func (b blobClient) get(ctx context.Context, id string) ([]byte, objectMeta, error) {
	var data []byte
	var meta objectMeta
	err := b.do(ctx, http.MethodGet, "/blobs/"+id, nil, "", func(resp *http.Response) error {
		var err error
		data, err = io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		meta.Creator = resp.Header.Get("X-Creator")
		meta.TraceID = resp.Header.Get("X-Trace-Id")
		if rawCreated := resp.Header.Get("X-Created"); rawCreated != "" {
			created, parseErr := time.Parse(time.RFC3339Nano, rawCreated)
			if parseErr != nil {
				return fmt.Errorf("parsing X-Created header %q: %w", rawCreated, parseErr)
			}
			meta.Created = created
		}
		return nil
	})
	return data, meta, err
}

func (b blobClient) delete(ctx context.Context, id string) error {
	return b.do(ctx, http.MethodDelete, "/blobs/"+id, nil, "", func(*http.Response) error { return nil })
}

func (b blobClient) put(ctx context.Context, id string, data []byte, creator string) error {
	return b.do(ctx, http.MethodPut, "/blobs/"+id, data, creator, func(*http.Response) error { return nil })
}

func (b blobClient) do(ctx context.Context, method, path string, body []byte, creator string, read func(*http.Response) error) (err error) {
	baseURL, err := url.Parse(b.base)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL.String(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.URL.Path = strings.TrimRight(baseURL.Path, "/") + path
	if creator != "" {
		req.Header.Set("X-Creator", creator)
	}
	req.Header.Set("X-Factory-Registry-Key", b.key)
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode == http.StatusNotFound {
		return errNotFound
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: %s", method, path, resp.Status)
	}
	return read(resp)
}

// closeAfter closes c and adds a failed Close to the error the caller returns.
func closeAfter(err error, c io.Closer) error {
	if closeErr := c.Close(); closeErr != nil {
		return errors.Join(err, closeErr)
	}
	return err
}

func closeRegistryResource(logger *slog.Logger, message string, resource io.Closer) {
	if err := resource.Close(); err != nil {
		logger.Warn(message, "error", err)
	}
}
