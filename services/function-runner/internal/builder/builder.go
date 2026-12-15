// Package builder formats, resolves modules, and compiles Go functions to WASI Preview 1 WASM.
package builder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go/format"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

import (
	"opensoftwarefactory/function-runner/internal/config"
	"opensoftwarefactory/function-runner/internal/protocol"
	"opensoftwarefactory/function-runner/internal/runtime"
	"opensoftwarefactory/function-runner/sdk"
)

const (
	entrypointFilename = "entrypoint_gen.go"
	sdkDirName         = "_sdk"
	sdkModulePath      = "factory/sdk"
	functionModulePath = "factory/function"
	buildTarget        = "wasip1/wasm"
	buildFlagsSummary  = "CGO_ENABLED=0 GOOS=wasip1 GOARCH=wasm -mod=readonly -trimpath -buildvcs=false"
)

const entrypointSource = `package main

import "factory/sdk"

func main() {
	sdk.Execute(Run)
}
`

const sdkGoMod = `module factory/sdk

go 1.24
`

// DefaultMainGo is the starter function source that compiles cleanly out of the box.
const DefaultMainGo = `package main

import (
	"factory/sdk"
)

func Run(ctx sdk.Context) (sdk.Output, error) {
	text, err := ctx.Text()
	if err != nil {
		return sdk.Output{}, err
	}
	return sdk.JSON(map[string]any{
		"length": len(text),
		"text":   text,
	})
}
`

// DefaultGoMod is the initial go.mod for a new function.
const DefaultGoMod = `module factory/function

go 1.24

require factory/sdk v0.0.0
`

// ModuleImport is one explicit module dependency requested by an author.
type ModuleImport struct {
	Path    string `json:"path"`
	Version string `json:"version"`
}

// Diagnostic is a structured compiler, module, or validation message.
type Diagnostic struct {
	Phase    string `json:"phase"`
	Severity string `json:"severity"`
	File     string `json:"file,omitempty"`
	Message  string `json:"message"`
	Line     int    `json:"line,omitempty"`
	Column   int    `json:"column,omitempty"`
}

// ResolveRequest asks the builder to resolve explicit module imports into go.mod and go.sum.
type ResolveRequest struct {
	MainGo  string         `json:"main_go"`
	GoMod   string         `json:"go_mod"`
	GoSum   string         `json:"go_sum"`
	Imports []ModuleImport `json:"imports"`
}

// ResolveResult holds the resolved go.mod, go.sum, dependency list, and any diagnostics.
type ResolveResult struct {
	GoMod       string         `json:"go_mod"`
	GoSum       string         `json:"go_sum"`
	Direct      []ModuleImport `json:"direct,omitempty"`
	Transitive  []ModuleImport `json:"transitive,omitempty"`
	Diagnostics []Diagnostic   `json:"diagnostics,omitempty"`
	DurationMS  int64          `json:"duration_ms"`
	OK          bool           `json:"ok"`
}

// BuildRequest holds all inputs needed for an offline WASI compilation.
type BuildRequest struct {
	MainGo string `json:"main_go"`
	GoMod  string `json:"go_mod"`
	GoSum  string `json:"go_sum"`
}

// BuildMetadata records exact build provenance stored in build.json.
type BuildMetadata struct {
	DraftFingerprint string         `json:"draft_fingerprint"`
	SourceSHA256     string         `json:"source_sha256"`
	WASMHash         string         `json:"wasm_sha256"`
	Target           string         `json:"target"`
	Flags            string         `json:"flags"`
	SDKVersion       string         `json:"sdk_version"`
	Compiler         string         `json:"compiler"`
	BuiltAt          string         `json:"built_at"`
	Dependencies     []ModuleImport `json:"dependencies,omitempty"`
	ProtocolVersion  int            `json:"protocol_version"`
	WASMSize         int            `json:"wasm_size"`
	BuildDurationMS  int64          `json:"build_duration_ms"`
}

