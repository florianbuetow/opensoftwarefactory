package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWriterLockExcludesSecondProcessOwner(t *testing.T) {
	if _, err := acquireWriterLock(""); err == nil {
		t.Fatal("empty lock path accepted")
	}
	var nilLock *writerLock
	if err := nilLock.Close(); err != nil {
		t.Fatalf("nil lock close: %v", err)
	}
	path := filepath.Join(t.TempDir(), "writer.lock")
	first, err := acquireWriterLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if second, secondErr := acquireWriterLock(path); secondErr == nil {
		_ = second.Close()
		t.Fatal("second writer acquired lock")
	}
	if err = first.Close(); err != nil {
		t.Fatal(err)
	}
	third, err := acquireWriterLock(path)
	if err != nil {
		t.Fatalf("lock was not released: %v", err)
	}
	_ = third.Close()
}

func TestProjectionStreamValidation(t *testing.T) {
	for _, name := range []string{"factory_measurements", "smoke_123_abc"} {
		if !validProjectionStream(name) {
			t.Fatalf("valid stream rejected %q", name)
		}
	}
	for _, name := range []string{"", "has/slash", "has space", ".hidden", "Uppercase", "1leading"} {
		if validProjectionStream(name) {
			t.Fatalf("invalid stream accepted %q", name)
		}
	}
}

