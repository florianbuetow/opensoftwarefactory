package builder_test

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

import (
	"opensoftwarefactory/function-runner/internal/builder"
	"opensoftwarefactory/function-runner/internal/config"
	"opensoftwarefactory/function-runner/internal/runtime"
	"opensoftwarefactory/function-runner/sdk"
)

func baseConfig() config.Config {
	return config.Config{
		GoProxy:                  "off",
		GoSumDB:                  "off",
		GoBinary:                 "go",
		HTTPReadTimeoutSeconds:   30,
		HTTPWriteTimeoutSeconds:  60,
		HTTPIdleTimeoutSeconds:   60,
		HTTPShutdownSeconds:      10,
		BlobstoreTimeoutSeconds:  10,
		RegistryTimeoutSeconds:   10,
		SQLDBTimeoutSeconds:      10,
		TemporalDialSeconds:      10,
		TemporalRetrySeconds:     1,
		HeartbeatIntervalSeconds: 2,
		TelemetryShutdownSeconds: 5,
		BuildConcurrency:         2,
		BuildTimeoutSeconds:      60,
		ResolveTimeoutSeconds:    30,
		FormatTimeoutSeconds:     5,
		BuildArtifactTTLSeconds:  300,
		ExecConcurrency:          2,
		ExecTimeoutSeconds:       60,
		TestTimeoutSeconds:       60,
		ReportHeadroomSeconds:    1,
		MaxMemoryPages:           512,
		MaxSourceBytes:           262144,
		MaxModuleDownloadBytes:   33554432,
		MaxWASMBytes:             16777216,
		MaxCompilerOutputBytes:   131072,
		MaxInputBytes:            1048576,
		MaxFileCount:             16,
		MaxFileBytes:             1048576,
		MaxTotalInputBytes:       4194304,
		MaxOutputBytes:           262144,
		MaxLogEntries:            64,
		MaxLogBytes:              16384,
		MaxStderrBytes:           16384,
		MaxDiagnosticBytes:       65536,
		DiagnosticRetentionSecs:  3600,
	}
}

