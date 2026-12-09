// Package api implements Sentinel's HTTP endpoints (contract: docs/API.md).
//
// Security model: officers log in with their 6-digit personal ID + password. Sessions are
// bearer tokens held in an HttpOnly cookie; only the sha256 of the token is stored. Every
// state-changing request must also present the session's CSRF secret in X-CSRF-Token
// (double-submit pattern — the secret never travels in a cookie). Case access is enforced
// per request against Postgres ACLs: owner > editor > viewer, with group shares resolved via
// membership. Passwords are argon2id-hashed; hashes never leave the store package's tests.
package api

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"clip_api/internal/auth"
	"clip_api/internal/embed"
	"clip_api/internal/store"
)

// Embedder is the subset of *embed.Client that handlers depend on (interface for tests).
type Embedder interface {
	IndexImage(ctx context.Context, caseID, id string, data []byte, caption string) (string, error)
	SearchText(ctx context.Context, caseID, q string, k int) ([]embed.Result, error)
	SearchImage(ctx context.Context, caseID string, data []byte, k int) ([]embed.Result, error)
	DeleteCase(ctx context.Context, caseID string) error
}

// maxUploadBytes caps one upload. 64 MiB covers realistic evidence photos — a 4K JPEG is
// typically <30 MB, a 4K PNG ~10–40 MB, a 61 MP DSLR JPEG ~30–50 MB, most TIFFs included.
const (
	maxUploadBytes = 64 << 20 // per single image upload; the over-size message is derived from it
	sessionCookie  = "sentinel_session"
	ctxUserKey     = "sentinel_user"
	ctxCSRFKey     = "sentinel_csrf"
	ctxBearerKey   = "sentinel_bearer" // true when authenticated via API token (CSRF-exempt)
	minPasswordLen = 8
	maxDownload    = 5000  // sanity cap on images per ZIP export
	exportCap      = 20000 // max vectors fetched per full-scan op — exact up to this many images per case
)

// allowedExts are the image types PIL/OpenCLIP can decode.
var allowedExts = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".bmp": true, ".tif": true, ".tiff": true}

// sniffImageType identifies an image by its magic bytes and returns "jpeg", "png", "webp",
// "bmp" or "tiff"; "" means the content is not a recognized image. This is what stops a
// renamed .exe/.pdf from being indexed as photo.jpg — extension checks alone can be fooled.
func sniffImageType(data []byte) string {
	switch {
	case len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF:
		return "jpeg"
	case len(data) >= 8 && bytes.Equal(data[:4], []byte{0x89, 'P', 'N', 'G'}) &&
		bytes.Equal(data[4:8], []byte{0x0D, 0x0A, 0x1A, 0x0A}):
		return "png"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "webp"
	case len(data) >= 2 && data[0] == 'B' && data[1] == 'M':
		return "bmp"
	case len(data) >= 4 && (bytes.Equal(data[:4], []byte{0x49, 0x49, 0x2A, 0x00}) || // little-endian TIFF
		bytes.Equal(data[:4], []byte{0x4D, 0x4D, 0x00, 0x2A})): // big-endian TIFF
		return "tiff"
	default:
		return ""
	}
}

// extImageType maps each allowed extension to the image family its content must belong to.
var extImageType = map[string]string{".jpg": "jpeg", ".jpeg": "jpeg", ".png": "png", ".webp": "webp", ".bmp": "bmp", ".tif": "tiff", ".tiff": "tiff"}

// validateImageData checks that an upload's content matches its extension (strict family
// match — for forensic work, predictable stored names beat permissiveness). Returns "" when
// OK, otherwise a 400-ready reason string.
func validateImageData(data []byte, ext string) string {
	got := sniffImageType(data)
	if got == "" {
		return "not a recognized image file"
	}
	want := extImageType[ext]
	if got != want {
		return fmt.Sprintf("file content does not match its image type (extension says %s, content is %s)", ext, got)
	}
	return ""
}

// uuidRe validates case ids before they touch the filesystem or the DB (defense in depth
// against traversal payloads like ..%2Fetc — see requireValidCaseID).
var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// requireValidCaseID rejects malformed :id values with a clean 400 before any handler runs.
func (h *Handler) requireValidCaseID(c *gin.Context) {
	if !uuidRe.MatchString(c.Param("id")) {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid case id"})
		return
	}
	c.Next()
}

// failureWindow tracks recent auth failures per key (officer ID for login, the global
// "register" key for registration). In-memory and per-process: it resets on api restart —
// acceptable here because compose runs exactly one api container.
type failureWindow struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

func (f *failureWindow) recent(key string, now time.Time) []time.Time {
	cut := now.Add(-15 * time.Minute)
	recent := f.hits[key][:0]
	for _, ts := range f.hits[key] {
		if ts.After(cut) {
			recent = append(recent, ts)
		}
	}
	return recent
}

// blocked reports whether the key has hit the failure threshold (5) within the window.
func (f *failureWindow) blocked(key string, now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.recent(key, now)) >= 5
}

// record adds a failed attempt for the key, pruning entries outside the window.
func (f *failureWindow) record(key string, now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hits[key] = append(f.recent(key, now), now)
}

// Handler serves the authenticated API. sem bounds concurrent upstream calls so an overload
// sheds load with fast 503s instead of piling goroutines on a slow embedder (each waiting
// request would otherwise hold memory and a connection for up to its deadline).
type Handler struct {
	st           *store.Store
	emb          Embedder
	sem          chan struct{}
	dataDir      string // case storage root: <dataDir>/cases/<caseID>/images/
	limiter      *failureWindow
	cookieSecure bool // set when COOKIE_SECURE=1 (TLS deployments) — marks session cookies Secure
}

func NewHandler(st *store.Store, emb Embedder, dataDir string) *Handler {
	return NewHandlerWithLimits(st, emb, embed.MaxConcurrent, dataDir)
}

// NewHandlerWithLimits is for tests and tuning: maxInFlight caps concurrent upstream calls.
func NewHandlerWithLimits(st *store.Store, emb Embedder, maxInFlight int, dataDir string) *Handler {
	return &Handler{st: st, emb: emb, sem: make(chan struct{}, maxInFlight), dataDir: dataDir,
		limiter:      &failureWindow{hits: map[string][]time.Time{}},
		cookieSecure: os.Getenv("COOKIE_SECURE") == "1"}
}

// acquire takes a fan-out slot; false means the budget is exhausted (caller responds 503).
func (h *Handler) acquire() bool {
	select {
	case h.sem <- struct{}{}:
		return true
	default:
		return false
	}
}

func busy(c *gin.Context) {
	c.Header("Retry-After", "1")
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": "server busy"})
}

// tooManyRequests answers a rate-limited auth attempt (5 failures within 15 minutes).
func tooManyRequests(c *gin.Context) {
	c.Header("Retry-After", "60")
	c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "too many failed attempts — try again in a minute"})
}

