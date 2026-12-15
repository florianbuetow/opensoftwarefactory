package sdk

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestSDKContextInputsParamsFilesLogsAndCanonicalOutput(t *testing.T) {
	req := WireRequest{
		Version: ProtocolVersion,
		Inputs: []Input{
			{Source: "step-a", Round: 1, Data: []byte(`{"b":1,"a":2,"big":9007199254740993}`)},
			{Source: "step-a", Round: 2, Kind: "previous", Data: []byte("unicode-✓-日本語")},
			{Source: "step-b", Round: 1, Data: []byte{0x00, 0x01, 0x00, 0xff}},
		},
		Params: json.RawMessage(`{"minimum_rows":10,"label":"ok"}`),
		Files: map[string][]byte{
			"report": {0x00, 'a', 'b', 0x00},
			"meta":   []byte(`{"k":"v"}`),
		},
		MaxLogEntries: 2,
		MaxLogBytes:   1024,
	}

	var inBuf bytes.Buffer
	if err := WriteFrame(&inBuf, req); err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}
	var outBuf bytes.Buffer
	ExecuteIO(&inBuf, &outBuf, func(ctx Context) (Output, error) {
		inputs := ctx.Inputs()
		if len(inputs) != 3 {
			t.Fatalf("expected 3 inputs, got %d", len(inputs))
		}
		if _, err := ctx.InputFrom("step-a"); err == nil {
			t.Fatal("expected ambiguous error for repeated source step-a")
		}
		if len(ctx.InputsFrom("step-a")) != 2 {
			t.Fatalf("expected 2 inputs from step-a")
		}
		bIn, err := ctx.InputFrom("step-b")
		if err != nil {
			return Output{}, err
		}
		if !bytes.Equal(bIn.Bytes(), []byte{0x00, 0x01, 0x00, 0xff}) {
			t.Fatalf("binary bytes corrupted: %x", bIn.Bytes())
		}
		var first map[string]any
		if jErr := ctx.JSON(&first); jErr != nil {
			return Output{}, jErr
		}
		num, ok := first["big"].(json.Number)
		if !ok || num.String() != "9007199254740993" {
			t.Fatalf("lost JSON number precision: %#v", first["big"])
		}
		var minRows int
		if pErr := ctx.Param("minimum_rows", &minRows); pErr != nil || minRows != 10 {
			t.Fatalf("Param minimum_rows: %d, %v", minRows, pErr)
		}
		if pErr := ctx.Param("missing", &minRows); pErr == nil {
			t.Fatal("expected error for missing param")
		}
		report, err := ctx.File("report")
		if err != nil || !bytes.Equal(report, []byte{0x00, 'a', 'b', 0x00}) {
			t.Fatalf("File report: %x, %v", report, err)
		}
		var meta map[string]string
		if err := ctx.FileJSON("meta", &meta); err != nil || meta["k"] != "v" {
			t.Fatalf("FileJSON meta: %#v, %v", meta, err)
		}
		names := ctx.FileNames()
		if strings.Join(names, ",") != "meta,report" {
			t.Fatalf("FileNames: %v", names)
		}

		ctx.LogDebug("dbg", F("b", true))
		ctx.LogInfo("first", F("n", 1))
		ctx.LogWarn("second")
		ctx.LogError("third-omitted")

		if b, bErr := ctx.Bytes(); bErr != nil || len(b) == 0 {
			t.Fatalf("ctx.Bytes: %v", bErr)
		}
		if s, sErr := ctx.Text(); sErr != nil || s == "" {
			t.Fatalf("ctx.Text: %v", sErr)
		}
		var allParams map[string]any
		if pErr := ctx.Params(&allParams); pErr != nil || len(allParams) != 2 {
			t.Fatalf("ctx.Params: %v", pErr)
		}
		if ft, ftErr := ctx.FileText("meta"); ftErr != nil || ft == "" {
			t.Fatalf("ctx.FileText: %v", ftErr)
		}
		_ = Binary("", []byte{1, 2})

		return JSON(map[string]any{
			"z":    1,
			"a":    2,
			"big":  num,
			"flag": true,
			"none": nil,
			"arr":  []any{false, "x"},
		})
	})

	resp, err := ReadFrame[WireResponse](&outBuf, 1<<20)
	if err != nil {
		t.Fatalf("ReadFrame: %v", err)
	}
	if !resp.OK {
		t.Fatalf("expected OK response, got error: %+v", resp.Error)
	}
	if resp.ContentType != "application/json" {
		t.Fatalf("unexpected content type: %q", resp.ContentType)
	}
	expected := `{"a":2,"arr":[false,"x"],"big":9007199254740993,"flag":true,"none":null,"z":1}`
	if string(resp.Data) != expected {
		t.Fatalf("canonical JSON mismatch: got %s, want %s", string(resp.Data), expected)
	}
	if len(resp.Logs) != 2 || !resp.LogsTruncated || resp.LogsOmitted != 2 {
		t.Fatalf("unexpected logs state: len=%d trunc=%v omit=%d", len(resp.Logs), resp.LogsTruncated, resp.LogsOmitted)
	}
}