// BuildResult is returned by Build.
type BuildResult struct {
	RawOutput   string        `json:"raw_output,omitempty"`
	WASM        []byte        `json:"-"`
	Diagnostics []Diagnostic  `json:"diagnostics,omitempty"`
	Metadata    BuildMetadata `json:"metadata"`
	Omitted     int           `json:"omitted,omitempty"`
	OK          bool          `json:"ok"`
	Truncated   bool          `json:"truncated,omitempty"`
}

// Builder compiles Go functions to WASI Preview 1 WASM with bounded concurrency.
type Builder struct {
	slots      chan struct{}
	executor   *runtime.Executor
	modCacheMu chan struct{}
	goVersion  string
	cfg        config.Config
}

// NewBuilder creates a Builder using cfg and an Executor for post-build WASM validation.
func NewBuilder(cfg *config.Config, exec *runtime.Executor) *Builder {
	ver := detectGoVersion(cfg.GoBinary)
	return &Builder{
		cfg:        *cfg,
		slots:      make(chan struct{}, cfg.BuildConcurrency),
		executor:   exec,
		goVersion:  ver,
		modCacheMu: make(chan struct{}, cfg.BuildConcurrency),
	}
}

// GoVersion returns the detected Go toolchain version string.
func (b *Builder) GoVersion() string {
	return b.goVersion
}

// Format formats Go source code using go/format.
func (b *Builder) Format(source string) (string, []Diagnostic, error) {
	if len(source) > b.cfg.MaxSourceBytes {
		err := fmt.Errorf("source size %d exceeds limit %d bytes", len(source), b.cfg.MaxSourceBytes)
		return "", []Diagnostic{{Phase: "format", Severity: "error", File: "main.go", Message: err.Error()}}, err
	}
	formatted, err := format.Source([]byte(source))
	if err != nil {
		diags := ParseDiagnostics("format", err.Error())
		return "", diags, err
	}
	return string(formatted), nil, nil
}

// DraftFingerprint computes a deterministic hash covering source, modules, SDK, target, toolchain, and flags.
func (b *Builder) DraftFingerprint(mainGo, goMod, goSum string) string {
	var sb strings.Builder
	writePart := func(label, val string) {
		sb.WriteString(label)
		sb.WriteByte(0)
		sb.WriteString(val)
		sb.WriteByte(0)
	}
	writePart("main.go", mainGo)
	writePart("go.mod", normalizeUserGoMod(goMod))
	writePart("go.sum", strings.TrimSpace(goSum))
	writePart("sdk", sdk.Version+":"+sha256Hex([]byte(sdk.Source)))
	writePart("target", buildTarget)
	writePart("compiler", b.goVersion)
	writePart("flags", buildFlagsSummary)
	return sha256Hex([]byte(sb.String()))
}

var (
	semverExactPattern = regexp.MustCompile(`^v\d+\.\d+\.\d+([+-][A-Za-z0-9._-]+)?$`)
	floatingSelectors  = map[string]bool{
		"latest": true, "upgrade": true, "patch": true, "main": true, "master": true, "head": true, "none": true,
	}
	modulePathPattern = regexp.MustCompile(`^[A-Za-z0-9._~/-]+$`)
)