// Register wires the routes. Public: login + bootstrap register. Everything else sits behind
// requireAuth (session cookie) and requireCSRF (X-CSRF-Token on mutations).
func (h *Handler) Register(r *gin.Engine) {
	r.POST("/api/auth/login", h.login)
	r.POST("/api/auth/register", h.register)
	// status tells the SPA whether bootstrap registration is still open (public, no secrets).
	r.GET("/api/auth/status", func(c *gin.Context) {
		n, err := h.st.UserCount()
		if err != nil {
			logErr(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"registration_open": n == 0})
	})

	a := r.Group("", h.requireAuth, h.requireCSRF)
	{
		a.GET("/api/auth/me", h.me) // session recovery after page reload (GET: CSRF-exempt)
		a.POST("/api/auth/logout", h.logout)
		a.GET("/api/v1/config", h.config)

		cases := a.Group("/api/v1/cases")
		cases.GET("", h.listCases)
		cases.POST("", h.createCase)
		// Batched progress for the multi-case upload dock: one poll covers every case with a
		// running batch, no matter which case is open. Static segment — gin resolves it ahead
		// of the :id wildcard below.
		cases.GET("/progress", h.indexProgressBatch)
		// :id routes sit behind UUID validation — malformed ids get a clean 400 before any
		// handler (and therefore before any filesystem or DB access).
		caseID := cases.Group("/:id", h.requireValidCaseID)
		caseID.DELETE("", h.deleteCase)
		caseID.GET("/images", h.listImages)
		caseID.GET("/index/progress", h.indexProgress)
		caseID.DELETE("/images/:imgId", h.deleteImage)
		caseID.GET("/images/:imgId/file", h.imageFile)
		caseID.GET("/images/:imgId/thumbnail", h.imageThumbnail)
		caseID.POST("/index", h.indexImage)
		caseID.GET("/search/text", h.searchText)
		caseID.POST("/search/image", h.searchImage)
		caseID.GET("/export/text", h.exportText)
		caseID.POST("/export/image", h.exportImage)
		caseID.POST("/download", h.downloadImages)
		caseID.GET("/access", h.listAccess)
		caseID.POST("/access", h.grantAccess)
		caseID.DELETE("/access", h.revokeAccess)

		groups := a.Group("/api/v1/groups")
		groups.GET("", h.listGroups)
		groups.POST("", h.createGroup)
		groups.POST("/:id/members", h.addMember)
		groups.DELETE("/:id/members/:userId", h.removeMember)

		users := a.Group("/api/v1/users")
		users.GET("", h.listUsers)
		users.POST("", h.createUser)
		users.DELETE("/:id", h.deleteUser)

		a.GET("/api/v1/admin/metrics", h.adminMetrics)

		tokens := a.Group("/api/v1/tokens")
		tokens.GET("", h.listTokens)
		tokens.POST("", h.createToken)
		tokens.DELETE("/:id", h.deleteToken)
	}
}

// --- middleware ---------------------------------------------------------------

func (h *Handler) requireAuth(c *gin.Context) {
	// Bearer API token (external pipelines): the header IS the credential, so no cookie or
	// CSRF dance — mutations are exempted downstream via ctxBearerKey.
	if authz := c.GetHeader("Authorization"); strings.HasPrefix(authz, "Bearer ") {
		raw := strings.TrimSpace(strings.TrimPrefix(authz, "Bearer "))
		u, err := h.st.GetUserByTokenHash(auth.HashToken(raw))
		if err != nil {
			unauthorized(c)
			return
		}
		c.Set(ctxUserKey, *u) // value type — currentUser() asserts store.User
		c.Set(ctxBearerKey, true)
		c.Next()
		return
	}
	tok, err := c.Cookie(sessionCookie)
	if err != nil || tok == "" {
		unauthorized(c)
		return
	}
	se, err := h.st.GetSession(auth.HashToken(tok)) // expired sessions are rejected + removed
	if err != nil {
		unauthorized(c)
		return
	}
	u, err := h.st.GetUserByID(se.UserID)
	if err != nil {
		unauthorized(c)
		return
	}
	c.Set(ctxUserKey, u)
	c.Set(ctxCSRFKey, se.CSRFToken)
	c.Next()
}

// requireCSRF enforces the double-submit pattern on state-changing requests: X-CSRF-Token
// must match the session's CSRF secret (which is never sent in a cookie). Compared in
// constant time. GET/HEAD/OPTIONS are read-only and exempt.
func (h *Handler) requireCSRF(c *gin.Context) {
	switch c.Request.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		c.Next()
		return
	}
	if isBearer(c) { // API-token auth carries its own credential; CSRF does not apply
		c.Next()
		return
	}
	v, _ := c.Get(ctxCSRFKey)
	want, _ := v.(string)
	got := c.GetHeader("X-CSRF-Token")
	if want == "" || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "csrf token missing or invalid"})
		return
	}
	c.Next()
}

func currentUser(c *gin.Context) store.User {
	v, _ := c.Get(ctxUserKey)
	u, _ := v.(store.User)
	return u
}

func isBearer(c *gin.Context) bool {
	v, _ := c.Get(ctxBearerKey)
	b, _ := v.(bool)
	return b
}

func unauthorized(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
}

// requireCaseRole enforces that the caller holds at least minRole on :id. On failure it
// writes 403/404 and returns false; handlers must return immediately when it does.
func (h *Handler) requireCaseRole(c *gin.Context, minRole string) bool {
	role, err := h.st.CaseRole(c.Param("id"), currentUser(c).ID)
	if errors.Is(err, store.ErrNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "case not found"})
		return false
	}
	if err != nil || !store.RoleAtLeast(role, minRole) {
		c.JSON(http.StatusForbidden, gin.H{"error": "no access to this case"})
		return false
	}
	return true
}

func (h *Handler) requireAdmin(c *gin.Context) bool {
	if !currentUser(c).IsAdmin {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "administrator required"})
		return false
	}
	return true
}

// --- auth ---------------------------------------------------------------------

type loginRequest struct {
	OfficerID string `json:"officer_id"`
	Password  string `json:"password"`
}

func validOfficerID(s string) bool {
	if len(s) != 6 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func (h *Handler) login(c *gin.Context) {
	var in loginRequest
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid JSON body")
		return
	}
	// Rate limit per officer ID: 5 failed attempts within 15 min -> 429. Keyed on the ID
	// alone (not IP — X-Forwarded-For is unreliable behind a proxy), and it also covers
	// unknown IDs, which keeps account enumeration as slow as brute force.
	if h.limiter.blocked(in.OfficerID, time.Now()) {
		tooManyRequests(c)
		return
	}
	// Uniform 401 for unknown ID and wrong password — never reveal which accounts exist.
	u, err := h.st.GetUserByID(in.OfficerID)
	if err == nil && auth.VerifyPassword(u.PassHash, in.Password) {
		se, serr := auth.NewSession()
		if serr != nil {
			logErr(c, serr)
			return
		}
		now := time.Now().UTC()
		row := store.Session{
			TokenHash: se.TokenHash, UserID: u.ID, CSRFToken: se.CSRFToken,
			CreatedAt: now.Format(time.RFC3339), ExpiresAt: se.ExpiresAt.UTC().Format(time.RFC3339),
		}
		if err := h.st.CreateSession(row); err != nil {
			logErr(c, err)
			return
		}
		h.setSessionCookie(c, se.Token)
		c.JSON(http.StatusOK, gin.H{"user": publicUser(u), "csrf_token": se.CSRFToken})
		return
	}
	h.limiter.record(in.OfficerID, time.Now()) // failed verify — counts toward the 15-min window
	c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid officer ID or password"})
}

