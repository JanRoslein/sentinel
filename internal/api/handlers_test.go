package api

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"clip_api/internal/auth"
	"clip_api/internal/embed"
	"clip_api/internal/store"
)

// --- fakes ----------------------------------------------------------------------

type indexedCall struct{ CaseID, ID string }

type fakeEmbedder struct {
	failWith  error
	deleteErr error
	delay     time.Duration // simulates slow inference for backpressure tests

	mu       sync.Mutex
	indexed  []indexedCall
	searched []string                  // caseIDs seen by SearchText/SearchImage
	deleted  []string                  // caseIDs passed to DeleteCase
	ks       []int                     // k values seen per search — lets tests assert full-scan fetches
	results  map[string][]embed.Result // caseID -> fake similarity hits (nil = legacy default)
}

func (f *fakeEmbedder) sleep() {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
}

func (f *fakeEmbedder) IndexImage(ctx context.Context, caseID, id string, data []byte, caption string) (string, error) {
	f.sleep()
	if f.failWith != nil {
		return "", f.failWith
	}
	f.mu.Lock()
	f.indexed = append(f.indexed, indexedCall{CaseID: caseID, ID: id})
	f.mu.Unlock()
	return id, nil // echo the client-supplied id, as the Python service does
}

func (f *fakeEmbedder) SearchText(ctx context.Context, caseID, q string, k int) ([]embed.Result, error) {
	f.sleep()
	if f.failWith != nil {
		return nil, f.failWith
	}
	f.mu.Lock()
	f.searched = append(f.searched, caseID)
	f.ks = append(f.ks, k)
	res := f.results[caseID]
	f.mu.Unlock()
	if res == nil {
		res = []embed.Result{{ID: "r1", Score: 0.9, Caption: q}}
	}
	if len(res) > k {
		res = res[:k]
	}
	return res, nil
}

func (f *fakeEmbedder) SearchImage(ctx context.Context, caseID string, data []byte, k int) ([]embed.Result, error) {
	f.sleep()
	if f.failWith != nil {
		return nil, f.failWith
	}
	f.mu.Lock()
	f.searched = append(f.searched, caseID)
	f.ks = append(f.ks, k)
	res := f.results[caseID]
	f.mu.Unlock()
	if res == nil {
		res = []embed.Result{{ID: "r2", Score: 0.8}}
	}
	if len(res) > k {
		res = res[:k]
	}
	return res, nil
}

func (f *fakeEmbedder) DeleteCase(ctx context.Context, caseID string) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.mu.Lock()
	f.deleted = append(f.deleted, caseID)
	f.mu.Unlock()
	return nil
}

// imgBytesFor returns REAL minimal image content whose magic bytes match the file's
// extension — validateImageData sniffs content, so fake literals like "PNG" are rejected.
func imgBytesFor(t *testing.T, name string) []byte {
	t.Helper()
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg":
		return tinyJPEG(t)
	default: // .png and anything else the tests use as a stand-in for png
		return tinyPNG(t)
	}
}

// --- test environment -------------------------------------------------------------

type env struct {
	t       *testing.T
	st      *store.Store
	r       *gin.Engine
	dataDir string
}

func newEnv(t *testing.T, emb Embedder) *env {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dataDir := t.TempDir() // case image files still live on disk; metadata lives in Postgres
	st := openTestStore(t)
	r := gin.New()
	r.UseRawPath = true // same routing semantics as production (main.go) — see TestMalformedCaseIDRejected
	NewHandlerWithLimits(st, emb, embed.MaxConcurrent, dataDir).Register(r)
	return &env{t: t, st: st, r: r, dataDir: dataDir}
}

// openTestStore connects to the throwaway Postgres from scripts/test_db.sh in a fresh,
// per-test schema (duplicated from internal/store — keeps this package's tests self-contained).
func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	dsn := os.Getenv("SENTINEL_TEST_DSN")
	if dsn == "" {
		t.Skip("SENTINEL_TEST_DSN not set — run via scripts/test_db.sh")
	}
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	schemaName := "tst_" + hex.EncodeToString(suffix)
	base, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open base: %v", err)
	}
	defer base.Close()
	if _, err := base.Exec("CREATE SCHEMA " + schemaName); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() { _, _ = base.Exec("DROP SCHEMA IF EXISTS " + schemaName + " CASCADE") })
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	st, err := store.Open(dsn + sep + "search_path=" + schemaName)
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// loginAs provisions a user directly in the store and mints a real session; returns the
// cookie value and CSRF token for authenticated requests.
func (e *env) loginAs(officerID, name string, isAdmin bool) (cookie, csrf string) {
	e.t.Helper()
	hash, err := auth.HashPassword("test-password-123")
	if err != nil {
		e.t.Fatal(err)
	}
	u := store.User{ID: officerID, Name: name, PassHash: hash, IsAdmin: isAdmin}
	if err := e.st.CreateUser(u); err != nil {
		e.t.Fatalf("create user %s: %v", officerID, err)
	}
	se, err := auth.NewSession()
	if err != nil {
		e.t.Fatal(err)
	}
	now := time.Now().UTC()
	row := store.Session{TokenHash: se.TokenHash, UserID: officerID, CSRFToken: se.CSRFToken,
		CreatedAt: now.Format(time.RFC3339), ExpiresAt: se.ExpiresAt.UTC().Format(time.RFC3339)}
	if err := e.st.CreateSession(row); err != nil {
		e.t.Fatal(err)
	}
	return sessionCookie + "=" + se.Token, se.CSRFToken
}

func (e *env) do(method, path, cookie, csrf string, body io.Reader, contentType string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, body)
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	if csrf != "" && method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	wres := httptest.NewRecorder()
	e.r.ServeHTTP(wres, req)
	return wres
}

// doBearer authenticates with an API token instead of a session cookie (no CSRF header).
func (e *env) doBearer(method, path, token string, body io.Reader, contentType string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, body)
	req.Header.Set("Authorization", "Bearer "+token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	wres := httptest.NewRecorder()
	e.r.ServeHTTP(wres, req)
	return wres
}

func (e *env) json(method, path, cookie, csrf string, payload any) *httptest.ResponseRecorder {
	data, _ := json.Marshal(payload)
	return e.do(method, path, cookie, csrf, bytes.NewReader(data), "application/json")
}

// multipart builds a form upload; fileContent == nil means no "file" field.
func (e *env) multipart(path, cookie, csrf string, fields map[string]string, fileContent []byte, filename string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for key, val := range fields {
		if err := w.WriteField(key, val); err != nil {
			e.t.Fatal(err)
		}
	}
	if fileContent != nil {
		fw, err := w.CreateFormFile("file", filename)
		if err != nil {
			e.t.Fatal(err)
		}
		if _, err := fw.Write(fileContent); err != nil {
			e.t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		e.t.Fatal(err)
	}
	return e.do(http.MethodPost, path, cookie, csrf, &buf, w.FormDataContentType())
}

// createCase logs in as owner (if needed), creates a case via the API and returns its id.
func (e *env) createCase(cookie, csrf string) string {
	e.t.Helper()
	wres := e.json(http.MethodPost, "/api/v1/cases", cookie, csrf, map[string]string{"name": "Harbor cam 04"})
	if wres.Code != http.StatusCreated {
		e.t.Fatalf("create case: status = %d body = %s", wres.Code, wres.Body.String())
	}
	var got struct {
		Case store.Case `json:"case"`
	}
	if err := json.Unmarshal(wres.Body.Bytes(), &got); err != nil {
		e.t.Fatal(err)
	}
	return got.Case.ID
}

// --- tests ------------------------------------------------------------------------

// tinyPNG / tinyJPEG return real minimal images so uploads pass the handler's magic-byte
// sniff — fake byte literals like "PNGDATA" would be rejected by validateImageData.
func tinyPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func tinyJPEG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 1, 1)), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestBootstrapRegisterAndLogin(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})

	// status reports the bootstrap window before any account exists
	wres := e.do(http.MethodGet, "/api/auth/status", "", "", nil, "")
	if wres.Code != http.StatusOK || !strings.Contains(wres.Body.String(), `"registration_open":true`) {
		t.Fatalf("status (open): %d %s", wres.Code, wres.Body.String())
	}

	// registration is open: first account becomes admin, later accounts are plain officers
	wres = e.json(http.MethodPost, "/api/auth/register", "", "", map[string]string{"officer_id": "123456"})
	if wres.Code != http.StatusBadRequest {
		t.Fatalf("register without password: status = %d body = %s", wres.Code, wres.Body.String())
	}
	wres = e.json(http.MethodPost, "/api/auth/register", "", "", map[string]string{
		"officer_id": "123456", "name": "Off. Doe", "password": "supersecret"})
	if wres.Code != http.StatusCreated {
		t.Fatalf("register: status = %d body = %s", wres.Code, wres.Body.String())
	}
	var reg struct {
		User struct {
			IsAdmin bool `json:"is_admin"`
		} `json:"user"`
	}
	if err := json.Unmarshal(wres.Body.Bytes(), &reg); err != nil {
		t.Fatal(err)
	}
	if !reg.User.IsAdmin {
		t.Fatalf("first account must be admin: %s", wres.Body.String())
	}

	// open registration: a second account can register, but is NOT admin
	wres = e.json(http.MethodPost, "/api/auth/register", "", "", map[string]string{
		"officer_id": "654321", "name": "Late", "password": "supersecret"})
	if wres.Code != http.StatusCreated {
		t.Fatalf("second register: status = %d body = %s (want 201 — registration is open)", wres.Code, wres.Body.String())
	}
	var reg2 struct {
		User struct {
			IsAdmin bool `json:"is_admin"`
		} `json:"user"`
	}
	if err := json.Unmarshal(wres.Body.Bytes(), &reg2); err != nil {
		t.Fatal(err)
	}
	if reg2.User.IsAdmin {
		t.Fatalf("second account must not be admin: %s", wres.Body.String())
	}

	// duplicate officer ID is rejected with 409
	wres = e.json(http.MethodPost, "/api/auth/register", "", "", map[string]string{
		"officer_id": "654321", "name": "Dup", "password": "supersecret"})
	if wres.Code != http.StatusConflict {
		t.Fatalf("duplicate register: status = %d body = %s (want 409)", wres.Code, wres.Body.String())
	}

	// login: wrong password and unknown ID both get the same 401 (no account enumeration)
	wres = e.json(http.MethodPost, "/api/auth/login", "", "", map[string]string{"officer_id": "123456", "password": "wrong"})
	if wres.Code != http.StatusUnauthorized {
		t.Fatalf("bad password: status = %d body = %s", wres.Code, wres.Body.String())
	}
	wres = e.json(http.MethodPost, "/api/auth/login", "", "", map[string]string{"officer_id": "999999", "password": "supersecret"})
	if wres.Code != http.StatusUnauthorized {
		t.Fatalf("unknown id: status = %d body = %s", wres.Code, wres.Body.String())
	}

	wres = e.json(http.MethodPost, "/api/auth/login", "", "", map[string]string{"officer_id": "123456", "password": "supersecret"})
	if wres.Code != http.StatusOK {
		t.Fatalf("login: status = %d body = %s", wres.Code, wres.Body.String())
	}
	var login struct {
		CSRFToken string `json:"csrf_token"`
	}
	if err := json.Unmarshal(wres.Body.Bytes(), &login); err != nil || login.CSRFToken == "" {
		t.Fatalf("login response missing csrf_token: %s", wres.Body.String())
	}
	cookieHdr := wres.Result().Header.Get("Set-Cookie")
	if !strings.Contains(cookieHdr, sessionCookie+"=") || !strings.Contains(cookieHdr, "HttpOnly") {
		t.Fatalf("session cookie not set correctly: %q", cookieHdr)
	}

	// the issued cookie works for a read (GET is CSRF-exempt)
	pair := strings.SplitN(strings.SplitN(cookieHdr, ";", 2)[0], "=", 2) // "sentinel_session=<token>"
	wres = e.do(http.MethodGet, "/api/v1/cases", pair[0]+"="+pair[1], "", nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("list cases with session: status = %d body = %s", wres.Code, wres.Body.String())
	}

	// /me restores user + CSRF for SPA reloads; registration is now closed
	wres = e.do(http.MethodGet, "/api/auth/me", pair[0]+"="+pair[1], "", nil, "")
	if wres.Code != http.StatusOK || !strings.Contains(wres.Body.String(), login.CSRFToken) {
		t.Fatalf("me: status = %d body = %s", wres.Code, wres.Body.String())
	}
	wres = e.do(http.MethodGet, "/api/auth/status", "", "", nil, "")
	if !strings.Contains(wres.Body.String(), `"registration_open":false`) {
		t.Fatalf("status (closed): %s", wres.Body.String())
	}
}