// ValidateImports checks that every import uses a valid module path and exact pinned version.
func ValidateImports(imports []ModuleImport) []Diagnostic {
	var diags []Diagnostic
	seen := map[string]bool{}
	for _, imp := range imports {
		p := strings.TrimSpace(imp.Path)
		v := strings.TrimSpace(imp.Version)
		if p == "" || !modulePathPattern.MatchString(p) || strings.Contains(p, "..") || strings.HasPrefix(p, "/") || strings.HasPrefix(p, ".") {
			diags = append(diags, Diagnostic{
				Phase: "resolve", Severity: "error", File: "go.mod",
				Message: fmt.Sprintf("invalid module path %q", imp.Path),
			})
			continue
		}
		if p == sdkModulePath || p == functionModulePath {
			diags = append(diags, Diagnostic{
				Phase: "resolve", Severity: "error", File: "go.mod",
				Message: fmt.Sprintf("module %q is managed by the Factory build environment", p),
			})
			continue
		}
		if seen[p] {
			diags = append(diags, Diagnostic{
				Phase: "resolve", Severity: "error", File: "go.mod",
				Message: fmt.Sprintf("duplicate module import %q", p),
			})
			continue
		}
		seen[p] = true
		if floatingSelectors[strings.ToLower(v)] || !semverExactPattern.MatchString(v) {
			diags = append(diags, Diagnostic{
				Phase: "resolve", Severity: "error", File: "go.mod",
				Message: fmt.Sprintf("module %q requires an exact semantic version (e.g. v1.2.3), got %q", p, imp.Version),
			})
		}
	}
	return diags
}

// ValidateGoMod rejects host path replacements, arbitrary toolchain directives, and malformed go.mod files.
func ValidateGoMod(goMod string) []Diagnostic {
	var diags []Diagnostic
	lines := strings.Split(goMod, "\n")
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "toolchain ") {
			diags = append(diags, Diagnostic{
				Phase: "resolve", Severity: "error", File: "go.mod", Line: i + 1,
				Message: "toolchain directives are not allowed; the Factory pins the Go toolchain",
			})
		}
		if strings.HasPrefix(line, "replace ") || strings.Contains(line, "=>") {
			if !strings.Contains(line, sdkModulePath) {
				diags = append(diags, Diagnostic{
					Phase: "resolve", Severity: "error", File: "go.mod", Line: i + 1,
					Message: "replace directives are not allowed in function go.mod",
				})
			}
		}
		if strings.HasPrefix(line, "retract ") {
			diags = append(diags, Diagnostic{
				Phase: "resolve", Severity: "error", File: "go.mod", Line: i + 1,
				Message: "retract directives are not allowed in function go.mod",
			})
		}
	}
	return diags
}