// register is open on this trusted internal network: any officer can create an account.
// The very first account becomes the administrator; later accounts are plain officers.
// A global failure window (5 failed attempts / 15 min) throttles ID-squatting and abuse of
// the open endpoint; successful registrations consume no budget, so onboarding a shift in
// one burst never trips it.
func (h *Handler) register(c *gin.Context) {
	if h.limiter.blocked("register", time.Now()) {
		tooManyRequests(c)
		return
	}
	fail := func() { h.limiter.record("register", time.Now()) } // client-caused failures count

	n, err := h.st.UserCount()
	if err != nil {
		logErr(c, err)
		return
	}
	var in struct {
		OfficerID string `json:"officer_id"`
		Name      string `json:"name"`
		Password  string `json:"password"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		fail()
		badRequest(c, "invalid JSON body")
		return
	}
	if !validOfficerID(in.OfficerID) {
		fail()
		badRequest(c, "'officer_id' must be a 6-digit personal ID")
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		fail()
		badRequest(c, "'name' is required")
		return
	}
	if len(in.Password) < minPasswordLen {
		fail()
		badRequest(c, "password must be at least 8 characters")
		return
	}
	hash, err := auth.HashPassword(in.Password)
	if err != nil {
		logErr(c, err)
		return
	}
	u := store.User{ID: in.OfficerID, Name: name, PassHash: hash, IsAdmin: n == 0} // first account is the admin
	if err := h.st.CreateUser(u); err != nil {
		if errors.Is(err, store.ErrExists) {
			fail() // duplicate = squatting attempt
			c.JSON(http.StatusConflict, gin.H{"error": "officer ID already registered"})
			return
		}
		logErr(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"user": publicUser(u)})
}

// me returns the current user + CSRF token so the SPA can recover its session after reload.
func (h *Handler) me(c *gin.Context) {
	v, _ := c.Get(ctxCSRFKey)
	csrf, _ := v.(string)
	c.JSON(http.StatusOK, gin.H{"user": publicUser(currentUser(c)), "csrf_token": csrf})
}

func (h *Handler) logout(c *gin.Context) {
	if tok, err := c.Cookie(sessionCookie); err == nil && tok != "" {
		_ = h.st.DeleteSession(auth.HashToken(tok))
	}
	http.SetCookie(c.Writer, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, Secure: h.cookieSecure})
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handler) setSessionCookie(c *gin.Context, token string) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     sessionCookie,
		Value:    token, // raw bearer token — the DB stores only its sha256
		Path:     "/",
		MaxAge:   int(auth.SessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   h.cookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
}

func publicUser(u store.User) gin.H {
	return gin.H{"id": u.ID, "name": u.Name, "is_admin": u.IsAdmin}
}

// --- cases --------------------------------------------------------------------

func (h *Handler) listCases(c *gin.Context) {
	out, err := h.st.ListCasesForUser(currentUser(c).ID)
	if err != nil {
		logErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"cases": out})
}

func (h *Handler) createCase(c *gin.Context) {
	var in struct {
		Name string `json:"name"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Name) == "" {
		badRequest(c, "'name' is required")
		return
	}
	id := uuid.NewString() // UUID case dirs keep projects from ever mixing (plan requirement)
	cse, err := h.st.CreateCase(id, strings.TrimSpace(in.Name), currentUser(c).ID)
	if err != nil {
		logErr(c, err)
		return
	}
	if err := os.MkdirAll(h.caseImagesDir(id), 0o755); err != nil { // pre-create so indexing can start at once
		log.Printf("create case dir %s: %v", id, err)
	}
	c.JSON(http.StatusCreated, gin.H{"case": cse})
}

// deleteCase removes a case end-to-end: its vectors in Postgres (via the Python service),
// image files on disk and all relational rows (images/jobs/ACLs cascade). Owner only. The
// Python call is best-effort — if the embedder is down we still remove local state; any
// orphaned embedding rows are inert (nothing references a deleted case) and can be purged
// from Postgres later.
func (h *Handler) deleteCase(c *gin.Context) {
	if !h.requireCaseRole(c, "owner") {
		return
	}
	id := c.Param("id")
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	if err := h.emb.DeleteCase(ctx, id); err != nil {
		log.Printf("delete-case: embedder cleanup for %s failed (continuing): %v", id, err)
	}
	if err := os.RemoveAll(filepath.Join(h.dataDir, "cases", id)); err != nil {
		log.Printf("delete-case: removing files for %s: %v", id, err)
	}
	err := h.st.DeleteCase(id)
	if errors.Is(err, store.ErrNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "case not found"})
		return
	}
	if err != nil {
		logErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"deleted": id})
}

func (h *Handler) caseImagesDir(caseID string) string {
	return filepath.Join(h.dataDir, "cases", caseID, "images")
}

// --- images -------------------------------------------------------------------

func (h *Handler) listImages(c *gin.Context) {
	if !h.requireCaseRole(c, "viewer") {
		return
	}
	imgs, err := h.st.ListImagesForCase(c.Param("id"))
	if err != nil {
		logErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"images": imgs})
}

// resolveCaseImage finds one image + verifies that its generated stored name stays inside the
// case image directory. Containment checks are defense in depth in addition to generated names.
func (h *Handler) resolveCaseImage(c *gin.Context, imgID string) (string, string, bool) {
	im, err := h.st.ImageByID(imgID)
	if errors.Is(err, store.ErrNotFound) || im.CaseID != c.Param("id") {
		c.JSON(http.StatusNotFound, gin.H{"error": "image not found"})
		return "", "", false
	}
	if err != nil {
		logErr(c, err)
		return "", "", false
	}
	dir := filepath.Join(h.dataDir, "cases", im.CaseID, "images")
	full := filepath.Join(dir, im.Filename)
	resolved, err := filepath.Abs(full)
	if err != nil {
		logErr(c, err)
		return "", "", false
	}
	dirResolved, _ := filepath.Abs(dir)
	if !strings.HasPrefix(resolved+string(os.PathSeparator), dirResolved+string(os.PathSeparator)) {
		c.JSON(http.StatusNotFound, gin.H{"error": "image not found"}) // path escape — refuse
		return "", "", false
	}
	return im.CaseID, full, true
}

