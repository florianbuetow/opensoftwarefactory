package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// newUpstream creates the transport selected by a validated Connection.
func newUpstream(c *Connection, runtime *resolvedRuntimeConfig) (upstream, error) {
	switch c.Transport {
	case "streamable-http":
		u, err := url.Parse(c.URL)
		if err != nil {
			return nil, err
		}
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return nil, fmt.Errorf("default HTTP transport is %T, not *http.Transport", http.DefaultTransport)
		}
		transport := base.Clone()
		return &httpUpstream{
			url:       u.String(),
			headers:   resolvedHeaders(c),
			client:    &http.Client{Transport: otelhttp.NewTransport(transport), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
			transport: transport,
		}, nil
	case "stdio":
		return &stdioUpstream{
			connection:       *c,
			maxMessageBytes:  runtime.MaxStdioMessageBytes,
			maxResponseBytes: runtime.MaxResponseBytes,
			cancelTimeout:    runtime.StdioCancelTimeout,
			stopTimeout:      runtime.StdioStopTimeout,
		}, nil
	default:
		return nil, fmt.Errorf("unknown MCP transport %q", c.Transport)
	}
}

// httpUpstream intentionally leaves the response body untouched. Callers that
// filter a JSON-RPC result can consume and replace it; normal JSON and SSE
// responses retain the upstream body's incremental behavior.
type httpUpstream struct {
	client    *http.Client
	transport *http.Transport
	headers   map[string]string
	url       string
}

// resolvedHeaders returns the configured headers with the API token in place of its placeholder.
func resolvedHeaders(c *Connection) map[string]string {
	out := make(map[string]string, len(c.Headers))
	for k, v := range c.Headers {
		out[k] = strings.ReplaceAll(v, apiTokenPlaceholder, c.APIToken)
	}
	return out
}

// header returns the request headers with the configured headers set over them.
func (u *httpUpstream) header(headers http.Header) http.Header {
	h := headers.Clone()
	if h == nil {
		h = http.Header{}
	}
	for k, v := range u.headers {
		h.Set(k, v)
	}
	return h
}

func (u *httpUpstream) RoundTrip(ctx context.Context, body []byte, headers http.Header) (*http.Response, error) {
	// Upstream URL is operator-configured in mcpconfig.json.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = u.header(headers)
	return u.client.Do(req)
}

func (u *httpUpstream) Delete(ctx context.Context, headers http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u.url, http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header = u.header(headers)
	return u.client.Do(req)
}

func (u *httpUpstream) Close() error {
	u.transport.CloseIdleConnections()
	return nil
}
