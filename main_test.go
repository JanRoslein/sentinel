package main

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestGzipFraming: a gzipped response must never carry the RAW body's Content-Length.
// c.Data/c.JSON stamp the header with the uncompressed length before our middleware
// compresses; when the compressed stream outgrows gin's 4 KiB buffer, headers flush
// mid-stream with that stale value. Chrome rejects such responses ("Failed to fetch");
// curl tolerates them — which is why every curl-based gate passed while a real browser
// got a broken document.
func TestGzipFraming(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(gzipMiddleware())

	// Incompressible payload, well above gin's 4 KiB response buffer: the compressed
	// stream flushes mid-handler while any stale Content-Length is still in the map.
	big := make([]byte, 27000)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	r.GET("/big", func(c *gin.Context) { c.Data(http.StatusOK, "text/html; charset=utf-8", big) })
	r.GET("/small", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"status": "ok"}) })

	for _, tc := range []struct {
		path    string
		wantRaw int
	}{{"/big", len(big)}, {"/small", len(`{"status":"ok"}`)}} {
		req := httptest.NewRequest("GET", tc.path, nil)
		req.Header.Set("Accept-Encoding", "gzip, deflate, br")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		body := w.Body.Bytes()
		if ce := w.Header().Get("Content-Encoding"); !strings.Contains(ce, "gzip") {
			t.Fatalf("%s: want Content-Encoding gzip, got %q", tc.path, ce)
		}
		if cl := w.Header().Get("Content-Length"); cl != "" && cl != strconv.Itoa(len(body)) {
			t.Errorf("%s: Content-Length=%s but wire body is %d bytes (raw-length leak)", tc.path, cl, len(body))
		}
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("%s: gunzip: %v", tc.path, err)
		}
		raw, err := io.ReadAll(zr)
		if err != nil {
			t.Fatalf("%s: read gzipped body: %v", tc.path, err)
		}
		if len(raw) != tc.wantRaw {
			t.Errorf("%s: gunzipped %d bytes, want %d", tc.path, len(raw), tc.wantRaw)
		}
	}
}
