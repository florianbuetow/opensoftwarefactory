package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestStoredDependencyFallbackParsesAndSortsExactReferences(t *testing.T) {
	reg := &registry{registryLimits: testRegistryLimits(t), prefix: agentsPrefix}
	prompt, err := json.Marshal("{{policy::zeta}} {{policy::alpha}} {{policy::zeta}}")
	if err != nil {
		t.Fatal(err)
	}
	content := &Content{Name: "reviewer", Version: "v1", Files: map[string]json.RawMessage{
		"agent.json":      json.RawMessage(`{"skills":["tools/git@v3","lint@v2"]}`),
		"systemprompt.md": prompt,
	}}
	got, err := reg.dependencies(t.Context(), content)
	if err != nil {
		t.Fatal(err)
	}
	want := []Dependency{
		{Kind: "policy", Name: "alpha", Version: latestVersion},
		{Kind: "policy", Name: "zeta", Version: latestVersion},
		{Kind: "skill", Name: "lint", Version: "v2"},
		{Kind: "skill", Name: "tools/git", Version: "v3"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("dependencies = %+v, want %+v", got, want)
	}
	for name, broken := range map[string]*Content{
		"agent json": {Files: map[string]json.RawMessage{"agent.json": json.RawMessage(`{`)}},
		"skill": {Files: map[string]json.RawMessage{
			"agent.json": json.RawMessage(`{"skills":["unpinned"]}`), "systemprompt.md": json.RawMessage(`"prompt"`),
		}},
		"prompt json": {Files: map[string]json.RawMessage{
			"agent.json": json.RawMessage(`{}`), "systemprompt.md": json.RawMessage(`7`),
		}},
		"policy": {Files: map[string]json.RawMessage{
			"agent.json": json.RawMessage(`{}`), "systemprompt.md": json.RawMessage(`"{{policy::bad name}}"`),
		}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := reg.dependencies(t.Context(), broken); err == nil {
				t.Fatal("broken stored dependency data was accepted")
			}
		})
	}
}

func TestIndexHelpersHandleSuccessAndFailures(t *testing.T) {
	var deleted string
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/config-versions":
			deleted = r.URL.RawQuery
			w.WriteHeader(http.StatusNoContent)
		case "/api/config-retirements/prepare":
			writeError(w, http.StatusConflict, "referenced")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(index.Close)
	reg := &registry{registryLimits: testRegistryLimits(t), prefix: agentsPrefix, sqldbURL: index.URL, http: index.Client(), logger: slog.New(slog.DiscardHandler)}
	if err := reg.deleteIndexedVersion(t.Context(), "group/reviewer", "v2"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(deleted, "name=group%2Freviewer") || !strings.Contains(deleted, "version=v2") {
		t.Fatalf("delete query = %q", deleted)
	}
	status, err := reg.callRetirement(t.Context(), "prepare", "retirement", []ConfigIdentity{{Kind: "agent", Name: "reviewer", Version: "v1"}})
	if status != http.StatusConflict || err == nil {
		t.Fatalf("retirement = %d %v", status, err)
	}
	keys := mapsKeys(map[string][]byte{"b": nil, "a": nil})
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"a", "b"}) {
		t.Fatalf("keys = %v", keys)
	}
	statusErr := &indexHTTPError{status: http.StatusConflict, text: "conflict"}
	if statusErr.Error() != "conflict" {
		t.Fatalf("error = %q", statusErr.Error())
	}
}

func TestConcurrentUpdatesFromSameBaseAllocateOneVersion(t *testing.T) {
	srv, _ := newTestRegistry(t, "")
	if status, body := call(t, http.MethodPost, srv.URL+"/agents/reviewer?create=true", demoFiles, nil); status != http.StatusCreated {
		t.Fatalf("create = %d %s", status, body)
	}
	start := make(chan struct{})
	statuses := make(chan int, 2)
	body := []byte(`{"files":{"systemprompt.md":"updated","agent.json":{"unpack_inputs":true,"timeout_seconds":600}}}`)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/agents/reviewer?base_version=v1", bytes.NewReader(body))
			if err != nil {
				statuses <- 0
				return
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				statuses <- 0
				return
			}
			_, readErr := io.Copy(io.Discard, resp.Body)
			closeErr := resp.Body.Close()
			if errors.Join(readErr, closeErr) != nil {
				statuses <- 0
				return
			}
			statuses <- resp.StatusCode
		}()
	}
	close(start)
	wg.Wait()
	close(statuses)
	got := []int{}
	for status := range statuses {
		got = append(got, status)
	}
	slices.Sort(got)
	if !slices.Equal(got, []int{http.StatusCreated, http.StatusConflict}) {
		t.Fatalf("statuses = %v", got)
	}
}