func privateImmutableCache(c *gin.Context, etag string) {
	c.Header("Cache-Control", "private, max-age=31536000, immutable")
	if etag != "" {
		c.Header("ETag", `"`+etag+`"`)
	}
}

// imageFile serves original image bytes (lightbox + downloads + original rendering). Originals are
// immutable UUID-named files; permissions are checked on every request before cache headers apply.
func (h *Handler) imageFile(c *gin.Context) {
	if !h.requireCaseRole(c, "viewer") {
		return
	}
	caseID, full, ok := h.resolveCaseImage(c, c.Param("imgId"))
	if !ok {
		return
	}
	privateImmutableCache(c, caseID+":"+c.Param("imgId")+":original")
	c.File(full)
}

func (h *Handler) imageThumbnail(c *gin.Context) {
	if !h.requireCaseRole(c, "viewer") {
		return
	}
	caseID, original, ok := h.resolveCaseImage(c, c.Param("imgId"))
	if !ok {
		return
	}
	width := 320
	if raw := c.Query("w"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || !thumbnailSizes[n] {
			badRequest(c, "unsupported thumbnail width")
			return
		}
		width = n
	}
	cacheDir := filepath.Join(h.dataDir, "cases", caseID, "thumbnails")
	cacheFile, err := cachedThumbnail(original, thumbnailCacheFile(cacheDir, c.Param("imgId"), width), width)
	if err != nil {
		// Display can fall back client-side; don't destroy/indexed originals if preview rendering fails.
		log.Printf("api: thumbnail for %s/%s: %v", caseID, c.Param("imgId"), err)
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "thumbnail unavailable"})
		return
	}
	privateImmutableCache(c, caseID+":"+c.Param("imgId")+":thumbnail:"+fmt.Sprint(width)+":v1")
	c.Header("Content-Type", "image/jpeg")
	c.File(cacheFile)
}

// deleteImage removes one indexed image from a case: its embedding vector and images row in
// one transaction (Store.DeleteImage), then the file on disk. Editor or owner — the same
// privilege that allows adding images. The DB delete goes first so the image disappears
// from listings and searches immediately; if the file removal fails it is logged, not fatal
// (an orphaned file is inert).
func (h *Handler) deleteImage(c *gin.Context) {
	if !h.requireCaseRole(c, "editor") {
		return
	}
	caseID := c.Param("id")
	imgID := c.Param("imgId")
	im, err := h.st.ImageByID(imgID)
	if errors.Is(err, store.ErrNotFound) || im.CaseID != caseID {
		c.JSON(http.StatusNotFound, gin.H{"error": "image not found"})
		return
	}
	if err := h.st.DeleteImage(imgID, caseID); err != nil {
		if errors.Is(err, store.ErrNotFound) { // deleted concurrently between the two calls
			c.JSON(http.StatusNotFound, gin.H{"error": "image not found"})
			return
		}
		logErr(c, err)
		return
	}
	if err := os.Remove(filepath.Join(h.caseImagesDir(caseID), im.Filename)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("delete-image: removing file %s: %v", im.Filename, err)
	}
	removeThumbnails(filepath.Join(h.dataDir, "cases", caseID, "thumbnails"), imgID)
	c.JSON(http.StatusOK, gin.H{"deleted": imgID})
}

// indexImage stores one uploaded image in the case and indexes it. Editor or owner.
func (h *Handler) indexImage(c *gin.Context) {
	if !h.requireCaseRole(c, "editor") {
		return
	}
	caseID := c.Param("id")
	data, filename, err := readUpload(c)
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	caption := c.PostForm("caption")
	ext := strings.ToLower(filepath.Ext(filename))
	if !allowedExts[ext] {
		badRequest(c, "unsupported image type (use jpg, jpeg, png, webp, bmp or tiff)")
		return
	}
	if reason := validateImageData(data, ext); reason != "" { // content must match the extension — a renamed .exe is not photo.jpg
		badRequest(c, reason)
		return
	}
	id := uuid.NewString() // client-supplied id: Go is the system of record for vector ids
	storedName := id + ext // stable on-disk name; the original upload name is persisted in images.original_name

	if !h.acquire() {
		busy(c)
		return
	}
	defer func() { <-h.sem }()

	full := filepath.Join(h.caseImagesDir(caseID), storedName)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		logErr(c, err)
		return
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		logErr(c, err)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), embedIndexDeadline())
	defer cancel()
	if _, err := h.emb.IndexImage(ctx, caseID, id, data, caption); err != nil {
		_ = os.Remove(full) // never leave a file behind for an image that was not indexed
		embedError(c, err)
		return
	}
	img := store.Image{ID: id, CaseID: caseID, Filename: storedName, OriginalName: filename, Caption: caption}
	if err := h.st.AddImage(img); err != nil {
		_ = os.Remove(full)
		logErr(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"id": id, "filename": filename, "original_name": filename, "caption": caption})
}

func embedIndexDeadline() time.Duration { return 60 * time.Second }

// indexProgress reports how many images are currently indexed in a case (status='indexed').
// The SPA polls it while an upload batch is running so the progress bar reflects server-side
// truth — which also covers indexing driven by external pipelines, not just this browser.
func (h *Handler) indexProgress(c *gin.Context) {
	if !h.requireCaseRole(c, "viewer") {
		return
	}
	n, err := h.st.CaseImageCount(c.Param("id"))
	if err != nil {
		logErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"indexed": n})
}

// maxProgressCases caps one batched progress poll — a dock with more active batches than this
// is a misuse (the UI only tracks cases the user actually dropped files into).
const maxProgressCases = 50

// indexProgressBatch answers progress for MANY cases in one round trip: GET /progress?cases=a,b,c.
// The SPA's multi-case upload dock polls this while batches run into different cases at once, so
// progress stays visible even when the user is looking at another case. Cases the caller cannot
// access (or that do not exist) are silently omitted — same no-enumeration stance as listCases;
// malformed ids in the list are a clean 400 before any DB work.
func (h *Handler) indexProgressBatch(c *gin.Context) {
	raw := c.Query("cases")
	if strings.TrimSpace(raw) == "" {
		badRequest(c, "'cases' is required — comma-separated case ids")
		return
	}
	seen := map[string]bool{}
	ids := []string{}
	for _, part := range strings.Split(raw, ",") {
		id := strings.ToLower(strings.TrimSpace(part))
		if !uuidRe.MatchString(id) {
			badRequest(c, "'cases' must be a comma-separated list of case ids")
			return
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) > maxProgressCases {
		badRequest(c, fmt.Sprintf("at most %d cases per progress poll", maxProgressCases))
		return
	}
	counts, err := h.st.CaseImageCountsForUser(ids, currentUser(c).ID)
	if err != nil {
		logErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"counts": counts})
}

// --- search -------------------------------------------------------------------

type searchResponse struct {
	Query   string         `json:"query,omitempty"`
	Results []embed.Result `json:"results"`
}

