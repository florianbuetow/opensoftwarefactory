// Package runtime executes compiled Go WASI functions in isolated wazero instances.
package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/tetratelabs/wazero/sys"
)

import (
	"opensoftwarefactory/function-runner/internal/config"
	"opensoftwarefactory/function-runner/internal/protocol"
	"opensoftwarefactory/function-runner/sdk"
)

const (
	wasiModuleName  = "wasi_snapshot_preview1"
	wasmMagicHeader = "\x00asm"
)

// Termination reason constants reported in execution results and diagnostics.
const (
	ReasonCompleted     = "completed"
	ReasonGuestError    = "guest_error"
	ReasonGuestPanic    = "guest_panic"
	ReasonTrap          = "trap"
	ReasonMemoryLimit   = "memory_limit"
	ReasonOutputLimit   = "output_limit"
	ReasonTimeout       = "timeout"
	ReasonCancelled     = "cancelled"
	ReasonProtocolError = "protocol_error"
	ReasonInvalidBinary = "invalid_binary"
)

// InvocationRequest is the host-side input to a single function execution.
type InvocationRequest struct {
	Files      map[string][]byte
	ExpectedSH string
	Params     []byte
	WASM       []byte
	Inputs     []sdk.Input
	Timeout    time.Duration
}

// InvocationResult captures the complete outcome, output, logs, and telemetry of one invocation.
type InvocationResult struct {
	ErrorCode         string
	ErrorMessage      string
	ErrorStack        string
	ContentType       string
	TerminationReason string
	Stderr            string
	WASMHash          string
	Output            []byte
	Logs              []sdk.LogEntry
	LoadDurationMS    int64
	ExecDurationMS    int64
	InputBytes        int64
	OutputBytes       int64
	MemoryBytes       uint64
	LogsOmitted       int
	StderrOmitted     int
	OK                bool
	LogsTruncated     bool
	StderrTruncated   bool
}

// Executor runs WASI function binaries with bounded concurrency, memory, I/O, and deadlines.
type Executor struct {
	slots chan struct{}
	cfg   config.Config
}

// NewExecutor creates a thread-safe Executor using the configured limits.
func NewExecutor(cfg *config.Config) *Executor {
	return &Executor{
		cfg:   *cfg,
		slots: make(chan struct{}, cfg.ExecConcurrency),
	}
}

// ActiveSlots returns the number of currently occupied execution slots.
func (e *Executor) ActiveSlots() int {
	return len(e.slots)
}

func memoryLimitPages(n int) uint32 {
	if n <= 0 {
		return 0
	}
	if n > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(n)
}

// ValidateWASM verifies WASM binary size, header, allowed imports, and initial memory limits.
func (e *Executor) ValidateWASM(ctx context.Context, wasmBytes []byte) (err error) {
	if len(wasmBytes) == 0 {
		return errors.New("empty WASM binary")
	}
	if len(wasmBytes) > e.cfg.MaxWASMBytes {
		return fmt.Errorf("WASM binary size %d exceeds limit %d bytes", len(wasmBytes), e.cfg.MaxWASMBytes)
	}
	if len(wasmBytes) < len(wasmMagicHeader) || string(wasmBytes[:4]) != wasmMagicHeader {
		return errors.New("invalid WASM binary header")
	}
	maxPages := memoryLimitPages(e.cfg.MaxMemoryPages)
	rcfg := wazero.NewRuntimeConfig().
		WithCloseOnContextDone(true).
		WithMemoryLimitPages(maxPages)
	r := wazero.NewRuntimeWithConfig(ctx, rcfg)
	defer func() {
		err = errors.Join(err, r.Close(context.Background()))
	}()
	compiled, err := r.CompileModule(ctx, wasmBytes)
	if err != nil {
		return fmt.Errorf("compiling WASM module: %w", err)
	}
	defer func() {
		err = errors.Join(err, compiled.Close(context.Background()))
	}()
	return validateCompiledModule(compiled, maxPages)
}

func validateCompiledModule(compiled wazero.CompiledModule, maxPages uint32) error {
	for _, fn := range compiled.ImportedFunctions() {
		modName, fnName, _ := fn.Import()
		if modName != wasiModuleName {
			return fmt.Errorf("unsupported WASM import %q.%q (only %s is permitted)", modName, fnName, wasiModuleName)
		}
	}
	for name, mem := range compiled.ExportedMemories() {
		if mem.Min() > maxPages {
			return fmt.Errorf("exported memory %q requires %d initial pages (limit %d)", name, mem.Min(), maxPages)
		}
	}
	return nil
}