func TestSDKErrorPanicAndProtocolEdgeCases(t *testing.T) {
	t.Run("guest error", func(t *testing.T) {
		var inBuf, outBuf bytes.Buffer
		_ = WriteFrame(&inBuf, WireRequest{Version: ProtocolVersion})
		ExecuteIO(&inBuf, &outBuf, func(ctx Context) (Output, error) {
			if string(ctx.RawParams()) != "{}" {
				t.Fatalf("empty params should be {}, got %s", string(ctx.RawParams()))
			}
			return Output{}, errors.New("boom")
		})
		resp, err := ReadFrame[WireResponse](&outBuf, 1<<20)
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
		if resp.OK || resp.Error == nil || resp.Error.Code != "guest_error" || resp.Error.Message != "boom" {
			t.Fatalf("unexpected resp: %+v", resp)
		}
	})

	t.Run("guest panic", func(t *testing.T) {
		var inBuf, outBuf bytes.Buffer
		_ = WriteFrame(&inBuf, WireRequest{Version: ProtocolVersion})
		ExecuteIO(&inBuf, &outBuf, func(_ Context) (Output, error) {
			panic("kaboom")
		})
		resp, err := ReadFrame[WireResponse](&outBuf, 1<<20)
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
		if resp.OK || resp.Error == nil || resp.Error.Code != "guest_panic" || !strings.Contains(resp.Error.Message, "kaboom") {
			t.Fatalf("unexpected panic resp: %+v", resp)
		}
	})

	t.Run("unknown ABI", func(t *testing.T) {
		var inBuf, outBuf bytes.Buffer
		_ = WriteFrame(&inBuf, WireRequest{Version: 99})
		ExecuteIO(&inBuf, &outBuf, func(_ Context) (Output, error) {
			return Text("ok"), nil
		})
		resp, err := ReadFrame[WireResponse](&outBuf, 1<<20)
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
		if resp.OK || resp.Error == nil || resp.Error.Code != "unsupported_abi" {
			t.Fatalf("expected unsupported_abi, got %+v", resp)
		}
	})

	t.Run("unexpected stdout prefix", func(t *testing.T) {
		buf := bytes.NewBufferString("hello stdout")
		if _, err := ReadFrame[WireResponse](buf, 1024); err == nil {
			t.Fatal("expected error for accidental stdout prefix")
		}
	})

	t.Run("oversized frame rejected before allocation", func(t *testing.T) {
		var buf bytes.Buffer
		_ = WriteFrame(&buf, map[string]string{"x": strings.Repeat("a", 500)})
		if _, err := ReadFrame[map[string]string](&buf, 100); err == nil {
			t.Fatal("expected error for oversized frame")
		}
	})

	t.Run("trailing bytes rejected", func(t *testing.T) {
		var buf bytes.Buffer
		_ = WriteFrame(&buf, map[string]string{"x": "1"})
		buf.WriteString("extra")
		if _, err := ReadFrame[map[string]string](&buf, 1024); err == nil {
			t.Fatal("expected error for trailing bytes")
		}
	})

	t.Run("context and wire error edge cases", func(t *testing.T) {
		we := &WireError{Code: "c", Message: "msg"}
		if we.Error() != "msg" {
			t.Fatalf("WireError.Error: %q", we.Error())
		}
		if _, err := NewContext(&WireRequest{Params: json.RawMessage("{bad")}); err == nil {
			t.Fatal("expected invalid params error")
		}
		ctx, err := NewContext(&WireRequest{
			Files: map[string][]byte{"bad": []byte("{bad")},
		})
		if err != nil {
			t.Fatalf("NewContext: %v", err)
		}
		if _, err := ctx.Input(); err == nil {
			t.Fatal("expected empty input error")
		}
		if _, err := ctx.Bytes(); err == nil {
			t.Fatal("expected empty Bytes error")
		}
		if _, err := ctx.Text(); err == nil {
			t.Fatal("expected empty Text error")
		}
		var dst any
		if err := ctx.JSON(&dst); err == nil {
			t.Fatal("expected empty JSON error")
		}
		if _, err := ctx.InputFrom("nope"); err == nil {
			t.Fatal("expected missing InputFrom error")
		}
		if _, err := ctx.File("nope"); err == nil {
			t.Fatal("expected missing File error")
		}
		if _, err := ctx.FileText("nope"); err == nil {
			t.Fatal("expected missing FileText error")
		}
		if err := ctx.FileJSON("nope", &dst); err == nil {
			t.Fatal("expected missing FileJSON error")
		}
		if err := ctx.FileJSON("bad", &dst); err == nil {
			t.Fatal("expected malformed FileJSON error")
		}
		if _, err := CanonicalJSONBytes([]byte(`{"a":1} trailing`)); err == nil {
			t.Fatal("expected trailing JSON error")
		}
		if _, err := CanonicalJSONBytes([]byte("")); err == nil {
			t.Fatal("expected empty JSON error")
		}
		if out := Text("hi"); out.ContentType != "text/plain; charset=utf-8" || string(out.Data) != "hi" {
			t.Fatalf("Text output mismatch: %+v", out)
		}
	})
}

