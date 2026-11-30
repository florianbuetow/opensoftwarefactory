package main

import (
	"encoding/hex"
	"fmt"

	"github.com/google/uuid"
)

// newRunID returns the trace ID of a new run: a version 7 UUID formatted as 32 lowercase
// hexadecimal characters without hyphens, matching OpenTelemetry's 128-bit trace_id wire
// format directly. Every run gets its ID here and nowhere else, so an ID is never derived
// from what started the run and never given to a second run.
func newRunID() (string, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return "", fmt.Errorf("generating a trace id: %w", err)
	}
	return hex.EncodeToString(id[:]), nil
}

// isTraceID reports whether s is a canonical 32-character lowercase hexadecimal trace ID.
func isTraceID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