// Execute runs a single isolated invocation of req.WASM with fresh module state.
func (e *Executor) Execute(ctx context.Context, req *InvocationRequest) InvocationResult {
	res := InvocationResult{
		TerminationReason: ReasonInvalidBinary,
	}

	if len(req.WASM) == 0 {
		res.ErrorCode = ReasonInvalidBinary
		res.ErrorMessage = "empty WASM binary"
		return res
	}
	if len(req.WASM) > e.cfg.MaxWASMBytes {
		res.ErrorCode = ReasonInvalidBinary
		res.ErrorMessage = fmt.Sprintf("WASM binary size %d exceeds limit %d bytes", len(req.WASM), e.cfg.MaxWASMBytes)
		return res
	}
	sum := sha256.Sum256(req.WASM)
	res.WASMHash = hex.EncodeToString(sum[:])
	if req.ExpectedSH != "" && !strings.EqualFold(req.ExpectedSH, res.WASMHash) {
		res.ErrorCode = "digest_mismatch"
		res.ErrorMessage = fmt.Sprintf("WASM digest mismatch: expected %s, got %s", req.ExpectedSH, res.WASMHash)
		return res
	}

	totalInputBytes, err := validateInputSizes(req, &e.cfg)
	if err != nil {
		res.TerminationReason = "invalid_input"
		res.ErrorCode = "invalid_input"
		res.ErrorMessage = err.Error()
		return res
	}
	res.InputBytes = totalInputBytes

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = config.Seconds(e.cfg.ExecTimeoutSeconds)
	}

	// Acquire bounded concurrency slot.
	select {
	case e.slots <- struct{}{}:
		defer func() { <-e.slots }()
	case <-ctx.Done():
		return classifyContextError(ctx, ctx, &res)
	}

	wireReq := sdk.WireRequest{
		Version:       sdk.ProtocolVersion,
		Inputs:        req.Inputs,
		Params:        req.Params,
		Files:         req.Files,
		MaxLogEntries: e.cfg.MaxLogEntries,
		MaxLogBytes:   e.cfg.MaxLogBytes,
	}
	var stdinBuf bytes.Buffer
	if frameErr := sdk.WriteFrame(&stdinBuf, wireReq); frameErr != nil {
		res.TerminationReason = ReasonProtocolError
		res.ErrorCode = ReasonProtocolError
		res.ErrorMessage = fmt.Sprintf("encoding request frame: %v", frameErr)
		return res
	}

	// Base64 expands bytes by 4/3; allow headroom for logs and JSON envelope while enforcing exact output bytes after decode.
	maxFrameBytes := ((e.cfg.MaxOutputBytes * 4) / 3) + e.cfg.MaxLogBytes + 65536
	stdout := &boundedBuffer{limit: maxFrameBytes}
	stderr := &truncatingBuffer{limit: e.cfg.MaxStderrBytes}

	loadStart := time.Now()
	maxPages := memoryLimitPages(e.cfg.MaxMemoryPages)
	rcfg := wazero.NewRuntimeConfig().
		WithCloseOnContextDone(true).
		WithMemoryLimitPages(maxPages)
	r := wazero.NewRuntimeWithConfig(ctx, rcfg)
	defer func() {
		if closeErr := r.Close(context.Background()); closeErr != nil {
			res.Stderr = strings.TrimSpace(res.Stderr + "\nclose runtime: " + closeErr.Error())
		}
	}()

	if _, instErr := wasi_snapshot_preview1.Instantiate(ctx, r); instErr != nil {
		res.TerminationReason = ReasonTrap
		res.ErrorCode = ReasonTrap
		res.ErrorMessage = fmt.Sprintf("instantiating WASI runtime: %v", instErr)
		return res
	}

	compiled, err := r.CompileModule(ctx, req.WASM)
	if err != nil {
		if ctx.Err() != nil {
			return classifyContextError(ctx, ctx, &res)
		}
		res.TerminationReason = ReasonInvalidBinary
		res.ErrorCode = ReasonInvalidBinary
		res.ErrorMessage = fmt.Sprintf("compiling WASM module: %v", err)
		return res
	}
	if valErr := validateCompiledModule(compiled, maxPages); valErr != nil {
		res.TerminationReason = ReasonInvalidBinary
		res.ErrorCode = ReasonInvalidBinary
		res.ErrorMessage = valErr.Error()
		return res
	}
	res.LoadDurationMS = time.Since(loadStart).Milliseconds()

	// Bound guest execution time separately from wazero module compilation.
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var virtualNano atomic.Int64
	virtualNano.Store(1)

	modCfg := wazero.NewModuleConfig().
		WithName("function").
		WithArgs("function").
		WithStdin(bytes.NewReader(stdinBuf.Bytes())).
		WithStdout(stdout).
		WithStderr(stderr).
		WithWalltime(func() (int64, int32) {
			return 0, 0
		}, 1).
		WithNanotime(func() int64 {
			return virtualNano.Add(1)
		}, 1).
		WithNanosleep(func(ns int64) {
			if runCtx.Err() != nil {
				return
			}
			if ns > 0 {
				virtualNano.Add(ns)
			}
		}).
		WithRandSource(&deterministicRand{state: 1})

	execStart := time.Now()
	mod, execErr := r.InstantiateModule(runCtx, compiled, modCfg)
	res.ExecDurationMS = time.Since(execStart).Milliseconds()

	if mod != nil {
		if mem := mod.Memory(); mem != nil {
			res.MemoryBytes = uint64(mem.Size())
		}
		if closeErr := mod.Close(context.Background()); closeErr != nil && execErr == nil {
			execErr = closeErr
		}
	}

	res.Stderr = protocol.Redact(stderr.String())
	res.StderrTruncated = stderr.truncated
	res.StderrOmitted = stderr.omitted

	if stdout.exceeded {
		res.TerminationReason = ReasonOutputLimit
		res.ErrorCode = ReasonOutputLimit
		res.ErrorMessage = fmt.Sprintf("function output exceeded configured limit of %d bytes", e.cfg.MaxOutputBytes)
		return res
	}

	if execErr != nil {
		if runCtx.Err() != nil {
			return classifyContextError(ctx, runCtx, &res)
		}
		var exitErr *sys.ExitError
		if !errors.As(execErr, &exitErr) || exitErr.ExitCode() != 0 {
			return classifyExecError(execErr, stderr.String(), e.cfg.MaxMemoryPages, &res)
		}
	}

	wireResp, frameErr := sdk.ReadFrame[sdk.WireResponse](bytes.NewReader(stdout.Bytes()), maxFrameBytes)
	if frameErr != nil {
		res.TerminationReason = ReasonProtocolError
		res.ErrorCode = ReasonProtocolError
		res.ErrorMessage = protocol.Redact(frameErr.Error())
		return res
	}
	if wireResp.Version != sdk.ProtocolVersion {
		res.TerminationReason = ReasonProtocolError
		res.ErrorCode = "unsupported_abi"
		res.ErrorMessage = fmt.Sprintf("unsupported response protocol version %d (expected %d)", wireResp.Version, sdk.ProtocolVersion)
		return res
	}

	res.Logs = redactLogs(wireResp.Logs)
	res.LogsTruncated = wireResp.LogsTruncated
	res.LogsOmitted = wireResp.LogsOmitted

	if !wireResp.OK {
		if wireResp.Error != nil {
			res.ErrorCode = wireResp.Error.Code
			res.ErrorMessage = protocol.Redact(wireResp.Error.Message)
			res.ErrorStack = protocol.Redact(wireResp.Error.Stack)
			if wireResp.Error.Code == ReasonGuestPanic {
				res.TerminationReason = ReasonGuestPanic
			} else {
				res.TerminationReason = ReasonGuestError
			}
		} else {
			res.TerminationReason = ReasonGuestError
			res.ErrorCode = ReasonGuestError
			res.ErrorMessage = "function returned an unspecified error"
		}
		return res
	}

	if len(wireResp.Data) > e.cfg.MaxOutputBytes {
		res.TerminationReason = ReasonOutputLimit
		res.ErrorCode = ReasonOutputLimit
		res.ErrorMessage = fmt.Sprintf("function output size %d exceeds configured limit %d bytes", len(wireResp.Data), e.cfg.MaxOutputBytes)
		return res
	}

	res.OK = true
	res.TerminationReason = ReasonCompleted
	res.ContentType = wireResp.ContentType
	res.Output = wireResp.Data
	res.OutputBytes = int64(len(wireResp.Data))
	return res
}

