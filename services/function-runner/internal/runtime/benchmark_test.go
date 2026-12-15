package runtime_test

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"
)

import (
	"opensoftwarefactory/function-runner/internal/builder"
	"opensoftwarefactory/function-runner/internal/runtime"
	"opensoftwarefactory/function-runner/sdk"
)

func percentile(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}

func TestLaptopBudgetMeasurements(t *testing.T) {
	cfg := testConfig()
	exec := runtime.NewExecutor(&cfg)
	b := builder.NewBuilder(&cfg, exec)

	minimalSrc := builder.DefaultMainGo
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
	return sdk.JSON(map[string]int{"rows": len(rows)})
}
`
	buildMin := b.Build(context.Background(), builder.BuildRequest{MainGo: minimalSrc, GoMod: builder.DefaultGoMod})
	if !buildMin.OK {
		t.Fatalf("minimal build failed: %+v", buildMin.Diagnostics)
	}
	buildCSV := b.Build(context.Background(), builder.BuildRequest{MainGo: csvSrc, GoMod: builder.DefaultGoMod})
	if !buildCSV.OK {
		t.Fatalf("csv build failed: %+v", buildCSV.Diagnostics)
	}

	const samples = 2
	minLoad := make([]int64, 0, samples)
	minExec := make([]int64, 0, samples)
	var minMem uint64
	for i := 0; i < samples; i++ {
		res := exec.Execute(context.Background(), &runtime.InvocationRequest{
			WASM:   buildMin.WASM,
			Inputs: []sdk.Input{{Source: "input", Round: 1, Data: []byte("benchmark payload")}},
		})
		if !res.OK {
			t.Fatalf("minimal exec failed: %+v", res)
		}
		minLoad = append(minLoad, res.LoadDurationMS)
		minExec = append(minExec, res.ExecDurationMS)
		if res.MemoryBytes > minMem {
			minMem = res.MemoryBytes
		}
	}
	sort.Slice(minLoad, func(i, j int) bool { return minLoad[i] < minLoad[j] })
	sort.Slice(minExec, func(i, j int) bool { return minExec[i] < minExec[j] })

	csvLoad := make([]int64, 0, samples)
	csvExec := make([]int64, 0, samples)
	var csvMem uint64
	for i := 0; i < samples; i++ {
		res := exec.Execute(context.Background(), &runtime.InvocationRequest{
			WASM:  buildCSV.WASM,
			Files: map[string][]byte{"report": []byte("a,b,c\n1,2,3\n4,5,6\n7,8,9\n")},
		})
		if !res.OK {
			t.Fatalf("csv exec failed: %+v", res)
		}
		csvLoad = append(csvLoad, res.LoadDurationMS)
		csvExec = append(csvExec, res.ExecDurationMS)
		if res.MemoryBytes > csvMem {
			csvMem = res.MemoryBytes
		}
	}
	sort.Slice(csvLoad, func(i, j int) bool { return csvLoad[i] < csvLoad[j] })
	sort.Slice(csvExec, func(i, j int) bool { return csvExec[i] < csvExec[j] })

	// Measure simultaneous build + execution.
	concStart := time.Now()
	var wg sync.WaitGroup
	wg.Add(3)
	var concErr error
	var mu sync.Mutex
	go func() {
		defer wg.Done()
		r := b.Build(context.Background(), builder.BuildRequest{MainGo: minimalSrc, GoMod: builder.DefaultGoMod})
		if !r.OK {
			mu.Lock()
			concErr = context.DeadlineExceeded
			mu.Unlock()
		}
	}()
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			r := exec.Execute(context.Background(), &runtime.InvocationRequest{
				WASM:   buildMin.WASM,
				Inputs: []sdk.Input{{Source: "input", Round: 1, Data: []byte("concurrent")}},
			})
			if !r.OK {
				mu.Lock()
				concErr = context.DeadlineExceeded
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if concErr != nil {
		t.Fatalf("simultaneous build+exec failed")
	}
	concMS := time.Since(concStart).Milliseconds()

	t.Logf("BENCH minimal: build=%dms wasm=%dB load_p50=%dms load_p95=%dms exec_p50=%dms exec_p95=%dms mem=%dB",
		buildMin.Metadata.BuildDurationMS, len(buildMin.WASM),
		percentile(minLoad, 0.50), percentile(minLoad, 0.95),
		percentile(minExec, 0.50), percentile(minExec, 0.95), minMem)
	t.Logf("BENCH csv: build=%dms wasm=%dB load_p50=%dms load_p95=%dms exec_p50=%dms exec_p95=%dms mem=%dB",
		buildCSV.Metadata.BuildDurationMS, len(buildCSV.WASM),
		percentile(csvLoad, 0.50), percentile(csvLoad, 0.95),
		percentile(csvExec, 0.50), percentile(csvExec, 0.95), csvMem)
	t.Logf("BENCH concurrent_build_plus_2exec: total=%dms", concMS)
}
