// Package store implements blobstore and Kubernetes Secret persistence for connector instances.
package store

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

import "opensoftwarefactory/integrations/internal/domain"

const serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// HTTPBlobStore reads and writes JSON objects in blobstore over HTTP with conditional ETags.
type HTTPBlobStore struct {
	http     *http.Client
	base     string
	maxBytes int64
}

// NewHTTPBlobStore constructs an HTTPBlobStore pointing at baseURL.
func NewHTTPBlobStore(baseURL string, client *http.Client, maxBytes int64) *HTTPBlobStore {
	return &HTTPBlobStore{base: strings.TrimRight(baseURL, "/"), http: client, maxBytes: maxBytes}
}

func closeAfter(err error, c io.Closer) error {
	if closeErr := c.Close(); closeErr != nil {
		return errors.Join(err, closeErr)
	}
	return err
}

func (b *HTTPBlobStore) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	u, err := url.Parse(b.base)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	req.URL.Path = strings.TrimRight(u.Path, "/") + path
	return req, nil
}

// GetWithRevision fetches an object and its ETag revision from blobstore.
func (b *HTTPBlobStore) GetWithRevision(ctx context.Context, id string) (data []byte, revision string, err error) {
	req, err := b.newRequest(ctx, http.MethodGet, "/blobs/"+id, http.NoBody)
	if err != nil {
		return nil, "", err
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("blobstore unavailable: %w", err)
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, "", domain.ErrNotFound
	}
	if resp.StatusCode/100 != 2 {
		return nil, "", fmt.Errorf("reading %s from blobstore: %s", id, resp.Status)
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, b.maxBytes))
	if err != nil {
		return nil, "", err
	}
	return data, strings.Trim(resp.Header.Get("ETag"), `"`), nil
}

// PutIfAbsent creates an object only when absent.
func (b *HTTPBlobStore) PutIfAbsent(ctx context.Context, id string, data []byte, creator string) (string, error) {
	return b.putConditional(ctx, id, data, creator, "If-None-Match", "*")
}

// PutIfMatch replaces an object only when revision matches its ETag.
func (b *HTTPBlobStore) PutIfMatch(ctx context.Context, id string, data []byte, creator, revision string) (string, error) {
	if revision == "" || strings.ContainsAny(revision, "\"\r\n") {
		return "", errors.New("invalid revision")
	}
	return b.putConditional(ctx, id, data, creator, "If-Match", `"`+revision+`"`)
}

func (b *HTTPBlobStore) putConditional(ctx context.Context, id string, data []byte, creator, header, value string) (string, error) {
	req, err := b.newRequest(ctx, http.MethodPut, "/blobs/"+id, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Creator", creator)
	req.Header.Set(header, value)
	resp, err := b.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("blobstore unavailable: %w", err)
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode == http.StatusPreconditionFailed {
		return "", domain.ErrPreconditionFailed
	}
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("writing %s to blobstore: %s", id, resp.Status)
	}
	return strings.Trim(resp.Header.Get("ETag"), `"`), nil
}

// PutJSON marshals and writes an unguarded JSON object (used for cursor snapshots).
func (b *HTTPBlobStore) PutJSON(ctx context.Context, id string, value any, creator string) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	req, err := b.newRequest(ctx, http.MethodPut, "/blobs/"+id, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Creator", creator)
	resp, err := b.http.Do(req)
	if err != nil {
		return fmt.Errorf("blobstore unavailable: %w", err)
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("writing %s to blobstore: %s", id, resp.Status)
	}
	return nil
}