func validateInputSizes(req *InvocationRequest, cfg *config.Config) (int64, error) {
	if len(req.Files) > cfg.MaxFileCount {
		return 0, fmt.Errorf("bound file count %d exceeds limit %d", len(req.Files), cfg.MaxFileCount)
	}
	var total int64
	for i, in := range req.Inputs {
		if len(in.Data) > cfg.MaxInputBytes {
			return 0, fmt.Errorf("input %d (%q) size %d exceeds limit %d bytes", i, in.Source, len(in.Data), cfg.MaxInputBytes)
		}
		total += int64(len(in.Data))
	}
	for name, data := range req.Files {
		if len(data) > cfg.MaxFileBytes {
			return 0, fmt.Errorf("bound file %q size %d exceeds limit %d bytes", name, len(data), cfg.MaxFileBytes)
		}
		total += int64(len(data))
	}
	total += int64(len(req.Params))
	if total > int64(cfg.MaxTotalInputBytes) {
		return 0, fmt.Errorf("total input size %d exceeds limit %d bytes", total, cfg.MaxTotalInputBytes)
	}
	return total, nil
}

func classifyContextError(parentCtx, runCtx context.Context, res *InvocationResult) InvocationResult {
	out := *res
	if errors.Is(parentCtx.Err(), context.Canceled) || errors.Is(runCtx.Err(), context.Canceled) {
		out.TerminationReason = ReasonCancelled
		out.ErrorCode = ReasonCancelled
		out.ErrorMessage = "execution cancelled"
		return out
	}
	out.TerminationReason = ReasonTimeout
	out.ErrorCode = ReasonTimeout
	out.ErrorMessage = "execution exceeded configured deadline"
	return out
}