func TestAPITokensAndBearerAuth(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	cookie, csrf := e.loginAs("100001", "Owner", true)

	// create a token via the API — raw value returned exactly once
	wres := e.json(http.MethodPost, "/api/v1/tokens", cookie, csrf, map[string]string{"name": "pipeline"})
	if wres.Code != http.StatusCreated {
		t.Fatalf("create token: %d %s", wres.Code, wres.Body.String())
	}
	var created struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(wres.Body.Bytes(), &created); err != nil || len(created.Token) != 64 || created.ID == "" {
		t.Fatalf("create token response: %s", wres.Body.String())
	}

	// the list shows metadata but never the raw token
	wres = e.do(http.MethodGet, "/api/v1/tokens", cookie, "", nil, "")
	if wres.Code != http.StatusOK || strings.Contains(wres.Body.String(), created.Token) {
		t.Fatalf("list tokens: %d %s (must not contain the raw token)", wres.Code, wres.Body.String())
	}

	// bearer auth works without a cookie and without CSRF
	wres = e.doBearer(http.MethodGet, "/api/auth/me", created.Token, nil, "")
	if wres.Code != http.StatusOK || !strings.Contains(wres.Body.String(), "100001") {
		t.Fatalf("bearer /me: %d %s", wres.Code, wres.Body.String())
	}

	// bearer mutations skip CSRF (the header IS the credential)
	wres = e.doBearer(http.MethodPost, "/api/v1/cases", created.Token, bytes.NewReader([]byte(`{"name":"via token"}`)), "application/json")
	if wres.Code != http.StatusCreated {
		t.Fatalf("bearer create case: %d %s (CSRF must be exempt for bearer)", wres.Code, wres.Body.String())
	}

	// wrong token → 401
	wres = e.doBearer(http.MethodGet, "/api/auth/me", "deadbeef", nil, "")
	if wres.Code != http.StatusUnauthorized {
		t.Fatalf("bad token: %d %s (want 401)", wres.Code, wres.Body.String())
	}

	// revoking a token stops it working immediately
	wres = e.do(http.MethodDelete, "/api/v1/tokens/"+created.ID, cookie, csrf, nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("delete token: %d %s", wres.Code, wres.Body.String())
	}
	wres = e.doBearer(http.MethodGet, "/api/auth/me", created.Token, nil, "")
	if wres.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token still works: %d %s (want 401)", wres.Code, wres.Body.String())
	}
}

func TestTokenDeleteIsOwnerScoped(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	cookieA, csrfA := e.loginAs("200001", "Officer A", true)
	cookieB, csrfB := e.loginAs("200002", "Officer B", false)

	mkToken := func(cookie, csrf string) (id, raw string) {
		wres := e.json(http.MethodPost, "/api/v1/tokens", cookie, csrf, map[string]string{"name": "pipeline"})
		if wres.Code != http.StatusCreated {
			t.Fatalf("create token: %d %s", wres.Code, wres.Body.String())
		}
		var c struct {
			ID    string `json:"id"`
			Token string `json:"token"`
		}
		if err := json.Unmarshal(wres.Body.Bytes(), &c); err != nil || c.ID == "" || len(c.Token) != 64 {
			t.Fatalf("create token response: %s", wres.Body.String())
		}
		return c.ID, c.Token
	}

	idA, rawA := mkToken(cookieA, csrfA)
	idB, rawB := mkToken(cookieB, csrfB)

	// A cannot revoke B's token — it is unknown to them (404, no enumeration).
	wres := e.do(http.MethodDelete, "/api/v1/tokens/"+idB, cookieA, csrfA, nil, "")
	if wres.Code != http.StatusNotFound {
		t.Fatalf("cross-user delete: status = %d body = %s (want 404)", wres.Code, wres.Body.String())
	}

	// B's token still authenticates after A's attempt.
	wres = e.doBearer(http.MethodGet, "/api/auth/me", rawB, nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("victim token broken by cross-user delete: %d %s (want 200)", wres.Code, wres.Body.String())
	}

	// A can revoke their own token; it stops working immediately.
	wres = e.do(http.MethodDelete, "/api/v1/tokens/"+idA, cookieA, csrfA, nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("own delete: status = %d body = %s", wres.Code, wres.Body.String())
	}
	wres = e.doBearer(http.MethodGet, "/api/auth/me", rawA, nil, "")
	if wres.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token still works: %d %s (want 401)", wres.Code, wres.Body.String())
	}
}

func TestLoginRateLimit(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})

	// Five failed logins for the same officer ID are tolerated (uniform 401s)...
	for i := 0; i < 5; i++ {
		wres := e.json(http.MethodPost, "/api/auth/login", "", "", map[string]string{
			"officer_id": "765432", "password": "wrong-password"})
		if wres.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status = %d body = %s (want 401)", i+1, wres.Code, wres.Body.String())
		}
	}

	// ...but the sixth attempt within the window is rate-limited with a Retry-After hint.
	wres := e.json(http.MethodPost, "/api/auth/login", "", "", map[string]string{
		"officer_id": "765432", "password": "wrong-password"})
	if wres.Code != http.StatusTooManyRequests {
		t.Fatalf("attempt 6: status = %d body = %s (want 429)", wres.Code, wres.Body.String())
	}
	if ra := wres.Header().Get("Retry-After"); ra == "" {
		t.Fatal("429 must carry a Retry-After header")
	}

	// The limiter keys on officer_id — other officers are unaffected.
	wres = e.json(http.MethodPost, "/api/auth/login", "", "", map[string]string{
		"officer_id": "765431", "password": "wrong-password"})
	if wres.Code != http.StatusUnauthorized {
		t.Fatalf("other officer: status = %d body = %s (want 401, not a global lockout)", wres.Code, wres.Body.String())
	}
}

func TestRegisterRateLimit(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})

	// A successful registration consumes no budget — only failures do.
	wres := e.json(http.MethodPost, "/api/auth/register", "", "", map[string]string{
		"officer_id": "867530", "name": "First", "password": "supersecret"})
	if wres.Code != http.StatusCreated {
		t.Fatalf("first register: status = %d body = %s (want 201)", wres.Code, wres.Body.String())
	}

	// Five failed attempts (duplicate ID) fill the global registration window...
	for i := 0; i < 5; i++ {
		wres := e.json(http.MethodPost, "/api/auth/register", "", "", map[string]string{
			"officer_id": "867530", "name": "Squatter", "password": "supersecret"})
		if wres.Code != http.StatusConflict {
			t.Fatalf("duplicate %d: status = %d body = %s (want 409)", i+1, wres.Code, wres.Body.String())
		}
	}

	// ...so the next registration attempt — even for a fresh, valid ID — is throttled.
	wres = e.json(http.MethodPost, "/api/auth/register", "", "", map[string]string{
		"officer_id": "867531", "name": "Fresh", "password": "supersecret"})
	if wres.Code != http.StatusTooManyRequests {
		t.Fatalf("register after 5 failures: status = %d body = %s (want 429)", wres.Code, wres.Body.String())
	}
	if ra := wres.Header().Get("Retry-After"); ra == "" {
		t.Fatal("429 must carry a Retry-After header")
	}
}

func TestSecureCookieFlag(t *testing.T) {
	// Default (plain-HTTP internal network): session cookie must NOT be Secure.
	e := newEnv(t, &fakeEmbedder{})
	e.loginAs("400001", "Plain Guy", true) // password is the fixed test-password-123
	wres := e.json(http.MethodPost, "/api/auth/login", "", "", map[string]string{
		"officer_id": "400001", "password": "test-password-123"})
	if wres.Code != http.StatusOK {
		t.Fatalf("login: status = %d body = %s", wres.Code, wres.Body.String())
	}
	sc := wres.Result().Header.Get("Set-Cookie")
	if !strings.Contains(sc, sessionCookie+"=") || strings.Contains(sc, "; Secure") {
		t.Fatalf("default cookie must be set without Secure: %q", sc)
	}

	// COOKIE_SECURE=1 (TLS deployments): the same login must mark the cookie Secure.
	t.Setenv("COOKIE_SECURE", "1")
	e2 := newEnv(t, &fakeEmbedder{})
	e2.loginAs("400002", "Secure Guy", true)
	wres = e2.json(http.MethodPost, "/api/auth/login", "", "", map[string]string{
		"officer_id": "400002", "password": "test-password-123"})
	if wres.Code != http.StatusOK {
		t.Fatalf("login (secure): status = %d body = %s", wres.Code, wres.Body.String())
	}
	sc = wres.Result().Header.Get("Set-Cookie")
	if !strings.Contains(sc, "; Secure") {
		t.Fatalf("COOKIE_SECURE=1 must set the Secure flag: %q", sc)
	}
}

func TestMalformedCaseIDRejected(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	ownerC, _ := e.loginAs("100001", "Owner", true)

	// Path-traversal attempt: must be a clean 400 — not a 500, never filesystem access.
	wres := e.do(http.MethodGet, "/api/v1/cases/..%2Fetc/images", ownerC, "", nil, "")
	if wres.Code != http.StatusBadRequest {
		t.Fatalf("traversal id: status = %d body = %s (want 400)", wres.Code, wres.Body.String())
	}

	// Plain non-UUID id: also a clean 400.
	wres = e.do(http.MethodGet, "/api/v1/cases/not-a-uuid/images", ownerC, "", nil, "")
	if wres.Code != http.StatusBadRequest {
		t.Fatalf("non-uuid id: status = %d body = %s (want 400)", wres.Code, wres.Body.String())
	}

	// A well-formed UUID still routes normally (unknown case -> 404 from the role check).
	wres = e.do(http.MethodGet, "/api/v1/cases/30751135-56c5-4ad8-82a0-0b1bbabb17d6/images", ownerC, "", nil, "")
	if wres.Code != http.StatusNotFound {
		t.Fatalf("valid uuid: status = %d body = %s (want 404)", wres.Code, wres.Body.String())
	}
}

