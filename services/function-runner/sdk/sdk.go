// Package sdk provides the guest runtime API for Open Software Factory functions.
package sdk

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"runtime/debug"
	"sort"
	"strings"
)

// ProtocolVersion is the wire contract version between the host runner and the guest SDK.
const ProtocolVersion = 1

// Version identifies this SDK contract version.
const Version = "v1"

// FrameMagic prefixes every length-delimited request and response frame.
const FrameMagic = "OSF1"

const (
	contentTypeJSON   = "application/json"
	contentTypeText   = "text/plain; charset=utf-8"
	contentTypeBinary = "application/octet-stream"
)

// Input is one ordered artifact passed into a function invocation.
type Input struct {
	Source string `json:"source"`
	Kind   string `json:"kind,omitempty"`
	Data   []byte `json:"data"`
	Round  int    `json:"round"`
}

// Bytes returns a copy of the input artifact bytes.
func (i Input) Bytes() []byte {
	if i.Data == nil {
		return nil
	}
	out := make([]byte, len(i.Data))
	copy(out, i.Data)
	return out
}

// Text returns the input bytes as a string.
func (i Input) Text() string {
	return string(i.Data)
}

// DecodeJSON decodes the input bytes as strict JSON into dst.
func (i Input) DecodeJSON(dst any) error {
	return decodeStrictJSON(i.Data, dst)
}

// Field is a structured key-value pair attached to a log entry.
type Field struct {
	Value any    `json:"value"`
	Key   string `json:"key"`
}

// F creates a structured log field.
func F(key string, value any) Field {
	return Field{Key: key, Value: value}
}

// LogEntry is a bounded structured diagnostic log record emitted by guest code.
type LogEntry struct {
	Fields  map[string]any `json:"fields,omitempty"`
	Level   string         `json:"level"`
	Message string         `json:"message"`
}

// Output is the single complete artifact returned by a function.
type Output struct {
	ContentType string
	Data        []byte
}

// JSON encodes v as canonical JSON (sorted object keys, no trailing newline).
func JSON(v any) (Output, error) {
	raw, err := CanonicalJSON(v)
	if err != nil {
		return Output{}, fmt.Errorf("encoding JSON output: %w", err)
	}
	return Output{
		ContentType: contentTypeJSON,
		Data:        raw,
	}, nil
}

// Text returns a UTF-8 plain text output artifact.
func Text(s string) Output {
	return Output{
		ContentType: contentTypeText,
		Data:        []byte(s),
	}
}

// Binary returns a binary output artifact with the given content type.
// An empty content type defaults to application/octet-stream.
func Binary(contentType string, data []byte) Output {
	ct := strings.TrimSpace(contentType)
	if ct == "" {
		ct = contentTypeBinary
	}
	copied := make([]byte, len(data))
	copy(copied, data)
	return Output{
		ContentType: ct,
		Data:        copied,
	}
}

// WireError describes a structured guest error or panic.
type WireError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Stack   string `json:"stack,omitempty"`
}

// WireRequest is the versioned request envelope sent from host to guest over stdin.
type WireRequest struct {
	Files         map[string][]byte `json:"files,omitempty"`
	Params        json.RawMessage   `json:"params,omitempty"`
	Inputs        []Input           `json:"inputs,omitempty"`
	Version       int               `json:"version"`
	MaxLogEntries int               `json:"max_log_entries"`
	MaxLogBytes   int               `json:"max_log_bytes"`
}

// WireResponse is the versioned response envelope sent from guest to host over stdout.
type WireResponse struct {
	Error         *WireError `json:"error,omitempty"`
	ContentType   string     `json:"content_type,omitempty"`
	Data          []byte     `json:"data,omitempty"`
	Logs          []LogEntry `json:"logs,omitempty"`
	Version       int        `json:"version"`
	LogsOmitted   int        `json:"logs_omitted,omitempty"`
	OK            bool       `json:"ok"`
	LogsTruncated bool       `json:"logs_truncated,omitempty"`
}

// Context provides deterministic access to ordered inputs, parameters, bound files, and logging.
// It intentionally excludes trace IDs, execution IDs, and wall-clock time.
type Context struct {
	files     map[string][]byte
	paramsMap map[string]json.RawMessage
	logger    *logBuffer
	rawParams []byte
	inputs    []Input
}

type logBuffer struct {
	entries   []LogEntry
	maxCount  int
	maxBytes  int
	usedBytes int
	omitted   int
	truncated bool
}