func classifyExecError(execErr error, stderr string, maxPages int, res *InvocationResult) InvocationResult {
	out := *res
	msg := execErr.Error()
	lower := strings.ToLower(msg + " " + stderr)
	if strings.Contains(lower, "out of memory") ||
		strings.Contains(lower, "cannot allocate memory") ||
		strings.Contains(lower, "memory.grow") ||
		strings.Contains(lower, "runtime: out of memory") {
		out.TerminationReason = ReasonMemoryLimit
		out.ErrorCode = ReasonMemoryLimit
		out.ErrorMessage = fmt.Sprintf("memory limit reached (%d pages / %d MiB): %s", maxPages, maxPages/16, protocol.Redact(msg))
		return out
	}
	out.TerminationReason = ReasonTrap
	out.ErrorCode = ReasonTrap
	out.ErrorMessage = protocol.Redact(msg)
	return out
}

func redactLogs(entries []sdk.LogEntry) []sdk.LogEntry {
	if len(entries) == 0 {
		return nil
	}
	out := make([]sdk.LogEntry, len(entries))
	for i, e := range entries {
		out[i] = sdk.LogEntry{
			Level:   e.Level,
			Message: protocol.Redact(e.Message),
		}
		if len(e.Fields) > 0 {
			fields := make(map[string]any, len(e.Fields))
			for k, v := range e.Fields {
				if s, ok := v.(string); ok {
					fields[k] = protocol.Redact(s)
				} else {
					fields[k] = v
				}
			}
			out[i].Fields = fields
		}
	}
	return out
}

type deterministicRand struct {
	state uint64
}

func (d *deterministicRand) Read(p []byte) (int, error) {
	for i := range p {
		// SplitMix64 step for deterministic, repeatable pseudo-random bytes.
		d.state += 0x9e3779b97f4a7c15
		z := d.state
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
		z = (z ^ (z >> 27)) * 0x94d049bb133111eb
		p[i] = byte((z ^ (z >> 31)) & 0xff)
	}
	return len(p), nil
}

type boundedBuffer struct {
	buf      bytes.Buffer
	limit    int
	exceeded bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.limit > 0 && b.buf.Len()+len(p) > b.limit {
		b.exceeded = true
		return 0, io.ErrShortWrite
	}
	return b.buf.Write(p)
}

func (b *boundedBuffer) Bytes() []byte {
	return b.buf.Bytes()
}

type truncatingBuffer struct {
	buf       bytes.Buffer
	limit     int
	omitted   int
	truncated bool
}

func (b *truncatingBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		return b.buf.Write(p)
	}
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		b.omitted += len(p)
		return len(p), nil
	}
	if len(p) > remaining {
		if _, err := b.buf.Write(p[:remaining]); err != nil {
			return 0, err
		}
		b.truncated = true
		b.omitted += len(p) - remaining
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *truncatingBuffer) String() string {
	return b.buf.String()
}