// Resolve resolves explicit module imports against the configured Go proxy and checksum DB.
func (b *Builder) Resolve(ctx context.Context, req ResolveRequest) ResolveResult {
	start := time.Now()
	res := ResolveResult{}

	if len(req.MainGo) > b.cfg.MaxSourceBytes {
		res.Diagnostics = []Diagnostic{{
			Phase: "resolve", Severity: "error", File: "main.go",
			Message: fmt.Sprintf("source size %d exceeds limit %d bytes", len(req.MainGo), b.cfg.MaxSourceBytes),
		}}
		return res
	}
	if diags := ValidateImports(req.Imports); len(diags) > 0 {
		res.Diagnostics = diags
		return res
	}
	if req.GoMod != "" {
		if diags := ValidateGoMod(req.GoMod); len(diags) > 0 {
			res.Diagnostics = diags
			return res
		}
	}

	resolveCtx, cancel := context.WithTimeout(ctx, config.Seconds(b.cfg.ResolveTimeoutSeconds))
	defer cancel()

	select {
	case b.slots <- struct{}{}:
		defer func() { <-b.slots }()
	case <-resolveCtx.Done():
		res.Diagnostics = []Diagnostic{{Phase: "resolve", Severity: "error", Message: contextErrorMessage(ctx, resolveCtx)}}
		return res
	}

	workDir, err := os.MkdirTemp("", "osf-fn-resolve-*")
	if err != nil {
		res.Diagnostics = []Diagnostic{{Phase: "resolve", Severity: "error", Message: fmt.Sprintf("creating workspace: %v", err)}}
		return res
	}
	defer removeTempDir(workDir)

	goModContent := buildGoModWithImports(req.Imports)
	if wsErr := writeWorkspace(workDir, req.MainGo, goModContent, req.GoSum); wsErr != nil {
		res.Diagnostics = []Diagnostic{{Phase: "resolve", Severity: "error", Message: wsErr.Error()}}
		return res
	}

	modCache := filepath.Join(workDir, "_modcache")
	buildCache := filepath.Join(workDir, "_gocache")
	env := b.goEnv(modCache, buildCache, false)

	// If explicit imports exist, run go mod download + go mod tidy to resolve checksums and transitives.
	if len(req.Imports) > 0 {
		args := make([]string, 0, len(req.Imports)+2)
		args = append(args, "get")
		for _, imp := range req.Imports {
			args = append(args, imp.Path+"@"+imp.Version)
		}
		out, truncated, _, cmdErr := b.runGoCommand(resolveCtx, workDir, env, args...)
		if cmdErr != nil {
			res.DurationMS = time.Since(start).Milliseconds()
			res.Diagnostics = ParseDiagnostics("resolve", out)
			if len(res.Diagnostics) == 0 {
				res.Diagnostics = []Diagnostic{{Phase: "resolve", Severity: "error", Message: protocol.Redact(cmdErr.Error())}}
			}
			if truncated {
				res.Diagnostics = append(res.Diagnostics, Diagnostic{Phase: "resolve", Severity: "warning", Message: "compiler output truncated"})
			}
			return res
		}
		if sizeErr := checkDirSize(modCache, b.cfg.MaxModuleDownloadBytes); sizeErr != nil {
			res.DurationMS = time.Since(start).Milliseconds()
			res.Diagnostics = []Diagnostic{{Phase: "resolve", Severity: "error", File: "go.mod", Message: sizeErr.Error()}}
			return res
		}
	}

	out, _, _, tidyErr := b.runGoCommand(resolveCtx, workDir, env, "mod", "tidy")
	if tidyErr != nil {
		res.DurationMS = time.Since(start).Milliseconds()
		res.Diagnostics = ParseDiagnostics("resolve", out)
		if len(res.Diagnostics) == 0 {
			res.Diagnostics = []Diagnostic{{Phase: "resolve", Severity: "error", Message: protocol.Redact(tidyErr.Error())}}
		}
		return res
	}

	root, rootErr := os.OpenRoot(workDir)
	if rootErr != nil {
		res.Diagnostics = []Diagnostic{{Phase: "resolve", Severity: "error", Message: fmt.Sprintf("opening workspace root: %v", rootErr)}}
		return res
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			fmt.Fprintf(os.Stderr, "closing workspace root: %v\n", closeErr)
		}
	}()

	resolvedModBytes, err := root.ReadFile("go.mod")
	if err != nil {
		res.Diagnostics = []Diagnostic{{Phase: "resolve", Severity: "error", Message: fmt.Sprintf("reading resolved go.mod: %v", err)}}
		return res
	}
	resolvedSumBytes, sumErr := root.ReadFile("go.sum")
	if sumErr != nil && !errors.Is(sumErr, os.ErrNotExist) {
		res.Diagnostics = []Diagnostic{{Phase: "resolve", Severity: "error", Message: fmt.Sprintf("reading resolved go.sum: %v", sumErr)}}
		return res
	}

	cleanedMod := stripSDKReplace(string(resolvedModBytes))
	direct, transitive := parseGoModRequires(cleanedMod)

	res.OK = true
	res.GoMod = cleanedMod
	res.GoSum = string(resolvedSumBytes)
	res.Direct = direct
	res.Transitive = transitive
	res.DurationMS = time.Since(start).Milliseconds()
	return res
}

