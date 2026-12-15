// Package resolver resolves direct inputs and JSON Pointer artifact bindings into bounded bytes and manifests.
package resolver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

import (
	"opensoftwarefactory/function-runner/internal/config"
	"opensoftwarefactory/function-runner/sdk"
)

// FileBinding declares one named file to resolve from a direct predecessor's JSON output.
type FileBinding struct {
	Name    string `json:"name" yaml:"name"`
	From    string `json:"from" yaml:"from"`
	Pointer string `json:"pointer" yaml:"pointer"`
}

// StepInputRef identifies one ordered input artifact passed to a step.
type StepInputRef struct {
	Source   string `json:"source"`
	Artifact string `json:"artifact"`
	Kind     string `json:"kind,omitempty"`
	Round    int    `json:"round"`
}

// BlobObject is the exact snapshot returned by a single blobstore GET response.
type BlobObject struct {
	ObjectID string
	Revision string
	Creator  string
	TraceID  string
	Data     []byte
}

// BlobReader fetches one blobstore object by exact key with a hard byte limit.
type BlobReader interface {
	GetBounded(ctx context.Context, objectID string, maxBytes int) (BlobObject, error)
}

// AuthorizedArtifact describes an artifact authorized for resolution in a run.
type AuthorizedArtifact struct {
	ObjectID    string `json:"object_id"`
	TraceID     string `json:"trace_id"`
	ExecutionID string `json:"execution_id,omitempty"`
	StepID      string `json:"step_id,omitempty"`
	Round       int    `json:"round,omitempty"`
}

// Authorizer checks whether objectID is an authorized completed output or attached file of the run.
type Authorizer interface {
	Authorize(ctx context.Context, traceID, executionID, objectID string) (AuthorizedArtifact, bool, error)
}

// ManifestEntry records immutable provenance for one resolved input or bound file.
type ManifestEntry struct {
	Alias       string `json:"alias,omitempty"`
	Source      string `json:"source"`
	ExecutionID string `json:"execution_id,omitempty"`
	Pointer     string `json:"pointer,omitempty"`
	ObjectID    string `json:"object_id"`
	Revision    string `json:"revision,omitempty"`
	SHA256      string `json:"sha256"`
	Kind        string `json:"kind,omitempty"`
	Size        int    `json:"size"`
	Round       int    `json:"round"`
}

// InputManifest records all resolved inputs and bound files for a single invocation.
type InputManifest struct {
	TraceID     string          `json:"trace_id"`
	ExecutionID string          `json:"execution_id,omitempty"`
	StepID      string          `json:"step_id,omitempty"`
	Inputs      []ManifestEntry `json:"inputs"`
	Files       []ManifestEntry `json:"files,omitempty"`
}

// ResolvedInputs holds the ready-to-execute guest inputs, bound files, and immutable manifest.
type ResolvedInputs struct {
	Files    map[string][]byte
	Manifest InputManifest
	Inputs   []sdk.Input
}

// ValidatePointer checks RFC 6901 JSON Pointer syntax (must be empty or start with '/').
func ValidatePointer(ptr string) error {
	if ptr == "" {
		return errors.New("JSON pointer must not be empty")
	}
	if !strings.HasPrefix(ptr, "/") {
		return fmt.Errorf("JSON pointer %q must start with '/'", ptr)
	}
	for i := 0; i < len(ptr); i++ {
		if ptr[i] == '~' {
			if i+1 >= len(ptr) || (ptr[i+1] != '0' && ptr[i+1] != '1') {
				return fmt.Errorf("JSON pointer %q contains invalid escape sequence", ptr)
			}
			i++
		}
	}
	return nil
}

// ValidateCanonicalObjectID rejects traversal, leading/trailing slashes, empty segments, and registry keys.
func ValidateCanonicalObjectID(id string) error {
	if id == "" {
		return errors.New("object ID must not be empty")
	}
	if strings.HasPrefix(id, "/") || strings.HasSuffix(id, "/") || strings.Contains(id, "\\") {
		return fmt.Errorf("invalid object ID %q", id)
	}
	if strings.Contains(id, "\x00") {
		return fmt.Errorf("invalid object ID %q", id)
	}
	parts := strings.Split(id, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return fmt.Errorf("invalid object ID %q: path traversal or empty segment", id)
		}
	}
	// Fail closed on registry namespaces.
	switch parts[0] {
	case "agents", "policies", "skills", "functions":
		return fmt.Errorf("object ID %q points to a registry namespace and is not allowed", id)
	}
	return nil
}