func (b *logBuffer) add(level, msg string, fields []Field) {
	if b == nil {
		return
	}
	lvl := strings.ToLower(strings.TrimSpace(level))
	if lvl == "" {
		lvl = "info"
	}
	entry := LogEntry{
		Level:   lvl,
		Message: msg,
	}
	if len(fields) > 0 {
		m := make(map[string]any, len(fields))
		for _, f := range fields {
			if f.Key != "" {
				m[f.Key] = f.Value
			}
		}
		if len(m) > 0 {
			entry.Fields = m
		}
	}
	encoded, err := json.Marshal(entry)
	if err != nil {
		entry = LogEntry{Level: lvl, Message: msg}
		encoded, err = json.Marshal(entry)
		if err != nil {
			return
		}
	}
	if (b.maxCount > 0 && len(b.entries) >= b.maxCount) || (b.maxBytes > 0 && b.usedBytes+len(encoded) > b.maxBytes) {
		b.truncated = true
		b.omitted++
		return
	}
	b.entries = append(b.entries, entry)
	b.usedBytes += len(encoded)
}

// NewContext constructs a Context from a WireRequest.
func NewContext(req *WireRequest) (Context, error) {
	rawParams := bytes.TrimSpace(req.Params)
	if len(rawParams) == 0 || bytes.Equal(rawParams, []byte("null")) {
		rawParams = []byte("{}")
	}
	var paramsMap map[string]json.RawMessage
	if err := decodeStrictJSON(rawParams, &paramsMap); err != nil {
		return Context{}, fmt.Errorf("invalid parameters object: %w", err)
	}
	if paramsMap == nil {
		paramsMap = map[string]json.RawMessage{}
	}
	canonicalParams, err := CanonicalJSONBytes(rawParams)
	if err != nil {
		return Context{}, fmt.Errorf("canonicalizing parameters: %w", err)
	}
	inputs := make([]Input, len(req.Inputs))
	for i, in := range req.Inputs {
		copied := make([]byte, len(in.Data))
		copy(copied, in.Data)
		inputs[i] = Input{
			Source: in.Source,
			Round:  in.Round,
			Kind:   in.Kind,
			Data:   copied,
		}
	}
	files := make(map[string][]byte, len(req.Files))
	for k, v := range req.Files {
		copied := make([]byte, len(v))
		copy(copied, v)
		files[k] = copied
	}
	return Context{
		inputs:    inputs,
		files:     files,
		rawParams: canonicalParams,
		paramsMap: paramsMap,
		logger: &logBuffer{
			maxCount: req.MaxLogEntries,
			maxBytes: req.MaxLogBytes,
		},
	}, nil
}

// Inputs returns all ordered inputs, preserving repeated sources and rounds.
func (c Context) Inputs() []Input {
	out := make([]Input, len(c.inputs))
	for i, in := range c.inputs {
		out[i] = Input{
			Source: in.Source,
			Round:  in.Round,
			Kind:   in.Kind,
			Data:   in.Bytes(),
		}
	}
	return out
}

// Input returns the first input artifact or an error if no inputs were provided.
func (c Context) Input() (Input, error) {
	if len(c.inputs) == 0 {
		return Input{}, errors.New("no inputs available")
	}
	in := c.inputs[0]
	return Input{
		Source: in.Source,
		Round:  in.Round,
		Kind:   in.Kind,
		Data:   in.Bytes(),
	}, nil
}

// InputsFrom returns all inputs emitted by the given source step, in order.
func (c Context) InputsFrom(source string) []Input {
	var out []Input
	for _, in := range c.inputs {
		if in.Source == source {
			out = append(out, Input{
				Source: in.Source,
				Round:  in.Round,
				Kind:   in.Kind,
				Data:   in.Bytes(),
			})
		}
	}
	return out
}

// InputFrom returns the unique input from source, or an error if missing or ambiguous.
func (c Context) InputFrom(source string) (Input, error) {
	matches := c.InputsFrom(source)
	if len(matches) == 0 {
		return Input{}, fmt.Errorf("input from %q not found", source)
	}
	if len(matches) > 1 {
		return Input{}, fmt.Errorf("input from %q is ambiguous (%d matches)", source, len(matches))
	}
	return matches[0], nil
}