// Build compiles mainGo with the resolved go.mod and go.sum into a validated WASI WASM binary.
func (b *Builder) Build(ctx context.Context, req BuildRequest) BuildResult {
	start := time.Now()
	res := BuildResult{}

	if strings.TrimSpace(req.MainGo) == "" {
		res.Diagnostics = []Diagnostic{{Phase: "build", Severity: "error", File: "main.go", Message: "main.go must not be empty"}}
		return res
	}
	if len(req.MainGo) > b.cfg.MaxSourceBytes {
		res.Diagnostics = []Diagnostic{{
			Phase: "build", Severity: "error", File: "main.go",
			Message: fmt.Sprintf("source size %d exceeds limit %d bytes", len(req.MainGo), b.cfg.MaxSourceBytes),
		}}
		return res
	}
	goMod := req.GoMod
	if strings.TrimSpace(goMod) == "" {
		goMod = DefaultGoMod
	}
	if diags := ValidateGoMod(goMod); len(diags) > 0 {
		res.Diagnostics = diags
		return res
	}

	buildCtx, cancel := context.WithTimeout(ctx, config.Seconds(b.cfg.BuildTimeoutSeconds))
	defer cancel()

	select {
	case b.slots <- struct{}{}:
		defer func() { <-b.slots }()
	case <-buildCtx.Done():
		res.Diagnostics = []Diagnostic{{Phase: "build", Severity: "error", Message: contextErrorMessage(ctx, buildCtx)}}
		return res
	}

	workDir, err := os.MkdirTemp("", "osf-fn-build-*")
	if err != nil {
		res.Diagnostics = []Diagnostic{{Phase: "build", Severity: "error", Message: fmt.Sprintf("creating workspace: %v", err)}}
		return res
	}
	defer removeTempDir(workDir)

	if wsErr := writeWorkspace(workDir, req.MainGo, goMod, req.GoSum); wsErr != nil {
		res.Diagnostics = []Diagnostic{{Phase: "build", Severity: "error", Message: wsErr.Error()}}
		return res
	}

	modCache := filepath.Join(workDir, "_modcache")
	buildCache := filepath.Join(workDir, "_gocache")

	direct, transitive := parseGoModRequires(goMod)
	hasExternalDeps := len(direct) > 0 || len(transitive) > 0

	// If external modules are listed, download them into the isolated per-build modcache with checksum verification,
	// then run the actual compilation strictly offline with -mod=readonly and GOPROXY=off.
	if hasExternalDeps {
		dlEnv := b.goEnv(modCache, buildCache, false)
		dlOut, dlTrunc, dlOmit, dlErr := b.runGoCommand(buildCtx, workDir, dlEnv, "mod", "download")
		if dlErr != nil {
			res.RawOutput = protocol.Redact(dlOut)
			res.Truncated = dlTrunc
			res.Omitted = dlOmit
			res.Diagnostics = ParseDiagnostics("resolve", dlOut)
			if len(res.Diagnostics) == 0 {
				res.Diagnostics = []Diagnostic{{Phase: "resolve", Severity: "error", Message: protocol.Redact(dlErr.Error())}}
			}
			return res
		}
		if sizeErr := checkDirSize(modCache, b.cfg.MaxModuleDownloadBytes); sizeErr != nil {
			res.Diagnostics = []Diagnostic{{Phase: "resolve", Severity: "error", File: "go.mod", Message: sizeErr.Error()}}
			return res
		}
	}

	wasmPath := filepath.Join(workDir, "function.wasm")
	offlineEnv := b.goEnv(modCache, buildCache, true)
	out, truncated, omitted, buildErr := b.runGoCommand(
		buildCtx,
		workDir,
		offlineEnv,
		"build",
		"-mod=readonly",
		"-trimpath",
		"-buildvcs=false",
		"-o", wasmPath,
		".",
	)
	res.RawOutput = protocol.Redact(out)
	res.Truncated = truncated
	res.Omitted = omitted
	if buildErr != nil {
		if buildCtx.Err() != nil {
			res.Diagnostics = []Diagnostic{{Phase: "build", Severity: "error", Message: contextErrorMessage(ctx, buildCtx)}}
			return res
		}
		res.Diagnostics = ParseDiagnostics("build", out)
		if len(res.Diagnostics) == 0 {
			res.Diagnostics = []Diagnostic{{Phase: "build", Severity: "error", Message: protocol.Redact(buildErr.Error())}}
		}
		return res
	}

	buildRoot, rootErr := os.OpenRoot(workDir)
	if rootErr != nil {
		res.Diagnostics = []Diagnostic{{Phase: "build", Severity: "error", Message: fmt.Sprintf("opening build workspace: %v", rootErr)}}
		return res
	}
	defer func() {
		if closeErr := buildRoot.Close(); closeErr != nil {
			fmt.Fprintf(os.Stderr, "closing build workspace: %v\n", closeErr)
		}
	}()
	wasmBytes, err := buildRoot.ReadFile("function.wasm")
	if err != nil {
		res.Diagnostics = []Diagnostic{{Phase: "build", Severity: "error", Message: fmt.Sprintf("reading compiled WASM: %v", err)}}
		return res
	}
	if len(wasmBytes) > b.cfg.MaxWASMBytes {
		res.Diagnostics = []Diagnostic{{
			Phase: "validate", Severity: "error",
			Message: fmt.Sprintf("compiled WASM size %d exceeds limit %d bytes", len(wasmBytes), b.cfg.MaxWASMBytes),
		}}
		return res
	}

	if b.executor != nil {
		if err := b.executor.ValidateWASM(buildCtx, wasmBytes); err != nil {
			res.Diagnostics = []Diagnostic{{Phase: "validate", Severity: "error", Message: err.Error()}}
			return res
		}
	}

	allDeps := make([]ModuleImport, 0, len(direct)+len(transitive))
	allDeps = append(allDeps, direct...)
	allDeps = append(allDeps, transitive...)

	res.OK = true
	res.WASM = wasmBytes
	res.Metadata = BuildMetadata{
		DraftFingerprint: b.DraftFingerprint(req.MainGo, goMod, req.GoSum),
		SourceSHA256:     sha256Hex([]byte(req.MainGo)),
		WASMHash:         sha256Hex(wasmBytes),
		WASMSize:         len(wasmBytes),
		Target:           buildTarget,
		Flags:            buildFlagsSummary,
		SDKVersion:       sdk.Version,
		ProtocolVersion:  sdk.ProtocolVersion,
		Compiler:         b.goVersion,
		BuiltAt:          time.Now().UTC().Format(time.RFC3339),
		BuildDurationMS:  time.Since(start).Milliseconds(),
		Dependencies:     allDeps,
	}
	return res
}

