// Command clip_api is Sentinel's API + web server (contract: docs/API.md).
package main

import (
	"compress/gzip"
	"context"
	"embed"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"

	"clip_api/internal/api"
	emb "clip_api/internal/embed"
	"clip_api/internal/store"
)

// webFS holds the entire local frontend (Bootstrap, fonts, app code — no CDN anywhere).
//
//go:embed web
var webFS embed.FS

func main() {
	port := envOr("PORT", "8080")
	embedderURL := envOr("EMBEDDER_URL", "http://127.0.0.1:8001")
	dataDir := envOr("DATA_DIR", "./data")
	dbURL := envOr("DATABASE_URL", "postgres://sentinel:sentinel@127.0.0.1:5432/sentinel?sslmode=disable")

	if err := os.MkdirAll(filepath.Join(dataDir, "cases"), 0o755); err != nil { // image files still live on disk
		log.Fatalf("create data dir: %v", err)
	}
	st, err := store.Open(dbURL)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer st.Close()

	client := emb.NewClient(embedderURL)
	h := api.NewHandler(st, client, dataDir)
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	// Route on the escaped path so encoded slashes (%2F) stay inside one segment: traversal
	// payloads like /api/v1/cases/..%2Fetc/images then reach requireValidCaseID and get a
	// clean 400 instead of falling through to NoRoute.
	r.UseRawPath = true
	// Multipart parsing keeps at most 16 MiB per request in memory; larger uploads spill
	// to temp disk (the handler's own LimitReader still caps the file at maxUploadBytes, 64 MiB).
	r.MaxMultipartMemory = 16 << 20
	r.Use(gin.Logger(), gin.Recovery())
	// Strict CSP: everything is same-origin (embedded frontend, no CDN), images may be
	// data:/blob: URLs from the lightbox. Requires zero inline styles/scripts in index.html.
	r.Use(func(c *gin.Context) {
		c.Header("Content-Security-Policy",
			"default-src 'self'; img-src 'self' data: blob:; style-src 'self'; script-src 'self'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'")
		c.Next()
	})
	// gzip JSON responses for clients that accept it; raw image bytes and ZIP downloads
	// are excluded — already binary/compressed.
	r.Use(gzipMiddleware())

	// healthz reports this process and its two dependencies (public — used by docker/compose).
	r.GET("/healthz", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
		defer cancel()
		status := "up"
		if err := client.Healthz(ctx); err != nil {
			status = "down"
		}
		dbStatus := "up"
		if err := st.Ping(ctx); err != nil {
			dbStatus = "down"
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok", "embedder": status, "db": dbStatus})
	})

	h.Register(r)

	// Local frontend (single page). All assets come from the embedded FS — no CDN.
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		log.Fatalf("web assets: %v", err)
	}
	static := http.FileServer(http.FS(sub))
	cache := gin.WrapH(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		p := req.URL.Path
		if strings.HasPrefix(p, "/vendor/") || strings.HasPrefix(p, "/fonts/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable") // vendored libs + fonts never change within a build
		} else if p == "/" {
			w.Header().Set("Cache-Control", "no-cache")
		}
		static.ServeHTTP(w, req)
	}))
	r.GET("/", func(c *gin.Context) { // serve index.html directly — FileServer would 301 /index.html -> / (loop)
		c.Header("Cache-Control", "no-cache")
		data, rerr := webFS.ReadFile("web/index.html")
		if rerr != nil {
			c.Status(http.StatusInternalServerError)
			return
		}
		c.Data(http.StatusOK, "text/html; charset=utf-8", data)
	})
	r.NoRoute(cache)

	srv := &http.Server{Addr: ":" + port, Handler: r}
	go func() {
		log.Printf("sentinel api listening on :%s (embedder=%s data=%s)", port, embedderURL, dataDir)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	log.Println("shutdown complete")
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// gzipMiddleware compresses responses for clients that accept gzip. Under
// /api/v1/cases/ only raw image bytes (/file) and ZIP downloads (/download) are
// excluded — they are already binary/compressed; case JSON (search results etc.)
// is compressed like everything else.
func gzipMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		p := c.Request.URL.Path
		binaryRoute := strings.HasSuffix(p, "/file") || strings.HasSuffix(p, "/download")
		if !strings.Contains(c.GetHeader("Accept-Encoding"), "gzip") || binaryRoute {
			c.Next()
			return
		}
		gz, err := gzip.NewWriterLevel(c.Writer, gzip.DefaultCompression)
		if err != nil {
			c.Next()
			return
		}
		c.Header("Content-Encoding", "gzip")
		c.Header("Vary", "Accept-Encoding")
		c.Writer = &gzipResponseWriter{ResponseWriter: c.Writer, gz: gz}
		defer func() {
			gz.Close() // flushes the gzip trailer; Content-Length is handled by the writer below
		}()
		c.Next()
	}
}

type gzipResponseWriter struct {
	gin.ResponseWriter
	gz      *gzip.Writer
	started bool
}

// Write drops any raw-length Content-Length on first use: c.Data/c.JSON stamp it with the
// UNCOMPRESSED size before we compress, and if the compressed stream outgrows gin's 4 KiB
// buffer the headers flush mid-stream carrying that stale value — Chrome rejects such a
// response ("Failed to fetch") while curl tolerates it. With no Content-Length set, Go
// falls back to chunked encoding (or gin stamps the true buffered length for small bodies).
func (w *gzipResponseWriter) Write(b []byte) (int, error) {
	if !w.started {
		w.started = true
		w.ResponseWriter.Header().Del("Content-Length")
	}
	return w.gz.Write(b)
}

func (w *gzipResponseWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }
