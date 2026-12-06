package test

import (
	"context"
	"io"
	"net/http"
	"time"
)

type cfg struct {
	TimeoutSeconds    int
	SaveTimeout       time.Duration
	MaxBodyBytes      int64
	MaxAttempts       int32
	ReadHeaderTimeout time.Duration
}

type retryPolicy struct {
	MaximumAttempts int32
}

func badExamples(ctx context.Context, w http.ResponseWriter, r *http.Request, base time.Duration) {
	// ruleid: go.no-hardcoded-durations
	_, cancel := context.WithTimeout(ctx, 3*time.Second)
	cancel()

	// ruleid: go.no-hardcoded-durations
	_, cancel2 := context.WithTimeout(ctx, time.Second)
	cancel2()

	// ruleid: go.no-hardcoded-durations
	time.Sleep(250 * time.Millisecond)

	// ruleid: go.no-hardcoded-durations
	_ = time.Now().Add(2 * time.Minute)

	// ruleid: go.no-hardcoded-durations
	_ = base + time.Minute

	// ruleid: go.no-hardcoded-durations
	_, _ = time.ParseDuration("10s")

	// ruleid: go.no-hardcoded-durations
	_ = &http.Client{Timeout: 10 * time.Second}

	// ruleid: go.no-hardcoded-durations
	_ = &http.Client{Timeout: time.Minute}

	// ruleid: go.no-hardcoded-operational-limits
	_ = io.LimitReader(r.Body, 4<<20)

	// ruleid: go.no-hardcoded-operational-limits
	_ = http.MaxBytesReader(w, r.Body, 1048576)

	// ruleid: go.no-hardcoded-operational-limits
	_ = retryPolicy{MaximumAttempts: 3}

	// ruleid: go.no-hardcoded-operational-limits
	_ = &http.Transport{MaxIdleConns: 100}
}

func goodExamples(ctx context.Context, w http.ResponseWriter, r *http.Request, c cfg, raw string) time.Duration {
	// ok: go.no-hardcoded-durations
	_, cancel := context.WithTimeout(ctx, c.SaveTimeout)
	cancel()

	// ok: go.no-hardcoded-durations
	_, cancel2 := context.WithTimeout(ctx, time.Duration(c.TimeoutSeconds)*time.Second)
	cancel2()

	// ok: go.no-hardcoded-durations
	_, _ = time.ParseDuration(raw)

	// ok: go.no-hardcoded-durations
	_ = &http.Client{Timeout: 0}

	// ok: go.no-hardcoded-operational-limits
	_ = io.LimitReader(r.Body, c.MaxBodyBytes)

	// ok: go.no-hardcoded-operational-limits
	_ = http.MaxBytesReader(w, r.Body, c.MaxBodyBytes)

	// ok: go.no-hardcoded-operational-limits
	_ = retryPolicy{MaximumAttempts: c.MaxAttempts}

	// ok: go.no-hardcoded-durations
	_ = time.Since(time.Now()).Truncate(time.Second)

	// ok: go.no-hardcoded-durations
	return time.Duration(c.TimeoutSeconds) * time.Second
}