func TestAuthAndCSRFEnforced(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	cookie, csrf := e.loginAs("100001", "Owner", true)

	wres := e.do(http.MethodGet, "/api/v1/cases", "", "", nil, "")
	if wres.Code != http.StatusUnauthorized {
		t.Fatalf("no session: status = %d body = %s", wres.Code, wres.Body.String())
	}

	// mutation without CSRF token -> 403 even with a valid session
	wres = e.do(http.MethodPost, "/api/v1/cases", cookie, "", bytes.NewReader([]byte(`{"name":"x"}`)), "application/json")
	if wres.Code != http.StatusForbidden || !strings.Contains(wres.Body.String(), "csrf") {
		t.Fatalf("missing csrf: status = %d body = %s", wres.Code, wres.Body.String())
	}
	// wrong CSRF token -> 403
	wres = e.do(http.MethodPost, "/api/v1/cases", cookie, "deadbeef", bytes.NewReader([]byte(`{"name":"x"}`)), "application/json")
	if wres.Code != http.StatusForbidden {
		t.Fatalf("wrong csrf: status = %d body = %s", wres.Code, wres.Body.String())
	}
	// correct token -> allowed
	wres = e.json(http.MethodPost, "/api/v1/cases", cookie, csrf, map[string]string{"name": "x"})
	if wres.Code != http.StatusCreated {
		t.Fatalf("valid csrf: status = %d body = %s", wres.Code, wres.Body.String())
	}
}

func TestCaseAccessControl(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	viewerC, viewerS := e.loginAs("200002", "Viewer", false)
	strangerC, strangerS := e.loginAs("300003", "Stranger", false)

	caseID := e.createCase(ownerC, ownerS)

	// no grant -> 403 for everyone but the owner
	wres := e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/images", strangerC, strangerS, nil, "")
	if wres.Code != http.StatusForbidden {
		t.Fatalf("stranger list images: status = %d body = %s", wres.Code, wres.Body.String())
	}

	// owner grants viewer role to 200002
	wres = e.json(http.MethodPost, "/api/v1/cases/"+caseID+"/access", ownerC, ownerS,
		map[string]string{"user_id": "200002", "role": "viewer"})
	if wres.Code != http.StatusOK {
		t.Fatalf("grant: status = %d body = %s", wres.Code, wres.Body.String())
	}

	wres = e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/images", viewerC, viewerS, nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("viewer list images after grant: status = %d body = %s", wres.Code, wres.Body.String())
	}

	// viewers may search but not upload or manage access
	wres = e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/search/text?q=cat", viewerC, "", nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("viewer search: status = %d body = %s", wres.Code, wres.Body.String())
	}
	wres = e.multipart("/api/v1/cases/"+caseID+"/index", viewerC, viewerS, nil, tinyPNG(t), "a.png")
	if wres.Code != http.StatusForbidden {
		t.Fatalf("viewer upload must be 403: status = %d body = %s", wres.Code, wres.Body.String())
	}
	wres = e.json(http.MethodPost, "/api/v1/cases/"+caseID+"/access", viewerC, viewerS,
		map[string]string{"user_id": "300003", "role": "viewer"})
	if wres.Code != http.StatusForbidden {
		t.Fatalf("viewer grant must be 403: status = %d body = %s", wres.Code, wres.Body.String())
	}

	// only the owner may delete
	wres = e.do(http.MethodDelete, "/api/v1/cases/"+caseID, strangerC, strangerS, nil, "")
	if wres.Code != http.StatusForbidden {
		t.Fatalf("stranger delete must be 403: status = %d body = %s", wres.Code, wres.Body.String())
	}

	// revoke removes access again
	wres = e.do(http.MethodDelete, "/api/v1/cases/"+caseID+"/access?user_id=200002", ownerC, ownerS, nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("revoke: status = %d body = %s", wres.Code, wres.Body.String())
	}
	wres = e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/images", viewerC, viewerS, nil, "")
	if wres.Code != http.StatusForbidden {
		t.Fatalf("viewer after revoke must be 403: status = %d body = %s", wres.Code, wres.Body.String())
	}
}

func TestIndexImageStoresFileAndRecordsRow(t *testing.T) {
	fake := &fakeEmbedder{}
	e := newEnv(t, fake)
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	caseID := e.createCase(ownerC, ownerS)

	pngBytes := tinyPNG(t) // real magic bytes — the handler sniffs content against the extension
	wres := e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS,
		map[string]string{"caption": "a cat"}, pngBytes, "photo.png")
	if wres.Code != http.StatusCreated {
		t.Fatalf("index: status = %d body = %s", wres.Code, wres.Body.String())
	}
	var got struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(wres.Body.Bytes(), &got); err != nil || got.ID == "" {
		t.Fatalf("bad id in response: %s", wres.Body.String())
	}

	// the embedder must have been called with this case and the client-supplied id
	fake.mu.Lock()
	calls := append([]indexedCall{}, fake.indexed...)
	fake.mu.Unlock()
	if len(calls) != 1 || calls[0].CaseID != caseID || calls[0].ID != got.ID {
		t.Fatalf("embedder calls = %+v, want one call for case %s id %s", calls, caseID, got.ID)
	}

	imgs, err := e.st.ListImagesForCase(caseID)
	if err != nil || len(imgs) != 1 {
		t.Fatalf("ListImagesForCase: %v %+v", err, imgs)
	}
	full := filepath.Join(e.dataDir, "cases", caseID, "images", imgs[0].Filename)
	data, err := os.ReadFile(full)
	if err != nil || !bytes.Equal(data, pngBytes) {
		t.Fatalf("stored file: %v", err)
	}
	if imgs[0].Caption != "a cat" || imgs[0].Status != "indexed" {
		t.Fatalf("image row = %+v", imgs[0])
	}

	// the lightbox endpoint serves the bytes back
	wres = e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/images/"+imgs[0].ID+"/file", ownerC, "", nil, "")
	if wres.Code != http.StatusOK || !bytes.Equal(wres.Body.Bytes(), pngBytes) {
		t.Fatalf("image file: status = %d", wres.Code)
	}
}

func TestUploadPersistsOriginalName(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	caseID := e.createCase(ownerC, ownerS)

	wres := e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, tinyJPEG(t), "ZÁZNAM_0451.jpg") // .jpg name needs JPEG content
	if wres.Code != http.StatusCreated {
		t.Fatalf("index: status = %d body = %s", wres.Code, wres.Body.String())
	}
	var got struct {
		ID           string `json:"id"`
		Filename     string `json:"filename"`
		OriginalName string `json:"original_name"`
	}
	if err := json.Unmarshal(wres.Body.Bytes(), &got); err != nil || got.OriginalName != "ZÁZNAM_0451.jpg" {
		t.Fatalf("201 response must carry original_name: %s", wres.Body.String())
	}

	imgs, err := e.st.ListImagesForCase(caseID)
	if err != nil || len(imgs) != 1 {
		t.Fatalf("ListImagesForCase: %v %+v", err, imgs)
	}
	if imgs[0].OriginalName != "ZÁZNAM_0451.jpg" {
		t.Fatalf("row original_name = %q (want ZÁZNAM_0451.jpg)", imgs[0].OriginalName)
	}
	if imgs[0].Filename == "ZÁZNAM_0451.jpg" || !strings.HasSuffix(imgs[0].Filename, ".jpg") {
		t.Fatalf("stored filename must stay the uuid-based name: %q", imgs[0].Filename)
	}

	// the list endpoint exposes original_name for the UI (raw store.Image serialization)
	wres = e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/images", ownerC, "", nil, "")
	if wres.Code != http.StatusOK || !strings.Contains(wres.Body.String(), `"original_name":"ZÁZNAM_0451.jpg"`) {
		t.Fatalf("list images: status = %d body = %s", wres.Code, wres.Body.String())
	}
}

func TestZipEntryName(t *testing.T) {
	cases := []struct {
		name string
		im   store.Image
		want string
	}{
		{"original name kept as-is", store.Image{ID: "i1", Filename: "a.png", OriginalName: "ZÁZNAM_0451.jpg"}, "ZÁZNAM_0451.jpg"},
		{"legacy row falls back to stored name", store.Image{ID: "i2", Filename: "b7c9d0e1-2f3a-4b5c-8d6e-7f8a9b0c1d2e.png"}, "b7c9d0e1-2f3a-4b5c-8d6e-7f8a9b0c1d2e.png"},
		{"path components stripped", store.Image{ID: "i3", Filename: "x.png", OriginalName: `..\..\evil\photo.png`}, "photo.png"},
		{"dot name falls back to id+ext", store.Image{ID: "i4", Filename: "y.jpg", OriginalName: "."}, "i4.jpg"},
	}
	for _, tc := range cases {
		if got := zipEntryName(tc.im, map[string]int{}); got != tc.want {
			t.Errorf("%s: zipEntryName = %q, want %q", tc.name, got, tc.want)
		}
	}

	// dedup within one export: second occurrence gets " (2)" before the extension
	used := map[string]int{}
	if got := zipEntryName(store.Image{ID: "i5", Filename: "p.png", OriginalName: "photo.png"}, used); got != "photo.png" {
		t.Errorf("first = %q, want photo.png", got)
	}
	if got := zipEntryName(store.Image{ID: "i6", Filename: "q.png", OriginalName: "photo.png"}, used); got != "photo (2).png" {
		t.Errorf("second = %q, want photo (2).png", got)
	}

	// case-insensitive collision is deduped too (Windows extraction is case-insensitive)
	used = map[string]int{}
	if got := zipEntryName(store.Image{ID: "i7", Filename: "r.jpg", OriginalName: "IMG_001.jpg"}, used); got != "IMG_001.jpg" {
		t.Errorf("first = %q, want IMG_001.jpg", got)
	}
	if got := zipEntryName(store.Image{ID: "i8", Filename: "s.JPG", OriginalName: "img_001.JPG"}, used); got != "img_001 (2).JPG" {
		t.Errorf("second = %q, want img_001 (2).JPG", got)
	}

	// dotfile has no stem to split — the whole name is suffixed
	used = map[string]int{}
	if got := zipEntryName(store.Image{ID: "i9", Filename: "t.png", OriginalName: ".hidden"}, used); got != ".hidden" {
		t.Errorf("first = %q, want .hidden", got)
	}
	if got := zipEntryName(store.Image{ID: "i10", Filename: "u.png", OriginalName: ".hidden"}, used); got != ".hidden (2)" {
		t.Errorf("second = %q, want .hidden (2)", got)
	}
}