func TestOpenObserveCredentialsParsing(t *testing.T) {
	if _, _, err := openObserveCredentials(filepath.Join(t.TempDir(), "missing.env")); err == nil {
		t.Fatal("missing file succeeded")
	}
	incomplete := filepath.Join(t.TempDir(), "incomplete.env")
	if err := os.WriteFile(incomplete, []byte("# comment\nZO_ROOT_USER_EMAIL=root@example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openObserveCredentials(incomplete); err == nil {
		t.Fatal("missing password succeeded")
	}
	valid := filepath.Join(t.TempDir(), "valid.env")
	content := "# OpenObserve\n\nNO_EQUALS_LINE\nZO_ROOT_USER_EMAIL=admin@example.com\nZO_ROOT_USER_PASSWORD=secret\n"
	if err := os.WriteFile(valid, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	user, pass, err := openObserveCredentials(valid)
	if err != nil || user != "admin@example.com" || pass != "secret" {
		t.Fatalf("got (%q, %q, %v)", user, pass, err)
	}
}

func TestInitTelemetryAndEnv(t *testing.T) {
	t.Setenv("EVALUATION_TEST_ENV", "")
	if _, err := requiredEnv("EVALUATION_TEST_ENV"); err == nil {
		t.Fatal("expected error for unset requiredEnv")
	}
	t.Setenv("EVALUATION_TEST_ENV", "custom")
	var bound string
	if err := loadRequiredEnv([]envBinding{{&bound, "EVALUATION_TEST_ENV"}}); err != nil || bound != "custom" {
		t.Fatalf("loadRequiredEnv = (%q, %v)", bound, err)
	}
	if err := loadRequiredEnv([]envBinding{{&bound, "EVALUATION_TEST_MISSING"}}); err == nil {
		t.Fatal("expected error for missing envBinding")
	}

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	if _, err := initTelemetry(t.Context()); err == nil {
		t.Fatal("expected error for empty OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")
	}

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:4318/v1/traces")
	shutdown, err := initTelemetry(t.Context())
	if err != nil {
		t.Fatalf("http telemetry: %v", err)
	}
	if err = shutdown(t.Context()); err != nil {
		t.Fatalf("http shutdown: %v", err)
	}
}

type failingCloser struct{ err error }

func (f failingCloser) Close() error { return f.err }

func TestCloseAfterJoinsCloseError(t *testing.T) {
	base := errors.New("base")
	closeErr := errors.New("close")
	joined := closeAfter(base, failingCloser{err: closeErr})
	if !errors.Is(joined, base) || !errors.Is(joined, closeErr) {
		t.Fatalf("closeAfter = %v", joined)
	}
}

func TestProjectPendingBoundsDirtyHoursAndRespectsCancel(t *testing.T) {
	f, blob, orch := newFixture(t)
	now := time.Now().UTC().Truncate(time.Hour)
	hours := []time.Time{now.Add(-3 * time.Hour), now.Add(-2 * time.Hour), now}
	f.mu.Lock()
	for i, h := range hours {
		op := mutationOperation{
			SchemaVersion: 1,
			ID:            "op-" + string(rune('a'+i)),
			MeasurementID: "m",
			AffectedHour:  h,
			Generation:    int64(i + 1),
			Phase:         opProjectionPending,
		}
		f.objects[operationPrefix+"/"+op.ID+".json"], _ = json.Marshal(op)
	}
	f.mu.Unlock()
	unconfigured := &service{blobs: blob.URL, orchestrator: orch.URL, http: http.DefaultClient, log: slog.New(slog.DiscardHandler), settings: testServiceSettings()}
	if err := unconfigured.projectPending(t.Context()); err == nil {
		t.Fatal("projectPending without OpenObserve succeeded")
	}

	openobserve := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/schema") {
			http.NotFound(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	defer openobserve.Close()
	s := &service{blobs: blob.URL, orchestrator: orch.URL, openobserve: openobserve.URL, openobserveUser: "u", openobservePassword: "p", http: http.DefaultClient, log: slog.New(slog.DiscardHandler), settings: testServiceSettings()}
	if err := s.projectPending(t.Context()); err != nil {
		t.Fatalf("projectPending with current hour: %v", err)
	}
	if _, err := s.readObject(t.Context(), projectionObject(hours[0])); err != nil {
		t.Fatalf("earliest dirty hour was not projected: %v", err)
	}
	if _, err := s.readObject(t.Context(), projectionObject(hours[2])); err != nil {
		t.Fatalf("current dirty hour was not projected: %v", err)
	}
	if _, err := s.readObject(t.Context(), projectionObject(hours[1])); !errors.Is(err, errNotFound) {
		t.Fatalf("middle dirty hour should be deferred by bound, got err=%v", err)
	}

	// Without current hour, selects earliest and latest.
	f.mu.Lock()
	delete(f.objects, operationPrefix+"/op-c.json")
	op := mutationOperation{SchemaVersion: 1, ID: "op-d", MeasurementID: "m", AffectedHour: now.Add(-time.Hour), Generation: 4, Phase: opProjectionPending}
	f.objects[operationPrefix+"/op-d.json"], _ = json.Marshal(op)
	f.mu.Unlock()
	if err := s.projectPending(t.Context()); err != nil {
		t.Fatalf("projectPending without current hour: %v", err)
	}
	if _, err := s.readObject(t.Context(), projectionObject(op.AffectedHour)); err != nil {
		t.Fatalf("latest dirty hour without current hour was not projected: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.projectPending(ctx); err == nil {
		t.Fatal("cancelled context succeeded")
	}
}

func TestCalculateCostWithRejectsInvalidDecimals(t *testing.T) {
	zero := int64(0)
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	m := Measurement{
		ID: "u1", Kind: kindUsage, OccurredAt: now, Vendor: "v", Model: "m", Effort: "none", Modes: &map[string]string{},
		InputTokens: &zero, CachedInputTokens: &zero, UncachedInputTokens: &zero, OutputTokens: &zero,
	}
	badPrice := []Price{{
		Vendor: "v", Model: "m", Effort: "none", Modes: map[string]string{}, From: now.Add(-time.Hour),
		Currency: currencyEUR, UnitTokens: 1000, InputUncached: "not-a-decimal", InputCached: "0", Output: "0",
	}}
	if _, err := calculateCostWith(&m, currencyEUR, 1, badPrice, nil); err == nil {
		t.Fatal("expected error for invalid price decimal")
	}
	validPrice := []Price{{
		Vendor: "v", Model: "m", Effort: "none", Modes: map[string]string{}, From: now.Add(-time.Hour),
		Currency: currencyEUR, UnitTokens: 1000, InputUncached: "1", InputCached: "0", Output: "0",
	}}
	badConv := []Conversion{{FromCurrency: currencyEUR, ToCurrency: currencyUSD, Rate: "0"}}
	if _, err := calculateCostWith(&m, currencyUSD, 1, validPrice, badConv); err == nil {
		t.Fatal("expected error for invalid conversion rate")
	}
}