func (b *Builder) goEnv(modCache, buildCache string, offline bool) []string {
	proxy := b.cfg.GoProxy
	sumdb := b.cfg.GoSumDB
	if offline {
		proxy = "off"
		sumdb = "off"
	}
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + filepath.Dir(modCache),
		"GOPATH=" + filepath.Join(filepath.Dir(modCache), "_gopath"),
		"GOMODCACHE=" + modCache,
		"GOCACHE=" + buildCache,
		"GOTMPDIR=" + filepath.Dir(modCache),
		"CGO_ENABLED=0",
		"GOOS=wasip1",
		"GOARCH=wasm",
		"GOPROXY=" + proxy,
		"GOSUMDB=" + sumdb,
		"GOTOOLCHAIN=local",
		"GOFLAGS=-buildvcs=false",
	}
}

func (b *Builder) runGoCommand(ctx context.Context, dir string, env []string, args ...string) (output string, truncated bool, omitted int, err error) {
	cmd := exec.CommandContext(ctx, b.cfg.GoBinary, args...)
	cmd.Dir = dir
	cmd.Env = env
	var combined bytes.Buffer
	cmd.Stdout = &combined
	cmd.Stderr = &combined
	err = cmd.Run()
	output, truncated, omitted = protocol.Truncate(combined.String(), b.cfg.MaxCompilerOutputBytes)
	return output, truncated, omitted, err
}

