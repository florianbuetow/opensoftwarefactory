package runtime_test

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

import (
	"opensoftwarefactory/function-runner/internal/builder"
	"opensoftwarefactory/function-runner/internal/config"
	"opensoftwarefactory/function-runner/internal/runtime"
	"opensoftwarefactory/function-runner/sdk"
)

func testConfig() config.Config {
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
		MaxMemoryPages:           512, // 32 MiB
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

func buildTestWASM(t *testing.T, cfg *config.Config, exec *runtime.Executor, src string) []byte {
	t.Helper()
	b := builder.NewBuilder(cfg, exec)
	res := b.Build(context.Background(), builder.BuildRequest{
		MainGo: src,
		GoMod:  builder.DefaultGoMod,
	})
	if !res.OK {
		t.Fatalf("build failed: %+v\nraw: %s", res.Diagnostics, res.RawOutput)
	}
	return res.WASM
}

func TestExecutorMinimalCSVAndDeterminism(t *testing.T) {
	cfg := testConfig()
	exec := runtime.NewExecutor(&cfg)

	csvSrc := `package main

import (
	"bytes"
	"encoding/csv"
	"factory/sdk"
)

func Run(ctx sdk.Context) (sdk.Output, error) {
	data, err := ctx.File("report")
	if err != nil {
		return sdk.Output{}, err
	}
	rows, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
	if err != nil {
		return sdk.Output{}, err
	}
	ctx.LogInfo("parsed csv", sdk.F("rows", len(rows)))
	return sdk.JSON(map[string]int{"rows": len(rows)})
}
`
	wasm := buildTestWASM(t, &cfg, exec, csvSrc)

	req := runtime.InvocationRequest{
		WASM: wasm,
		Files: map[string][]byte{
			"report": []byte("a,b\n1,2\n3,4\n"),
		},
	}
	first := exec.Execute(context.Background(), &req)
	if !first.OK {
		t.Fatalf("first run failed: %+v", first)
	}
	if string(first.Output) != `{"rows":3}` {
		t.Fatalf("unexpected output: %s", string(first.Output))
	}
	if len(first.Logs) != 1 || first.Logs[0].Message != "parsed csv" {
		t.Fatalf("unexpected logs: %+v", first.Logs)
	}

	// Fresh Executor instance must produce byte-identical output.
	exec2 := runtime.NewExecutor(&cfg)
	second := exec2.Execute(context.Background(), &req)
	if !second.OK || !bytes.Equal(first.Output, second.Output) {
		t.Fatalf("determinism check failed: first=%s second=%s ok=%v", first.Output, second.Output, second.OK)
	}
}

func TestExecutorInfiniteLoopCancellationAndHealthySibling(t *testing.T) {
	cfg := testConfig()
	exec := runtime.NewExecutor(&cfg)

	loopSrc := `package main

import "factory/sdk"

func Run(ctx sdk.Context) (sdk.Output, error) {
	var x int
	for {
		x++
		if x < 0 {
			break
		}
	}
	return sdk.Text("never"), nil
}
`
	healthySrc := `package main

import "factory/sdk"

func Run(ctx sdk.Context) (sdk.Output, error) {
	txt, err := ctx.Text()
	if err != nil {
		return sdk.Output{}, err
	}
	return sdk.Text("ok:" + txt), nil
}
`
	loopWASM := buildTestWASM(t, &cfg, exec, loopSrc)
	healthyWASM := buildTestWASM(t, &cfg, exec, healthySrc)

	cancelCtx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var loopRes, healthyRes runtime.InvocationResult

	wg.Add(2)
	go func() {
		defer wg.Done()
		loopRes = exec.Execute(cancelCtx, &runtime.InvocationRequest{
			WASM:    loopWASM,
			Timeout: 5 * time.Second,
		})
	}()
	go func() {
		defer wg.Done()
		time.Sleep(100 * time.Millisecond)
		healthyRes = exec.Execute(context.Background(), &runtime.InvocationRequest{
			WASM:   healthyWASM,
			Inputs: []sdk.Input{{Source: "input", Round: 1, Data: []byte("hi")}},
		})
	}()

	time.Sleep(250 * time.Millisecond)
	cancel()
	wg.Wait()

	if loopRes.OK || loopRes.TerminationReason != runtime.ReasonCancelled {
		t.Fatalf("expected loop cancelled, got ok=%v reason=%s err=%s", loopRes.OK, loopRes.TerminationReason, loopRes.ErrorMessage)
	}
	if !healthyRes.OK || string(healthyRes.Output) != "ok:hi" {
		t.Fatalf("expected healthy sibling to succeed, got %+v", healthyRes)
	}
	if exec.ActiveSlots() != 0 {
		t.Fatalf("expected all slots released, got %d", exec.ActiveSlots())
	}
}

func TestExecutorMemoryLimitPanicOutputLimitAndAccidentalStdout(t *testing.T) {
	cfg := testConfig()
	cfg.MaxMemoryPages = 128 // 8 MiB
	cfg.MaxOutputBytes = 1024
	exec := runtime.NewExecutor(&cfg)

	t.Run("oversized allocation trapped", func(t *testing.T) {
		oomSrc := `package main

import "factory/sdk"

func Run(ctx sdk.Context) (sdk.Output, error) {
	var chunks [][]byte
	for i := 0; i < 64; i++ {
		b := make([]byte, 1024*1024)
		b[0] = byte(i)
		chunks = append(chunks, b)
	}
	return sdk.JSON(map[string]int{"n": len(chunks)})
}
`
		wasm := buildTestWASM(t, &cfg, exec, oomSrc)
		res := exec.Execute(context.Background(), &runtime.InvocationRequest{WASM: wasm})
		if res.OK {
			t.Fatal("expected OOM failure")
		}
		if res.TerminationReason != runtime.ReasonMemoryLimit && res.TerminationReason != runtime.ReasonTrap {
			t.Fatalf("expected memory_limit or trap, got %s (%s)", res.TerminationReason, res.ErrorMessage)
		}
	})

	t.Run("guest panic", func(t *testing.T) {
		panicSrc := `package main

import "factory/sdk"

func Run(ctx sdk.Context) (sdk.Output, error) {
	panic("something went wrong")
}
`
		wasm := buildTestWASM(t, &cfg, exec, panicSrc)
		res := exec.Execute(context.Background(), &runtime.InvocationRequest{WASM: wasm})
		if res.OK || res.TerminationReason != runtime.ReasonGuestPanic {
			t.Fatalf("expected guest_panic, got %+v", res)
		}
	})

	t.Run("output limit exceeded", func(t *testing.T) {
		bigOutSrc := `package main

import (
	"strings"
	"factory/sdk"
)

func Run(ctx sdk.Context) (sdk.Output, error) {
	return sdk.Text(strings.Repeat("x", 4096)), nil
}
`
		wasm := buildTestWASM(t, &cfg, exec, bigOutSrc)
		res := exec.Execute(context.Background(), &runtime.InvocationRequest{WASM: wasm})
		if res.OK || res.TerminationReason != runtime.ReasonOutputLimit {
			t.Fatalf("expected output_limit, got %+v", res)
		}
	})

	t.Run("accidental stdout detected", func(t *testing.T) {
		stdoutSrc := `package main

import (
	"fmt"
	"factory/sdk"
)

func Run(ctx sdk.Context) (sdk.Output, error) {
	fmt.Println("accidental print")
	return sdk.Text("ok"), nil
}
`
		wasm := buildTestWASM(t, &cfg, exec, stdoutSrc)
		res := exec.Execute(context.Background(), &runtime.InvocationRequest{WASM: wasm})
		if res.OK || res.TerminationReason != runtime.ReasonProtocolError {
			t.Fatalf("expected protocol_error for accidental stdout, got %+v", res)
		}
	})

	t.Run("timers and sandbox isolation", func(t *testing.T) {
		isoSrc := `package main

import (
	"os"
	"time"
	"factory/sdk"
)

func Run(ctx sdk.Context) (sdk.Output, error) {
	time.Sleep(5 * time.Millisecond)
	_, err := os.ReadFile("/etc/passwd")
	return sdk.JSON(map[string]any{
		"env_count": len(os.Environ()),
		"fs_blocked": err != nil,
		"unix": time.Now().Unix(),
	})
}
`
		wasm := buildTestWASM(t, &cfg, exec, isoSrc)
		res := exec.Execute(context.Background(), &runtime.InvocationRequest{WASM: wasm})
		if !res.OK {
			t.Fatalf("expected isolation test to succeed: %+v", res)
		}
		var out map[string]any
		if err := json.Unmarshal(res.Output, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if out["fs_blocked"] != true {
			t.Fatalf("expected fs_blocked=true, got %+v", out)
		}
		if out["env_count"] != float64(0) {
			t.Fatalf("expected env_count=0, got %+v", out)
		}
		if out["unix"] != float64(0) {
			t.Fatalf("expected deterministic unix=0, got %+v", out)
		}
	})

	t.Run("validation and error edges", func(t *testing.T) {
		if err := exec.ValidateWASM(context.Background(), nil); err == nil {
			t.Fatal("expected empty wasm error")
		}
		if err := exec.ValidateWASM(context.Background(), []byte("not-wasm")); err == nil {
			t.Fatal("expected invalid header error")
		}
		if res := exec.Execute(context.Background(), &runtime.InvocationRequest{}); res.OK || res.ErrorCode != runtime.ReasonInvalidBinary {
			t.Fatalf("expected invalid_binary for empty wasm, got %+v", res)
		}
		if res := exec.Execute(context.Background(), &runtime.InvocationRequest{WASM: []byte("\x00asm"), ExpectedSH: "deadbeef"}); res.OK || res.ErrorCode != "digest_mismatch" {
			t.Fatalf("expected digest_mismatch, got %+v", res)
		}
		const invalidInputCode = "invalid_input"
		if res := exec.Execute(context.Background(), &runtime.InvocationRequest{WASM: []byte("\x00asm"), Inputs: []sdk.Input{{Source: "s", Data: make([]byte, cfg.MaxInputBytes+1)}}}); res.OK || res.ErrorCode != invalidInputCode {
			t.Fatalf("expected invalid_input for oversized input, got %+v", res)
		}
		if res := exec.Execute(context.Background(), &runtime.InvocationRequest{WASM: []byte("\x00asm"), Files: map[string][]byte{"f": make([]byte, cfg.MaxFileBytes+1)}}); res.OK || res.ErrorCode != invalidInputCode {
			t.Fatalf("expected invalid_input for oversized file, got %+v", res)
		}
		tooMany := map[string][]byte{}
		for i := 0; i <= cfg.MaxFileCount; i++ {
			tooMany[string(rune('a'+i))] = []byte("x")
		}
		if res := exec.Execute(context.Background(), &runtime.InvocationRequest{WASM: []byte("\x00asm"), Files: tooMany}); res.OK || res.ErrorCode != invalidInputCode {
			t.Fatalf("expected invalid_input for too many files, got %+v", res)
		}
		if res := exec.Execute(context.Background(), &runtime.InvocationRequest{WASM: make([]byte, cfg.MaxWASMBytes+1)}); res.OK || res.ErrorCode != runtime.ReasonInvalidBinary {
			t.Fatalf("expected invalid_binary for oversized wasm, got %+v", res)
		}
		if err := exec.ValidateWASM(context.Background(), make([]byte, cfg.MaxWASMBytes+1)); err == nil {
			t.Fatal("expected oversized wasm error in ValidateWASM")
		}
		// Stderr truncation + guest error + log redaction
		stderrCfg := cfg
		stderrCfg.MaxStderrBytes = 16
		stderrExec := runtime.NewExecutor(&stderrCfg)
		stderrSrc := `package main
import (
	"fmt"
	"os"
	"strings"
	"factory/sdk"
)
func Run(ctx sdk.Context) (sdk.Output, error) {
	fmt.Fprintln(os.Stderr, strings.Repeat("E", 64))
	ctx.LogInfo("token=supersecret123", sdk.F("path", "/Users/alice/secret"))
	return sdk.Text("ok"), nil
}
`
		stderrWASM := buildTestWASM(t, &stderrCfg, stderrExec, stderrSrc)
		sRes := stderrExec.Execute(context.Background(), &runtime.InvocationRequest{WASM: stderrWASM})
		if !sRes.OK || !sRes.StderrTruncated || sRes.StderrOmitted == 0 {
			t.Fatalf("expected truncated stderr, got %+v", sRes)
		}
		if len(sRes.Logs) != 1 || sRes.Logs[0].Message == "token=supersecret123" {
			t.Fatalf("expected redacted log, got %+v", sRes.Logs)
		}
	})
}