func TestDownloadZipUsesOriginalNames(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	caseID := e.createCase(ownerC, ownerS)

	indexImg := func(name string) string {
		wres := e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, imgBytesFor(t, name), name)
		if wres.Code != http.StatusCreated {
			t.Fatalf("index %s: %d %s", name, wres.Code, wres.Body.String())
		}
		var got struct {
			ID string `json:"id"`
		}
		json.Unmarshal(wres.Body.Bytes(), &got)
		return got.ID
	}
	idRed := indexImg("red.png")
	idA := indexImg("IMG_001.jpg")
	idB := indexImg("img_001.JPG") // case-insensitive collision with the previous name

	wres := e.json(http.MethodPost, "/api/v1/cases/"+caseID+"/download", ownerC, ownerS,
		map[string]any{"image_ids": []string{idRed, idA, idB}})
	if wres.Code != http.StatusOK {
		t.Fatalf("download: status = %d body = %s", wres.Code, wres.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(wres.Body.Bytes()), int64(wres.Body.Len()))
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	names := make([]string, 0, len(zr.File))
	for _, f := range zr.File {
		names = append(names, f.Name)
	}

	plainRe := regexp.MustCompile(`(?i)^img_001\.jpg$`)
	dupRe := regexp.MustCompile(`(?i)^img_001 \(2\)\.jpg$`)
	var reds, plains, dups int
	for _, n := range names {
		switch {
		case n == "red.png":
			reds++
		case plainRe.MatchString(n):
			plains++
		case dupRe.MatchString(n):
			dups++
		default:
			t.Fatalf("unexpected zip entry %q (entries: %v)", n, names)
		}
	}
	if len(names) != 3 || reds != 1 || plains != 1 || dups != 1 {
		t.Fatalf("zip entries = %v — want one red.png, one plain IMG_001 (either case), one suffixed", names)
	}
}

func TestDownloadZipDedupsRepeatedOriginalNames(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	caseID := e.createCase(ownerC, ownerS)

	indexImg := func(name string) string {
		wres := e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, imgBytesFor(t, name), name)
		if wres.Code != http.StatusCreated {
			t.Fatalf("index %s: %d %s", name, wres.Code, wres.Body.String())
		}
		var got struct {
			ID string `json:"id"`
		}
		json.Unmarshal(wres.Body.Bytes(), &got)
		return got.ID
	}
	id1 := indexImg("photo.png") // two distinct files sharing one original name
	id2 := indexImg("photo.png")

	wres := e.json(http.MethodPost, "/api/v1/cases/"+caseID+"/download", ownerC, ownerS,
		map[string]any{"image_ids": []string{id1, id2}})
	if wres.Code != http.StatusOK {
		t.Fatalf("download: status = %d body = %s", wres.Code, wres.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(wres.Body.Bytes()), int64(wres.Body.Len()))
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	names := make([]string, 0, len(zr.File))
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	sort.Strings(names)
	want := []string{"photo (2).png", "photo.png"}
	if len(names) != 2 || names[0] != want[0] || names[1] != want[1] {
		t.Fatalf("zip entries = %v, want %v", names, want)
	}
}

func TestDownloadZipLegacyFallsBackToStoredName(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	caseID := e.createCase(ownerC, ownerS)

	// legacy row: original name was never persisted (pre-migration data shape)
	id := "123e4567-e89b-12d3-a456-426614174000"
	storedName := id + ".png"
	if err := e.st.AddImage(store.Image{ID: id, CaseID: caseID, Filename: storedName}); err != nil {
		t.Fatalf("AddImage legacy row: %v", err)
	}
	dir := filepath.Join(e.dataDir, "cases", caseID, "images")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, storedName), []byte("LEGACY"), 0o644); err != nil {
		t.Fatal(err)
	}

	wres := e.json(http.MethodPost, "/api/v1/cases/"+caseID+"/download", ownerC, ownerS,
		map[string]any{"image_ids": []string{id}})
	if wres.Code != http.StatusOK {
		t.Fatalf("download: status = %d body = %s", wres.Code, wres.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(wres.Body.Bytes()), int64(wres.Body.Len()))
	if err != nil || len(zr.File) != 1 {
		t.Fatalf("zip: %v (entries=%d)", err, len(zr.File))
	}
	if zr.File[0].Name != storedName {
		t.Fatalf("legacy entry = %q, want the stored name %q", zr.File[0].Name, storedName)
	}
}

func TestIndexRejectsBadTypeAndMissingFile(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	caseID := e.createCase(ownerC, ownerS)

	wres := e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, []byte("MZ..."), "virus.exe")
	if wres.Code != http.StatusBadRequest || !strings.Contains(wres.Body.String(), "unsupported image type") {
		t.Fatalf("bad ext: status = %d body = %s", wres.Code, wres.Body.String())
	}
	wres = e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, nil, "")
	if wres.Code != http.StatusBadRequest || !strings.Contains(wres.Body.String(), "file") {
		t.Fatalf("missing file: status = %d body = %s", wres.Code, wres.Body.String())
	}
}

func TestIndexRejectsContentMismatch(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	caseID := e.createCase(ownerC, ownerS)

	// PNG content under a .jpg name — the extension check passes, the magic-byte sniff must not
	wres := e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, tinyPNG(t), "photo.jpg")
	if wres.Code != http.StatusBadRequest || !strings.Contains(wres.Body.String(), "does not match") {
		t.Fatalf("png-as-jpg: status = %d body = %s", wres.Code, wres.Body.String())
	}
	// garbage content under a valid extension — no magic bytes at all
	wres = e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, []byte("definitely not an image"), "photo.png")
	if wres.Code != http.StatusBadRequest || !strings.Contains(wres.Body.String(), "not a recognized image file") {
		t.Fatalf("garbage-as-png: status = %d body = %s", wres.Code, wres.Body.String())
	}
	// rejected uploads must leave no rows and no files behind
	if imgs, err := e.st.ListImagesForCase(caseID); err != nil || len(imgs) != 0 {
		t.Fatalf("rejected uploads must not leave rows: %v %+v", err, imgs)
	}
}

func TestSearchImageRejectsGarbage(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	caseID := e.createCase(ownerC, ownerS)

	wres := e.multipart("/api/v1/cases/"+caseID+"/search/image", ownerC, ownerS, map[string]string{"k": "5"}, []byte("not an image"), "ref.bin")
	if wres.Code != http.StatusBadRequest || !strings.Contains(wres.Body.String(), "not a recognized image file") {
		t.Fatalf("garbage search: status = %d body = %s", wres.Code, wres.Body.String())
	}
	// real content still works — stateless search accepts any decodable type (no extension requirement)
	wres = e.multipart("/api/v1/cases/"+caseID+"/search/image", ownerC, ownerS, map[string]string{"k": "5"}, tinyPNG(t), "query")
	if wres.Code != http.StatusOK {
		t.Fatalf("png search: status = %d body = %s", wres.Code, wres.Body.String())
	}
}

func TestIndexRejectsOverCap(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	caseID := e.createCase(ownerC, ownerS)

	big := make([]byte, maxUploadBytes+1) // 64 MiB + 1 — just over the cap
	copy(big, tinyPNG(t))                 // valid magic bytes: size is what must fail here
	wres := e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, big, "big.png")
	if wres.Code != http.StatusBadRequest || !strings.Contains(wres.Body.String(), "file exceeds 64 MiB limit") {
		t.Fatalf("over cap: status = %d body = %s", wres.Code, wres.Body.String())
	}
}

func TestIndexProgressReportsIndexedCount(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	strangerC, _ := e.loginAs("300002", "Stranger", false)
	caseID := e.createCase(ownerC, ownerS)

	// no access -> 403 before any count is served (no case enumeration via this endpoint)
	wres := e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/index/progress", strangerC, "", nil, "")
	if wres.Code != http.StatusForbidden {
		t.Fatalf("stranger progress: status = %d body = %s", wres.Code, wres.Body.String())
	}

	// empty case -> 0
	wres = e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/index/progress", ownerC, "", nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("empty progress: status = %d body = %s", wres.Code, wres.Body.String())
	}
	var got struct {
		Indexed int `json:"indexed"`
	}
	if err := json.Unmarshal(wres.Body.Bytes(), &got); err != nil || got.Indexed != 0 {
		t.Fatalf("empty progress body: %q (err=%v)", wres.Body.String(), err)
	}

	// three indexed images -> 3
	pngBytes := tinyPNG(t)
	for i := 0; i < 3; i++ {
		wres = e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, pngBytes, "photo.png")
		if wres.Code != http.StatusCreated {
			t.Fatalf("index %d: status = %d body = %s", i, wres.Code, wres.Body.String())
		}
	}
	wres = e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/index/progress", ownerC, "", nil, "")
	if err := json.NewDecoder(wres.Body).Decode(&got); err != nil || got.Indexed != 3 {
		t.Fatalf("progress after 3 indexes: status = %d body = %q (err=%v)", wres.Code, wres.Body.String(), err)
	}

	// deleting one image drops the count again
	imgs, err := e.st.ListImagesForCase(caseID)
	if err != nil || len(imgs) != 3 {
		t.Fatalf("ListImagesForCase: %v %+v", err, imgs)
	}
	wres = e.do(http.MethodDelete, "/api/v1/cases/"+caseID+"/images/"+imgs[0].ID, ownerC, ownerS, nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("delete image: status = %d body = %s", wres.Code, wres.Body.String())
	}
	wres = e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/index/progress", ownerC, "", nil, "")
	if err := json.NewDecoder(wres.Body).Decode(&got); err != nil || got.Indexed != 2 {
		t.Fatalf("progress after delete: status = %d body = %q (err=%v)", wres.Code, wres.Body.String(), err)
	}
}

