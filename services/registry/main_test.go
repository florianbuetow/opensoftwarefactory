package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBlobstore implements the parts of the blobstore API the registry uses.
type fakeBlobstore struct {
	data map[string][]byte
	meta map[string]objectMeta
	mu   sync.Mutex
}

func newFakeBlobstore() *fakeBlobstore {
	return &fakeBlobstore{data: map[string][]byte{}, meta: map[string]objectMeta{}}
}

func (f *fakeBlobstore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/blobs/"):
		id := strings.TrimPrefix(r.URL.Path, "/blobs/")
		body, _ := io.ReadAll(r.Body)
		f.data[id] = body
		f.meta[id] = objectMeta{ID: id, Size: int64(len(body)), Created: time.Now().UTC(), Creator: r.Header.Get("X-Creator")}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/blobs/"):
		id := strings.TrimPrefix(r.URL.Path, "/blobs/")
		if _, ok := f.data[id]; !ok {
			http.NotFound(w, r)
			return
		}
		delete(f.data, id)
		delete(f.meta, id)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/blobs/"):
		id := strings.TrimPrefix(r.URL.Path, "/blobs/")
		data, ok := f.data[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Creator", f.meta[id].Creator)
		w.Header().Set("X-Created", f.meta[id].Created.Format(time.RFC3339Nano))
		_, _ = w.Write(data)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/list/"):
		prefix := strings.Trim(strings.TrimPrefix(r.URL.Path, "/list/"), "/")
		dirs, objects := map[string]bool{}, []objectMeta{}
		found := prefix == ""
		for id, m := range f.meta {
			rest := id
			if prefix != "" {
				if !strings.HasPrefix(id, prefix+"/") {
					continue
				}
				rest = strings.TrimPrefix(id, prefix+"/")
			}
			found = true
			if i := strings.Index(rest, "/"); i >= 0 {
				dirs[rest[:i]] = true
			} else {
				objects = append(objects, m)
			}
		}
		if !found {
			http.NotFound(w, r)
			return
		}
		l := listing{Prefix: prefix, Directories: []string{}, Objects: objects}
		for d := range dirs {
			l.Directories = append(l.Directories, d)
		}
		sort.Strings(l.Directories)
		sort.Slice(l.Objects, func(i, j int) bool { return l.Objects[i].ID < l.Objects[j].ID })
		_ = json.NewEncoder(w).Encode(l)
	default:
		http.NotFound(w, r)
	}
}

func newTestRegistry(t *testing.T, seed string) (*httptest.Server, *fakeBlobstore) {
	t.Helper()
	blobs := newFakeBlobstore()
	blobSrv := httptest.NewServer(blobs)
	t.Cleanup(blobSrv.Close)
	reg := &registry{registryLimits: testRegistryLimits(t), prefix: "agents", files: []string{"systemprompt.md", "agent.json"}, blobs: blobClient{base: blobSrv.URL, client: http.DefaultClient}, logger: slog.New(slog.DiscardHandler)}
	if seed != "" {
		if err := reg.seedWithRetry(t.Context(), seed, time.Second); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(reg.routes())
	t.Cleanup(srv.Close)
	return srv, blobs
}

func newTestRegistryWithPolicies(t *testing.T, policies http.Handler) (*httptest.Server, *fakeBlobstore) {
	t.Helper()
	blobs := newFakeBlobstore()
	blobSrv := httptest.NewServer(blobs)
	policySrv := httptest.NewServer(policies)
	t.Cleanup(blobSrv.Close)
	t.Cleanup(policySrv.Close)
	reg := &registry{
		registryLimits: testRegistryLimits(t),
		prefix:         "agents", files: []string{"systemprompt.md", "agent.json"},
		blobs:       blobClient{base: blobSrv.URL, client: http.DefaultClient},
		policiesURL: policySrv.URL, http: policySrv.Client(), logger: slog.New(slog.DiscardHandler),
	}
	srv := httptest.NewServer(reg.routes())
	t.Cleanup(srv.Close)
	return srv, blobs
}

func newTestSkillRegistry(t *testing.T, seed string) (*httptest.Server, *fakeBlobstore) {
	t.Helper()
	blobs := newFakeBlobstore()
	blobSrv := httptest.NewServer(blobs)
	t.Cleanup(blobSrv.Close)
	reg := &registry{
		registryLimits: testRegistryLimits(t),
		prefix:         "skills", files: []string{"SKILL.md"}, openFiles: true,
		blobs: blobClient{base: blobSrv.URL, client: http.DefaultClient}, logger: slog.New(slog.DiscardHandler),
	}
	if seed != "" {
		if err := reg.seedWithRetry(t.Context(), seed, time.Second); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(reg.routes())
	t.Cleanup(srv.Close)
	return srv, blobs
}

// demoFiles is a valid agent version for the tests that only need an entry to exist.
const demoFiles = `{"files":{"systemprompt.md":"x","agent.json":{"a":1,"unpack_inputs":true,"timeout_seconds":600}}}`

const (
	testConfigReferencesPath  = "/api/config-references"
	testConfigVersionsPath    = "/api/config-versions"
	testConfigVersionHeadPath = "/api/config-version-head"
	testRetirementPreparePath = "/api/config-retirements/prepare"
	testGitSkillVersionPath   = "/skills/git/v3"
)

func call(t *testing.T, method, url, body string, headers map[string]string) (status int, response string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data, readErr := io.ReadAll(resp.Body)
	if closeErr := resp.Body.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if readErr != nil {
		t.Fatal(readErr)
	}
	return resp.StatusCode, string(data)
}

func TestCreateListAndReadVersions(t *testing.T) {
	srv, blobs := newTestRegistry(t, "")
	if code, body := call(t, http.MethodGet, srv.URL+"/agents", "", nil); code != http.StatusOK || body != "{\"entries\":[]}\n" {
		t.Fatalf("empty registry %d %s", code, body)
	}
	first := `{"files":{"systemprompt.md":"# Intake\nBe brief.","agent.json":{"unpack_inputs":true,"timeout_seconds":600,"models":["m"],"tools":[]}}}`
	code, body := call(t, http.MethodPost, srv.URL+"/agents/intake", first, map[string]string{"X-Creator": "flo"})
	if code != http.StatusCreated || !strings.Contains(body, `"version":"v1"`) {
		t.Fatalf("create %d %s", code, body)
	}
	if string(blobs.data["agents/intake/v1/systemprompt.md"]) != "# Intake\nBe brief." || blobs.meta["agents/intake/v1/systemprompt.md"].Creator != "flo" {
		t.Fatalf("stored %q %+v", blobs.data["agents/intake/v1/systemprompt.md"], blobs.meta["agents/intake/v1/systemprompt.md"])
	}
	if !strings.Contains(string(blobs.data["agents/intake/v1/agent.json"]), "\"models\": [") {
		t.Fatalf("json not indented: %q", blobs.data["agents/intake/v1/agent.json"])
	}
	second := `{"files":{"systemprompt.md":"# Intake v2","agent.json":{"unpack_inputs":true,"timeout_seconds":600,"models":["m2"]}}}`
	if code, body = call(t, http.MethodPost, srv.URL+"/agents/intake", second, nil); code != http.StatusCreated || !strings.Contains(body, `"version":"v2"`) {
		t.Fatalf("second version %d %s", code, body)
	}
	if _, ok := blobs.data["agents/intake/v1/systemprompt.md"]; !ok {
		t.Fatal("v1 was removed")
	}

	code, body = call(t, http.MethodGet, srv.URL+"/agents", "", nil)
	var entries struct{ Entries []Entry }
	_ = json.Unmarshal([]byte(body), &entries)
	if code != http.StatusOK || len(entries.Entries) != 1 || entries.Entries[0].Latest != "v2" || strings.Join(entries.Entries[0].Versions, ",") != "v1,v2" {
		t.Fatalf("entries %d %s", code, body)
	}
	code, body = call(t, http.MethodGet, srv.URL+"/agents/intake", "", nil)
	if code != http.StatusOK || !strings.Contains(body, `"creator":"flo"`) || !strings.Contains(body, `"version":"v2"`) {
		t.Fatalf("versions %d %s", code, body)
	}
	code, body = call(t, http.MethodGet, srv.URL+"/agents/intake/latest", "", nil)
	var c Content
	_ = json.Unmarshal([]byte(body), &c)
	var md string
	_ = json.Unmarshal(c.Files["systemprompt.md"], &md)
	if code != http.StatusOK || c.Version != "v2" || md != "# Intake v2" || !strings.Contains(string(c.Files["agent.json"]), `"m2"`) || c.Creator != "unknown" {
		t.Fatalf("latest %d %s", code, body)
	}
	if code, _ = call(t, http.MethodGet, srv.URL+"/agents/intake/v1", "", nil); code != http.StatusOK {
		t.Fatalf("v1 %d", code)
	}
	if code, _ = call(t, http.MethodGet, srv.URL+"/agents/intake/v9", "", nil); code != http.StatusNotFound {
		t.Fatalf("missing version %d", code)
	}
	if code, _ = call(t, http.MethodGet, srv.URL+"/agents/nobody", "", nil); code != http.StatusNotFound {
		t.Fatalf("missing entry %d", code)
	}
}

func TestRegistryRequiresServiceKeyExceptForHealth(t *testing.T) {
	blobs := newFakeBlobstore()
	blobSrv := httptest.NewServer(blobs)
	t.Cleanup(blobSrv.Close)
	reg := &registry{
		registryLimits: testRegistryLimits(t), prefix: agentsPrefix,
		files: []string{"systemprompt.md", "agent.json"}, blobs: blobClient{base: blobSrv.URL, client: http.DefaultClient},
		registryKey: "factory-secret", logger: slog.New(slog.DiscardHandler),
	}
	srv := httptest.NewServer(reg.routes())
	t.Cleanup(srv.Close)
	if code, _ := call(t, http.MethodGet, srv.URL+"/healthz", "", nil); code != http.StatusOK {
		t.Fatalf("health = %d", code)
	}
	for _, headers := range []map[string]string{nil, {"X-Factory-Registry-Key": "wrong"}} {
		if code, body := call(t, http.MethodGet, srv.URL+"/agents", "", headers); code != http.StatusUnauthorized || !strings.Contains(body, "authorization required") {
			t.Fatalf("unauthorized = %d %s", code, body)
		}
	}
	if code, body := call(t, http.MethodGet, srv.URL+"/agents", "", map[string]string{"X-Factory-Registry-Key": "factory-secret"}); code != http.StatusOK || body != "{\"entries\":[]}\n" {
		t.Fatalf("authorized = %d %s", code, body)
	}
}

func TestValidateChecksDefinitionWithoutWriting(t *testing.T) {
	srv, blobs := newTestRegistry(t, "")
	valid := `{"files":{"systemprompt.md":"prompt","agent.json":{"unpack_inputs":true,"timeout_seconds":600,"models":["m"]}}}`
	if code, body := call(t, http.MethodPost, srv.URL+"/agents/reviewer?validate=true", valid, nil); code != http.StatusOK || body != "{\"valid\":true}\n" {
		t.Fatalf("validate = %d %s", code, body)
	}
	if len(blobs.data) != 0 {
		t.Fatalf("validation wrote objects: %v", blobs.data)
	}
	invalid := `{"files":{"systemprompt.md":"prompt","agent.json":{"unpack_inputs":true,"timeout_seconds":0}}}`
	if code, body := call(t, http.MethodPost, srv.URL+"/agents/reviewer?validate=true", invalid, nil); code != http.StatusUnprocessableEntity || !strings.Contains(body, "timeout_seconds must be a positive integer") {
		t.Fatalf("invalid = %d %s", code, body)
	}
	for _, query := range []string{"?validate=false", "?validate=true&create=true", "?validate=true&base_version=v1"} {
		if code, body := call(t, http.MethodPost, srv.URL+"/agents/reviewer"+query, valid, nil); code != http.StatusBadRequest {
			t.Errorf("query %s = %d %s", query, code, body)
		}
	}
	if len(blobs.data) != 0 {
		t.Fatalf("refused validation wrote objects: %v", blobs.data)
	}
}

func TestIndexedCollectionPreservesRegistryContractAndPagination(t *testing.T) {
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/config-entries" || r.URL.Query().Get("kind") != "agent" || r.URL.Query().Get("cursor") != "alpha" || r.URL.Query().Get("limit") != "2" {
			t.Errorf("unexpected index request %s", r.URL.String())
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"entries":     []map[string]any{{"name": "beta", "latest": "v2", "versions": []map[string]string{{"version": "v1"}, {"version": "v2"}}}},
			"next_cursor": "beta", "query_complete": false,
		})
	}))
	t.Cleanup(index.Close)
	reg := &registry{registryLimits: testRegistryLimits(t), prefix: agentsPrefix, files: []string{"systemprompt.md", "agent.json"}, sqldbURL: index.URL, http: index.Client(), logger: slog.New(slog.DiscardHandler)}
	srv := httptest.NewServer(reg.routes())
	t.Cleanup(srv.Close)
	code, body := call(t, http.MethodGet, srv.URL+"/agents?cursor=alpha&limit=2", "", nil)
	if code != http.StatusOK || !strings.Contains(body, `"versions":["v1","v2"]`) || !strings.Contains(body, `"next_cursor":"beta"`) || !strings.Contains(body, `"query_complete":false`) {
		t.Fatalf("list = %d %s", code, body)
	}
}

