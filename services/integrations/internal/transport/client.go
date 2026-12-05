// Package transport provides one shared HTTP/GraphQL client with strict timeouts,
// redirect refusal, bounded reads, 429 backoff handling, and secret scrubbing.
package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client executes outbound HTTP requests for all connector adapters.
type Client struct {
	http             *http.Client
	maxResponseBytes int64
}

// NewClient creates a Client that refuses HTTP redirects and enforces maxResponseBytes.
func NewClient(base *http.Client, timeout time.Duration, maxResponseBytes int64) *Client {
	c := &http.Client{Timeout: timeout}
	if base != nil {
		cp := *base
		cp.Timeout = timeout
		c = &cp
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &Client{http: c, maxResponseBytes: maxResponseBytes}
}

// HTTPClient exposes the configured underlying *http.Client for streaming proxies and WebSocket dials.
func (c *Client) HTTPClient() *http.Client {
	return c.http
}

// MaxResponseBytes returns the configured upper bound on response body reads.
func (c *Client) MaxResponseBytes() int64 {
	return c.maxResponseBytes
}

// ValidateHTTPURL verifies raw is an http or https URL with a host and no whitespace/control bytes.
func ValidateHTTPURL(raw string) (*url.URL, error) {
	u, err := url.ParseRequestURI(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.Fragment != "" {
		return nil, errors.New("must be an http or https URL without a fragment")
	}
	return u, nil
}

// Scrub replaces every secret value in text with [REDACTED].
func Scrub(text string, secrets ...string) string {
	out := text
	for _, s := range secrets {
		if s != "" {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
	}
	return out
}

// Response captures a bounded HTTP response.
type Response struct {
	Headers    http.Header
	Body       []byte
	StatusCode int
}

// Do executes one HTTP request, retrying once on 429 if Retry-After fits within ctx.
func (c *Client) Do(ctx context.Context, method, rawURL string, headers map[string]string, body []byte, secrets ...string) (Response, error) {
	if _, err := ValidateHTTPURL(rawURL); err != nil {
		return Response{}, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		var reader io.Reader = http.NoBody
		if len(body) > 0 {
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
		if err != nil {
			return Response{}, errors.New(Scrub(err.Error(), secrets...))
		}
		for k, v := range headers {
			if k != "" && v != "" {
				req.Header.Set(k, v)
			}
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return Response{}, errors.New(Scrub(err.Error(), secrets...))
		}
		res, readErr := c.readBounded(resp, secrets...)
		if closeErr := resp.Body.Close(); closeErr != nil && readErr == nil {
			readErr = closeErr
		}
		if readErr != nil {
			return Response{}, readErr
		}
		if res.StatusCode >= 300 && res.StatusCode < 400 {
			return Response{}, fmt.Errorf("unexpected HTTP redirect (%d)", res.StatusCode)
		}
		if res.StatusCode == http.StatusTooManyRequests && attempt == 0 {
			delay := parseRetryAfter(res.Headers.Get("Retry-After"), c.http.Timeout)
			if err := sleepWithContext(ctx, delay); err != nil {
				return Response{}, err
			}
			continue
		}
		return res, nil
	}
	return Response{}, errors.New("request retry exhausted")
}

func (c *Client) readBounded(resp *http.Response, secrets ...string) (Response, error) {
	if c.maxResponseBytes <= 0 {
		return Response{}, errors.New("max_response_bytes must be positive")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, c.maxResponseBytes+1))
	if err != nil {
		return Response{}, errors.New(Scrub(err.Error(), secrets...))
	}
	if int64(len(data)) > c.maxResponseBytes {
		return Response{}, fmt.Errorf("response body exceeded %d bytes", c.maxResponseBytes)
	}
	return Response{StatusCode: resp.StatusCode, Headers: resp.Header.Clone(), Body: data}, nil
}

// DoJSON encodes reqBody (when non-nil), performs the request, checks for 2xx, and decodes JSON into out (when non-nil).
func (c *Client) DoJSON(ctx context.Context, method, rawURL string, headers map[string]string, reqBody, out any, secrets ...string) (int, error) {
	var encoded []byte
	if reqBody != nil {
		var err error
		encoded, err = json.Marshal(reqBody)
		if err != nil {
			return 0, err
		}
		if headers == nil {
			headers = map[string]string{}
		}
		if _, ok := headers["Content-Type"]; !ok {
			headers["Content-Type"] = "application/json"
		}
	}
	res, err := c.Do(ctx, method, rawURL, headers, encoded, secrets...)
	if err != nil {
		return 0, err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		msg := strings.TrimSpace(Scrub(string(res.Body), secrets...))
		if len(msg) > 512 {
			msg = msg[:512]
		}
		return res.StatusCode, fmt.Errorf("HTTP %d: %s", res.StatusCode, msg)
	}
	if out != nil && len(res.Body) > 0 {
		if err := json.Unmarshal(res.Body, out); err != nil {
			return res.StatusCode, fmt.Errorf("decoding response JSON: %w", err)
		}
	}
	return res.StatusCode, nil
}

// DoGraphQL posts a GraphQL query/variables payload and checks for top-level GraphQL errors.
func (c *Client) DoGraphQL(ctx context.Context, rawURL string, headers map[string]string, query string, variables map[string]any, out any, secrets ...string) error {
	var envelope struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	payload := map[string]any{"query": query}
	if variables != nil {
		payload["variables"] = variables
	}
	if _, err := c.DoJSON(ctx, http.MethodPost, rawURL, headers, payload, &envelope, secrets...); err != nil {
		return err
	}
	if len(envelope.Errors) > 0 {
		return errors.New(Scrub(envelope.Errors[0].Message, secrets...))
	}
	if out != nil && len(envelope.Data) > 0 {
		if err := json.Unmarshal(envelope.Data, out); err != nil {
			return fmt.Errorf("decoding GraphQL data: %w", err)
		}
	}
	return nil
}

func parseRetryAfter(raw string, maxWait time.Duration) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || secs <= 0 {
		return time.Second
	}
	d := time.Duration(secs) * time.Second
	if maxWait > 0 && d > maxWait {
		return maxWait
	}
	return d
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