func writeWorkspace(workDir, mainGo, goMod, goSum string) error {
	sdkDir := filepath.Join(workDir, sdkDirName)
	if err := os.MkdirAll(sdkDir, 0o700); err != nil {
		return fmt.Errorf("creating sdk directory: %w", err)
	}
	if err := os.WriteFile(filepath.Join(sdkDir, "go.mod"), []byte(sdkGoMod), 0o600); err != nil {
		return fmt.Errorf("writing sdk go.mod: %w", err)
	}
	if err := os.WriteFile(filepath.Join(sdkDir, "sdk.go"), []byte(sdk.Source), 0o600); err != nil {
		return fmt.Errorf("writing sdk.go: %w", err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "main.go"), []byte(mainGo), 0o600); err != nil {
		return fmt.Errorf("writing main.go: %w", err)
	}
	if err := os.WriteFile(filepath.Join(workDir, entrypointFilename), []byte(entrypointSource), 0o600); err != nil {
		return fmt.Errorf("writing entrypoint: %w", err)
	}
	effectiveMod := ensureSDKReplace(goMod)
	if err := os.WriteFile(filepath.Join(workDir, "go.mod"), []byte(effectiveMod), 0o600); err != nil {
		return fmt.Errorf("writing go.mod: %w", err)
	}
	if strings.TrimSpace(goSum) != "" {
		if err := os.WriteFile(filepath.Join(workDir, "go.sum"), []byte(goSum), 0o600); err != nil {
			return fmt.Errorf("writing go.sum: %w", err)
		}
	}
	return nil
}

func ensureSDKReplace(goMod string) string {
	normalized := normalizeUserGoMod(goMod)
	var b strings.Builder
	b.WriteString(normalized)
	if !strings.HasSuffix(normalized, "\n") {
		b.WriteByte('\n')
	}
	if !strings.Contains(normalized, sdkModulePath) {
		b.WriteString("require factory/sdk v0.0.0\n")
	}
	b.WriteString("replace factory/sdk => ./_sdk\n")
	return b.String()
}

func stripSDKReplace(goMod string) string {
	lines := strings.Split(goMod, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "replace "+sdkModulePath) {
			continue
		}
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n")) + "\n"
}

func normalizeUserGoMod(goMod string) string {
	trimmed := strings.TrimSpace(goMod)
	if trimmed == "" {
		return DefaultGoMod
	}
	return stripSDKReplace(trimmed)
}

func buildGoModWithImports(imports []ModuleImport) string {
	var b strings.Builder
	b.WriteString("module factory/function\n\ngo 1.24\n\nrequire (\n\tfactory/sdk v0.0.0\n")
	sorted := make([]ModuleImport, len(imports))
	copy(sorted, imports)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	for _, imp := range sorted {
		b.WriteString("\t")
		b.WriteString(strings.TrimSpace(imp.Path))
		b.WriteString(" ")
		b.WriteString(strings.TrimSpace(imp.Version))
		b.WriteString("\n")
	}
	b.WriteString(")\n")
	return b.String()
}

var requireLinePattern = regexp.MustCompile(`^([A-Za-z0-9._~/-]+)\s+(v\S+)(.*)$`)

func parseGoModRequires(goMod string) (direct, transitive []ModuleImport) {
	inBlock := false
	for _, raw := range strings.Split(goMod, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		if strings.HasPrefix(line, "require (") {
			inBlock = true
			continue
		}
		if inBlock && line == ")" {
			inBlock = false
			continue
		}
		candidate := line
		if !inBlock {
			if !strings.HasPrefix(line, "require ") {
				continue
			}
			candidate = strings.TrimSpace(strings.TrimPrefix(line, "require "))
		}
		m := requireLinePattern.FindStringSubmatch(candidate)
		if len(m) < 4 {
			continue
		}
		if m[1] == sdkModulePath {
			continue
		}
		imp := ModuleImport{Path: m[1], Version: m[2]}
		if strings.Contains(m[3], "// indirect") {
			transitive = append(transitive, imp)
		} else {
			direct = append(direct, imp)
		}
	}
	sort.Slice(direct, func(i, j int) bool { return direct[i].Path < direct[j].Path })
	sort.Slice(transitive, func(i, j int) bool { return transitive[i].Path < transitive[j].Path })
	return direct, transitive
}