func TestExplicitMigrationIndexesExistingCatalog(t *testing.T) {
	var indexed []map[string]any
	references := 0
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == testConfigReferencesPath {
			references++
			writeJSON(w, http.StatusOK, map[string]any{"targets": 0})
			return
		}
		if r.Method != http.MethodPut || r.URL.Path != testConfigVersionsPath {
			http.NotFound(w, r)
			return
		}
		var row map[string]any
		if err := json.NewDecoder(r.Body).Decode(&row); err != nil {
			t.Error(err)
		}
		indexed = append(indexed, row)
		writeJSON(w, http.StatusOK, row)
	}))
	t.Cleanup(index.Close)
	blobs := newFakeBlobstore()
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for name, content := range map[string][]byte{"systemprompt.md": []byte("prompt"), "agent.json": []byte(`{"unpack_inputs":true,"timeout_seconds":600}`)} {
		id := "agents/demo/v1/" + name
		blobs.data[id] = content
		blobs.meta[id] = objectMeta{ID: id, Size: int64(len(content)), Created: created, Creator: "existing-user"}
	}
	blobSrv := httptest.NewServer(blobs)
	t.Cleanup(blobSrv.Close)
	reg := &registry{
		registryLimits: testRegistryLimits(t), prefix: agentsPrefix, files: []string{"systemprompt.md", "agent.json"},
		blobs: blobClient{base: blobSrv.URL, client: blobSrv.Client()}, sqldbURL: index.URL, http: index.Client(), registryKey: "migration-key", logger: slog.New(slog.DiscardHandler),
	}
	srv := httptest.NewServer(reg.routes())
	t.Cleanup(srv.Close)
	code, body := call(t, http.MethodPost, srv.URL+"/internal/migrate-index", "", map[string]string{"X-Factory-Registry-Key": "migration-key"})
	if code != http.StatusOK || !strings.Contains(body, `"versions_indexed":1`) || len(indexed) != 1 || references != 1 || indexed[0]["name"] != "demo" || indexed[0]["creator"] != "existing-user" {
		t.Fatalf("migration = %d %s indexed=%v", code, body, indexed)
	}
	code, body = call(t, http.MethodPost, srv.URL+"/internal/migrate-index", "", map[string]string{"X-Factory-Registry-Key": "migration-key"})
	if code != http.StatusOK || len(indexed) != 2 || references != 2 {
		t.Fatalf("repeated migration = %d %s indexed=%v references=%d", code, body, indexed, references)
	}
}