// resolveCaseIDs resolves the effective case set for a search/export request: the comma
// separated "cases" query/form param (multi-case selection) when present, else the path's
// :id. Every case in the set must be known and grant the caller at least viewer — fail closed.
func (h *Handler) resolveCaseIDs(c *gin.Context, primary string) ([]string, bool) {
	raw := c.Query("cases")
	if raw == "" {
		raw = c.PostForm("cases")
	}
	ids := []string{}
	if strings.TrimSpace(raw) != "" {
		seen := map[string]bool{}
		for _, part := range strings.Split(raw, ",") {
			id := strings.ToLower(strings.TrimSpace(part))
			if !uuidRe.MatchString(id) {
				badRequest(c, "'cases' must be a comma-separated list of case ids")
				return nil, false
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
	} else {
		ids = []string{primary}
	}
	for _, id := range ids {
		role, err := h.st.CaseRole(id, currentUser(c).ID)
		if errors.Is(err, store.ErrNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "case not found"})
			return nil, false
		}
		if err != nil || !store.RoleAtLeast(role, "viewer") {
			c.JSON(http.StatusForbidden, gin.H{"error": "no access to this case"})
			return nil, false
		}
	}
	if !containsString(ids, primary) {
		// an explicit multi-case list is inclusive — the path's primary case joins when not listed
		ids = append([]string{primary}, ids...)
	}
	return ids, true
}

func containsString(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// searchRetrievalK separates output N from retrieval pool size. scope=all asks the embedder
// for every indexed image in a case (up to exportCap), leaving threshold / Top-N / Bottom-N
// selection to the caller instead of silently selecting from only the highest-scoring k.
func (h *Handler) searchRetrievalK(caseID string, k int, full bool) (int, error) {
	if !full {
		return k, nil
	}
	count, err := h.st.CaseImageCount(caseID)
	if err != nil {
		return 0, err
	}
	if count > exportCap {
		count = exportCap
	}
	return count, nil
}

func (h *Handler) searchText(c *gin.Context) {
	if !h.requireCaseRole(c, "viewer") {
		return
	}
	q := c.Query("q")
	if q == "" {
		badRequest(c, "'q' is required")
		return
	}
	k, err := kFrom(c.Query("k"))
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	caseIDs, ok := h.resolveCaseIDs(c, c.Param("id"))
	if !ok {
		return
	}
	if !h.acquire() {
		busy(c)
		return
	}
	defer func() { <-h.sem }()
	full := c.Query("scope") == "all"
	var results []embed.Result
	for _, caseID := range caseIDs {
		retrievalK, err := h.searchRetrievalK(caseID, k, full)
		if err != nil {
			logErr(c, err)
			return
		}
		if retrievalK == 0 {
			continue // no images in this case; don't ask the embedder for k=0
		}
		res, err := h.emb.SearchText(c.Request.Context(), caseID, q, retrievalK)
		if err != nil {
			embedError(c, err)
			return
		}
		for i := range res {
			res[i].CaseID = caseID
		}
		results = append(results, res...)
	}
	c.JSON(http.StatusOK, searchResponse{Query: q, Results: results})
}

func (h *Handler) searchImage(c *gin.Context) {
	if !h.requireCaseRole(c, "viewer") {
		return
	}
	data, _, err := readUpload(c)
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	// Search is stateless (nothing is stored under the upload's name), so no extension check —
	// but the content must be a recognizable image; garbage never reaches the embedder.
	if sniffImageType(data) == "" {
		badRequest(c, "not a recognized image file")
		return
	}
	k, err := kFrom(c.PostForm("k"))
	if err != nil {
		badRequest(c, err.Error())
		return
	}
	caseIDs, ok := h.resolveCaseIDs(c, c.Param("id"))
	if !ok {
		return
	}
	if !h.acquire() {
		busy(c)
		return
	}
	defer func() { <-h.sem }()
	full := c.PostForm("scope") == "all"
	var results []embed.Result
	for _, caseID := range caseIDs {
		retrievalK, err := h.searchRetrievalK(caseID, k, full)
		if err != nil {
			logErr(c, err)
			return
		}
		if retrievalK == 0 {
			continue
		}
		res, err := h.emb.SearchImage(c.Request.Context(), caseID, data, retrievalK)
		if err != nil {
			embedError(c, err)
			return
		}
		for i := range res {
			res[i].CaseID = caseID
		}
		results = append(results, res...)
	}
	c.JSON(http.StatusOK, searchResponse{Results: results})
}

// --- export (cutoff ZIPs) ---------------------------------------------------------

type exportEntry struct {
	im   store.Image
	data []byte
}

// collectCutoffEntries runs one case's full similarity search (fetch = the case's indexed
// count, capped at exportCap — NOT the client's display k) and keeps the images whose score
// is at or above cutoff. Results come back score-descending, so the ≥ cutoff subset is the
// head of the list; everything below the cutoff is dropped.
func (h *Handler) collectCutoffEntries(ctx context.Context, caseID, q string, imgData []byte, cutoff float64, ge bool) ([]exportEntry, error) {
	count, err := h.st.CaseImageCount(caseID)
	if err != nil || count == 0 {
		return nil, nil
	}
	fetch := count
	if fetch > exportCap {
		fetch = exportCap
	}
	var res []embed.Result
	var serr error
	if imgData != nil {
		res, serr = h.emb.SearchImage(ctx, caseID, imgData, fetch)
	} else {
		res, serr = h.emb.SearchText(ctx, caseID, q, fetch)
	}
	if serr != nil {
		return nil, serr
	}
	var out []exportEntry
	for _, r := range res {
		if ge && r.Score < cutoff {
			continue // keep only the images at or above the threshold
		}
		if !ge && r.Score > cutoff {
			continue // bottom-N mode: keep only the images at or below the threshold
		}
		im, ierr := h.st.ImageByID(r.ID)
		if ierr != nil || im.Status != "indexed" {
			continue
		}
		data, derr := os.ReadFile(filepath.Join(h.caseImagesDir(caseID), im.Filename))
		if derr != nil {
			continue // skip unreadable entries rather than failing the whole export
		}
		out = append(out, exportEntry{im: im, data: data})
	}
	return out, nil
}

// sendZip writes the collected entries into an in-memory ZIP served as an attachment.
func (h *Handler) sendZip(c *gin.Context, filename string, entries []exportEntry) {
	c.Header("Content-Type", "application/zip")
	c.Header("Content-Disposition", `attachment; filename="`+filename+`"`)
	// how many images the export actually contained — the SPA shows this in the success toast
	c.Header("X-Export-Count", strconv.Itoa(len(entries)))
	zw := zip.NewWriter(c.Writer)
	defer zw.Close()
	usedNames := make(map[string]int) // per-export dedup of entry names (case-insensitive)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: zipEntryName(e.im, usedNames), Method: zip.Deflate}
		w, werr := zw.CreateHeader(hdr)
		if werr == nil {
			_, _ = io.Copy(w, bytes.NewReader(e.data))
		}
	}
}