func makeModZip(t *testing.T, modPath, version string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(modPath + "@" + version + "/" + name)
		if err != nil {
			t.Fatalf("zip create: %v", err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("zip write: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func createLocalFileProxy(t *testing.T) (proxyURL, proxyDir string) {
	t.Helper()
	dir := t.TempDir()
	modPath := "example.com/greeter"
	vDir := filepath.Join(dir, modPath, "@v")
	if err := os.MkdirAll(vDir, 0o700); err != nil {
		t.Fatalf("mkdir proxy: %v", err)
	}
	zipV1 := makeModZip(t, modPath, "v1.0.0", map[string]string{
		"go.mod":     "module example.com/greeter\n\ngo 1.24\n",
		"greeter.go": "package greeter\n\nfunc Hello(name string) string { return \"hello v1 \" + name }\n",
	})
	zipV2 := makeModZip(t, modPath, "v1.1.0", map[string]string{
		"go.mod":     "module example.com/greeter\n\ngo 1.24\n",
		"greeter.go": "package greeter\n\nfunc Hello(name string) string { return \"hello v2 \" + name }\n",
	})
	for ver, zipBytes := range map[string][]byte{"v1.0.0": zipV1, "v1.1.0": zipV2} {
		info := fmt.Sprintf(`{"Version":%q,"Time":"2026-01-01T00:00:00Z"}`, ver)
		if err := os.WriteFile(filepath.Join(vDir, ver+".info"), []byte(info), 0o600); err != nil {
			t.Fatalf("write info: %v", err)
		}
		if err := os.WriteFile(filepath.Join(vDir, ver+".mod"), []byte("module example.com/greeter\n\ngo 1.24\n"), 0o600); err != nil {
			t.Fatalf("write mod: %v", err)
		}
		if err := os.WriteFile(filepath.Join(vDir, ver+".zip"), zipBytes, 0o600); err != nil {
			t.Fatalf("write zip: %v", err)
		}
	}
	return "file://" + dir, dir
}

func TestBuilderFormatAndDiagnostics(t *testing.T) {
	cfg := baseConfig()
	exec := runtime.NewExecutor(&cfg)
	b := builder.NewBuilder(&cfg, exec)

	formatted, diags, err := b.Format("package main\nimport \"factory/sdk\"\nfunc Run(ctx sdk.Context)(sdk.Output,error){return sdk.Text(\"hi\"),nil}\n")
	if err != nil || len(diags) != 0 || !strings.Contains(formatted, "func Run(ctx sdk.Context) (sdk.Output, error)") {
		t.Fatalf("Format failed: err=%v diags=%+v out=%q", err, diags, formatted)
	}

	// Missing Run signature maps back to main.go.
	res := b.Build(context.Background(), builder.BuildRequest{
		MainGo: "package main\nfunc NotRun() {}\n",
		GoMod:  builder.DefaultGoMod,
	})
	if res.OK {
		t.Fatal("expected build failure for missing Run")
	}
	foundMapped := false
	for _, d := range res.Diagnostics {
		if d.File == "main.go" && strings.Contains(d.Message, "func Run(ctx sdk.Context)") {
			foundMapped = true
		}
	}
	if !foundMapped {
		t.Fatalf("expected entrypoint error mapped to main.go, got %+v", res.Diagnostics)
	}

	// Reject floating selectors and replace/toolchain/retract directives.
	if b.GoVersion() == "" {
		t.Fatal("expected non-empty GoVersion")
	}
	if _, _, err := b.Format("package main\nfunc (\n"); err == nil {
		t.Fatal("expected syntax error in Format")
	}
	if diags := builder.ValidateImports([]builder.ModuleImport{{Path: "example.com/a", Version: "latest"}}); len(diags) == 0 {
		t.Fatal("expected floating selector to be rejected")
	}
	if diags := builder.ValidateImports([]builder.ModuleImport{{Path: "factory/sdk", Version: "v1.0.0"}}); len(diags) == 0 {
		t.Fatal("expected factory/sdk import to be rejected")
	}
	if diags := builder.ValidateImports([]builder.ModuleImport{{Path: "../bad", Version: "v1.0.0"}}); len(diags) == 0 {
		t.Fatal("expected traversal path to be rejected")
	}
	if diags := builder.ValidateGoMod("module factory/function\ntoolchain go1.99.0\nretract v1.0.0\nreplace foo => /etc/passwd\n"); len(diags) < 3 {
		t.Fatalf("expected 3 go.mod violations, got %+v", diags)
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if r := b.Resolve(cancelCtx, builder.ResolveRequest{MainGo: builder.DefaultMainGo}); r.OK {
		t.Fatal("expected cancelled resolve to fail")
	}
	if r := b.Build(cancelCtx, builder.BuildRequest{MainGo: builder.DefaultMainGo}); r.OK {
		t.Fatal("expected cancelled build to fail")
	}
	if r := b.Build(context.Background(), builder.BuildRequest{MainGo: ""}); r.OK {
		t.Fatal("expected empty source build to fail")
	}
	if r := b.Build(context.Background(), builder.BuildRequest{MainGo: strings.Repeat("a", cfg.MaxSourceBytes+1)}); r.OK {
		t.Fatal("expected oversized source build to fail")
	}
	if r := b.Build(context.Background(), builder.BuildRequest{MainGo: builder.DefaultMainGo, GoMod: "replace x => /tmp\n"}); r.OK {
		t.Fatal("expected invalid go.mod build to fail")
	}
	if r := b.Resolve(context.Background(), builder.ResolveRequest{MainGo: strings.Repeat("a", cfg.MaxSourceBytes+1)}); r.OK {
		t.Fatal("expected oversized source resolve to fail")
	}
	if r := b.Resolve(context.Background(), builder.ResolveRequest{MainGo: builder.DefaultMainGo, GoMod: "toolchain go1.99\n"}); r.OK {
		t.Fatal("expected invalid go.mod resolve to fail")
	}
	parsed := builder.ParseDiagnostics("build", "# pkg\ngo.mod:3: bad mod\nwarning: unused\n./main.go:10:2: undefined: x\nplain error\n")
	if len(parsed) != 4 {
		t.Fatalf("expected 4 diagnostics, got %+v", parsed)
	}
}

func TestBuilderLocalProxyResolveBuildUpgradeAndOfflineRun(t *testing.T) {
	proxyURL, proxyDir := createLocalFileProxy(t)

	cfg := baseConfig()
	cfg.GoProxy = proxyURL
	cfg.GoSumDB = "off"
	exec := runtime.NewExecutor(&cfg)
	b := builder.NewBuilder(&cfg, exec)

	src := `package main

import (
	"example.com/greeter"
	"factory/sdk"
)

func Run(ctx sdk.Context) (sdk.Output, error) {
	name, err := ctx.Text()
	if err != nil {
		return sdk.Output{}, err
	}
	return sdk.Text(greeter.Hello(name)), nil
}
`
	resolved := b.Resolve(context.Background(), builder.ResolveRequest{
		MainGo:  src,
		Imports: []builder.ModuleImport{{Path: "example.com/greeter", Version: "v1.0.0"}},
	})
	if !resolved.OK {
		t.Fatalf("Resolve v1.0.0 failed: %+v", resolved.Diagnostics)
	}
	if !strings.Contains(resolved.GoMod, "example.com/greeter v1.0.0") || !strings.Contains(resolved.GoSum, "example.com/greeter v1.0.0") {
		t.Fatalf("unexpected resolved files:\ngo.mod:\n%s\ngo.sum:\n%s", resolved.GoMod, resolved.GoSum)
	}

	built := b.Build(context.Background(), builder.BuildRequest{
		MainGo: src,
		GoMod:  resolved.GoMod,
		GoSum:  resolved.GoSum,
	})
	if !built.OK {
		t.Fatalf("Build v1.0.0 failed: %+v\nraw: %s", built.Diagnostics, built.RawOutput)
	}

	// Upgrade to v1.1.0.
	resolved2 := b.Resolve(context.Background(), builder.ResolveRequest{
		MainGo:  src,
		GoMod:   resolved.GoMod,
		GoSum:   resolved.GoSum,
		Imports: []builder.ModuleImport{{Path: "example.com/greeter", Version: "v1.1.0"}},
	})
	if !resolved2.OK {
		t.Fatalf("Resolve v1.1.0 failed: %+v", resolved2.Diagnostics)
	}
	built2 := b.Build(context.Background(), builder.BuildRequest{
		MainGo: src,
		GoMod:  resolved2.GoMod,
		GoSum:  resolved2.GoSum,
	})
	if !built2.OK {
		t.Fatalf("Build v1.1.0 failed: %+v", built2.Diagnostics)
	}

	// Remove proxy directory and prove both binaries execute completely offline.
	_ = os.RemoveAll(proxyDir)

	run1 := exec.Execute(context.Background(), &runtime.InvocationRequest{
		WASM:   built.WASM,
		Inputs: []sdk.Input{{Source: "input", Round: 1, Data: []byte("factory")}},
	})
	if !run1.OK || string(run1.Output) != "hello v1 factory" {
		t.Fatalf("offline run v1 failed: %+v", run1)
	}

	run2 := exec.Execute(context.Background(), &runtime.InvocationRequest{
		WASM:   built2.WASM,
		Inputs: []sdk.Input{{Source: "input", Round: 1, Data: []byte("factory")}},
	})
	if !run2.OK || string(run2.Output) != "hello v2 factory" {
		t.Fatalf("offline run v2 failed: %+v", run2)
	}
}
