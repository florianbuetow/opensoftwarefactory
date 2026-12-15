package main

import (
	"crypto/subtle"
	"net/http"
	"path"
	"strings"
)

const (
	skillNamespace    = "skills"
	headerRegistryKey = "X-Factory-Registry-Key"
)

func isProtectedRegistryID(id string) bool {
	namespace, _, _ := strings.Cut(id, "/")
	switch namespace {
	case "agents", "policies", skillNamespace:
		return true
	default:
		return false
	}
}

func hasValidRegistryKey(r *http.Request, key string) bool {
	return key != "" && subtle.ConstantTimeCompare([]byte(key), []byte(r.Header.Get(headerRegistryKey))) == 1
}

// Registry files are private even when the caller can read workflow artifacts.
func protectRegistryFiles(next http.Handler, key string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clean := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		operation, id, _ := strings.Cut(clean, "/")
		if (operation == "blobs" || operation == "meta" || operation == "list") && isProtectedRegistryID(id) {
			if !hasValidRegistryKey(r, key) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