func TestAgentDependenciesAreReadFromPinnedVersion(t *testing.T) {
	var indexed struct {
		Source  ConfigIdentity   `json:"source"`
		Targets []ConfigIdentity `json:"targets"`
	}
	versionIndexed := false
	dependencies := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (strings.HasPrefix(r.URL.Path, "/skills/") || strings.HasPrefix(r.URL.Path, "/policies/")) && r.Header.Get("X-Factory-Registry-Key") != "registry-secret" {
			t.Errorf("registry key = %q", r.Header.Get("X-Factory-Registry-Key"))
		}
		switch r.URL.Path {
		case testGitSkillVersionPath, "/policies/security/latest":
			writeJSON(w, http.StatusOK, map[string]any{"version": "v3", "files": map[string]string{}})
		case testConfigReferencesPath:
			if err := json.NewDecoder(r.Body).Decode(&indexed); err != nil {
				t.Error(err)
			}
			writeJSON(w, http.StatusOK, map[string]any{"targets": len(indexed.Targets)})
		case testConfigVersionsPath:
			if r.Method == http.MethodGet {
				versions := []map[string]string{}
				if versionIndexed {
					versions = append(versions, map[string]string{"version": "v1"})
				}
				writeJSON(w, http.StatusOK, map[string]any{"versions": versions})
			} else {
				versionIndexed = true
				writeJSON(w, http.StatusOK, map[string]any{"indexed": true})
			}
		case testConfigVersionHeadPath:
			head := 0
			if versionIndexed {
				head = 1
			}
			writeJSON(w, http.StatusOK, map[string]any{"head": head})
		case "/api/config-dependencies":
			writeJSON(w, http.StatusOK, map[string]any{"references": []ConfigReference{
				{Source: indexed.Source, Target: ConfigIdentity{Kind: "policy", Name: "security", Version: "v3"}},
				{Source: indexed.Source, Target: ConfigIdentity{Kind: "skill", Name: "git", Version: "v3"}},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(dependencies.Close)
	blobs := newFakeBlobstore()
	blobSrv := httptest.NewServer(blobs)
	t.Cleanup(blobSrv.Close)
	reg := &registry{
		registryLimits: testRegistryLimits(t),
		prefix:         agentsPrefix,
		files:          []string{"systemprompt.md", "agent.json"},
		blobs:          blobClient{base: blobSrv.URL, client: http.DefaultClient},
		policiesURL:    dependencies.URL,
		skillsURL:      dependencies.URL,
		sqldbURL:       dependencies.URL,
		registryKey:    "registry-secret",
		http:           dependencies.Client(),
		logger:         slog.New(slog.DiscardHandler),
	}
	srv := httptest.NewServer(reg.routes())
	t.Cleanup(srv.Close)
	body := `{"files":{"systemprompt.md":"{{policy::security}} then {{policy::security}}","agent.json":{"unpack_inputs":true,"timeout_seconds":600,"skills":["git@v3"]}}}`
	if code, response := call(t, http.MethodPost, srv.URL+"/agents/reviewer", body, map[string]string{"X-Factory-Registry-Key": "registry-secret"}); code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, response)
	}
	if indexed.Source != (ConfigIdentity{Kind: "agent", Name: "reviewer", Version: "v1"}) || len(indexed.Targets) != 2 || indexed.Targets[1] != (ConfigIdentity{Kind: "policy", Name: "security", Version: "v3"}) {
		t.Fatalf("indexed references = %+v", indexed)
	}
	code, response := call(t, http.MethodGet, srv.URL+"/agents/reviewer/v1/dependencies", "", map[string]string{"X-Factory-Registry-Key": "registry-secret"})
	if code != http.StatusOK {
		t.Fatalf("dependencies = %d %s", code, response)
	}
	var got struct {
		Dependencies []Dependency `json:"dependencies"`
	}
	if err := json.Unmarshal([]byte(response), &got); err != nil {
		t.Fatal(err)
	}
	want := []Dependency{{Kind: "policy", Name: "security", Version: "v3"}, {Kind: "skill", Name: "git", Version: "v3"}}
	if !slices.Equal(got.Dependencies, want) {
		t.Fatalf("dependencies = %+v, want %+v", got.Dependencies, want)
	}
	if code, _ := call(t, http.MethodGet, srv.URL+"/agents/reviewer/v2/dependencies", "", map[string]string{"X-Factory-Registry-Key": "registry-secret"}); code != http.StatusNotFound {
		t.Fatalf("missing dependencies = %d", code)
	}
}

func TestAgentPolicyReferencesAreValidatedBeforeVersionWrite(t *testing.T) {
	var requests []string
	policies := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.Path)
		switch r.URL.Path {
		case "/policies/security/review/latest":
			writeJSON(w, http.StatusOK, map[string]any{"version": "v3", "files": map[string]string{"policy.md": "Never expose secrets."}})
		case "/policies/unavailable/latest":
			http.Error(w, "down", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	})
	srv, blobs := newTestRegistryWithPolicies(t, policies)
	body := func(prompt string) string {
		data, _ := json.Marshal(map[string]any{"files": map[string]any{"systemprompt.md": prompt, "agent.json": map[string]any{"models": []string{"m"}, "unpack_inputs": true, "timeout_seconds": 600}}})
		return string(data)
	}
	stored := "Before\n{{policy::security/review}}\n{{policy::security/review}}\nAfter"
	code, response := call(t, http.MethodPost, srv.URL+"/agents/test/policy", body(stored), nil)
	if code != http.StatusCreated || len(requests) != 1 || requests[0] != "/policies/security/review/latest" {
		t.Fatalf("valid policy create = %d %s requests=%v", code, response, requests)
	}
	if got := string(blobs.data["agents/test/policy/v1/systemprompt.md"]); got != stored {
		t.Fatalf("stored expanded prompt %q", got)
	}
	writes := len(blobs.data)
	for _, test := range []struct {
		prompt string
		want   string
		status int
	}{
		{"{{policy::missing}}", `required policy \"missing\" does not exist`, http.StatusUnprocessableEntity},
		{"{{policy::unavailable}}", "cannot validate required policies", http.StatusBadGateway},
		{"{{policy::Bad ID}}", "malformed policy reference", http.StatusUnprocessableEntity},
		{"{{policy::missing", "malformed policy reference", http.StatusUnprocessableEntity},
	} {
		code, response = call(t, http.MethodPost, srv.URL+"/agents/test/rejected", body(test.prompt), nil)
		if code != test.status || !strings.Contains(response, test.want) {
			t.Errorf("prompt %q = %d %s, want %d containing %q", test.prompt, code, response, test.status, test.want)
		}
		if len(blobs.data) != writes {
			t.Fatalf("rejected prompt wrote a version: %v", blobs.data)
		}
	}
}

func TestCreateRejectsBadInput(t *testing.T) {
	srv, _ := newTestRegistry(t, "")
	cases := map[string]string{
		"missing file":  `{"files":{"systemprompt.md":"x"}}`,
		"json not obj":  `{"files":{"systemprompt.md":"x","agent.json":[1]}}`,
		"md not string": `{"files":{"systemprompt.md":{"a":1},"agent.json":{}}}`,
		"extra file":    `{"files":{"systemprompt.md":"x","agent.json":{},"other.txt":"y"}}`,
	}
	for name, body := range cases {
		if code, _ := call(t, http.MethodPost, srv.URL+"/agents/intake", body, nil); code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d", name, code)
		}
	}
	if code, _ := call(t, http.MethodPost, srv.URL+"/agents/Bad_Name", `{"files":{}}`, nil); code != http.StatusBadRequest {
		t.Errorf("bad name accepted: %d", code)
	}
	if code, _ := call(t, http.MethodPost, srv.URL+"/agents/intake", `{"files":{},"extra":1}`, nil); code != http.StatusBadRequest {
		t.Errorf("unknown field accepted: %d", code)
	}
	// "one" is not a version, so intake/one names an entry in folder intake, which does not exist.
	if code, _ := call(t, http.MethodGet, srv.URL+"/agents/intake/one", "", nil); code != http.StatusNotFound {
		t.Errorf("unknown nested entry: %d", code)
	}
}