// exportText zips EVERY image in the (multi-case) dataset scoring >= cutoff for query q —
// the whole selected case set, not only the images behind the last display window (k <= 500).
func (h *Handler) exportText(c *gin.Context) {
	if !h.requireCaseRole(c, "viewer") {
		return
	}
	q := c.Query("q")
	if strings.TrimSpace(q) == "" {
		badRequest(c, "'q' is required")
		return
	}
	cutoff, err := strconv.ParseFloat(c.Query("cutoff"), 64)
	if err != nil {
		cutoff = 0
	}
	ge := true // top mode (default): keep scores >= cutoff; bottom mode: keep scores <= cutoff
	if b, berr := strconv.ParseBool(c.Query("ge")); berr == nil {
		ge = b
	}
	caseIDs, ok := h.resolveCaseIDs(c, c.Param("id"))
	if !ok {
		return
	}
	if !h.acquire() {
		busy(c)
		return
	}
	defer func() { <-h.sem }()
	var entries []exportEntry
	for _, caseID := range caseIDs {
		es, err := h.collectCutoffEntries(c.Request.Context(), caseID, q, nil, cutoff, ge)
		if err != nil {
			embedError(c, err)
			return
		}
		entries = append(entries, es...)
	}
	if len(entries) == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "no images at or above cutoff"})
		return
	}
	h.sendZip(c, fmt.Sprintf("export_%s.zip", time.Now().UTC().Format("20060102_150405")), entries)
}

// exportImage is the image-query twin of exportText (multipart 'file' + 'cutoff' + cases).
func (h *Handler) exportImage(c *gin.Context) {
	if !h.requireCaseRole(c, "viewer") {
		return
	}
	fh, err := c.FormFile("file")
	if err != nil || fh.Size == 0 {
		badRequest(c, "multipart field 'file' is required")
		return
	}
	cutoff, err := strconv.ParseFloat(c.Query("cutoff"), 64)
	if err != nil {
		cutoff = 0
	}
	ge := true // top mode (default): keep scores >= cutoff; bottom mode: keep scores <= cutoff
	if b, berr := strconv.ParseBool(c.Query("ge")); berr == nil {
		ge = b
	}
	caseIDs, ok := h.resolveCaseIDs(c, c.Param("id"))
	if !ok {
		return
	}
	if !h.acquire() {
		busy(c)
		return
	}
	defer func() { <-h.sem }()
	rc, err := fh.Open()
	if err != nil {
		badRequest(c, "cannot read file: "+err.Error())
		return
	}
	data, err := io.ReadAll(io.LimitReader(rc, maxUploadBytes+1))
	rc.Close()
	if err != nil || int64(len(data)) > maxUploadBytes {
		badRequest(c, "file too large")
		return
	}
	var entries []exportEntry
	for _, caseID := range caseIDs {
		es, err := h.collectCutoffEntries(c.Request.Context(), caseID, "", data, cutoff, ge)
		if err != nil {
			embedError(c, err)
			return
		}
		entries = append(entries, es...)
	}
	if len(entries) == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "no images at or above cutoff"})
		return
	}
	h.sendZip(c, fmt.Sprintf("export_%s.zip", time.Now().UTC().Format("20060102_150405")), entries)
}

// zipEntryName picks the name an exported image gets inside the ZIP: the original upload
// filename when known (so exported images join back with forensic reports by name), falling
// back to the stored <uuid><ext> name for legacy rows whose original was never persisted.
// Names are deduplicated case-insensitively within one export — Windows extraction is
// case-insensitive, so "IMG_001.jpg" and "img_001.JPG" would otherwise collide into a single
// file on disk. The second occurrence gets a " (2)" suffix before the extension.
func zipEntryName(im store.Image, used map[string]int) string {
	name := im.OriginalName
	if name == "" {
		name = im.Filename // legacy row: original name was never stored
	}
	// Strip any path components — both separator styles, so behaviour is identical on every
	// host OS (filepath.Base would keep backslashes verbatim on Linux).
	if i := strings.LastIndexAny(name, "/\\"); i >= 0 {
		name = name[i+1:]
	}
	if name == "" || name == "." || name == ".." {
		name = im.ID + strings.ToLower(filepath.Ext(im.Filename))
	}
	key := strings.ToLower(name)
	n := used[key]
	used[key]++
	if n == 0 {
		return name
	}
	ext := filepath.Ext(name)
	if ext == name { // dotfile like ".hidden" — no stem to split; suffix the whole name
		return fmt.Sprintf("%s (%d)", name, n+1)
	}
	root := name[:len(name)-len(ext)]
	return fmt.Sprintf("%s (%d)%s", root, n+1, ext)
}