var (
	compilerLocPattern = regexp.MustCompile(`^(?:\./)?([^:\s]+\.go):(\d+)(?::(\d+))?:\s*(.+)$`)
	goModLocPattern    = regexp.MustCompile(`^go\.mod:(\d+):\s*(.+)$`)
)

// ParseDiagnostics turns raw Go compiler/module output into structured diagnostics.
func ParseDiagnostics(phase, raw string) []Diagnostic {
	lines := strings.Split(raw, "\n")
	diags := make([]Diagnostic, 0, len(lines))
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "# ") {
			continue
		}
		redacted := protocol.Redact(line)
		if m := compilerLocPattern.FindStringSubmatch(redacted); len(m) == 5 {
			file := filepath.Base(m[1])
			lineNum, err := strconv.Atoi(m[2])
			if err != nil {
				lineNum = 0
			}
			colNum := 0
			if m[3] != "" {
				if parsed, colErr := strconv.Atoi(m[3]); colErr == nil {
					colNum = parsed
				}
			}
			msg := m[4]
			// Map generated entrypoint errors back to main.go Run signature requirements.
			if file == entrypointFilename {
				file = "main.go"
				lineNum = 1
				colNum = 1
				if strings.Contains(msg, "undefined: Run") {
					msg = "missing required function signature: func Run(ctx sdk.Context) (sdk.Output, error)"
				} else if strings.Contains(msg, "cannot use Run") {
					msg = "Run has the wrong signature; expected func Run(ctx sdk.Context) (sdk.Output, error) (" + msg + ")"
				}
			}
			diags = append(diags, Diagnostic{
				Phase:    phase,
				Severity: "error",
				File:     file,
				Line:     lineNum,
				Column:   colNum,
				Message:  msg,
			})
			continue
		}
		if m := goModLocPattern.FindStringSubmatch(redacted); len(m) == 3 {
			lineNum, err := strconv.Atoi(m[1])
			if err != nil {
				lineNum = 0
			}
			diags = append(diags, Diagnostic{
				Phase:    phase,
				Severity: "error",
				File:     "go.mod",
				Line:     lineNum,
				Message:  m[2],
			})
			continue
		}
		severity := "error"
		if strings.HasPrefix(strings.ToLower(redacted), "warning:") {
			severity = "warning"
		}
		diags = append(diags, Diagnostic{
			Phase:    phase,
			Severity: severity,
			Message:  redacted,
		})
	}
	return diags
}

func checkDirSize(root string, maxBytes int) error {
	var total int64
	err := filepath.WalkDir(root, func(_ string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		if total > int64(maxBytes) {
			return fmt.Errorf("downloaded module size exceeds limit of %d bytes", maxBytes)
		}
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func contextErrorMessage(parentCtx, runCtx context.Context) string {
	if errors.Is(parentCtx.Err(), context.Canceled) || errors.Is(runCtx.Err(), context.Canceled) {
		return "operation cancelled"
	}
	return "operation timed out"
}

func detectGoVersion(goBinary string) string {
	out, err := exec.Command(goBinary, "version").Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

func removeTempDir(dir string) {
	if root, err := os.OpenRoot(dir); err == nil {
		if walkErr := fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if rel == "." {
				return nil
			}
			var chmodErr error
			if d.IsDir() {
				chmodErr = root.Chmod(rel, 0o700)
			} else {
				chmodErr = root.Chmod(rel, 0o600)
			}
			if chmodErr != nil && !errors.Is(chmodErr, os.ErrNotExist) {
				return chmodErr
			}
			return nil
		}); walkErr != nil && !errors.Is(walkErr, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "preparing temp dir cleanup %s: %v\n", protocol.Redact(dir), walkErr)
		}
		if closeErr := root.Close(); closeErr != nil {
			fmt.Fprintf(os.Stderr, "closing temp dir root %s: %v\n", protocol.Redact(dir), closeErr)
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		fmt.Fprintf(os.Stderr, "cleanup temp dir %s: %v\n", protocol.Redact(dir), err)
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