// TestIndexProgressBatch covers the multi-case upload dock's polling endpoint: one request
// must answer for MANY cases at once, omit inaccessible/unknown ids silently, and reject
// malformed input cleanly.
func TestIndexProgressBatch(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	strangerC, _ := e.loginAs("300002", "Stranger", false)
	caseA := e.createCase(ownerC, ownerS)
	caseB := e.createCase(ownerC, ownerS)

	pngBytes := tinyPNG(t)
	for i := 0; i < 2; i++ { // case A gets 2 indexed images, case B stays empty
		wres := e.multipart("/api/v1/cases/"+caseA+"/index", ownerC, ownerS, nil, pngBytes, "a.png")
		if wres.Code != http.StatusCreated {
			t.Fatalf("index a%d: status = %d body = %s", i, wres.Code, wres.Body.String())
		}
	}

	// missing cases param -> 400 before any DB work
	wres := e.do(http.MethodGet, "/api/v1/cases/progress", ownerC, "", nil, "")
	if wres.Code != http.StatusBadRequest {
		t.Fatalf("no cases param: status = %d body = %s", wres.Code, wres.Body.String())
	}

	// malformed id in the list -> clean 400 (no enumeration, no partial answers)
	wres = e.do(http.MethodGet, "/api/v1/cases/progress?cases="+caseA+",not-a-uuid", ownerC, "", nil, "")
	if wres.Code != http.StatusBadRequest {
		t.Fatalf("malformed id: status = %d body = %s", wres.Code, wres.Body.String())
	}

	// both owned cases in ONE request -> counts for each; stranger's request omits them entirely
	wres = e.do(http.MethodGet, "/api/v1/cases/progress?cases="+caseA+","+caseB, ownerC, "", nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("batch progress: status = %d body = %s", wres.Code, wres.Body.String())
	}
	var got struct {
		Counts map[string]int `json:"counts"`
	}
	if err := json.Unmarshal(wres.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v body = %q", err, wres.Body.String())
	}
	if got.Counts[caseA] != 2 || got.Counts[caseB] != 0 {
		t.Fatalf("counts = %v (want %s=2, %s=0)", got.Counts, caseA, caseB)
	}
	wres = e.do(http.MethodGet, "/api/v1/cases/progress?cases="+caseA+","+caseB, strangerC, "", nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("stranger batch: status = %d", wres.Code)
	}
	got.Counts = map[string]int{}
	if err := json.Unmarshal(wres.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Counts) != 0 {
		t.Fatalf("stranger must not see counts for cases it cannot access: %v", got.Counts)
	}

	// unknown-but-well-formed id is silently omitted (same no-enumeration stance as listCases)
	wres = e.do(http.MethodGet, "/api/v1/cases/progress?cases="+caseA+","+uuid.NewString(), ownerC, "", nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("unknown id: status = %d", wres.Code)
	}
	got.Counts = map[string]int{}
	if err := json.Unmarshal(wres.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Counts) != 1 || got.Counts[caseA] != 2 {
		t.Fatalf("counts with unknown id = %v (want only %s=2)", got.Counts, caseA)
	}

	// duplicate ids collapse; more than maxProgressCases -> 400
	wres = e.do(http.MethodGet, "/api/v1/cases/progress?cases="+caseA+","+caseA, ownerC, "", nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("dup ids: status = %d", wres.Code)
	}
	many := make([]string, maxProgressCases+1)
	for i := range many {
		many[i] = uuid.NewString()
	}
	wres = e.do(http.MethodGet, "/api/v1/cases/progress?cases="+strings.Join(many, ","), ownerC, "", nil, "")
	if wres.Code != http.StatusBadRequest {
		t.Fatalf("over cap: status = %d body = %s", wres.Code, wres.Body.String())
	}
}

// TestConcurrentIndexAcrossCases hammers the index endpoint from several cases AT THE SAME
// TIME — the multi-case upload dock's whole premise is that one user can push images into
// case A and case B concurrently. Verifies: no cross-case contamination (each image lands in
// its own case), every upload succeeds under concurrency, and the batched progress endpoint
// answers while the uploads are still running.
func TestConcurrentIndexAcrossCases(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	caseA := e.createCase(ownerC, ownerS)
	caseB := e.createCase(ownerC, ownerS)

	const perCase = 6
	pngBytes := tinyPNG(t)

	// mid-flight poll: while uploads are running, the batched endpoint must answer for both
	// cases without blocking or erroring (counts may lag — that is exactly what polling tolerates).
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		for i := 0; i < 3; i++ {
			wres := e.do(http.MethodGet, "/api/v1/cases/progress?cases="+caseA+","+caseB, ownerC, "", nil, "")
			if wres.Code != http.StatusOK {
				t.Errorf("mid-flight poll: status = %d body = %s", wres.Code, wres.Body.String())
				return
			}
			var got struct {
				Counts map[string]int `json:"counts"`
			}
			if err := json.Unmarshal(wres.Body.Bytes(), &got); err != nil {
				t.Errorf("mid-flight poll decode: %v", err)
				return
			}
			if _, ok := got.Counts[caseA]; !ok {
				t.Errorf("mid-flight poll missing case A: %v", got.Counts)
				return
			}
		}
	}()

	var wg sync.WaitGroup
	errCh := make(chan error, perCase*2)
	for _, tc := range []struct{ caseID, prefix string }{{caseA, "a"}, {caseB, "b"}} {
		for i := 0; i < perCase; i++ {
			wg.Add(1)
			go func(caseID, name string) {
				defer wg.Done()
				wres := e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, pngBytes, name+".png")
				if wres.Code != http.StatusCreated {
					errCh <- fmt.Errorf("index %s: status = %d body = %s", name, wres.Code, wres.Body.String())
				}
			}(tc.caseID, fmt.Sprintf("%s%d", tc.prefix, i))
		}
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	<-pollDone

	// every image landed in the RIGHT case — no contamination between concurrent batches
	for _, tc := range []struct {
		caseID string
		prefix string
		want   int
	}{{caseA, "a", perCase}, {caseB, "b", perCase}} {
		imgs, err := e.st.ListImagesForCase(tc.caseID)
		if err != nil {
			t.Fatalf("ListImagesForCase(%s): %v", tc.caseID, err)
		}
		if len(imgs) != tc.want {
			t.Fatalf("case %s: got %d images, want %d", tc.prefix, len(imgs), tc.want)
		}
		for _, im := range imgs {
			if im.CaseID != tc.caseID {
				t.Fatalf("image %s in wrong case %s (want %s)", im.ID, im.CaseID, tc.caseID)
			}
		}
	}

	// after everything settled, the batched endpoint reports exact per-case counts in one shot
	wres := e.do(http.MethodGet, "/api/v1/cases/progress?cases="+caseA+","+caseB, ownerC, "", nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("final poll: status = %d body = %s", wres.Code, wres.Body.String())
	}
	var got struct {
		Counts map[string]int `json:"counts"`
	}
	if err := json.Unmarshal(wres.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Counts[caseA] != perCase || got.Counts[caseB] != perCase {
		t.Fatalf("final counts = %v (want both = %d)", got.Counts, perCase)
	}
}

func TestSearchIsCaseScoped(t *testing.T) {
	fake := &fakeEmbedder{}
	e := newEnv(t, fake)
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	caseID := e.createCase(ownerC, ownerS)

	wres := e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/search/text?q=a%20cat&k=3", ownerC, "", nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("search: status = %d body = %s", wres.Code, wres.Body.String())
	}
	var got struct {
		Results []embed.Result `json:"results"`
	}
	if err := json.Unmarshal(wres.Body.Bytes(), &got); err != nil || len(got.Results) != 1 {
		t.Fatalf("search results: %s", wres.Body.String())
	}

	// the embedder must have received this case's id — searches never cross cases
	fake.mu.Lock()
	searched := append([]string{}, fake.searched...)
	fake.mu.Unlock()
	if len(searched) != 1 || searched[0] != caseID {
		t.Fatalf("embedder saw cases %v, want [%s]", searched, caseID)
	}

	wres = e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/search/text", ownerC, "", nil, "")
	if wres.Code != http.StatusBadRequest || !strings.Contains(wres.Body.String(), "'q' is required") {
		t.Fatalf("missing q: status = %d body = %s", wres.Code, wres.Body.String())
	}
	wres = e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/search/text?q=x&k=999", ownerC, "", nil, "")
	if wres.Code != http.StatusBadRequest || !strings.Contains(wres.Body.String(), "k must be") {
		t.Fatalf("bad k: %d %s", wres.Code, wres.Body.String())
	}
}

func TestExportTextCutoffZipsAllAboveThreshold(t *testing.T) {
	fake := &fakeEmbedder{results: map[string][]embed.Result{}}
	e := newEnv(t, fake)
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	caseID := e.createCase(ownerC, ownerS)

	indexImg := func(name string) string {
		wres := e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, tinyPNG(t), name)
		if wres.Code != http.StatusCreated {
			t.Fatalf("index %s: %d %s", name, wres.Code, wres.Body.String())
		}
		var got struct {
			ID string `json:"id"`
		}
		json.Unmarshal(wres.Body.Bytes(), &got)
		return got.ID
	}
	idLow := indexImg("low.png")
	idMid := indexImg("mid.png")
	idHigh := indexImg("high.png")

	fake.mu.Lock()
	fake.results[caseID] = []embed.Result{
		{ID: idHigh, Score: 0.9, Caption: "cat"},
		{ID: idMid, Score: 0.5, Caption: "cat"},
		{ID: idLow, Score: 0.1, Caption: "cat"},
	}
	fake.mu.Unlock()

	// full-scan cutoff export above 0.7 -> exactly the top hit
	wres := e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/export/text?q=cat&cutoff=0.7", ownerC, "", nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("export: status = %d body = %s", wres.Code, wres.Body.String())
	}
	if got := wres.Header().Get("X-Export-Count"); got != "1" {
		t.Fatalf("X-Export-Count = %q, want 1", got)
	}
	zr, err := zip.NewReader(bytes.NewReader(wres.Body.Bytes()), int64(wres.Body.Len()))
	if err != nil {
		t.Fatalf("zip open: %v", err)
	}
	if len(zr.File) != 1 || zr.File[0].Name != "high.png" {
		names := []string{}
		for _, f := range zr.File {
			names = append(names, f.Name)
		}
		t.Fatalf("zip entries = %v, want [high.png]", names)
	}

	// the embedder must have been asked for the FULL case count (3) — the export scans the whole
	// dataset, not the client's display window (k <= 500)
	fake.mu.Lock()
	ks := append([]int{}, fake.ks...)
	fake.mu.Unlock()
	if len(ks) != 1 || ks[0] != 3 {
		t.Fatalf("embedder fetch k = %v, want [3] — full case scan, not the display window", ks)
	}
}

func TestExportTextCutoffExportsAllAboveZero(t *testing.T) {
	fake := &fakeEmbedder{results: map[string][]embed.Result{}}
	e := newEnv(t, fake)
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	caseID := e.createCase(ownerC, ownerS)

	indexImg := func(name string) string {
		wres := e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, tinyPNG(t), name)
		if wres.Code != http.StatusCreated {
			t.Fatalf("index %s: %d %s", name, wres.Code, wres.Body.String())
		}
		var got struct {
			ID string `json:"id"`
		}
		json.Unmarshal(wres.Body.Bytes(), &got)
		return got.ID
	}
	idLow := indexImg("low.png")
	idMid := indexImg("mid.png")
	idHigh := indexImg("high.png")

	fake.mu.Lock()
	fake.results[caseID] = []embed.Result{
		{ID: idHigh, Score: 0.9, Caption: "cat"},
		{ID: idMid, Score: 0.5, Caption: "cat"},
		{ID: idLow, Score: 0.1, Caption: "cat"},
	}
	fake.mu.Unlock()

	// cutoff 0 -> every indexed image of the case is exported (the user-reported scenario: "even
	// 0.00 must not cap the export at the 500 displayed images")
	wres := e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/export/text?q=cat&cutoff=0", ownerC, "", nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("export: status = %d body = %s", wres.Code, wres.Body.String())
	}
	if got := wres.Header().Get("X-Export-Count"); got != "3" {
		t.Fatalf("X-Export-Count = %q, want 3", got)
	}
	zr, err := zip.NewReader(bytes.NewReader(wres.Body.Bytes()), int64(wres.Body.Len()))
	if err != nil {
		t.Fatalf("zip open: %v", err)
	}
	if len(zr.File) != 3 {
		names := []string{}
		for _, f := range zr.File {
			names = append(names, f.Name)
		}
		t.Fatalf("zip entries = %v, want 3", names)
	}

	// cutoff above everything -> 404, no (empty) zip
	wres = e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/export/text?q=cat&cutoff=5", ownerC, "", nil, "")
	if wres.Code != http.StatusNotFound {
		t.Fatalf("empty export: status = %d body = %s", wres.Code, wres.Body.String())
	}
}