func TestCreateRequiresUnpackInputs(t *testing.T) {
	srv, blobs := newTestRegistry(t, "")
	post := func(agentJSON string) (int, string) {
		return call(t, http.MethodPost, srv.URL+"/agents/intake", `{"files":{"systemprompt.md":"x","agent.json":`+agentJSON+`}}`, nil)
	}
	for name, test := range map[string]struct{ agentJSON, want string }{
		"missing": {`{"models":["m"]}`, "agent.json: unpack_inputs is required and must be true or false"},
		"string":  {`{"models":["m"],"unpack_inputs":"true"}`, `agent.json: unpack_inputs must be true or false, got \"true\"`},
		"number":  {`{"models":["m"],"unpack_inputs":1}`, "agent.json: unpack_inputs must be true or false, got 1"},
		"null":    {`{"models":["m"],"unpack_inputs":null}`, "agent.json: unpack_inputs must be true or false, got null"},
	} {
		if code, body := post(test.agentJSON); code != http.StatusUnprocessableEntity || !strings.Contains(body, test.want) {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	if len(blobs.data) != 0 {
		t.Fatalf("a refused version was stored: %v", blobs.data)
	}
	for i, agentJSON := range []string{`{"models":["m"],"unpack_inputs":true,"timeout_seconds":600}`, `{"models":["m"],"unpack_inputs":false,"timeout_seconds":600}`} {
		if code, body := post(agentJSON); code != http.StatusCreated {
			t.Fatalf("%s: %d %s", agentJSON, code, body)
		}
		want := []string{`"unpack_inputs": true`, `"unpack_inputs": false`}[i]
		if stored := string(blobs.data["agents/intake/v"+strconv.Itoa(i+1)+"/agent.json"]); !strings.Contains(stored, want) {
			t.Fatalf("the setting was not stored as given: %q", stored)
		}
	}
}

func TestCreateRequiresTimeoutSeconds(t *testing.T) {
	srv, blobs := newTestRegistry(t, "")
	post := func(agentJSON string) (int, string) {
		return call(t, http.MethodPost, srv.URL+"/agents/intake", `{"files":{"systemprompt.md":"x","agent.json":`+agentJSON+`}}`, nil)
	}
	for name, test := range map[string]struct{ agentJSON, want string }{
		"missing":  {`{"models":["m"],"unpack_inputs":true}`, "agent.json: timeout_seconds is required and must be a positive integer"},
		"zero":     {`{"models":["m"],"unpack_inputs":true,"timeout_seconds":0}`, "agent.json: timeout_seconds must be a positive integer, got 0"},
		"negative": {`{"models":["m"],"unpack_inputs":true,"timeout_seconds":-5}`, "agent.json: timeout_seconds must be a positive integer, got -5"},
		"float":    {`{"models":["m"],"unpack_inputs":true,"timeout_seconds":1.5}`, "agent.json: timeout_seconds must be a positive integer, got 1.5"},
		"string":   {`{"models":["m"],"unpack_inputs":true,"timeout_seconds":"60"}`, `agent.json: timeout_seconds must be a positive integer, got \"60\"`},
		"null":     {`{"models":["m"],"unpack_inputs":true,"timeout_seconds":null}`, "agent.json: timeout_seconds must be a positive integer, got null"},
	} {
		if code, body := post(test.agentJSON); code != http.StatusUnprocessableEntity || !strings.Contains(body, test.want) {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	if len(blobs.data) != 0 {
		t.Fatalf("a refused version was stored: %v", blobs.data)
	}
	if code, body := post(`{"models":["m"],"unpack_inputs":true,"timeout_seconds":300}`); code != http.StatusCreated {
		t.Fatalf("valid timeout_seconds: %d %s", code, body)
	}
	if stored := string(blobs.data["agents/intake/v1/agent.json"]); !strings.Contains(stored, `"timeout_seconds": 300`) {
		t.Fatalf("the setting was not stored as given: %q", stored)
	}
}

func TestCreateValidatesModelSettings(t *testing.T) {
	srv, blobs := newTestRegistry(t, "")
	post := func(agentJSON string) (int, string) {
		return call(t, http.MethodPost, srv.URL+"/agents/intake", `{"files":{"systemprompt.md":"x","agent.json":`+agentJSON+`}}`, nil)
	}
	for name, test := range map[string]struct{ agentJSON, want string }{
		"temperature string":   {`{"unpack_inputs":true,"timeout_seconds":600,"models":["m"],"temperature":"0.2"}`, "temperature must be a number from 0 to 2"},
		"temperature bool":     {`{"unpack_inputs":true,"timeout_seconds":600,"models":["m"],"temperature":true}`, "temperature must be a number from 0 to 2"},
		"temperature null":     {`{"unpack_inputs":true,"timeout_seconds":600,"models":["m"],"temperature":null}`, "temperature must be a number from 0 to 2"},
		"temperature negative": {`{"unpack_inputs":true,"timeout_seconds":600,"models":["m"],"temperature":-0.1}`, "temperature must be a number from 0 to 2"},
		"temperature too high": {`{"unpack_inputs":true,"timeout_seconds":600,"models":["m"],"temperature":2.01}`, "temperature must be a number from 0 to 2"},
	} {
		if code, body := post(test.agentJSON); code != http.StatusUnprocessableEntity || !strings.Contains(body, test.want) {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	if len(blobs.data) != 0 {
		t.Fatalf("a refused version was stored: %v", blobs.data)
	}
	if code, body := post(`{"unpack_inputs":true,"timeout_seconds":600,"models":["m"],"temperature":0.2}`); code != http.StatusCreated {
		t.Fatalf("valid settings: %d %s", code, body)
	}
	if stored := string(blobs.data["agents/intake/v1/agent.json"]); !strings.Contains(stored, `"temperature": 0.2`) {
		t.Fatalf("the temperature was not stored as given: %q", stored)
	}
	for name, agentJSON := range map[string]string{
		"lower bound": `{"unpack_inputs":true,"timeout_seconds":600,"models":["m"],"temperature":0}`,
		"upper bound": `{"unpack_inputs":true,"timeout_seconds":600,"models":["m"],"temperature":2}`,
		"neither":     `{"unpack_inputs":true,"timeout_seconds":600,"models":["m"]}`,
	} {
		if code, body := post(agentJSON); code != http.StatusCreated {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
}

func TestCreateValidatesCommands(t *testing.T) {
	srv, blobs := newTestRegistry(t, "")
	post := func(agentJSON string) (int, string) {
		return call(t, http.MethodPost, srv.URL+"/agents/intake", `{"files":{"systemprompt.md":"x","agent.json":`+agentJSON+`}}`, nil)
	}
	for name, commands := range map[string]string{
		"string":       `"git status"`,
		"null":         `null`,
		"object":       `{"a":"git status"}`,
		"number item":  `["git status", 3]`,
		"null item":    `["git status", null]`,
		"empty item":   `["git status", ""]`,
		"blank item":   `["  "]`,
		"nested lists": `[["git status"]]`,
	} {
		code, body := post(`{"unpack_inputs":true,"timeout_seconds":600,"models":["m"],"commands":` + commands + `}`)
		if code != http.StatusUnprocessableEntity || !strings.Contains(body, "agent.json: commands must be a list of non-empty strings, got") {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	if len(blobs.data) != 0 {
		t.Fatalf("a refused version was stored: %v", blobs.data)
	}
	if code, body := post(`{"unpack_inputs":true,"timeout_seconds":600,"models":["m"],"commands":["./verify.sh","git commit *"]}`); code != http.StatusCreated {
		t.Fatalf("valid commands: %d %s", code, body)
	}
	if stored := string(blobs.data["agents/intake/v1/agent.json"]); !strings.Contains(stored, `"git commit *"`) {
		t.Fatalf("the commands were not stored as given: %q", stored)
	}
	for name, agentJSON := range map[string]string{
		"empty list": `{"unpack_inputs":true,"timeout_seconds":600,"models":["m"],"commands":[]}`,
		"missing":    `{"unpack_inputs":true,"timeout_seconds":600,"models":["m"]}`,
	} {
		if code, body := post(agentJSON); code != http.StatusCreated {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
}

func TestSeedStoresMissingVersionsOnly(t *testing.T) {
	seed := t.TempDir()
	for _, v := range []string{"v1", "v2"} {
		dir := filepath.Join(seed, "intake", v)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "systemprompt.md"), []byte("prompt "+v), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "agent.json"), []byte(`{"models":["m"],"timeout_seconds":600}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	srv, blobs := newTestRegistry(t, seed)
	if string(blobs.data["agents/intake/v2/systemprompt.md"]) != "prompt v2" || blobs.meta["agents/intake/v1/systemprompt.md"].Creator != "seed" {
		t.Fatalf("seed not stored: %v", blobs.data)
	}
	if code, body := call(t, http.MethodGet, srv.URL+"/agents", "", nil); code != http.StatusOK || !strings.Contains(body, `"latest":"v2"`) {
		t.Fatalf("entries %d %s", code, body)
	}
}

func TestSeedNeverRecreatesRetiredIndexedVersion(t *testing.T) {
	seed := t.TempDir()
	dir := filepath.Join(seed, "reviewer", "v1")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "systemprompt.md"), []byte("seed prompt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agent.json"), []byte(`{"timeout_seconds":600}`), 0o600); err != nil {
		t.Fatal(err)
	}
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/config-version-state" {
			t.Errorf("unexpected index request %s", r.URL.String())
		}
		writeJSON(w, http.StatusOK, map[string]any{"state": "retired"})
	}))
	t.Cleanup(index.Close)
	blobs := newFakeBlobstore()
	blobSrv := httptest.NewServer(blobs)
	t.Cleanup(blobSrv.Close)
	reg := &registry{registryLimits: testRegistryLimits(t), prefix: agentsPrefix, files: []string{"systemprompt.md", "agent.json"}, blobs: blobClient{base: blobSrv.URL, client: blobSrv.Client()}, sqldbURL: index.URL, http: index.Client(), logger: slog.New(slog.DiscardHandler)}
	if err := reg.seedWithRetry(t.Context(), seed, time.Second); err != nil {
		t.Fatal(err)
	}
	if len(blobs.data) != 0 {
		t.Fatalf("retired seed was rewritten: %v", blobs.data)
	}
}

func TestVersionNumber(t *testing.T) {
	for v, want := range map[string]int{"v1": 1, "v12": 12} {
		if n, ok := versionNumber(v); !ok || n != want {
			t.Errorf("%s: %d %v", v, n, ok)
		}
	}
	for _, v := range []string{"1", "v0", "v01", "va", "latest", ""} {
		if _, ok := versionNumber(v); ok {
			t.Errorf("accepted %q", v)
		}
	}
}

func TestDeleteEntryRemovesEveryVersion(t *testing.T) {
	srv, blobs := newTestRegistry(t, "")
	body := demoFiles
	for i := 0; i < 2; i++ {
		if code, _ := call(t, http.MethodPost, srv.URL+"/agents/demo", body, nil); code != http.StatusCreated {
			t.Fatalf("create %d", code)
		}
	}
	if code, _ := call(t, http.MethodDelete, srv.URL+"/agents/demo", "", nil); code != http.StatusNoContent {
		t.Fatalf("delete %d", code)
	}
	if len(blobs.data) != 0 {
		t.Fatalf("objects left: %v", blobs.data)
	}
	if code, _ := call(t, http.MethodGet, srv.URL+"/agents/demo", "", nil); code != http.StatusNotFound {
		t.Fatalf("after delete %d", code)
	}
	if code, _ := call(t, http.MethodDelete, srv.URL+"/agents/demo", "", nil); code != http.StatusNotFound {
		t.Fatalf("delete missing %d", code)
	}
}

func TestDeleteRefusesIndexedDependent(t *testing.T) {
	versionIndexed := false
	sqldb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == testConfigVersionsPath {
			versionIndexed = true
			writeJSON(w, http.StatusOK, map[string]any{"indexed": true})
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == testConfigVersionsPath {
			versions := []map[string]string{}
			if versionIndexed {
				versions = append(versions, map[string]string{"version": "v1"})
			}
			writeJSON(w, http.StatusOK, map[string]any{"versions": versions})
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == testConfigVersionHeadPath {
			writeJSON(w, http.StatusOK, map[string]any{"head": 0})
			return
		}
		if r.Method == http.MethodPut && r.URL.Path == testConfigReferencesPath {
			writeJSON(w, http.StatusOK, map[string]any{"targets": 0})
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == testRetirementPreparePath {
			writeError(w, http.StatusConflict, "configuration version is referenced")
			return
		}
		t.Errorf("unexpected index request %s %s", r.Method, r.URL.String())
		http.NotFound(w, r)
	}))
	t.Cleanup(sqldb.Close)
	blobs := newFakeBlobstore()
	blobSrv := httptest.NewServer(blobs)
	t.Cleanup(blobSrv.Close)
	reg := &registry{
		registryLimits: testRegistryLimits(t), prefix: agentsPrefix,
		files: []string{"systemprompt.md", "agent.json"}, blobs: blobClient{base: blobSrv.URL, client: http.DefaultClient},
		sqldbURL: sqldb.URL, http: sqldb.Client(), logger: slog.New(slog.DiscardHandler),
	}
	srv := httptest.NewServer(reg.routes())
	t.Cleanup(srv.Close)
	if code, body := call(t, http.MethodPost, srv.URL+"/agents/demo", demoFiles, nil); code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, body)
	}
	if code, body := call(t, http.MethodDelete, srv.URL+"/agents/demo/v1", "", nil); code != http.StatusConflict || !strings.Contains(body, "cannot be retired") {
		t.Fatalf("delete = %d %s", code, body)
	}
	if _, ok := blobs.data["agents/demo/v1/systemprompt.md"]; !ok {
		t.Fatal("referenced version was deleted")
	}
}

func TestIndexedDeletionPreflightsWholeBatchAndNeverPartiallyDeletes(t *testing.T) {
	versions := []string{}
	prepared := 0
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == testConfigVersionsPath:
			rows := []map[string]string{}
			for _, version := range versions {
				rows = append(rows, map[string]string{"version": version})
			}
			writeJSON(w, http.StatusOK, map[string]any{"versions": rows})
		case r.Method == http.MethodGet && r.URL.Path == testConfigVersionHeadPath:
			writeJSON(w, http.StatusOK, map[string]any{"head": len(versions)})
		case r.Method == http.MethodPut && r.URL.Path == testConfigVersionsPath:
			versions = append(versions, "v"+strconv.Itoa(len(versions)+1))
			writeJSON(w, http.StatusOK, map[string]any{"indexed": true})
		case r.Method == http.MethodPut && r.URL.Path == testConfigReferencesPath:
			writeJSON(w, http.StatusOK, map[string]any{"targets": 0})
		case r.Method == http.MethodPost && r.URL.Path == testRetirementPreparePath:
			var request struct {
				Versions []ConfigIdentity `json:"versions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			prepared = len(request.Versions)
			writeError(w, http.StatusConflict, "v2 is referenced")
		default:
			t.Errorf("unexpected index request %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(index.Close)
	blobs := newFakeBlobstore()
	blobSrv := httptest.NewServer(blobs)
	t.Cleanup(blobSrv.Close)
	reg := &registry{registryLimits: testRegistryLimits(t), prefix: agentsPrefix, files: []string{"systemprompt.md", "agent.json"}, blobs: blobClient{base: blobSrv.URL, client: blobSrv.Client()}, sqldbURL: index.URL, http: index.Client(), logger: slog.New(slog.DiscardHandler)}
	srv := httptest.NewServer(reg.routes())
	t.Cleanup(srv.Close)
	for range 2 {
		if code, body := call(t, http.MethodPost, srv.URL+"/agents/demo", demoFiles, nil); code != http.StatusCreated {
			t.Fatalf("create = %d %s", code, body)
		}
	}
	before := len(blobs.data)
	if code, body := call(t, http.MethodDelete, srv.URL+"/agents/demo", "", nil); code != http.StatusConflict {
		t.Fatalf("delete = %d %s", code, body)
	}
	if prepared != 2 || len(blobs.data) != before {
		t.Fatalf("prepared=%d blobs before=%d after=%d", prepared, before, len(blobs.data))
	}
}

func TestIndexedDeletionTombstonesWithoutRewritingContentOrReusingVersions(t *testing.T) {
	active := []string{}
	head := 0
	state := map[string]string{}
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == testConfigVersionsPath:
			rows := []map[string]string{}
			for _, version := range active {
				rows = append(rows, map[string]string{"version": version})
			}
			writeJSON(w, http.StatusOK, map[string]any{"versions": rows})
		case r.Method == http.MethodGet && r.URL.Path == testConfigVersionHeadPath:
			writeJSON(w, http.StatusOK, map[string]any{"head": head})
		case r.Method == http.MethodGet && r.URL.Path == "/api/config-version-state":
			version := r.URL.Query().Get("version")
			value, ok := state[version]
			if !ok {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"state": value})
		case r.Method == http.MethodPut && r.URL.Path == testConfigVersionsPath:
			head++
			version := "v" + strconv.Itoa(head)
			active = append(active, version)
			state[version] = "active"
			writeJSON(w, http.StatusOK, map[string]any{"indexed": true})
		case r.Method == http.MethodPut && r.URL.Path == testConfigReferencesPath:
			writeJSON(w, http.StatusOK, map[string]any{"targets": 0})
		case r.Method == http.MethodPost && r.URL.Path == testRetirementPreparePath:
			for _, version := range active {
				state[version] = "retiring"
			}
			writeJSON(w, http.StatusOK, map[string]any{"prepared": len(active)})
		case r.Method == http.MethodPost && r.URL.Path == "/api/config-retirements/commit":
			for _, version := range active {
				state[version] = "retired"
			}
			active = []string{}
			writeJSON(w, http.StatusOK, map[string]any{"state": "retired"})
		default:
			t.Errorf("unexpected index request %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(index.Close)
	blobs := newFakeBlobstore()
	blobSrv := httptest.NewServer(blobs)
	t.Cleanup(blobSrv.Close)
	reg := &registry{registryLimits: testRegistryLimits(t), prefix: agentsPrefix, files: []string{"systemprompt.md", "agent.json"}, blobs: blobClient{base: blobSrv.URL, client: blobSrv.Client()}, sqldbURL: index.URL, http: index.Client(), logger: slog.New(slog.DiscardHandler)}
	srv := httptest.NewServer(reg.routes())
	t.Cleanup(srv.Close)
	for range 2 {
		if code, body := call(t, http.MethodPost, srv.URL+"/agents/demo", demoFiles, nil); code != http.StatusCreated {
			t.Fatalf("create = %d %s", code, body)
		}
	}
	stored := maps.Clone(blobs.data)
	if code, body := call(t, http.MethodDelete, srv.URL+"/agents/demo", "", nil); code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", code, body)
	}
	if !reflect.DeepEqual(stored, blobs.data) {
		t.Fatalf("tombstoning rewrote content: before=%v after=%v", stored, blobs.data)
	}
	if code, _ := call(t, http.MethodGet, srv.URL+"/agents/demo/v2", "", nil); code != http.StatusNotFound {
		t.Fatalf("retired direct read = %d", code)
	}
	if code, body := call(t, http.MethodPost, srv.URL+"/agents/demo", demoFiles, nil); code != http.StatusCreated || !strings.Contains(body, `"version":"v3"`) {
		t.Fatalf("post-retirement create = %d %s", code, body)
	}
	if _, ok := blobs.data["agents/demo/v1/agent.json"]; !ok {
		t.Fatal("v1 content was rewritten or removed")
	}
}

func TestDeleteVersionRemovesOnlyThatVersion(t *testing.T) {
	srv, blobs := newTestRegistry(t, "")
	body := demoFiles
	for _, name := range []string{"intake/triage", "intake/triage", "intake/intake"} {
		if code, _ := call(t, http.MethodPost, srv.URL+"/agents/"+name, body, nil); code != http.StatusCreated {
			t.Fatalf("create %s: %d", name, code)
		}
	}
	if code, _ := call(t, http.MethodDelete, srv.URL+"/agents/intake/triage/v1", "", nil); code != http.StatusNoContent {
		t.Fatalf("delete v1: %d", code)
	}
	if _, ok := blobs.data["agents/intake/triage/v1/systemprompt.md"]; ok {
		t.Fatal("v1 is still stored")
	}
	if _, ok := blobs.data["agents/intake/triage/v2/systemprompt.md"]; !ok {
		t.Fatal("v2 was deleted with v1")
	}
	if _, ok := blobs.data["agents/intake/intake/v1/systemprompt.md"]; !ok {
		t.Fatal("another entry of the group was deleted")
	}
	if code, _ := call(t, http.MethodDelete, srv.URL+"/agents/intake/triage/v9", "", nil); code != http.StatusNotFound {
		t.Fatalf("delete missing version: %d", code)
	}
	if code, _ := call(t, http.MethodDelete, srv.URL+"/agents/intake/triage/v2", "", nil); code != http.StatusNoContent {
		t.Fatalf("delete last version: %d", code)
	}
	if code, _ := call(t, http.MethodGet, srv.URL+"/agents/intake/triage", "", nil); code != http.StatusNotFound {
		t.Fatalf("entry without versions: %d", code)
	}
}

func TestFoldersGroupEntries(t *testing.T) {
	srv, blobs := newTestRegistry(t, "")
	body := demoFiles
	if code, b := call(t, http.MethodPost, srv.URL+"/agents/translation/en-2-de", body, nil); code != http.StatusCreated || !strings.Contains(b, `"name":"translation/en-2-de"`) {
		t.Fatalf("create in folder %d %s", code, b)
	}
	if _, ok := blobs.data["agents/translation/en-2-de/v1/systemprompt.md"]; !ok {
		t.Fatal("not stored under the folder")
	}
	if code, _ := call(t, http.MethodPost, srv.URL+"/agents/solo", body, nil); code != http.StatusCreated {
		t.Fatalf("create top level %d", code)
	}
	code, b := call(t, http.MethodGet, srv.URL+"/agents", "", nil)
	if code != http.StatusOK || !strings.Contains(b, `"name":"solo"`) || !strings.Contains(b, `"name":"translation/en-2-de"`) || strings.Contains(b, `"name":"translation"`) {
		t.Fatalf("list %d %s", code, b)
	}
	if code, b := call(t, http.MethodGet, srv.URL+"/agents/translation/en-2-de/latest", "", nil); code != http.StatusOK || !strings.Contains(b, `"version":"v1"`) {
		t.Fatalf("get latest %d %s", code, b)
	}
	if code, b := call(t, http.MethodGet, srv.URL+"/agents/translation/en-2-de", "", nil); code != http.StatusOK || !strings.Contains(b, `"versions"`) {
		t.Fatalf("versions %d %s", code, b)
	}
	// A folder is not an entry, and an entry cannot become a folder.
	if code, _ := call(t, http.MethodPost, srv.URL+"/agents/translation", body, nil); code != http.StatusConflict {
		t.Fatalf("entry over folder %d", code)
	}
	if code, _ := call(t, http.MethodPost, srv.URL+"/agents/solo/child", body, nil); code != http.StatusConflict {
		t.Fatalf("folder under entry %d", code)
	}
	for _, bad := range []string{"/agents/a/v2/b", "/agents/Upper", "/agents/a/b/c/d/e"} {
		if code, _ := call(t, http.MethodPost, srv.URL+bad, body, nil); code != http.StatusBadRequest {
			t.Errorf("POST %s: %d, want 400", bad, code)
		}
	}
	if code, _ := call(t, http.MethodDelete, srv.URL+"/agents/translation/en-2-de", "", nil); code != http.StatusNoContent {
		t.Fatalf("delete in folder %d", code)
	}
}

func TestSkillRegistryStoresReadsAndDeletesNestedFiles(t *testing.T) {
	srv, blobs := newTestSkillRegistry(t, "")
	root := "---\nname: git\ndescription: Git procedures\n---\n# Git\n"
	release := "---\nname: release\ndescription: Create a release\n---\n# Release\n"
	body, _ := json.Marshal(map[string]any{"files": map[string]any{
		"SKILL.md": root, "release/SKILL.md": release, "release/scripts/tag.sh": "#!/bin/sh\necho tag\n",
		"release/settings.json": `{"version":1}`,
	}})
	code, response := call(t, http.MethodPost, srv.URL+"/skills/git", string(body), nil)
	if code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, response)
	}
	if got := string(blobs.data["skills/git/v1/release/scripts/tag.sh"]); got != "#!/bin/sh\necho tag\n" {
		t.Fatalf("nested script = %q", got)
	}
	code, response = call(t, http.MethodGet, srv.URL+"/skills/git/v1", "", nil)
	if code != http.StatusOK || !strings.Contains(response, `"release/scripts/tag.sh":"#!/bin/sh\necho tag\n"`) ||
		!strings.Contains(response, `"release/settings.json":"{\"version\":1}"`) {
		t.Fatalf("read = %d %s", code, response)
	}
	code, response = call(t, http.MethodGet, srv.URL+"/skills", "", nil)
	if code != http.StatusOK || !strings.Contains(response, `"name":"git"`) || strings.Contains(response, `"name":"git/release"`) {
		t.Fatalf("entries = %d %s", code, response)
	}
	if code, response = call(t, http.MethodDelete, srv.URL+"/skills/git/v1", "", nil); code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", code, response)
	}
	if _, reserved := blobs.data["skills/git/.retired-v1"]; !reserved || len(blobs.data) != 1 {
		t.Fatalf("expected only the retired version marker: %v", blobs.data)
	}
}

func TestDeletedSkillVersionsAreNeverReissued(t *testing.T) {
	srv, _ := newTestSkillRegistry(t, "")
	entry := srv.URL + "/skills/git"
	body := `{"files":{"SKILL.md":"---\nname: git\ndescription: Versioned guide\n---\n"}}`
	check := func(method, route, payload string, wantCode int, wantText string) {
		t.Helper()
		if code, response := call(t, method, route, payload, nil); code != wantCode || !strings.Contains(response, wantText) {
			t.Fatalf("%s %s: %d %s", method, route, code, response)
		}
	}
	check(http.MethodPost, entry, body, http.StatusCreated, `"version":"v1"`)
	check(http.MethodPost, entry, body, http.StatusCreated, `"version":"v2"`)
	check(http.MethodDelete, entry+"/v2", "", http.StatusNoContent, "")
	check(http.MethodPost, entry, body, http.StatusCreated, `"version":"v3"`)
	check(http.MethodGet, entry+"/v2", "", http.StatusNotFound, "")
	check(http.MethodDelete, entry, "", http.StatusNoContent, "")
	check(http.MethodGet, srv.URL+"/skills", "", http.StatusOK, `"entries":[]`)
	check(http.MethodPost, entry, body, http.StatusCreated, `"version":"v4"`)
	for _, version := range []string{"v1", "v2", "v3"} {
		check(http.MethodGet, entry+"/"+version, "", http.StatusNotFound, "")
	}
}

func TestSkillRegistryValidatesPathsTextAndFrontMatter(t *testing.T) {
	srv, blobs := newTestSkillRegistry(t, "")
	validRoot := "---\nname: git\ndescription: Git procedures\n---\n"
	for name, files := range map[string]map[string]any{
		"missing root":       {"notes.md": "text"},
		"absolute path":      {"SKILL.md": validRoot, "/script.sh": "x"},
		"parent path":        {"SKILL.md": validRoot, "scripts/../x": "x"},
		"non text":           {"SKILL.md": validRoot, "data.json": map[string]any{"x": 1}},
		"null text":          {"SKILL.md": validRoot, "notes.md": nil},
		"folder is a file":   {"SKILL.md": validRoot, "scripts": "x", "scripts/run.sh": "x"},
		"root name mismatch": {"SKILL.md": "---\nname: other\ndescription: Git\n---\n"},
		"empty description":  {"SKILL.md": "---\nname: git\ndescription: ''\n---\n"},
		"subskill mismatch":  {"SKILL.md": validRoot, "release/SKILL.md": "---\nname: deploy\ndescription: Release\n---\n"},
	} {
		body, _ := json.Marshal(map[string]any{"files": files})
		if code, response := call(t, http.MethodPost, srv.URL+"/skills/git", string(body), nil); code != http.StatusUnprocessableEntity {
			t.Errorf("%s accepted: %d %s", name, code, response)
		}
	}
	if len(blobs.data) != 0 {
		t.Fatalf("invalid skill wrote files: %v", blobs.data)
	}
	reg := registry{registryLimits: testRegistryLimits(t), prefix: "skills", files: []string{"SKILL.md"}, openFiles: true}
	invalidUTF8 := json.RawMessage(append([]byte{'"'}, append([]byte{0xff}, '"')...))
	if _, err := reg.encodeFiles(map[string]json.RawMessage{"SKILL.md": invalidUTF8}); err == nil || !strings.Contains(err.Error(), `file "SKILL.md" must be UTF-8 text`) {
		t.Fatalf("invalid UTF-8 error = %v", err)
	}
}

func TestIncompleteSkillIsInvisibleAndItsFilesAreRemovedOnRetry(t *testing.T) {
	srv, blobs := newTestSkillRegistry(t, "")
	blobs.mu.Lock()
	id := "skills/git/v1/stale/files.txt"
	blobs.data[id] = []byte("unpublished")
	blobs.meta[id] = objectMeta{ID: id}
	blobs.mu.Unlock()
	if code, response := call(t, http.MethodGet, srv.URL+"/skills/git/v1", "", nil); code != http.StatusNotFound {
		t.Fatalf("incomplete skill read = %d %s", code, response)
	}
	if code, response := call(t, http.MethodPost, srv.URL+"/skills/git",
		`{"files":{"SKILL.md":"---\nname: git\ndescription: Git procedures\n---\n"}}`, nil); code != http.StatusCreated || !strings.Contains(response, `"version":"v1"`) {
		t.Fatalf("retry = %d %s", code, response)
	}
	if code, response := call(t, http.MethodGet, srv.URL+"/skills/git/v1", "", nil); code != http.StatusOK || strings.Contains(response, "stale") {
		t.Fatalf("published skill read = %d %s", code, response)
	}
}

func TestSkillCanExceedTheFixedRegistryBodyLimit(t *testing.T) {
	srv, blobs := newTestSkillRegistry(t, "")
	large := strings.Repeat("a", int(testRegistryLimits(t).maxBodyBytes))
	body, err := json.Marshal(map[string]any{"files": map[string]string{
		"SKILL.md": "---\nname: git\ndescription: Git procedures\n---\n", "large.txt": large,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if code, response := call(t, http.MethodPost, srv.URL+"/skills/git", string(body), nil); code != http.StatusCreated {
		t.Fatalf("create = %d %s", code, response)
	}
	if got := len(blobs.data["skills/git/v1/large.txt"]); got != len(large) {
		t.Fatalf("stored %d bytes, want %d", got, len(large))
	}
}

func TestSkillSeedStoresNestedFiles(t *testing.T) {
	seed := t.TempDir()
	dir := filepath.Join(seed, "git", "v2", "scripts")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "git", "v2", "SKILL.md"), []byte("---\nname: git\ndescription: Git procedures\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "status.sh"), []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, blobs := newTestSkillRegistry(t, seed)
	if got := string(blobs.data["skills/git/v2/scripts/status.sh"]); got != "#!/bin/sh\n" {
		t.Fatalf("seeded script = %q", got)
	}
	if code, response := call(t, http.MethodGet, srv.URL+"/skills/git/v2", "", nil); code != http.StatusOK || !strings.Contains(response, "scripts/status.sh") {
		t.Fatalf("seed read = %d %s", code, response)
	}
}

func TestAgentSkillReferencesArePinnedUniqueAndExist(t *testing.T) {
	var requests []string
	skills := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.Path)
		if r.URL.Path == testGitSkillVersionPath {
			writeJSON(w, http.StatusOK, map[string]any{"version": "v3", "files": map[string]string{"SKILL.md": "text"}})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(skills.Close)
	blobs := newFakeBlobstore()
	blobSrv := httptest.NewServer(blobs)
	t.Cleanup(blobSrv.Close)
	reg := &registry{
		registryLimits: testRegistryLimits(t),
		prefix:         "agents", files: []string{"systemprompt.md", "agent.json"},
		blobs: blobClient{base: blobSrv.URL, client: http.DefaultClient}, policiesURL: skills.URL,
		skillsURL: skills.URL, http: skills.Client(), logger: slog.New(slog.DiscardHandler),
	}
	srv := httptest.NewServer(reg.routes())
	t.Cleanup(srv.Close)
	post := func(agent map[string]any) (int, string) {
		agent["unpack_inputs"] = true
		agent["timeout_seconds"] = 600
		body, _ := json.Marshal(map[string]any{"files": map[string]any{"systemprompt.md": "prompt", "agent.json": agent}})
		return call(t, http.MethodPost, srv.URL+"/agents/coder", string(body), nil)
	}
	if code, response := post(map[string]any{"skills": []string{"git@v3"}, "skill_script_timeout_seconds": 300}); code != http.StatusCreated {
		t.Fatalf("valid = %d %s", code, response)
	}
	if len(requests) != 1 || requests[0] != testGitSkillVersionPath {
		t.Fatalf("requests = %v", requests)
	}
	for name, agent := range map[string]map[string]any{
		"unpinned":  {"skills": []string{"git"}},
		"latest":    {"skills": []string{"git@latest"}},
		"duplicate": {"skills": []string{"git@v3", "git@v2"}},
		"missing":   {"skills": []string{"git@v9"}},
		"timeout":   {"skill_script_timeout_seconds": 0},
	} {
		if code, response := post(agent); code != http.StatusUnprocessableEntity {
			t.Errorf("%s accepted: %d %s", name, code, response)
		}
	}
}

func TestVersionPreconditionsForAgentsAndSkills(t *testing.T) {
	srv, _ := newTestRegistry(t, "")
	agentBody := `{"files":{"systemprompt.md":"v1 prompt","agent.json":{"unpack_inputs":true,"timeout_seconds":600}}}`
	agentV2 := `{"files":{"systemprompt.md":"v2 prompt","agent.json":{"unpack_inputs":false,"timeout_seconds":600}}}`

	// Invalid query parameters are refused with 400.
	for _, query := range []string{"?create=maybe", "?create=true&base_version=v1", "?base_version=latest", "?base_version=v0", "?base_version=1"} {
		if code, response := call(t, http.MethodPost, srv.URL+"/agents/reviewer"+query, agentBody, nil); code != http.StatusBadRequest {
			t.Fatalf("query %s = %d %s", query, code, response)
		}
	}

	// Update on missing entry fails with 404.
	if code, response := call(t, http.MethodPost, srv.URL+"/agents/reviewer?base_version=v1", agentBody, nil); code != http.StatusNotFound {
		t.Fatalf("update missing = %d %s", code, response)
	}

	// Create succeeds with v1, second create fails with 409.
	if code, response := call(t, http.MethodPost, srv.URL+"/agents/reviewer?create=true", agentBody, nil); code != http.StatusCreated || !strings.Contains(response, `"version":"v1"`) {
		t.Fatalf("create = %d %s", code, response)
	}
	if code, response := call(t, http.MethodPost, srv.URL+"/agents/reviewer?create=true", agentV2, nil); code != http.StatusConflict {
		t.Fatalf("duplicate create = %d %s", code, response)
	}

	// Update with matching base_version stores v2 and preserves v1.
	if code, response := call(t, http.MethodPost, srv.URL+"/agents/reviewer?base_version=v1", agentV2, nil); code != http.StatusCreated || !strings.Contains(response, `"version":"v2"`) {
		t.Fatalf("update v1->v2 = %d %s", code, response)
	}
	// Stale base_version fails with 409.
	if code, response := call(t, http.MethodPost, srv.URL+"/agents/reviewer?base_version=v1", agentV2, nil); code != http.StatusConflict {
		t.Fatalf("stale update = %d %s", code, response)
	}
	// v1 was preserved untouched.
	if code, response := call(t, http.MethodGet, srv.URL+"/agents/reviewer/v1", "", nil); code != http.StatusOK || !strings.Contains(response, "v1 prompt") {
		t.Fatalf("v1 preserved = %d %s", code, response)
	}

	// Same preconditions work on skill registry (open-files mode).
	skillSrv, _ := newTestSkillRegistry(t, "")
	skillV1 := `{"files":{"SKILL.md":"---\nname: lint\ndescription: Lint rules\n---\n# v1\n"}}`
	skillV2 := `{"files":{"SKILL.md":"---\nname: lint\ndescription: Lint rules\n---\n# v2\n","rules.md":"check"}}`
	if code, response := call(t, http.MethodPost, skillSrv.URL+"/skills/lint?create=true", skillV1, nil); code != http.StatusCreated || !strings.Contains(response, `"version":"v1"`) {
		t.Fatalf("create skill = %d %s", code, response)
	}
	if code, response := call(t, http.MethodPost, skillSrv.URL+"/skills/lint?create=true", skillV2, nil); code != http.StatusConflict {
		t.Fatalf("duplicate skill = %d %s", code, response)
	}
	if code, response := call(t, http.MethodPost, skillSrv.URL+"/skills/lint?base_version=v1", skillV2, nil); code != http.StatusCreated || !strings.Contains(response, `"version":"v2"`) {
		t.Fatalf("update skill = %d %s", code, response)
	}
	if code, response := call(t, http.MethodPost, skillSrv.URL+"/skills/lint?base_version=v1", skillV2, nil); code != http.StatusConflict {
		t.Fatalf("stale skill update = %d %s", code, response)
	}
}

func testRegistryLimits(t *testing.T) registryLimits {
	t.Helper()
	l, err := loadRegistryConfig("../../infra/kubernetes/base/registries/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestAgentRegistryValidatesPingSettings(t *testing.T) {
	srv, _ := newTestRegistry(t, "")
	valid := `{"files":{"systemprompt.md":"Monitor pod.","agent.json":{"unpack_inputs":true,"timeout_seconds":60,"ping_interval_seconds":120,"ping_mode":"fixed","ping_prompt":"Check build status"}}}`
	if code, response := call(t, http.MethodPost, srv.URL+"/agents/watcher?create=true", valid, nil); code != http.StatusCreated {
		t.Fatalf("valid fixed ping = %d %s", code, response)
	}
	afterAct := `{"files":{"systemprompt.md":"Monitor pod.","agent.json":{"unpack_inputs":true,"timeout_seconds":60,"ping_interval_seconds":60,"ping_mode":"after_activity","ping_prompt":"Ping!"}}}`
	if code, response := call(t, http.MethodPost, srv.URL+"/agents/watcher2?create=true", afterAct, nil); code != http.StatusCreated {
		t.Fatalf("valid after_activity ping = %d %s", code, response)
	}
	for i, bad := range []string{
		`{"files":{"systemprompt.md":"x","agent.json":{"unpack_inputs":true,"timeout_seconds":60,"ping_interval_seconds":-1,"ping_prompt":"x"}}}`,
		`{"files":{"systemprompt.md":"x","agent.json":{"unpack_inputs":true,"timeout_seconds":60,"ping_interval_seconds":60}}}`,
		`{"files":{"systemprompt.md":"x","agent.json":{"unpack_inputs":true,"timeout_seconds":60,"ping_interval_seconds":60,"ping_mode":"cron","ping_prompt":"x"}}}`,
	} {
		if code, response := call(t, http.MethodPost, srv.URL+"/agents/bad-watcher-"+strconv.Itoa(i)+"?create=true", bad, nil); code != http.StatusUnprocessableEntity {
			t.Fatalf("bad ping %s -> code=%d %s, want 422", bad, code, response)
		}
	}
}