// downloadImages streams a ZIP of the requested images (selection export / cutoff export —
// the client decides which ids to pass). Only this case's indexed images are ever included.
func (h *Handler) downloadImages(c *gin.Context) {
	if !h.requireCaseRole(c, "viewer") {
		return
	}
	caseID := c.Param("id")
	var in struct {
		ImageIDs []string `json:"image_ids"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || len(in.ImageIDs) == 0 {
		badRequest(c, "'image_ids' must be a non-empty array")
		return
	}
	if len(in.ImageIDs) > maxDownload {
		badRequest(c, "too many images (max "+strconv.Itoa(maxDownload)+")")
		return
	}
	imgs, err := h.st.ImagesByIDs(in.ImageIDs)
	if err != nil {
		logErr(c, err)
		return
	}
	valid := []store.Image{}
	for _, im := range imgs { // cross-case ids are silently dropped — never serve another case's bytes
		if im.CaseID == caseID && im.Status == "indexed" {
			valid = append(valid, im)
		}
	}
	if len(valid) == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "no downloadable images found"})
		return
	}
	c.Header("Content-Disposition", `attachment; filename="case-`+caseID[:8]+`.zip"`)
	zw := zip.NewWriter(c.Writer)
	defer zw.Close()
	usedNames := make(map[string]int) // per-export dedup of entry names (case-insensitive)
	for _, im := range valid {
		f, err := os.Open(filepath.Join(h.caseImagesDir(caseID), im.Filename))
		if err != nil {
			log.Printf("download: missing file for %s: %v", im.ID, err)
			continue // skip unreadable entries rather than failing the whole export
		}
		hdr := &zip.FileHeader{Name: zipEntryName(im, usedNames), Method: zip.Deflate}
		w, werr := zw.CreateHeader(hdr)
		if werr == nil {
			_, _ = io.Copy(w, f)
		}
		f.Close()
	}
}

// --- sharing (owner only) -------------------------------------------------------

func (h *Handler) listAccess(c *gin.Context) {
	if !h.requireCaseRole(c, "owner") {
		return
	}
	caseID := c.Param("id")
	members, err := h.st.ListCaseMembers(caseID)
	if err != nil {
		logErr(c, err)
		return
	}
	shares, err := h.st.ListCaseGroupShares(caseID)
	if err != nil {
		logErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"members": members, "group_shares": shares})
}

func (h *Handler) grantAccess(c *gin.Context) {
	if !h.requireCaseRole(c, "owner") {
		return
	}
	var in struct {
		UserID  string `json:"user_id"` // exactly one of user_id / group_id
		GroupID string `json:"group_id"`
		Role    string `json:"role"` // editor | viewer
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid JSON body")
		return
	}
	hasUser, hasGroup := in.UserID != "", in.GroupID != ""
	if hasUser == hasGroup {
		badRequest(c, "exactly one of user_id or group_id is required")
		return
	}
	if in.Role != "editor" && in.Role != "viewer" {
		badRequest(c, "'role' must be 'editor' or 'viewer'")
		return
	}
	caseID := c.Param("id")
	var err error
	if hasUser {
		if _, uerr := h.st.GetUserByID(in.UserID); errors.Is(uerr, store.ErrNotFound) {
			badRequest(c, "no account with that officer ID (an administrator must create it first)")
			return
		}
		err = h.st.AddCaseMember(caseID, in.UserID, in.Role)
	} else {
		if _, gerr := h.st.GetGroup(in.GroupID); errors.Is(gerr, store.ErrNotFound) {
			badRequest(c, "no such group")
			return
		}
		err = h.st.AddCaseGroupShare(caseID, in.GroupID, in.Role)
	}
	if err != nil {
		logErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handler) revokeAccess(c *gin.Context) {
	if !h.requireCaseRole(c, "owner") {
		return
	}
	caseID := c.Param("id")
	uid, gid := c.Query("user_id"), c.Query("group_id")
	if (uid == "") == (gid == "") {
		badRequest(c, "exactly one of user_id or group_id is required")
		return
	}
	var err error
	if uid != "" {
		err = h.st.RemoveCaseMember(caseID, uid)
	} else {
		err = h.st.RemoveCaseGroupShare(caseID, gid)
	}
	if err != nil {
		logErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// --- groups ---------------------------------------------------------------------

func (h *Handler) listGroups(c *gin.Context) {
	out, err := h.st.ListGroupsForUser(currentUser(c).ID)
	if err != nil {
		logErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"groups": out})
}

func (h *Handler) createGroup(c *gin.Context) {
	var in struct {
		Name string `json:"name"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Name) == "" {
		badRequest(c, "'name' is required")
		return
	}
	g := store.Group{ID: uuid.NewString(), Name: strings.TrimSpace(in.Name), OwnerID: currentUser(c).ID}
	if err := h.st.CreateGroup(g); err != nil { // creator is auto-added as a member
		logErr(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"group": g})
}

func (h *Handler) addMember(c *gin.Context) {
	g, ok := h.requireGroupOwner(c)
	if !ok {
		return
	}
	var in struct {
		UserID string `json:"user_id"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || in.UserID == "" {
		badRequest(c, "'user_id' is required")
		return
	}
	if _, uerr := h.st.GetUserByID(in.UserID); errors.Is(uerr, store.ErrNotFound) {
		badRequest(c, "no account with that officer ID (an administrator must create it first)")
		return
	}
	if err := h.st.AddGroupMember(g.ID, in.UserID); err != nil {
		logErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handler) removeMember(c *gin.Context) {
	g, ok := h.requireGroupOwner(c)
	if !ok {
		return
	}
	if err := h.st.RemoveGroupMember(g.ID, c.Param("userId")); err != nil {
		logErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// requireGroupOwner loads :id and enforces that the caller owns it (only owners manage members).
func (h *Handler) requireGroupOwner(c *gin.Context) (store.Group, bool) {
	g, err := h.st.GetGroup(c.Param("id"))
	if errors.Is(err, store.ErrNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "group not found"})
		return g, false
	}
	if err != nil || g.OwnerID != currentUser(c).ID {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "only the group owner can change members"})
		return g, false
	}
	return g, true
}

// --- user provisioning (admin only) ----------------------------------------------

// listUsers is the admin user-management view: every account with how much it owns (cases +
// indexed images), so a delete confirmation can state its exact scope.
func (h *Handler) listUsers(c *gin.Context) {
	if !h.requireAdmin(c) {
		return
	}
	stats, err := h.st.PerUserStats()
	if err != nil {
		logErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"users": stats})
}

// deleteUser removes an officer account end-to-end (admin only). Every case they own is deleted
// with the exact same cleanup as a normal case deletion (vectors via the embedder best-effort,
// files on disk, DB rows); groups they own are transferred to the acting admin so group-based
// access keeps working; then the account row goes — sessions, tokens and memberships cascade.
// Guards: deleting the only remaining administrator is refused (409 — this also covers an admin
// trying to delete themselves when they are the last one), any other self-deletion is 400.
func (h *Handler) deleteUser(c *gin.Context) {
	if !h.requireAdmin(c) {
		return
	}
	id := c.Param("id")
	target, err := h.st.GetUserByID(id)
	if errors.Is(err, store.ErrNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "no such officer ID"})
		return
	}
	if err != nil {
		logErr(c, err)
		return
	}
	if target.IsAdmin {
		admins, aerr := h.st.AdminCount()
		if aerr != nil {
			logErr(c, aerr)
			return
		}
		if admins <= 1 {
			c.JSON(http.StatusConflict, gin.H{"error": "cannot delete the last administrator"})
			return
		}
	}
	if id == currentUser(c).ID {
		badRequest(c, "cannot delete your own account")
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()

	caseIDs, err := h.st.ListOwnedCaseIDs(id)
	if err != nil {
		logErr(c, err)
		return
	}
	for _, caseID := range caseIDs { // same cleanup sequence as deleteCase
		if err := h.emb.DeleteCase(ctx, caseID); err != nil {
			log.Printf("delete-user: embedder cleanup for case %s failed (continuing): %v", caseID, err)
		}
		if err := os.RemoveAll(filepath.Join(h.dataDir, "cases", caseID)); err != nil {
			log.Printf("delete-user: removing files for case %s: %v", caseID, err)
		}
		if err := h.st.DeleteCase(caseID); err != nil && !errors.Is(err, store.ErrNotFound) {
			logErr(c, err)
			return
		}
	}

	groupIDs, err := h.st.ListOwnedGroupIDs(id)
	if err != nil {
		logErr(c, err)
		return
	}
	for _, groupID := range groupIDs { // transfer ownership — group shares keep working
		if err := h.st.ReassignGroupOwner(groupID, currentUser(c).ID); err != nil {
			logErr(c, err)
			return
		}
	}

	if err := h.st.DeleteUser(id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "no such officer ID"})
			return
		}
		logErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"deleted": id, "cases_deleted": len(caseIDs)})
}

// adminMetrics is the admin overview: system-wide totals plus per-user ownership counts.
// storage_bytes walks the case data dir — an admin-only, low-frequency endpoint, so a
// synchronous walk is fine at this scale.
func (h *Handler) adminMetrics(c *gin.Context) {
	if !h.requireAdmin(c) {
		return
	}
	usersTotal, err := h.st.UserCount()
	if err != nil {
		logErr(c, err)
		return
	}
	admins, err := h.st.AdminCount()
	if err != nil {
		logErr(c, err)
		return
	}
	casesTotal, imagesIndexed, err := h.st.SystemCaseTotals()
	if err != nil {
		logErr(c, err)
		return
	}
	groupsTotal, err := h.st.GroupCount()
	if err != nil {
		logErr(c, err)
		return
	}
	tokensTotal, err := h.st.TokenCount()
	if err != nil {
		logErr(c, err)
		return
	}
	stats, err := h.st.PerUserStats()
	if err != nil {
		logErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"users":          gin.H{"total": usersTotal, "admins": admins},
		"cases_total":    casesTotal,
		"images_indexed": imagesIndexed,
		"storage_bytes":  dirSize(filepath.Join(h.dataDir, "cases")),
		"groups_total":   groupsTotal,
		"tokens_total":   tokensTotal,
		"per_user":       stats,
	})
}

// dirSize sums the sizes of all regular files under root (missing root counts as 0).
func dirSize(root string) int64 {
	var total int64
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if info, ierr := d.Info(); ierr == nil {
				total += info.Size()
			}
		}
		return nil // descend into everything; unreadable entries just contribute nothing
	})
	return total
}

func (h *Handler) createUser(c *gin.Context) {
	if !h.requireAdmin(c) {
		return
	}
	var in struct {
		OfficerID string `json:"officer_id"`
		Name      string `json:"name"`
		Password  string `json:"password"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		badRequest(c, "invalid JSON body")
		return
	}
	if !validOfficerID(in.OfficerID) {
		badRequest(c, "'officer_id' must be a 6-digit personal ID")
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		badRequest(c, "'name' is required")
		return
	}
	if len(in.Password) < minPasswordLen {
		badRequest(c, "password must be at least 8 characters")
		return
	}
	hash, err := auth.HashPassword(in.Password)
	if err != nil {
		logErr(c, err)
		return
	}
	u := store.User{ID: in.OfficerID, Name: name, PassHash: hash} // provisioned accounts are never admins
	if err := h.st.CreateUser(u); err != nil {
		if errors.Is(err, store.ErrExists) {
			c.JSON(http.StatusConflict, gin.H{"error": "an account with that officer ID already exists"})
			return
		}
		logErr(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"user": publicUser(u)})
}

