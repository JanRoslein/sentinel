// Package embed is the HTTP client for the Python OpenCLIP embedding service
// (pgvector-backed per-case search; contract in docs/API.md).
package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MaxConcurrent bounds in-flight requests to the Python service. The handler layer uses it
// as its fan-out semaphore; NewClient sizes keep-alive pooling to match, so a saturated
// load never re-dials connections.
const MaxConcurrent = 32

// Per-operation deadlines: a search is one forward pass; indexing adds decode + persist.
// They cap how long one upstream call can hold a goroutine (the client-level timeout below
// remains as an absolute backstop).
const (
	searchDeadline = 10 * time.Second
	indexDeadline  = 60 * time.Second
)

// maxEmbedResponseBytes caps how much of the embedder's JSON response we read. Full-scan
// exports ask for k = the case's whole indexed count (up to exportCap 20000), whose response
// body runs to many MB once captions are included — a small cap would silently truncate it and
// fail JSON decoding with "unexpected end of JSON input".
const maxEmbedResponseBytes = 64 << 20 // 64 MiB

// Circuit breaker: after breakerThreshold consecutive failures, fail fast for
// breakerCooldown without touching the network. Without it a dead embedder holds one
// goroutine per request for the full timeout — under load that is an OOM path.
const (
	breakerThreshold = 3
	breakerCooldown  = 2 * time.Second
)

// Result is one hit from the embedding service.
type Result struct {
	ID      string  `json:"id"`
	Score   float64 `json:"score"`
	Caption string  `json:"caption"`
	CaseID  string  `json:"case_id,omitempty"` // owning case — set by the API layer (multi-case fan-out)
}

// Client talks to the Python service over plain HTTP with raw binary image bodies.
type Client struct {
	baseURL string
	http    *http.Client

	mu          sync.Mutex
	failures    int
	openedUntil time.Time
}

func NewClient(baseURL string) *Client {
	return &Client{
		baseURL: baseURL,
		http: &http.Client{
			Timeout: 120 * time.Second, // absolute backstop; per-op deadlines are tighter
			Transport: &http.Transport{
				// The zero-value Transport keeps only 2 idle keep-alive conns per host —
				// under concurrency that means constant re-dialing against one upstream.
				MaxIdleConnsPerHost: MaxConcurrent,
			},
		},
	}
}

// enc percent-encodes a query value (spaces as %20, matching the contract's style).
func enc(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }

// breakerOpen reports whether the circuit is currently open (fail fast, no network call).
func (c *Client) breakerOpen() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Before(c.openedUntil)
}

// recordResult feeds the breaker: success resets it; breakerThreshold consecutive
// failures opens it for breakerCooldown.
func (c *Client) recordResult(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		c.failures = 0
		c.openedUntil = time.Time{}
		return
	}
	c.failures++
	if c.failures >= breakerThreshold {
		c.openedUntil = time.Now().Add(breakerCooldown)
		c.failures = 0
	}
}

// IndexImage posts raw image bytes for a case; `id` may be empty (Python then generates one).
func (c *Client) IndexImage(ctx context.Context, caseID, id string, data []byte, caption string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, indexDeadline)
	defer cancel()
	u := c.baseURL + "/v1/index?case=" + enc(caseID)
	if id != "" {
		u += "&id=" + enc(id)
	}
	if caption != "" {
		u += "&caption=" + enc(caption)
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := c.do(ctx, http.MethodPost, u, "application/octet-stream", data, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

func (c *Client) SearchText(ctx context.Context, caseID, q string, k int) ([]Result, error) {
	ctx, cancel := context.WithTimeout(ctx, searchDeadline)
	defer cancel()
	var out struct {
		Results []Result `json:"results"`
	}
	u := c.baseURL + "/v1/search/text?case=" + enc(caseID) + "&q=" + enc(q) + "&k=" + strconv.Itoa(k)
	if err := c.do(ctx, http.MethodPost, u, "", nil, &out); err != nil {
		return nil, err
	}
	return out.Results, nil
}

func (c *Client) SearchImage(ctx context.Context, caseID string, data []byte, k int) ([]Result, error) {
	ctx, cancel := context.WithTimeout(ctx, searchDeadline)
	defer cancel()
	var out struct {
		Results []Result `json:"results"`
	}
	u := c.baseURL + "/v1/search/image?case=" + enc(caseID) + "&k=" + strconv.Itoa(k)
	if err := c.do(ctx, http.MethodPost, u, "application/octet-stream", data, &out); err != nil {
		return nil, err
	}
	return out.Results, nil
}

// DeleteCase removes all of a case's vectors from Postgres on the Python side.
func (c *Client) DeleteCase(ctx context.Context, caseID string) error {
	ctx, cancel := context.WithTimeout(ctx, searchDeadline)
	defer cancel()
	u := c.baseURL + "/v1/delete-case?case=" + enc(caseID)
	return c.do(ctx, http.MethodPost, u, "", nil, nil)
}

// Healthz returns nil iff the Python service answers /healthz with 2xx. The caller's
// context (main.go uses a 2s probe timeout) bounds it — no extra deadline here.
func (c *Client) Healthz(ctx context.Context) error {
	var out struct {
		Status string `json:"status"`
	}
	return c.do(ctx, http.MethodGet, c.baseURL+"/healthz", "", nil, &out)
}

// ServiceError is a non-2xx response from the Python service (or an open circuit).
type ServiceError struct {
	Status int
	Body   string
}

func (e *ServiceError) Error() string {
	return fmt.Sprintf("embedder returned %d: %s", e.Status, e.Body)
}

func (c *Client) do(ctx context.Context, method, u, contentType string, body []byte, out any) error {
	if c.breakerOpen() {
		return &ServiceError{Status: http.StatusServiceUnavailable, Body: "embedder circuit breaker open"}
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.recordResult(err)
		return fmt.Errorf("embedder request failed: %w", err)
	}
	defer resp.Body.Close()
	data, rerr := io.ReadAll(io.LimitReader(resp.Body, maxEmbedResponseBytes))
	if rerr != nil {
		c.recordResult(rerr)
		return fmt.Errorf("embedder response read failed: %w", rerr)
	}
	var resultErr error
	switch {
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		resultErr = &ServiceError{Status: resp.StatusCode, Body: string(data)}
	case out != nil && len(data) > 0:
		if err := json.Unmarshal(data, out); err != nil {
			resultErr = fmt.Errorf("bad embedder response: %w", err)
		}
	}
	c.recordResult(resultErr)
	return resultErr
}