// Bytes returns the raw bytes of the first input.
func (c Context) Bytes() ([]byte, error) {
	in, err := c.Input()
	if err != nil {
		return nil, err
	}
	return in.Bytes(), nil
}

// Text returns the text content of the first input.
func (c Context) Text() (string, error) {
	in, err := c.Input()
	if err != nil {
		return "", err
	}
	return in.Text(), nil
}

// JSON decodes the first input as strict JSON into dst.
func (c Context) JSON(dst any) error {
	in, err := c.Input()
	if err != nil {
		return err
	}
	return in.DecodeJSON(dst)
}

// RawParams returns the canonical JSON bytes of the parameter object.
func (c Context) RawParams() []byte {
	out := make([]byte, len(c.rawParams))
	copy(out, c.rawParams)
	return out
}

// Params decodes the full parameter object into dst.
func (c Context) Params(dst any) error {
	return decodeStrictJSON(c.rawParams, dst)
}

// Param decodes a single named parameter into dst, returning an error if missing or malformed.
func (c Context) Param(name string, dst any) error {
	raw, ok := c.paramsMap[name]
	if !ok {
		return fmt.Errorf("parameter %q not found", name)
	}
	if err := decodeStrictJSON(raw, dst); err != nil {
		return fmt.Errorf("parameter %q: %w", name, err)
	}
	return nil
}

// File returns a copy of the bytes for a named bound file.
func (c Context) File(name string) ([]byte, error) {
	data, ok := c.files[name]
	if !ok {
		return nil, fmt.Errorf("bound file %q not found", name)
	}
	out := make([]byte, len(data))
	copy(out, data)
	return out, nil
}

// FileText returns the UTF-8 text of a named bound file.
func (c Context) FileText(name string) (string, error) {
	data, err := c.File(name)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// FileJSON decodes a named bound file as strict JSON into dst.
func (c Context) FileJSON(name string, dst any) error {
	data, err := c.File(name)
	if err != nil {
		return err
	}
	if err := decodeStrictJSON(data, dst); err != nil {
		return fmt.Errorf("bound file %q: %w", name, err)
	}
	return nil
}

// FileNames returns the sorted names of all bound files.
func (c Context) FileNames() []string {
	names := make([]string, 0, len(c.files))
	for k := range c.files {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// Log records a bounded structured diagnostic log entry outside the function output.
func (c Context) Log(level, message string, fields ...Field) {
	c.logger.add(level, message, fields)
}

// LogDebug records a debug-level log entry.
func (c Context) LogDebug(message string, fields ...Field) {
	c.Log("debug", message, fields...)
}

// LogInfo records an info-level log entry.
func (c Context) LogInfo(message string, fields ...Field) {
	c.Log("info", message, fields...)
}

// LogWarn records a warn-level log entry.
func (c Context) LogWarn(message string, fields ...Field) {
	c.Log("warn", message, fields...)
}

// LogError records an error-level log entry.
func (c Context) LogError(message string, fields ...Field) {
	c.Log("error", message, fields...)
}

// Execute runs the guest Run function using WASI stdin/stdout framing.
func Execute(run func(Context) (Output, error)) {
	ExecuteIO(os.Stdin, os.Stdout, run)
}

func writeResponseFrame(w io.Writer, resp *WireResponse) {
	if err := WriteFrame(w, resp); err != nil {
		fmt.Fprintf(os.Stderr, "writing function response frame: %v\n", err)
	}
}

// ExecuteIO runs the guest Run function over arbitrary streams (used by Execute and tests).
func ExecuteIO(r io.Reader, w io.Writer, run func(Context) (Output, error)) {
	var resp WireResponse
	resp.Version = ProtocolVersion

	req, err := ReadFrame[WireRequest](r, 0)
	if err != nil {
		resp.Error = &WireError{Code: "protocol_error", Message: fmt.Sprintf("reading request: %v", err)}
		writeResponseFrame(w, &resp)
		return
	}
	if req.Version != ProtocolVersion {
		resp.Error = &WireError{
			Code:    "unsupported_abi",
			Message: fmt.Sprintf("unsupported protocol version %d (expected %d)", req.Version, ProtocolVersion),
		}
		writeResponseFrame(w, &resp)
		return
	}
	ctx, err := NewContext(&req)
	if err != nil {
		resp.Error = &WireError{Code: "invalid_input", Message: err.Error()}
		writeResponseFrame(w, &resp)
		return
	}

	out, runErr := invokeWithRecover(ctx, run)
	resp.Logs = ctx.logger.entries
	resp.LogsTruncated = ctx.logger.truncated
	resp.LogsOmitted = ctx.logger.omitted

	if runErr != nil {
		var werr *WireError
		if errors.As(runErr, &werr) {
			resp.Error = werr
		} else {
			resp.Error = &WireError{Code: "guest_error", Message: runErr.Error()}
		}
		writeResponseFrame(w, &resp)
		return
	}

	ct := strings.TrimSpace(out.ContentType)
	if ct == "" {
		ct = contentTypeBinary
	}
	resp.OK = true
	resp.ContentType = ct
	resp.Data = out.Data
	writeResponseFrame(w, &resp)
}

func (e *WireError) Error() string {
	return e.Message
}

func invokeWithRecover(ctx Context, run func(Context) (Output, error)) (out Output, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = &WireError{
				Code:    "guest_panic",
				Message: fmt.Sprintf("panic: %v", r),
				Stack:   string(debug.Stack()),
			}
		}
	}()
	return run(ctx)
}

// WriteFrame writes a length-delimited frame prefixed with FrameMagic.
func WriteFrame(w io.Writer, v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshaling frame: %w", err)
	}
	n := len(payload)
	if n < 0 || n > math.MaxInt32 {
		return fmt.Errorf("frame payload size %d exceeds maximum", n)
	}
	header := make([]byte, len(FrameMagic)+4)
	copy(header[:4], FrameMagic)
	binary.BigEndian.PutUint32(header[4:8], uint32(n))
	if _, err := w.Write(header); err != nil {
		return fmt.Errorf("writing frame header: %w", err)
	}
	if _, err := w.Write(payload); err != nil {
		return fmt.Errorf("writing frame payload: %w", err)
	}
	return nil
}