// --- helpers ----------------------------------------------------------------------

// readUpload extracts the "file" multipart field (capped at maxUploadBytes) and returns its bytes + original name.
func readUpload(c *gin.Context) ([]byte, string, error) {
	file, hdr, err := c.Request.FormFile("file")
	if err != nil {
		return nil, "", errors.New("missing 'file' form field (multipart/form-data required)")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxUploadBytes+1))
	if err != nil {
		log.Printf("api: read upload on %s: %v", c.Request.URL.Path, err) // detail stays server-side
		return nil, "", errors.New("failed to read upload")
	}
	if len(data) > maxUploadBytes {
		return nil, "", fmt.Errorf("file exceeds %d MiB limit", maxUploadBytes>>20) // derived from the constant so it can never drift
	}
	if len(data) == 0 {
		return nil, "", errors.New("'file' is empty")
	}
	name := filepath.Base(hdr.Filename) // strip any client-supplied path components
	if name == "" || name == "." || name == string(os.PathSeparator) {
		name = "upload" + extOf(data)
	}
	return data, name, nil
}

// extOf guesses an extension from magic bytes when the client sent none (used only as a fallback).
func extOf(data []byte) string {
	switch {
	case len(data) > 3 && data[0] == 0x89 && data[1] == 'P' && data[2] == 'N' && data[3] == 'G':
		return ".png"
	case len(data) > 2 && data[0] == 0xFF && data[1] == 0xD8:
		return ".jpg"
	default:
		return ".bin"
	}
}

func (h *Handler) config(c *gin.Context) {
	formats := make([]string, 0, len(allowedExts))
	for ext := range allowedExts {
		formats = append(formats, ext)
	}
	// Stable output isn't required; clients match extensions case-insensitively.
	c.JSON(http.StatusOK, gin.H{
		"max_upload_bytes":     maxUploadBytes,
		"supported_extensions": formats,
		"result_dom_limit":     500,
		"result_limit":         500,
	})
}

// kFrom parses result count; default 5, range 1..500 (Top-N / Bottom-N review is capped at 500).
func kFrom(v string) (int, error) {
	if v == "" {
		return 5, nil // default
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 500 {
		return 0, errors.New("k must be an integer between 1 and 500")
	}
	return n, nil
}

func badRequest(c *gin.Context, msg string) {
	c.JSON(http.StatusBadRequest, gin.H{"error": msg})
}

// logErr logs the real error server-side and returns a generic 500 (no internals to clients).
func logErr(c *gin.Context, err error) {
	log.Printf("api: %s %s: %v", c.Request.Method, c.Request.URL.Path, err)
	c.JSON(http.StatusInternalServerError, gin.H{"error": "internal server error"})
}

// Bearer API tokens for external pipelines — the raw value is returned exactly once, at creation.
func (h *Handler) createToken(c *gin.Context) {
	var body struct {
		Name string `json:"name"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || strings.TrimSpace(body.Name) == "" {
		badRequest(c, "token name is required")
		return
	}
	name := strings.TrimSpace(body.Name)
	id, raw, err := h.st.CreateToken(currentUser(c).ID, name)
	if err != nil {
		logErr(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"id": id, "name": name, "token": raw})
}

func (h *Handler) listTokens(c *gin.Context) {
	list, err := h.st.ListTokensForUser(currentUser(c).ID)
	if err != nil {
		logErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"tokens": list})
}

func (h *Handler) deleteToken(c *gin.Context) {
	err := h.st.DeleteToken(c.Param("id"), currentUser(c).ID) // owner-scoped in the store
	if errors.Is(err, store.ErrNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "token not found"})
		return
	}
	if err != nil {
		logErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// embedError maps upstream failures: client-side (4xx) -> 400 passthrough, upstream busy
// (503, incl. an open circuit breaker) -> 503 + Retry-After, everything else
// (connection refused, timeout, other 5xx) -> 502.
func embedError(c *gin.Context, err error) {
	var se *embed.ServiceError
	if errors.As(err, &se) && se.Status >= 400 && se.Status < 500 {
		badRequest(c, "bad request to embedder: "+se.Body)
		return
	}
	if errors.As(err, &se) && se.Status == http.StatusServiceUnavailable {
		c.Header("Retry-After", "2")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "embedder busy"})
		return
	}
	log.Printf("api: embedder failure on %s: %v", c.Request.URL.Path, err)
	c.JSON(http.StatusBadGateway, gin.H{"error": "embedder unavailable"})
}