func TestExportImageCutoffZipsAllAboveThreshold(t *testing.T) {
	fake := &fakeEmbedder{results: map[string][]embed.Result{}}
	e := newEnv(t, fake)
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	caseID := e.createCase(ownerC, ownerS)

	indexImg := func(name string) string {
		wres := e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, tinyPNG(t), name)
		if wres.Code != http.StatusCreated {
			t.Fatalf("index %s: %d %s", name, wres.Code, wres.Body.String())
		}
		var got struct {
			ID string `json:"id"`
		}
		json.Unmarshal(wres.Body.Bytes(), &got)
		return got.ID
	}
	idA := indexImg("a.png")
	idB := indexImg("b.png")

	fake.mu.Lock()
	fake.results[caseID] = []embed.Result{
		{ID: idB, Score: 0.8},
		{ID: idA, Score: 0.4},
	}
	fake.mu.Unlock()

	// image-to-image full-scan export above 0.5 -> only the closer match (b.png)
	wres := e.multipart("/api/v1/cases/"+caseID+"/export/image?cutoff=0.5", ownerC, ownerS, nil, tinyPNG(t), "ref.png")
	if wres.Code != http.StatusOK {
		t.Fatalf("export image: status = %d body = %s", wres.Code, wres.Body.String())
	}
	if got := wres.Header().Get("X-Export-Count"); got != "1" {
		t.Fatalf("X-Export-Count = %q, want 1", got)
	}
	zr, err := zip.NewReader(bytes.NewReader(wres.Body.Bytes()), int64(wres.Body.Len()))
	if err != nil {
		t.Fatalf("zip open: %v", err)
	}
	if len(zr.File) != 1 || zr.File[0].Name != "b.png" {
		names := []string{}
		for _, f := range zr.File {
			names = append(names, f.Name)
		}
		t.Fatalf("zip entries = %v, want [b.png]", names)
	}
}

func TestSearchFullPoolScope(t *testing.T) {
	fake := &fakeEmbedder{results: map[string][]embed.Result{}}
	e := newEnv(t, fake)
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	caseID := e.createCase(ownerC, ownerS)

	for _, name := range []string{"one.png", "two.png", "three.png"} {
		wres := e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, tinyPNG(t), name)
		if wres.Code != http.StatusCreated {
			t.Fatalf("index %s: %d %s", name, wres.Code, wres.Body.String())
		}
	}

	// Fake results are intentionally not reduced here by score; SearchText returns only k.
	// Scope=all must request enough results to cover every indexed image.
	fake.mu.Lock()
	fake.results[caseID] = []embed.Result{
		{ID: "low", Score: 0.1}, {ID: "high", Score: 0.9}, {ID: "middle", Score: 0.5},
	}
	fake.ks = nil
	fake.mu.Unlock()

	wres := e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/search/text?q=cat&k=1&scope=all", ownerC, "", nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("full-pool search: %d %s", wres.Code, wres.Body.String())
	}
	var got struct {
		Results []embed.Result `json:"results"`
	}
	if err := json.Unmarshal(wres.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Results) != 3 {
		t.Fatalf("full-pool results = %d, want all 3 for client Top/Bottom selection: %s", len(got.Results), wres.Body.String())
	}

	fake.mu.Lock()
	ks := append([]int(nil), fake.ks...)
	fake.mu.Unlock()
	if len(ks) != 1 || ks[0] != 3 {
		t.Fatalf("embedder ks = %v, want [3] rather than output k=1 or legacy top-k=1", ks)
	}

	// Legacy callers without scope=all retain server-side top-k retrieval.
	fake.mu.Lock()
	fake.ks = nil
	fake.mu.Unlock()
	wres = e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/search/text?q=cat&k=1", ownerC, "", nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("legacy search: %d %s", wres.Code, wres.Body.String())
	}
	fake.mu.Lock()
	ks = append([]int(nil), fake.ks...)
	fake.mu.Unlock()
	if len(ks) != 1 || ks[0] != 1 {
		t.Fatalf("legacy embedder ks = %v, want [1]", ks)
	}
}

func TestSearchAndExportMultipleCases(t *testing.T) {
	fake := &fakeEmbedder{results: map[string][]embed.Result{}}
	e := newEnv(t, fake)
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	c1 := e.createCase(ownerC, ownerS)
	c2 := e.createCase(ownerC, ownerS)

	indexIn := func(caseID, name string) string {
		wres := e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, tinyPNG(t), name)
		if wres.Code != http.StatusCreated {
			t.Fatalf("index %s: %d %s", name, wres.Code, wres.Body.String())
		}
		var got struct {
			ID string `json:"id"`
		}
		json.Unmarshal(wres.Body.Bytes(), &got)
		return got.ID
	}
	id1 := indexIn(c1, "one.png")
	id2 := indexIn(c2, "two.png")

	fake.mu.Lock()
	fake.results[c1] = []embed.Result{{ID: id1, Score: 0.9, Caption: "cat"}}
	fake.results[c2] = []embed.Result{{ID: id2, Score: 0.8, Caption: "dog"}}
	fake.mu.Unlock()

	// multi-case text search: primary + additional, results tagged per case
	wres := e.do(http.MethodGet, "/api/v1/cases/"+c1+"/search/text?q=cat&k=5&cases="+c2, ownerC, "", nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("multi-case search: status = %d body = %s", wres.Code, wres.Body.String())
	}
	var got struct {
		Results []embed.Result `json:"results"`
	}
	if err := json.Unmarshal(wres.Body.Bytes(), &got); err != nil || len(got.Results) != 2 {
		t.Fatalf("multi-case search results: %s", wres.Body.String())
	}
	seen := map[string]bool{}
	for _, r := range got.Results {
		if r.CaseID != c1 && r.CaseID != c2 {
			t.Fatalf("result not tagged with a known case: %+v", r)
		}
		seen[r.CaseID] = true
	}
	if !seen[c1] || !seen[c2] {
		t.Fatalf("missing per-case hits: %v", seen)
	}

	// multi-case cutoff export must zip from BOTH cases (full scan per case, threshold applied)
	wres = e.do(http.MethodGet, "/api/v1/cases/"+c1+"/export/text?q=cat&cutoff=0.5&cases="+c2, ownerC, "", nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("multi-case export: status = %d body = %s", wres.Code, wres.Body.String())
	}
	if got := wres.Header().Get("X-Export-Count"); got != "2" {
		t.Fatalf("X-Export-Count = %q, want 2", got)
	}
	zr, err := zip.NewReader(bytes.NewReader(wres.Body.Bytes()), int64(wres.Body.Len()))
	if err != nil {
		t.Fatalf("zip open: %v", err)
	}
	if len(zr.File) != 2 {
		names := []string{}
		for _, f := range zr.File {
			names = append(names, f.Name)
		}
		t.Fatalf("zip entries = %v, want 2", names)
	}
}

func TestDeleteCaseCascades(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	caseID := e.createCase(ownerC, ownerS)
	wres := e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, tinyPNG(t), "a.png")
	if wres.Code != http.StatusCreated {
		t.Fatalf("index: %d %s", wres.Code, wres.Body.String())
	}

	wres = e.do(http.MethodDelete, "/api/v1/cases/"+caseID, ownerC, ownerS, nil, "")
	if wres.Code != http.StatusOK || !strings.Contains(wres.Body.String(), caseID) {
		t.Fatalf("delete: status = %d body = %s", wres.Code, wres.Body.String())
	}

	if _, err := e.st.GetCase(caseID); !errors_IsNotFound(err) {
		t.Fatalf("case row must be gone, got %+v / %v", caseID, err)
	}
	if _, err := os.Stat(filepath.Join(e.dataDir, "cases", caseID)); !os.IsNotExist(err) {
		t.Fatal("case directory must be removed from disk")
	}
	wres = e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/images", ownerC, "", nil, "")
	if wres.Code != http.StatusNotFound {
		t.Fatalf("list after delete: status = %d body = %s", wres.Code, wres.Body.String())
	}
}

func errors_IsNotFound(err error) bool { return err == store.ErrNotFound }

func TestDeleteImageEndpoint(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	viewerC, viewerS := e.loginAs("200002", "Viewer", false)
	caseID := e.createCase(ownerC, ownerS)

	indexImg := func(name string) string {
		wres := e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, imgBytesFor(t, name), name)
		if wres.Code != http.StatusCreated {
			t.Fatalf("index %s: %d %s", name, wres.Code, wres.Body.String())
		}
		var got struct {
			ID string `json:"id"`
		}
		json.Unmarshal(wres.Body.Bytes(), &got)
		return got.ID
	}
	idA := indexImg("a.png")
	idB := indexImg("b.jpg")

	// a viewer with case access may search but not delete (editor or owner required)
	e.json(http.MethodPost, "/api/v1/cases/"+caseID+"/access", ownerC, ownerS,
		map[string]string{"user_id": "200002", "role": "viewer"})
	wres := e.do(http.MethodDelete, "/api/v1/cases/"+caseID+"/images/"+idA, viewerC, viewerS, nil, "")
	if wres.Code != http.StatusForbidden {
		t.Fatalf("viewer delete: status = %d body = %s (want 403)", wres.Code, wres.Body.String())
	}

	// owner deletes one image: row and file gone, sibling untouched
	wres = e.do(http.MethodDelete, "/api/v1/cases/"+caseID+"/images/"+idA, ownerC, ownerS, nil, "")
	if wres.Code != http.StatusOK || !strings.Contains(wres.Body.String(), idA) {
		t.Fatalf("delete: status = %d body = %s", wres.Code, wres.Body.String())
	}
	if _, err := e.st.ImageByID(idA); !errors_IsNotFound(err) {
		t.Fatalf("image row must be gone, got %v", err)
	}
	imgs, _ := e.st.ListImagesForCase(caseID)
	if len(imgs) != 1 || imgs[0].ID != idB {
		t.Fatalf("sibling image must survive: %+v", imgs)
	}
	entries, err := os.ReadDir(filepath.Join(e.dataDir, "cases", caseID, "images"))
	if err != nil || len(entries) != 1 || entries[0].Name() != imgs[0].Filename {
		t.Fatalf("deleted file must be gone from disk: %v %v", entries, err)
	}

	// re-delete -> 404; unknown id under this case's URL -> 404 (no cross-case access)
	wres = e.do(http.MethodDelete, "/api/v1/cases/"+caseID+"/images/"+idA, ownerC, ownerS, nil, "")
	if wres.Code != http.StatusNotFound {
		t.Fatalf("re-delete: status = %d body = %s (want 404)", wres.Code, wres.Body.String())
	}
	wres = e.do(http.MethodDelete, "/api/v1/cases/"+caseID+"/images/30751135-56c5-4ad8-82a0-0b1bbabb17d6", ownerC, ownerS, nil, "")
	if wres.Code != http.StatusNotFound {
		t.Fatalf("unknown id: status = %d body = %s (want 404)", wres.Code, wres.Body.String())
	}
}