// List returns the object IDs under prefix.
func (b *HTTPBlobStore) List(ctx context.Context, prefix string) ([]string, error) {
	req, err := b.newRequest(ctx, http.MethodGet, "/list/"+prefix, http.NoBody)
	if err != nil {
		return nil, err
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("blobstore unavailable: %w", err)
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("listing %s in blobstore: %s", prefix, resp.Status)
	}
	var listing struct {
		Objects []struct {
			ID string `json:"id"`
		} `json:"objects"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, b.maxBytes)).Decode(&listing); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(listing.Objects))
	for _, o := range listing.Objects {
		ids = append(ids, o.ID)
	}
	return ids, nil
}

// Delete removes an object from blobstore, treating 404 as already deleted.
func (b *HTTPBlobStore) Delete(ctx context.Context, id string) error {
	req, err := b.newRequest(ctx, http.MethodDelete, "/blobs/"+id, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return fmt.Errorf("blobstore unavailable: %w", err)
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("deleting %s from blobstore: %s", id, resp.Status)
	}
	return nil
}

// KubeSecretStore manages per-instance Kubernetes Secrets in one namespace.
type KubeSecretStore struct {
	http             *http.Client
	baseURL          *url.URL
	namespace        string
	tokenFile        string
	maxResponseBytes int64
}

// NewKubeSecretStore builds a Kubernetes Secret store using the pod's service account CA when present.
func NewKubeSecretStore(base, namespace, tokenFile string, timeout time.Duration, maxResponseBytes int64) (*KubeSecretStore, error) {
	parsed, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("invalid Kubernetes API URL %q", base)
	}
	if timeout <= 0 {
		return nil, errors.New("kubernetes API timeout must be positive")
	}
	if maxResponseBytes <= 0 {
		return nil, errors.New("kubernetes API max response bytes must be positive")
	}
	defaultTransport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, fmt.Errorf("unexpected default HTTP transport %T", http.DefaultTransport)
	}
	tr := defaultTransport.Clone()
	if ca, readErr := os.ReadFile(serviceAccountDir + "/ca.crt"); readErr == nil {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(ca) {
			return nil, errors.New("service account ca.crt holds no certificate")
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &KubeSecretStore{
		baseURL:          parsed,
		namespace:        namespace,
		tokenFile:        tokenFile,
		maxResponseBytes: maxResponseBytes,
		http:             &http.Client{Timeout: timeout, Transport: tr},
	}, nil
}

func (k *KubeSecretStore) secretsPath(name string) string {
	base := "/api/v1/namespaces/" + url.PathEscape(k.namespace) + "/secrets"
	if name == "" {
		return base
	}
	return base + "/" + url.PathEscape(name)
}

func readTokenFile(path string) (data []byte, err error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { err = closeAfter(err, root) }()
	return root.ReadFile(filepath.Base(path))
}

func (k *KubeSecretStore) do(ctx context.Context, method, path string, in, out any) (code int, err error) {
	var encoded []byte
	if in != nil {
		encoded, err = json.Marshal(in)
		if err != nil {
			return 0, err
		}
	}
	u := *k.baseURL
	u.Path = strings.TrimRight(u.Path, "/") + path
	var body io.Reader = http.NoBody
	if encoded != nil {
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return 0, err
	}
	tokenBytes, err := readTokenFile(k.tokenFile)
	if err != nil {
		return 0, fmt.Errorf("reading Kubernetes service account token: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tokenBytes)))
	req.Header.Set("Accept", "application/json")
	if encoded != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := k.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { err = closeAfter(err, resp.Body) }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, k.maxResponseBytes))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return resp.StatusCode, domain.ErrNotFound
	}
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, fmt.Errorf("kubernetes API %s %s: %d %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

// ApplySecret creates or replaces a Kubernetes Secret holding stringData.
func (k *KubeSecretStore) ApplySecret(ctx context.Context, name string, labels, data map[string]string) error {
	payload := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"name": name, "namespace": k.namespace, "labels": labels},
		"type":       "Opaque",
		"stringData": data,
	}
	code, err := k.do(ctx, http.MethodPut, k.secretsPath(name), payload, nil)
	if errors.Is(err, domain.ErrNotFound) || code == http.StatusNotFound {
		_, err = k.do(ctx, http.MethodPost, k.secretsPath(""), payload, nil)
	}
	return err
}

// Secret reads and base64-decodes a Kubernetes Secret's data map.
func (k *KubeSecretStore) Secret(ctx context.Context, name string) (map[string]string, error) {
	var raw struct {
		Data map[string]string `json:"data"`
	}
	if _, err := k.do(ctx, http.MethodGet, k.secretsPath(name), nil, &raw); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(raw.Data))
	for key, val := range raw.Data {
		decoded, err := base64.StdEncoding.DecodeString(val)
		if err != nil {
			return nil, fmt.Errorf("decoding secret key %q: %w", key, err)
		}
		out[key] = string(decoded)
	}
	return out, nil
}

// DeleteSecret removes a Secret, ignoring 404.
func (k *KubeSecretStore) DeleteSecret(ctx context.Context, name string) error {
	_, err := k.do(ctx, http.MethodDelete, k.secretsPath(name), nil, nil)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	return err
}