type failAfterWriter struct {
	failAt int
	calls  int
}

func (w *failAfterWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls >= w.failAt {
		return 0, errors.New("write failed")
	}
	return len(p), nil
}

func TestSDKEdgeCases(t *testing.T) {
	if got := (Input{}).Bytes(); got != nil {
		t.Fatalf("expected nil bytes for nil Input.Data, got %v", got)
	}
	if _, err := JSON(make(chan int)); err == nil {
		t.Fatal("expected error from JSON(chan)")
	}

	var nilBuf *logBuffer
	nilBuf.add("info", "ignored", nil)

	ctx, err := NewContext(&WireRequest{
		Params:        json.RawMessage(`{"label":"ok"}`),
		MaxLogEntries: 10,
		MaxLogBytes:   1024,
	})
	if err != nil {
		t.Fatalf("NewContext: %v", err)
	}
	var badInt int
	if pErr := ctx.Param("label", &badInt); pErr == nil {
		t.Fatal("expected type mismatch error for Param")
	}
	ctx.Log("", "default-level", F("bad", make(chan int)))
	if len(ctx.logger.entries) != 1 || ctx.logger.entries[0].Level != "info" {
		t.Fatalf("unexpected log entry after fallback: %+v", ctx.logger.entries)
	}

	// ExecuteIO: unreadable request frame -> protocol_error.
	var outBuf bytes.Buffer
	ExecuteIO(bytes.NewReader(nil), &outBuf, func(_ Context) (Output, error) {
		return Text("unused"), nil
	})
	resp, err := ReadFrame[WireResponse](&outBuf, 1<<20)
	if err != nil || resp.OK || resp.Error == nil || resp.Error.Code != "protocol_error" {
		t.Fatalf("expected protocol_error, got resp=%+v err=%v", resp, err)
	}

	// ExecuteIO: invalid params in request -> invalid_input.
	var inBuf bytes.Buffer
	outBuf.Reset()
	_ = WriteFrame(&inBuf, WireRequest{Version: ProtocolVersion, Params: json.RawMessage(`"not-an-object"`)})
	ExecuteIO(&inBuf, &outBuf, func(_ Context) (Output, error) {
		return Text("unused"), nil
	})
	resp, err = ReadFrame[WireResponse](&outBuf, 1<<20)
	if err != nil || resp.OK || resp.Error == nil || resp.Error.Code != "invalid_input" {
		t.Fatalf("expected invalid_input, got resp=%+v err=%v", resp, err)
	}

	// ExecuteIO: empty Output.ContentType defaults to application/octet-stream.
	inBuf.Reset()
	outBuf.Reset()
	_ = WriteFrame(&inBuf, WireRequest{Version: ProtocolVersion})
	ExecuteIO(&inBuf, &outBuf, func(_ Context) (Output, error) {
		return Output{Data: []byte{1, 2}}, nil
	})
	resp, err = ReadFrame[WireResponse](&outBuf, 1<<20)
	if err != nil || !resp.OK || resp.ContentType != contentTypeBinary {
		t.Fatalf("expected default binary content type, got resp=%+v err=%v", resp, err)
	}

	// writeResponseFrame logs to stderr on write failure without panicking.
	writeResponseFrame(&failAfterWriter{failAt: 1}, &WireResponse{Version: ProtocolVersion})

	// WriteFrame marshal error, header write error, payload write error.
	if err := WriteFrame(&outBuf, make(chan int)); err == nil {
		t.Fatal("expected marshal error from WriteFrame")
	}
	if err := WriteFrame(&failAfterWriter{failAt: 1}, map[string]int{"a": 1}); err == nil {
		t.Fatal("expected header write error from WriteFrame")
	}
	if err := WriteFrame(&failAfterWriter{failAt: 2}, map[string]int{"a": 1}); err == nil {
		t.Fatal("expected payload write error from WriteFrame")
	}

	// ReadFrame truncated payload and bad JSON payload.
	hdr := make([]byte, 8)
	copy(hdr[:4], FrameMagic)
	binary.BigEndian.PutUint32(hdr[4:], 10)
	if _, err := ReadFrame[map[string]any](bytes.NewReader(append(hdr, 'x')), 1024); err == nil {
		t.Fatal("expected truncated payload error from ReadFrame")
	}
	badPayload := []byte("{bad")
	binary.BigEndian.PutUint32(hdr[4:], 4)
	if _, err := ReadFrame[map[string]any](bytes.NewReader(append(hdr, badPayload...)), 1024); err == nil {
		t.Fatal("expected bad JSON payload error from ReadFrame")
	}

	// decodeStrictJSON empty input and ensureEOF trailing JSON value.
	var dst any
	if err := decodeStrictJSON([]byte("   "), &dst); err == nil {
		t.Fatal("expected error for empty JSON")
	}
	if _, err := CanonicalJSONBytes([]byte(`{"a":1} {"b":2}`)); err == nil {
		t.Fatal("expected error for trailing JSON value")
	}

	// writeCanonicalValue default branch (typed Go value and unmarshalable value).
	var canonBuf bytes.Buffer
	if err := writeCanonicalValue(&canonBuf, 42); err != nil || canonBuf.String() != "42" {
		t.Fatalf("writeCanonicalValue(42): %q, %v", canonBuf.String(), err)
	}
	if err := writeCanonicalValue(&canonBuf, make(chan int)); err == nil {
		t.Fatal("expected error from writeCanonicalValue(chan)")
	}
}