// ResolvePointer evaluates an RFC 6901 JSON Pointer on raw JSON bytes and requires a nonempty string result.
func ResolvePointer(raw []byte, ptr string) (string, error) {
	if err := ValidatePointer(ptr); err != nil {
		return "", err
	}
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(raw)))
	dec.UseNumber()
	var current any
	if err := dec.Decode(&current); err != nil {
		return "", fmt.Errorf("parsing JSON for pointer %q: %w", ptr, err)
	}
	tokens := strings.Split(ptr[1:], "/")
	for _, rawTok := range tokens {
		tok := unescapePointerToken(rawTok)
		switch node := current.(type) {
		case map[string]any:
			next, ok := node[tok]
			if !ok {
				return "", fmt.Errorf("JSON pointer %q: key %q not found", ptr, tok)
			}
			current = next
		case []any:
			if tok == "-" || (len(tok) > 1 && strings.HasPrefix(tok, "0")) {
				return "", fmt.Errorf("JSON pointer %q: invalid array index %q", ptr, tok)
			}
			idx, err := strconv.Atoi(tok)
			if err != nil || idx < 0 || idx >= len(node) {
				return "", fmt.Errorf("JSON pointer %q: array index %q out of bounds", ptr, tok)
			}
			current = node[idx]
		default:
			return "", fmt.Errorf("JSON pointer %q: cannot traverse into %T at %q", ptr, current, tok)
		}
	}
	str, ok := current.(string)
	if !ok {
		return "", fmt.Errorf("JSON pointer %q must resolve to a string, got %T", ptr, current)
	}
	if strings.TrimSpace(str) == "" {
		return "", fmt.Errorf("JSON pointer %q resolved to an empty string", ptr)
	}
	return str, nil
}

func unescapePointerToken(tok string) string {
	// RFC 6901: replace ~1 with / first, then ~0 with ~.
	s := strings.ReplaceAll(tok, "~1", "/")
	return strings.ReplaceAll(s, "~0", "~")
}