func TestGroupShareGrantsAccess(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	memberC, memberS := e.loginAs("200004", "Member", false)
	strangerC, strangerS := e.loginAs("300005", "Stranger", false)

	caseID := e.createCase(ownerC, ownerS)

	// create group (creator auto-added as member)
	wres := e.json(http.MethodPost, "/api/v1/groups", ownerC, ownerS, map[string]string{"name": "Night shift"})
	if wres.Code != http.StatusCreated {
		t.Fatalf("create group: %d %s", wres.Code, wres.Body.String())
	}
	var g struct {
		Group store.Group `json:"group"`
	}
	if err := json.Unmarshal(wres.Body.Bytes(), &g); err != nil {
		t.Fatal(err)
	}

	// only the group owner may manage membership
	wres = e.json(http.MethodPost, "/api/v1/groups/"+g.Group.ID+"/members", strangerC, strangerS, map[string]string{"user_id": "200004"})
	if wres.Code != http.StatusForbidden {
		t.Fatalf("non-owner add member: %d %s", wres.Code, wres.Body.String())
	}
	wres = e.json(http.MethodPost, "/api/v1/groups/"+g.Group.ID+"/members", ownerC, ownerS, map[string]string{"user_id": "200004"})
	if wres.Code != http.StatusOK {
		t.Fatalf("add member: %d %s", wres.Code, wres.Body.String())
	}

	// before the share: no access; after: viewer access via group membership
	wres = e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/images", memberC, memberS, nil, "")
	if wres.Code != http.StatusForbidden {
		t.Fatalf("member before share: %d %s", wres.Code, wres.Body.String())
	}
	wres = e.json(http.MethodPost, "/api/v1/cases/"+caseID+"/access", ownerC, ownerS,
		map[string]string{"group_id": g.Group.ID, "role": "viewer"})
	if wres.Code != http.StatusOK {
		t.Fatalf("share to group: %d %s", wres.Code, wres.Body.String())
	}
	wres = e.do(http.MethodGet, "/api/v1/cases/"+caseID+"/images", memberC, memberS, nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("member after share: %d %s", wres.Code, wres.Body.String())
	}

	// the group appears in the owner's list with both members
	wres = e.do(http.MethodGet, "/api/v1/groups", memberC, "", nil, "")
	if wres.Code != http.StatusOK || !strings.Contains(wres.Body.String(), "Night shift") {
		t.Fatalf("list groups: %d %s", wres.Code, wres.Body.String())
	}
}

func TestAdminUserProvisioning(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	adminC, adminS := e.loginAs("100001", "Admin", true)
	plainC, plainS := e.loginAs("200006", "Plain", false)

	// non-admins cannot list or create users
	wres := e.do(http.MethodGet, "/api/v1/users", plainC, "", nil, "")
	if wres.Code != http.StatusForbidden {
		t.Fatalf("plain list users: %d %s", wres.Code, wres.Body.String())
	}
	wres = e.json(http.MethodPost, "/api/v1/users", plainC, plainS, map[string]string{
		"officer_id": "555555", "name": "Newbie", "password": "supersecret"})
	if wres.Code != http.StatusForbidden {
		t.Fatalf("plain create user: %d %s", wres.Code, wres.Body.String())
	}

	wres = e.json(http.MethodPost, "/api/v1/users", adminC, adminS, map[string]string{
		"officer_id": "555555", "name": "Newbie", "password": "supersecret"})
	if wres.Code != http.StatusCreated {
		t.Fatalf("admin create user: %d %s", wres.Code, wres.Body.String())
	}

	// duplicate -> 409
	wres = e.json(http.MethodPost, "/api/v1/users", adminC, adminS, map[string]string{
		"officer_id": "555555", "name": "Newbie", "password": "supersecret"})
	if wres.Code != http.StatusConflict {
		t.Fatalf("duplicate user: %d %s", wres.Code, wres.Body.String())
	}

	// the provisioned officer can log in over HTTP with the given password
	wres = e.json(http.MethodPost, "/api/auth/login", "", "", map[string]string{"officer_id": "555555", "password": "supersecret"})
	if wres.Code != http.StatusOK {
		t.Fatalf("provisioned login: %d %s", wres.Code, wres.Body.String())
	}

	// admin can list users (and the hash is never exposed)
	wres = e.do(http.MethodGet, "/api/v1/users", adminC, "", nil, "")
	if wres.Code != http.StatusOK || !strings.Contains(wres.Body.String(), "555555") {
		t.Fatalf("list users: %d %s", wres.Code, wres.Body.String())
	}
	if strings.Contains(wres.Body.String(), "$argon2id") {
		t.Fatal("password hash leaked in user list response")
	}
}

func TestDownloadZip(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	caseID := e.createCase(ownerC, ownerS)
	var ids []string
	for _, name := range []string{"a.png", "b.jpg"} {
		wres := e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, imgBytesFor(t, name), name)
		if wres.Code != http.StatusCreated {
			t.Fatalf("index %s: %d %s", name, wres.Code, wres.Body.String())
		}
		var got struct {
			ID string `json:"id"`
		}
		json.Unmarshal(wres.Body.Bytes(), &got)
		ids = append(ids, got.ID)
	}

	wres := e.json(http.MethodPost, "/api/v1/cases/"+caseID+"/download", ownerC, ownerS, map[string][]string{"image_ids": ids})
	if wres.Code != http.StatusOK {
		t.Fatalf("download: %d %s", wres.Code, wres.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(wres.Body.Bytes()), int64(wres.Body.Len()))
	if err != nil {
		t.Fatalf("zip parse: %v", err)
	}
	if len(zr.File) != 2 {
		t.Fatalf("zip entries = %d, want 2", len(zr.File))
	}

	// empty selection -> 400; unknown ids only -> 404
	wres = e.json(http.MethodPost, "/api/v1/cases/"+caseID+"/download", ownerC, ownerS, map[string][]string{"image_ids": []string{}})
	if wres.Code != http.StatusBadRequest {
		t.Fatalf("empty download: %d %s", wres.Code, wres.Body.String())
	}
	wres = e.json(http.MethodPost, "/api/v1/cases/"+caseID+"/download", ownerC, ownerS, map[string][]string{"image_ids": []string{"nope"}})
	if wres.Code != http.StatusNotFound {
		t.Fatalf("unknown ids: %d %s", wres.Code, wres.Body.String())
	}
}

func TestBusyReturns503WhenFanOutBudgetExhausted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dataDir := t.TempDir()
	st := openTestStore(t)
	r := gin.New()
	NewHandlerWithLimits(st, &fakeEmbedder{delay: 300 * time.Millisecond}, 1, dataDir).Register(r)

	hash, _ := auth.HashPassword("test-password-123")
	if err := st.CreateUser(store.User{ID: "100001", Name: "Owner", PassHash: hash}); err != nil {
		t.Fatal(err)
	}
	se, _ := auth.NewSession()
	now := time.Now().UTC()
	st.CreateSession(store.Session{TokenHash: se.TokenHash, UserID: "100001", CSRFToken: se.CSRFToken,
		CreatedAt: now.Format(time.RFC3339), ExpiresAt: se.ExpiresAt.UTC().Format(time.RFC3339)})

	caseID := func() string {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/cases", strings.NewReader(`{"name":"x"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Cookie", sessionCookie+"="+se.Token)
		req.Header.Set("X-CSRF-Token", se.CSRFToken)
		wres := httptest.NewRecorder()
		r.ServeHTTP(wres, req)
		var got struct {
			Case store.Case `json:"case"`
		}
		json.Unmarshal(wres.Body.Bytes(), &got)
		return got.Case.ID
	}()

	first := make(chan int, 1)
	go func() { // holds the only fan-out slot for ~300ms
		req := httptest.NewRequest(http.MethodGet, "/api/v1/cases/"+caseID+"/search/text?q=x", nil)
		req.Header.Set("Cookie", sessionCookie+"="+se.Token)
		wres := httptest.NewRecorder()
		r.ServeHTTP(wres, req)
		first <- wres.Code
	}()

	time.Sleep(80 * time.Millisecond) // first request is now inside the embedder call
	req := httptest.NewRequest(http.MethodGet, "/api/v1/cases/"+caseID+"/search/text?q=y", nil)
	req.Header.Set("Cookie", sessionCookie+"="+se.Token)
	wres := httptest.NewRecorder()
	r.ServeHTTP(wres, req)

	if wres.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d body = %s", wres.Code, wres.Body.String())
	}
	if !strings.Contains(wres.Body.String(), "busy") || wres.Header().Get("Retry-After") == "" {
		t.Fatalf("body = %s headers = %v", wres.Body.String(), wres.Header())
	}
	if code := <-first; code != http.StatusOK {
		t.Fatalf("first request status = %d", code)
	}
}

func TestUpstreamErrorMapping(t *testing.T) {
	// connection-level failure -> 502 (and no orphan file left behind)
	e := newEnv(t, &fakeEmbedder{failWith: io.ErrUnexpectedEOF})
	ownerC, ownerS := e.loginAs("100001", "Owner", true)
	caseID := e.createCase(ownerC, ownerS)
	wres := e.multipart("/api/v1/cases/"+caseID+"/index", ownerC, ownerS, nil, tinyPNG(t), "a.png")
	if wres.Code != http.StatusBadGateway || !strings.Contains(wres.Body.String(), "embedder unavailable") {
		t.Fatalf("5xx: status = %d body = %s", wres.Code, wres.Body.String())
	}
	imgs, _ := e.st.ListImagesForCase(caseID)
	if len(imgs) != 0 {
		t.Fatalf("failed index must not leave a DB row: %+v", imgs)
	}

	// embedder 4xx -> 400 passthrough
	e2 := newEnv(t, &fakeEmbedder{failWith: &embed.ServiceError{Status: 400, Body: `{"detail":"undecodable image: x"}`}})
	c2, s2 := e2.loginAs("100001", "Owner", true)
	caseID2 := e2.createCase(c2, s2)
	wres = e2.multipart("/api/v1/cases/"+caseID2+"/index", c2, s2, nil, tinyPNG(t), "a.png")
	if wres.Code != http.StatusBadRequest || !strings.Contains(wres.Body.String(), "undecodable") {
		t.Fatalf("4xx: status = %d body = %s", wres.Code, wres.Body.String())
	}

	// embedder 503 -> 503 + Retry-After (circuit breaker / inference queue full)
	e3 := newEnv(t, &fakeEmbedder{failWith: &embed.ServiceError{Status: 503, Body: `{"detail":"busy"}`}})
	c3, s3 := e3.loginAs("100001", "Owner", true)
	caseID3 := e3.createCase(c3, s3)
	wres = e3.do(http.MethodGet, "/api/v1/cases/"+caseID3+"/search/text?q=x", c3, "", nil, "")
	if wres.Code != http.StatusServiceUnavailable || !strings.Contains(wres.Body.String(), "busy") {
		t.Fatalf("503: status = %d body = %s", wres.Code, wres.Body.String())
	}
	if wres.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After header")
	}
}

