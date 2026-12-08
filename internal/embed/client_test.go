package embed

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIndexImageSendsRawBodyAndParams(t *testing.T) {
	var gotBody []byte
	var gotQ url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		gotQ = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"abc123"}`)
	}))
	defer srv.Close()

	c := NewClient(srv.URL)
	id, err := c.IndexImage(context.Background(), "case-1", "vec-id-9", []byte("IMGDATA"), "a cat")
	if err != nil {
		t.Fatal(err)
	}
	if id != "abc123" {
		t.Fatalf("id = %q", id)
	}
	if string(gotBody) != "IMGDATA" {
		t.Fatalf("body = %q, want raw bytes passthrough", gotBody)
	}
	if gotQ.Get("case") != "case-1" || gotQ.Get("id") != "vec-id-9" || gotQ.Get("caption") != "a cat" {
		t.Fatalf("query = %v", gotQ)
	}
}

func TestIndexImageOmitsEmptyID(t *testing.T) {
	var gotQ url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQ = r.URL.Query()
		io.WriteString(w, `{"id":"gen-1"}`)
	}))
	defer srv.Close()

	if _, err := NewClient(srv.URL).IndexImage(context.Background(), "c", "", []byte("x"), ""); err != nil {
		t.Fatal(err)
	}
	if gotQ.Get("case") != "c" || gotQ.Has("id") || gotQ.Has("caption") {
		t.Fatalf("query = %v", gotQ)
	}
}

func TestSearchTextBuildsURLAndDecodesResults(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/search/text" {
			t.Errorf("path = %q", r.URL.Path)
		}
		q := r.URL.Query()
		if q.Get("case") != "cA" || q.Get("q") != "a cat" || q.Get("k") != "5" {
			t.Errorf("query = %v", q)
		}
		io.WriteString(w, `{"results":[{"id":"r1","score":0.9,"caption":"c"}]}`)
	}))
	defer srv.Close()

	res, err := NewClient(srv.URL).SearchText(context.Background(), "cA", "a cat", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].ID != "r1" || res[0].Score != 0.9 || res[0].Caption != "c" {
		t.Fatalf("results = %+v", res)
	}
}

func TestSearchImageSendsRawBody(t *testing.T) {
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		if r.URL.Query().Get("case") != "cB" || r.URL.Query().Get("k") != "3" {
			t.Errorf("query = %v", r.URL.Query())
		}
		io.WriteString(w, `{"results":[]}`)
	}))
	defer srv.Close()

	if _, err := NewClient(srv.URL).SearchImage(context.Background(), "cB", []byte("PIXELS"), 3); err != nil {
		t.Fatal(err)
	}
	if string(gotBody) != "PIXELS" {
		t.Fatalf("body = %q", gotBody)
	}
}

// TestSearchTextReadsFullResponseBody is a regression test: the client used to cap responses
// at 1 MiB (io.LimitReader(resp.Body, 1<<20)), which silently truncated large payloads — e.g.
// the full-scan export response for k=15539 images (~1.2 MB of JSON) — and failed JSON decoding
// with "unexpected end of JSON input". The server now streams the full body up to
// maxEmbedResponseBytes; this test serves a response larger than the old cap and requires a
// clean decode.
func TestSearchTextReadsFullResponseBody(t *testing.T) {
	const n = 6000 // each result carries a ~150-char caption → ~1.3 MB body, above the old 1 MiB cap
	var sb strings.Builder
	sb.WriteString(`{"results":[`)
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, `{"id":"r%d","score":0.5,"caption":"%s"}`, i, strings.Repeat("c", 150))
	}
	sb.WriteString(`]}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, sb.String())
	}))
	defer srv.Close()

	res, err := NewClient(srv.URL).SearchText(context.Background(), "c", "q", n)
	if err != nil {
		t.Fatalf("SearchText failed on >1MiB response: %v", err)
	}
	if len(res) != n {
		t.Fatalf("len(res) = %d, want %d", len(res), n)
	}
}

func TestDeleteCaseSendsCaseParam(t *testing.T) {
	var gotPath string
	var gotQ url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQ = r.URL.Query()
		io.WriteString(w, `{"deleted":true}`)
	}))
	defer srv.Close()

	if err := NewClient(srv.URL).DeleteCase(context.Background(), "doomed-case"); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/delete-case" || gotQ.Get("case") != "doomed-case" {
		t.Fatalf("path=%q query=%v", gotPath, gotQ)
	}
}

func TestServiceErrorSurfacesStatusAndBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"detail":"undecodable image: x"}`)
	}))
	defer srv.Close()

	_, err := NewClient(srv.URL).IndexImage(context.Background(), "c", "", []byte("x"), "")
	var se *ServiceError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *ServiceError", err)
	}
	if se.Status != 400 || !contains(se.Body, "undecodable") {
		t.Fatalf("se = %+v", se)
	}
}

func TestCircuitBreakerOpensAfterConsecutiveFailures(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"detail":"boom"}`)
	}))
	defer srv.Close()

	c := NewClient(srv.URL)
	for i := 0; i < breakerThreshold; i++ {
		_, err := c.SearchText(context.Background(), "c", "q", 1)
		var se *ServiceError
		if !errors.As(err, &se) || se.Status != http.StatusInternalServerError {
			t.Fatalf("call %d: err = %v, want ServiceError{500}", i+1, err)
		}
	}

	before := atomic.LoadInt32(&hits)
	_, err := c.SearchText(context.Background(), "c", "q", 1) // breaker is open now
	var se *ServiceError
	if !errors.As(err, &se) || se.Status != http.StatusServiceUnavailable {
		t.Fatalf("breaker call: err = %v, want ServiceError{503}", err)
	}
	if got := atomic.LoadInt32(&hits); got != before {
		t.Fatalf("breaker did not short-circuit: server hit %d more time(s)", got-before)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