// Resolve loads ordered step inputs and resolves all declared FileBindings with authorization and byte caps.
func Resolve(
	ctx context.Context,
	cfg *config.Config,
	reader BlobReader,
	auth Authorizer,
	traceID, executionID, stepID string,
	inputRefs []StepInputRef,
	bindings []FileBinding,
) (ResolvedInputs, error) {
	if len(bindings) > cfg.MaxFileCount {
		return ResolvedInputs{}, fmt.Errorf("file binding count %d exceeds limit %d", len(bindings), cfg.MaxFileCount)
	}
	seenBindingNames := map[string]bool{}
	for _, b := range bindings {
		if strings.TrimSpace(b.Name) == "" {
			return ResolvedInputs{}, errors.New("file binding name must not be empty")
		}
		if seenBindingNames[b.Name] {
			return ResolvedInputs{}, fmt.Errorf("duplicate file binding name %q", b.Name)
		}
		seenBindingNames[b.Name] = true
		if err := ValidatePointer(b.Pointer); err != nil {
			return ResolvedInputs{}, fmt.Errorf("file binding %q: %w", b.Name, err)
		}
	}

	// Deduplicate identical blob reads within one invocation.
	fetched := map[string]BlobObject{}
	fetchOnce := func(objectID string, maxBytes int) (BlobObject, error) {
		if obj, ok := fetched[objectID]; ok {
			if len(obj.Data) > maxBytes {
				return BlobObject{}, fmt.Errorf("artifact %q size %d exceeds limit %d bytes", objectID, len(obj.Data), maxBytes)
			}
			return obj, nil
		}
		obj, err := reader.GetBounded(ctx, objectID, maxBytes)
		if err != nil {
			return BlobObject{}, err
		}
		fetched[objectID] = obj
		return obj, nil
	}

	out := ResolvedInputs{
		Inputs: make([]sdk.Input, 0, len(inputRefs)),
		Files:  make(map[string][]byte, len(bindings)),
		Manifest: InputManifest{
			TraceID:     traceID,
			ExecutionID: executionID,
			StepID:      stepID,
			Inputs:      make([]ManifestEntry, 0, len(inputRefs)),
			Files:       make([]ManifestEntry, 0, len(bindings)),
		},
	}

	var totalBytes int64
	for _, ref := range inputRefs {
		if err := ValidateCanonicalObjectID(ref.Artifact); err != nil {
			return ResolvedInputs{}, fmt.Errorf("input %q: %w", ref.Source, err)
		}
		obj, err := fetchOnce(ref.Artifact, cfg.MaxInputBytes)
		if err != nil {
			return ResolvedInputs{}, fmt.Errorf("loading input %q (%s): %w", ref.Source, ref.Artifact, err)
		}
		totalBytes += int64(len(obj.Data))
		if totalBytes > int64(cfg.MaxTotalInputBytes) {
			return ResolvedInputs{}, fmt.Errorf("total input bytes %d exceeds limit %d", totalBytes, cfg.MaxTotalInputBytes)
		}
		copied := make([]byte, len(obj.Data))
		copy(copied, obj.Data)
		out.Inputs = append(out.Inputs, sdk.Input{
			Source: ref.Source,
			Round:  ref.Round,
			Kind:   ref.Kind,
			Data:   copied,
		})
		out.Manifest.Inputs = append(out.Manifest.Inputs, ManifestEntry{
			Source:      ref.Source,
			ExecutionID: executionID,
			ObjectID:    ref.Artifact,
			Revision:    obj.Revision,
			SHA256:      sha256Hex(obj.Data),
			Kind:        ref.Kind,
			Size:        len(obj.Data),
			Round:       ref.Round,
		})
	}

	for _, b := range bindings {
		matchIdx, err := findDesignatedInput(inputRefs, b.From)
		if err != nil {
			return ResolvedInputs{}, fmt.Errorf("file binding %q: %w", b.Name, err)
		}
		sourceData := out.Inputs[matchIdx].Data
		targetID, err := ResolvePointer(sourceData, b.Pointer)
		if err != nil {
			return ResolvedInputs{}, fmt.Errorf("file binding %q (from %q): %w", b.Name, b.From, err)
		}
		if idErr := ValidateCanonicalObjectID(targetID); idErr != nil {
			return ResolvedInputs{}, fmt.Errorf("file binding %q (from %q, pointer %q): %w", b.Name, b.From, b.Pointer, idErr)
		}
		if auth == nil {
			return ResolvedInputs{}, fmt.Errorf("file binding %q: authorizer is required", b.Name)
		}
		authRec, ok, err := auth.Authorize(ctx, traceID, executionID, targetID)
		if err != nil {
			return ResolvedInputs{}, fmt.Errorf("file binding %q: authorization check failed: %w", b.Name, err)
		}
		if !ok {
			return ResolvedInputs{}, fmt.Errorf("file binding %q: artifact %q is not an authorized output of trace %s", b.Name, targetID, traceID)
		}
		obj, err := fetchOnce(targetID, cfg.MaxFileBytes)
		if err != nil {
			return ResolvedInputs{}, fmt.Errorf("file binding %q (%s): %w", b.Name, targetID, err)
		}
		if obj.TraceID != "" && obj.TraceID != traceID {
			return ResolvedInputs{}, fmt.Errorf("file binding %q: artifact %q belongs to trace %q, not %q", b.Name, targetID, obj.TraceID, traceID)
		}
		totalBytes += int64(len(obj.Data))
		if totalBytes > int64(cfg.MaxTotalInputBytes) {
			return ResolvedInputs{}, fmt.Errorf("file binding %q: total input bytes %d exceeds limit %d", b.Name, totalBytes, cfg.MaxTotalInputBytes)
		}
		copied := make([]byte, len(obj.Data))
		copy(copied, obj.Data)
		out.Files[b.Name] = copied
		out.Manifest.Files = append(out.Manifest.Files, ManifestEntry{
			Alias:       b.Name,
			Source:      b.From,
			ExecutionID: authRec.ExecutionID,
			Pointer:     b.Pointer,
			ObjectID:    targetID,
			Revision:    obj.Revision,
			SHA256:      sha256Hex(obj.Data),
			Size:        len(obj.Data),
			Round:       inputRefs[matchIdx].Round,
		})
	}

	return out, nil
}

func findDesignatedInput(refs []StepInputRef, from string) (int, error) {
	// Prefer highest round for the matching source; if multiple entries share the highest round, fail as ambiguous.
	bestIdx := -1
	bestRound := -1
	ambiguous := false
	for i, ref := range refs {
		if ref.Source != from {
			continue
		}
		if ref.Kind != "" {
			continue
		}
		if ref.Round > bestRound {
			bestRound = ref.Round
			bestIdx = i
			ambiguous = false
		} else if ref.Round == bestRound {
			ambiguous = true
		}
	}
	if bestIdx < 0 {
		return -1, fmt.Errorf("predecessor %q not found in inputs", from)
	}
	if ambiguous {
		return -1, fmt.Errorf("predecessor %q has ambiguous inputs in round %d", from, bestRound)
	}
	return bestIdx, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