// ReadFrame reads a length-delimited frame prefixed with FrameMagic.
// If maxBytes > 0, payloads exceeding maxBytes are rejected before allocation.
func ReadFrame[T any](r io.Reader, maxBytes int) (T, error) {
	var zero T
	header := make([]byte, len(FrameMagic)+4)
	if _, err := io.ReadFull(r, header); err != nil {
		return zero, fmt.Errorf("reading frame header: %w", err)
	}
	if string(header[:4]) != FrameMagic {
		return zero, fmt.Errorf("unexpected output before response frame (magic %q)", string(header[:4]))
	}
	length := binary.BigEndian.Uint32(header[4:])
	if maxBytes > 0 && int(length) > maxBytes {
		return zero, fmt.Errorf("frame size %d exceeds limit %d", length, maxBytes)
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return zero, fmt.Errorf("reading frame payload: %w", err)
	}
	var trailing [1]byte
	if n, err := r.Read(trailing[:]); n > 0 || (err != nil && !errors.Is(err, io.EOF)) {
		return zero, errors.New("unexpected trailing bytes after response frame")
	}
	var out T
	if err := decodeStrictJSON(payload, &out); err != nil {
		return zero, fmt.Errorf("decoding frame payload: %w", err)
	}
	return out, nil
}

// CanonicalJSON marshals v into deterministic canonical JSON bytes.
func CanonicalJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return CanonicalJSONBytes(raw)
}

// CanonicalJSONBytes parses raw JSON preserving number precision and writes canonical JSON.
func CanonicalJSONBytes(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, err
	}
	if err := ensureEOF(dec); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := writeCanonicalValue(&buf, val); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeCanonicalValue(buf *bytes.Buffer, v any) error {
	switch val := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if val {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case json.Number:
		buf.WriteString(val.String())
	case string:
		b, err := json.Marshal(val)
		if err != nil {
			return err
		}
		buf.Write(b)
	case []any:
		buf.WriteByte('[')
		for i, elem := range val {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonicalValue(buf, elem); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, err := json.Marshal(k)
			if err != nil {
				return err
			}
			buf.Write(kb)
			buf.WriteByte(':')
			if err := writeCanonicalValue(buf, val[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		b, err := json.Marshal(val)
		if err != nil {
			return err
		}
		buf.Write(b)
	}
	return nil
}

func decodeStrictJSON(raw []byte, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("empty JSON input")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return ensureEOF(dec)
}

func ensureEOF(dec *json.Decoder) error {
	var extra any
	if err := dec.Decode(&extra); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("trailing data after JSON value: %w", err)
	}
	return errors.New("trailing JSON value")
}