func TestDeleteUserCascades(t *testing.T) {
	fake := &fakeEmbedder{}
	e := newEnv(t, fake)
	adminC, adminS := e.loginAs("100001", "Off. Admin", true)
	victimC, victimS := e.loginAs("200006", "Off. Victim", false)
	bystanderC, _ := e.loginAs("300007", "Bystander", false)

	// the victim owns a case with one indexed image (file on disk + DB row), and owns a group
	caseID := e.createCase(victimC, victimS)
	wres := e.multipart("/api/v1/cases/"+caseID+"/index", victimC, victimS, nil, tinyPNG(t), "photo.png")
	if wres.Code != http.StatusCreated {
		t.Fatalf("victim index: %d %s", wres.Code, wres.Body.String())
	}

	wres = e.json(http.MethodPost, "/api/v1/groups", victimC, victimS, map[string]string{"name": "Victim team"})
	if wres.Code != http.StatusCreated {
		t.Fatalf("victim create group: %d %s", wres.Code, wres.Body.String())
	}
	var g struct {
		Group store.Group `json:"group"`
	}
	if err := json.Unmarshal(wres.Body.Bytes(), &g); err != nil {
		t.Fatal(err)
	}

	// the bystander joins the victim's group; the admin shares their own case with that group, so we
	// can verify group-based access survives the owner's deletion
	wres = e.json(http.MethodPost, "/api/v1/groups/"+g.Group.ID+"/members", victimC, victimS, map[string]string{"user_id": "300007"})
	if wres.Code != http.StatusOK {
		t.Fatalf("add member: %d %s", wres.Code, wres.Body.String())
	}
	adminCase := e.createCase(adminC, adminS)
	wres = e.json(http.MethodPost, "/api/v1/cases/"+adminCase+"/access", adminC, adminS, map[string]string{"group_id": g.Group.ID, "role": "viewer"})
	if wres.Code != http.StatusOK {
		t.Fatalf("share to group: %d %s", wres.Code, wres.Body.String())
	}

	wres = e.do(http.MethodDelete, "/api/v1/users/200006", adminC, adminS, nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("delete user: %d %s", wres.Code, wres.Body.String())
	}
	var del struct {
		Deleted      string `json:"deleted"`
		CasesDeleted int    `json:"cases_deleted"`
	}
	if err := json.Unmarshal(wres.Body.Bytes(), &del); err != nil || del.Deleted != "200006" || del.CasesDeleted != 1 {
		t.Fatalf("delete response: %s (err=%v)", wres.Body.String(), err)
	}

	// the case is gone everywhere: DB row, files on disk, and the embedder got the vector cleanup call
	if _, err := e.st.GetCase(caseID); err != store.ErrNotFound {
		t.Fatalf("case must be gone from the DB, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.dataDir, "cases", caseID)); !os.IsNotExist(err) {
		t.Fatalf("case dir must be removed from disk: %v", err)
	}
	fake.mu.Lock()
	deletedCases := append([]string{}, fake.deleted...)
	fake.mu.Unlock()
	if len(deletedCases) != 1 || deletedCases[0] != caseID {
		t.Fatalf("embedder DeleteCase calls = %+v, want [%s]", deletedCases, caseID)
	}

	// the account is gone: the victim's session cookie no longer authenticates
	wres = e.do(http.MethodGet, "/api/v1/cases", victimC, "", nil, "")
	if wres.Code != http.StatusUnauthorized {
		t.Fatalf("victim after delete: %d %s (session must be dead)", wres.Code, wres.Body.String())
	}

	// the group survives with the acting admin as owner; group-based access to the admin's case
	// still works for the bystander
	wres = e.do(http.MethodGet, "/api/v1/cases/"+adminCase+"/images", bystanderC, "", nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("bystander via reassigned group: %d %s", wres.Code, wres.Body.String())
	}
	groups, err := e.st.ListGroupsForUser("100001")
	if err != nil || len(groups) != 1 || groups[0].ID != g.Group.ID || groups[0].OwnerID != "100001" {
		t.Fatalf("group must be reassigned to the acting admin: %v %+v", err, groups)
	}

	// the enriched user list no longer contains the victim and shows ownership counts for the rest
	wres = e.do(http.MethodGet, "/api/v1/users", adminC, "", nil, "")
	if wres.Code != http.StatusOK || strings.Contains(wres.Body.String(), "200006") {
		t.Fatalf("user list after delete: %d %s", wres.Code, wres.Body.String())
	}
	var ul struct {
		Users []struct {
			ID     string `json:"id"`
			Cases  int    `json:"cases"`
			Images int    `json:"images"`
		} `json:"users"`
	}
	if err := json.Unmarshal(wres.Body.Bytes(), &ul); err != nil || len(ul.Users) != 2 {
		t.Fatalf("user list shape: %s (err=%v)", wres.Body.String(), err)
	}
	counts := map[string][2]int{}
	for _, u := range ul.Users {
		counts[u.ID] = [2]int{u.Cases, u.Images}
	}
	if counts["100001"] != [2]int{1, 0} || counts["300007"] != [2]int{0, 0} {
		t.Fatalf("ownership counts: %v (admin must show their surviving case)", counts)
	}
}

func TestDeleteUserGuards(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	adminC, adminS := e.loginAs("100001", "Off. Admin", true)
	secondAdminC, secondAdminS := e.loginAs("200006", "Off. Admin2", true)
	plainC, plainS := e.loginAs("300007", "Plain", false)

	// non-admins cannot delete anyone (403 even for a valid target id)
	wres := e.do(http.MethodDelete, "/api/v1/users/100001", plainC, plainS, nil, "")
	if wres.Code != http.StatusForbidden {
		t.Fatalf("plain delete: %d %s", wres.Code, wres.Body.String())
	}

	// self-deletion while another admin exists -> 400 (the last-admin guard does not fire)
	wres = e.do(http.MethodDelete, "/api/v1/users/200006", secondAdminC, secondAdminS, nil, "")
	if wres.Code != http.StatusBadRequest || !strings.Contains(wres.Body.String(), "your own") {
		t.Fatalf("self delete: %d %s", wres.Code, wres.Body.String())
	}

	// the last administrator cannot be deleted (409) — here the sole admin deleting themselves
	e2 := newEnv(t, &fakeEmbedder{})
	soloC, soloS := e2.loginAs("100001", "Solo Admin", true)
	wres = e2.do(http.MethodDelete, "/api/v1/users/100001", soloC, soloS, nil, "")
	if wres.Code != http.StatusConflict || !strings.Contains(wres.Body.String(), "last administrator") {
		t.Fatalf("last admin: %d %s", wres.Code, wres.Body.String())
	}

	// unknown id -> 404 (no information leak)
	wres = e.do(http.MethodDelete, "/api/v1/users/999999", adminC, adminS, nil, "")
	if wres.Code != http.StatusNotFound {
		t.Fatalf("unknown user: %d %s", wres.Code, wres.Body.String())
	}

	// deleting a non-admin is allowed (the guard only protects the last administrator)
	wres = e.do(http.MethodDelete, "/api/v1/users/300007", adminC, adminS, nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("delete plain: %d %s", wres.Code, wres.Body.String())
	}
}

func TestAdminMetrics(t *testing.T) {
	e := newEnv(t, &fakeEmbedder{})
	adminC, adminS := e.loginAs("100001", "Off. Admin", true)
	plainC, plainS := e.loginAs("200006", "Plain", false)

	// non-admins cannot read the overview
	wres := e.do(http.MethodGet, "/api/v1/admin/metrics", plainC, "", nil, "")
	if wres.Code != http.StatusForbidden {
		t.Fatalf("plain metrics: %d %s", wres.Code, wres.Body.String())
	}

	// seed: two cases (one per user), two indexed images total, one group, one token
	caseA := e.createCase(adminC, adminS)
	for i := 0; i < 2; i++ {
		wres = e.multipart("/api/v1/cases/"+caseA+"/index", adminC, adminS, nil, tinyPNG(t), "a.png")
		if wres.Code != http.StatusCreated {
			t.Fatalf("index: %d %s", wres.Code, wres.Body.String())
		}
	}
	caseB := e.createCase(plainC, plainS)
	wres = e.json(http.MethodPost, "/api/v1/groups", adminC, adminS, map[string]string{"name": "Ops"})
	if wres.Code != http.StatusCreated {
		t.Fatalf("create group: %d %s", wres.Code, wres.Body.String())
	}
	if _, _, err := e.st.CreateToken("100001", "ci"); err != nil {
		t.Fatal(err)
	}

	wres = e.do(http.MethodGet, "/api/v1/admin/metrics", adminC, "", nil, "")
	if wres.Code != http.StatusOK {
		t.Fatalf("metrics: %d %s", wres.Code, wres.Body.String())
	}
	var m struct {
		Users struct {
			Total  int `json:"total"`
			Admins int `json:"admins"`
		} `json:"users"`
		CasesTotal    int   `json:"cases_total"`
		ImagesIndexed int   `json:"images_indexed"`
		StorageBytes  int64 `json:"storage_bytes"`
		GroupsTotal   int   `json:"groups_total"`
		TokensTotal   int   `json:"tokens_total"`
		PerUser       []struct {
			ID     string `json:"id"`
			Cases  int    `json:"cases"`
			Images int    `json:"images"`
		} `json:"per_user"`
	}
	if err := json.Unmarshal(wres.Body.Bytes(), &m); err != nil {
		t.Fatalf("metrics body: %s (err=%v)", wres.Body.String(), err)
	}
	if m.Users.Total != 2 || m.Users.Admins != 1 {
		t.Fatalf("users = %+v, want total=2 admins=1", m.Users)
	}
	if m.CasesTotal != 2 || m.ImagesIndexed != 2 {
		t.Fatalf("totals: cases=%d images=%d, want 2/2", m.CasesTotal, m.ImagesIndexed)
	}
	if m.GroupsTotal != 1 || m.TokensTotal != 1 {
		t.Fatalf("groups/tokens = %d/%d, want 1/1", m.GroupsTotal, m.TokensTotal)
	}
	if m.StorageBytes < 6 { // two real PNG files on disk under cases/<caseA>/images/
		t.Fatalf("storage_bytes = %d, want >= 6", m.StorageBytes)
	}
	counts := map[string][2]int{}
	for _, u := range m.PerUser {
		counts[u.ID] = [2]int{u.Cases, u.Images}
	}
	if len(m.PerUser) != 2 || counts["100001"] != [2]int{1, 2} || counts["200006"] != [2]int{1, 0} {
		t.Fatalf("per_user = %v (body: %s)", counts, wres.Body.String())
	}
	_ = caseB
}
