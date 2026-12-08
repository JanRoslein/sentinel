// Package store is the PostgreSQL system of record for users, sessions, cases, images,
// jobs and access control (pgx/v5 stdlib over database/sql). Image bytes live on disk
// under <dataDir>/cases/<caseID>/images/; this DB holds metadata only.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	_ "github.com/jackc/pgx/v5/stdlib" // PostgreSQL driver, no CGO — keeps container builds static

	"clip_api/internal/auth"
)

// ErrNotFound is returned when a case/image/job/user/session id does not exist.
var ErrNotFound = errors.New("not found")

// ErrExists is returned when an insert violates a unique constraint (e.g. duplicate officer ID).
var ErrExists = errors.New("already exists")

// isUniqueViolation matches PostgreSQL's unique-constraint error text.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "duplicate key value violates unique constraint")
}

type User struct {
	ID        string `json:"id"` // 6-digit officer personal ID
	Name      string `json:"name"`
	PassHash  string `json:"-"`        // argon2id PHC string — never serialized
	IsAdmin   bool   `json:"is_admin"` // first account; can provision other officers
	CreatedAt string `json:"created_at"`
}

type Session struct {
	TokenHash string // sha256 of the bearer token (the raw token is only in the cookie)
	UserID    string
	CSRFToken string
	CreatedAt string
	ExpiresAt string
}

type Group struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	OwnerID   string `json:"owner_id"`
	CreatedAt string `json:"created_at"`
}

type MemberRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// GroupInfo is a group plus its members (for the sharing UI).
type GroupInfo struct {
	Group
	Members []MemberRef `json:"members"`
}

type CaseMember struct {
	UserID string `json:"user_id"`
	Name   string `json:"name"`
	Role   string `json:"role"` // editor | viewer
}

type CaseGroupShare struct {
	GroupID string `json:"group_id"`
	Name    string `json:"name"`
	Role    string `json:"role"` // editor | viewer
}

type Case struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	OwnerID   string `json:"owner_id"`
	CreatedAt string `json:"created_at"`
}

// CaseWithCount is a case plus its indexed-image count and the caller's effective role.
type CaseWithCount struct {
	Case
	ImageCount int    `json:"image_count"`
	Role       string `json:"role"` // owner | editor | viewer
}

type Image struct {
	ID           string `json:"id"`
	CaseID       string `json:"case_id"`
	Filename     string `json:"filename"`      // path relative to the case's images dir (stored <uuid><ext>)
	OriginalName string `json:"original_name"` // uploaded file's original name — display + export; '' for legacy rows
	Caption      string `json:"caption"`
	Status       string `json:"status"` // "indexed" | "failed"
	CreatedAt    string `json:"created_at"`
}

type Job struct {
	ID          string `json:"id"`
	CaseID      string `json:"case_id"`
	Kind        string `json:"kind"`   // "bulk_index"
	Status      string `json:"status"` // queued | running | done | failed
	Total       int    `json:"total"`
	Done        int    `json:"done"`
	Failed      int    `json:"failed"`
	Skipped     int    `json:"skipped"`
	CurrentFile string `json:"current_file"`
	Error       string `json:"error"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

// "error" is a reserved word in PostgreSQL — always quoted.
// The pgvector extension is created here AND by python_service/pgstore.py, idempotently on
// both sides: whichever service starts first wins, so cold-start ordering can't break schema
// application (the embeddings table below needs the vector type to exist).
const schema = `
CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public;
CREATE TABLE IF NOT EXISTS users (
	id         TEXT PRIMARY KEY,
	name       TEXT NOT NULL,
	pass_hash  TEXT NOT NULL,
	is_admin   BOOLEAN NOT NULL DEFAULT FALSE,
	created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS sessions (
	token_hash TEXT PRIMARY KEY,
	user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	csrf_token TEXT NOT NULL,
	created_at TEXT NOT NULL,
	expires_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id);
CREATE TABLE IF NOT EXISTS groups (
	id         TEXT PRIMARY KEY,
	name       TEXT NOT NULL,
	owner_id   TEXT NOT NULL REFERENCES users(id),
	created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS group_members (
	group_id TEXT NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
	user_id  TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	PRIMARY KEY (group_id, user_id)
);
CREATE TABLE IF NOT EXISTS cases (
	id         TEXT PRIMARY KEY,
	name       TEXT NOT NULL,
	owner_id   TEXT NOT NULL REFERENCES users(id),
	created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS case_members (
	case_id  TEXT NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
	user_id  TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	role     TEXT NOT NULL CHECK (role IN ('editor','viewer')),
	PRIMARY KEY (case_id, user_id)
);
CREATE TABLE IF NOT EXISTS case_group_shares (
	case_id  TEXT NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
	group_id TEXT NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
	role     TEXT NOT NULL CHECK (role IN ('editor','viewer')),
	PRIMARY KEY (case_id, group_id)
);
CREATE TABLE IF NOT EXISTS images (
	id            TEXT PRIMARY KEY,
	case_id       TEXT NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
	filename      TEXT NOT NULL,
	original_name TEXT NOT NULL DEFAULT '',
	caption       TEXT NOT NULL DEFAULT '',
	status        TEXT NOT NULL DEFAULT 'indexed',
	created_at    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_images_case ON images(case_id);
-- Migration for pre-existing volumes: original_name was added after the first release.
ALTER TABLE images ADD COLUMN IF NOT EXISTS original_name TEXT NOT NULL DEFAULT '';
-- Vector store table: created by python_service/pgstore.py too — keep the DDL in sync.
-- No FK to images(id) (the embedder inserts before/after Go's row independently), so
-- DeleteImage removes both rows itself, in one transaction.
CREATE TABLE IF NOT EXISTS embeddings (
	id         TEXT PRIMARY KEY,
	case_id    TEXT NOT NULL,
	caption    TEXT NOT NULL DEFAULT '',
	-- public-qualified: the vector type lives in the extension's schema and test stores run
	-- under a custom search_path that does not include it.
	vector     public.vector NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS embeddings_case_idx ON embeddings(case_id);
CREATE TABLE IF NOT EXISTS jobs (
	id           TEXT PRIMARY KEY,
	case_id      TEXT NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
	kind         TEXT NOT NULL DEFAULT 'bulk_index',
	status       TEXT NOT NULL DEFAULT 'queued',
	total        INTEGER NOT NULL DEFAULT 0,
	done         INTEGER NOT NULL DEFAULT 0,
	failed       INTEGER NOT NULL DEFAULT 0,
	skipped      INTEGER NOT NULL DEFAULT 0,
	current_file TEXT NOT NULL DEFAULT '',
	"error"      TEXT NOT NULL DEFAULT '',
	created_at   TEXT NOT NULL,
	updated_at   TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS api_tokens (
	id         TEXT PRIMARY KEY,
	user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name       TEXT NOT NULL,
	token_hash TEXT NOT NULL UNIQUE,
	created_at TEXT NOT NULL
);`

type Store struct{ db *sql.DB }

// Open connects to PostgreSQL at dsn and applies the schema idempotently. The pool is
// sized for concurrent API traffic: 20 open conns (the DB was the old SQLite bottleneck),
// 5 idle, 1h max lifetime so long-lived servers recycle connections cleanly.
func Open(dsn string) (*Store, error) {
	db, err := sql.Open("pgx", dsn) // pgx/v5 stdlib driver name is "pgx"
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	db.SetMaxOpenConns(20)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(time.Hour)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Ping reports DB reachability for /healthz.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

func now() string { return time.Now().UTC().Format(time.RFC3339) }

// --- users ------------------------------------------------------------------

func (s *Store) CreateUser(u User) error {
	if u.CreatedAt == "" {
		u.CreatedAt = now()
	}
	_, err := s.db.Exec(`INSERT INTO users (id, name, pass_hash, is_admin, created_at) VALUES ($1, $2, $3, $4, $5)`,
		u.ID, u.Name, u.PassHash, u.IsAdmin, u.CreatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrExists
		}
		return fmt.Errorf("create user: %w", err)
	}
	return nil
}

func (s *Store) GetUserByID(id string) (User, error) {
	var u User
	err := s.db.QueryRow(`SELECT id, name, pass_hash, is_admin, created_at FROM users WHERE id = $1`, id).
		Scan(&u.ID, &u.Name, &u.PassHash, &u.IsAdmin, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNotFound
	}
	if err != nil {
		return u, fmt.Errorf("get user: %w", err)
	}
	return u, nil
}

// ListUsers returns all accounts (no password material), for the admin provisioning UI.
func (s *Store) ListUsers() ([]User, error) {
	rows, err := s.db.Query(`SELECT id, name, pass_hash, is_admin, created_at FROM users ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	defer rows.Close()
	out := []User{}
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Name, &u.PassHash, &u.IsAdmin, &u.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan user: %w", err)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) UserCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("user count: %w", err)
	}
	return n, nil
}

// AdminCount is the number of administrator accounts (last-admin guard for user deletion).
func (s *Store) AdminCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE is_admin`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("admin count: %w", err)
	}
	return n, nil
}

// ListOwnedCaseIDs returns every case id owned by userID (for admin user-deletion cleanup).
func (s *Store) ListOwnedCaseIDs(userID string) ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM cases WHERE owner_id = $1`, userID)
	if err != nil {
		return nil, fmt.Errorf("list owned cases: %w", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan case id: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ListOwnedGroupIDs returns every group id owned by userID (for admin user-deletion cleanup).
func (s *Store) ListOwnedGroupIDs(userID string) ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM groups WHERE owner_id = $1`, userID)
	if err != nil {
		return nil, fmt.Errorf("list owned groups: %w", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan group id: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ReassignGroupOwner transfers a group to newOwnerID. Used when the owner's account is deleted
// so that case shares granted through the group keep working for everyone else. Group visibility
// is membership-based (the creator gets a member row at creation), so the new owner is added as
// a member too — otherwise they would own a group they cannot see.
func (s *Store) ReassignGroupOwner(groupID, newOwnerID string) error {
	if _, err := s.db.Exec(`UPDATE groups SET owner_id = $2 WHERE id = $1`, groupID, newOwnerID); err != nil {
		return fmt.Errorf("reassign group: %w", err)
	}
	if _, err := s.db.Exec(`INSERT INTO group_members (group_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, groupID, newOwnerID); err != nil {
		return fmt.Errorf("add owner to group members: %w", err)
	}
	return nil
}

// DeleteUser removes the account row. Sessions, group memberships, case grants and API tokens
// cascade via FK; what the user OWNS (cases, groups — non-cascading FKs) must be deleted or
// reassigned by the caller first. Returns ErrNotFound when no such account exists.
func (s *Store) DeleteUser(id string) error {
	res, err := s.db.Exec(`DELETE FROM users WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("delete user: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// UserStat is one account plus how much it owns (admin overview + delete-confirmation scope).
type UserStat struct {
	User
	Cases  int `json:"cases"`
	Images int `json:"images"` // indexed images across the user's cases
}

// PerUserStats returns every account with its owned-case count and total indexed images in one
// aggregate pass. Users without cases still appear (LEFT JOIN, zero counts).
func (s *Store) PerUserStats() ([]UserStat, error) {
	rows, err := s.db.Query(`SELECT u.id, u.name, u.pass_hash, u.is_admin, u.created_at,
		COUNT(DISTINCT c.id), COALESCE(SUM(CASE WHEN im.status = 'indexed' THEN 1 END), 0)
		FROM users u
		LEFT JOIN cases c ON c.owner_id = u.id
		LEFT JOIN images im ON im.case_id = c.id
		GROUP BY u.id, u.name, u.pass_hash, u.is_admin, u.created_at
		ORDER BY u.name`)
	if err != nil {
		return nil, fmt.Errorf("per-user stats: %w", err)
	}
	defer rows.Close()
	out := []UserStat{}
	for rows.Next() {
		var us UserStat
		if err := rows.Scan(&us.ID, &us.Name, &us.PassHash, &us.IsAdmin, &us.CreatedAt, &us.Cases, &us.Images); err != nil {
			return nil, fmt.Errorf("scan user stat: %w", err)
		}
		out = append(out, us)
	}
	return out, rows.Err()
}

// SystemCaseTotals is the system-wide case count and indexed-image count (admin overview).
func (s *Store) SystemCaseTotals() (cases, images int, err error) {
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM cases`).Scan(&cases); err != nil {
		return 0, 0, fmt.Errorf("case total: %w", err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM images WHERE status = 'indexed'`).Scan(&images); err != nil {
		return 0, 0, fmt.Errorf("image total: %w", err)
	}
	return cases, images, nil
}

// GroupCount is the number of groups (admin overview).
func (s *Store) GroupCount() (int, error) {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM groups`).Scan(&n); err != nil {
		return 0, fmt.Errorf("group count: %w", err)
	}
	return n, nil
}

// TokenCount is the number of API tokens (admin overview).
func (s *Store) TokenCount() (int, error) {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM api_tokens`).Scan(&n); err != nil {
		return 0, fmt.Errorf("token count: %w", err)
	}
	return n, nil
}

// --- sessions ---------------------------------------------------------------

func (s *Store) CreateSession(se Session) error {
	_, err := s.db.Exec(`INSERT INTO sessions (token_hash, user_id, csrf_token, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5)`, se.TokenHash, se.UserID, se.CSRFToken, se.CreatedAt, se.ExpiresAt)
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	return nil
}

// GetSession returns the live session for a token hash; expired sessions are rejected and removed.
func (s *Store) GetSession(tokenHash string) (Session, error) {
	var se Session
	err := s.db.QueryRow(`SELECT token_hash, user_id, csrf_token, created_at, expires_at FROM sessions WHERE token_hash = $1`,
		tokenHash).Scan(&se.TokenHash, &se.UserID, &se.CSRFToken, &se.CreatedAt, &se.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return se, ErrNotFound
	}
	if err != nil {
		return se, fmt.Errorf("get session: %w", err)
	}
	exp, perr := time.Parse(time.RFC3339, se.ExpiresAt)
	if perr == nil && time.Now().After(exp) {
		s.db.Exec(`DELETE FROM sessions WHERE token_hash = $1`, tokenHash) // lazy cleanup
		return se, ErrNotFound
	}
	return se, nil
}

func (s *Store) DeleteSession(tokenHash string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token_hash = $1`, tokenHash)
	return err
}

// DeleteSessionsForUser ends every session of a user (logout-all / password change).
func (s *Store) DeleteSessionsForUser(userID string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE user_id = $1`, userID)
	return err
}

// --- groups -----------------------------------------------------------------

// CreateGroup creates the group and adds its owner as a member.
func (s *Store) CreateGroup(g Group) error {
	if g.CreatedAt == "" {
		g.CreatedAt = now()
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO groups (id, name, owner_id, created_at) VALUES ($1, $2, $3, $4)`,
		g.ID, g.Name, g.OwnerID, g.CreatedAt); err != nil {
		return fmt.Errorf("create group: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO group_members (group_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, g.ID, g.OwnerID); err != nil {
		return fmt.Errorf("add owner to group: %w", err)
	}
	return tx.Commit()
}

func (s *Store) AddGroupMember(groupID, userID string) error {
	_, err := s.db.Exec(`INSERT INTO group_members (group_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, groupID, userID)
	if err != nil {
		return fmt.Errorf("add group member: %w", err)
	}
	return nil
}

func (s *Store) RemoveGroupMember(groupID, userID string) error {
	_, err := s.db.Exec(`DELETE FROM group_members WHERE group_id = $1 AND user_id = $2`, groupID, userID)
	if err != nil {
		return fmt.Errorf("remove group member: %w", err)
	}
	return nil
}

func (s *Store) GetGroup(id string) (Group, error) {
	var g Group
	err := s.db.QueryRow(`SELECT id, name, owner_id, created_at FROM groups WHERE id = $1`, id).
		Scan(&g.ID, &g.Name, &g.OwnerID, &g.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return g, ErrNotFound
	}
	if err != nil {
		return g, fmt.Errorf("get group: %w", err)
	}
	return g, nil
}

// ListGroupsForUser returns every group the user belongs to (or owns), with members.
func (s *Store) ListGroupsForUser(userID string) ([]GroupInfo, error) {
	rows, err := s.db.Query(`SELECT g.id, g.name, g.owner_id, g.created_at FROM groups g
		JOIN group_members gm ON gm.group_id = g.id WHERE gm.user_id = $1 ORDER BY g.created_at DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("list groups: %w", err)
	}
	groups := []Group{}
	for rows.Next() { // drain fully first — keeps the pool free for the per-group queries below
		var g Group
		if err := rows.Scan(&g.ID, &g.Name, &g.OwnerID, &g.CreatedAt); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan group: %w", err)
		}
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	out := []GroupInfo{}
	for _, g := range groups { // now safe to run per-group member queries
		members, err := s.groupMembers(g.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, GroupInfo{Group: g, Members: members})
	}
	return out, nil
}

func (s *Store) groupMembers(groupID string) ([]MemberRef, error) {
	rows, err := s.db.Query(`SELECT u.id, u.name FROM group_members gm JOIN users u ON u.id = gm.user_id
		WHERE gm.group_id = $1 ORDER BY u.name`, groupID)
	if err != nil {
		return nil, fmt.Errorf("list members: %w", err)
	}
	defer rows.Close()
	members := []MemberRef{}
	for rows.Next() {
		var m MemberRef
		if err := rows.Scan(&m.ID, &m.Name); err != nil {
			return nil, fmt.Errorf("scan member: %w", err)
		}
		members = append(members, m)
	}
	return members, rows.Err()
}

// --- cases ------------------------------------------------------------------

func (s *Store) CreateCase(id, name, ownerID string) (Case, error) {
	ts := now()
	if _, err := s.db.Exec(`INSERT INTO cases (id, name, owner_id, created_at) VALUES ($1, $2, $3, $4)`, id, name, ownerID, ts); err != nil {
		return Case{}, fmt.Errorf("create case: %w", err)
	}
	return Case{ID: id, Name: name, OwnerID: ownerID, CreatedAt: ts}, nil
}

func (s *Store) GetCase(id string) (CaseWithCount, error) {
	var c CaseWithCount
	err := s.db.QueryRow(`SELECT ca.id, ca.name, ca.owner_id, ca.created_at, COUNT(im.id)
		FROM cases ca LEFT JOIN images im ON im.case_id = ca.id AND im.status = 'indexed'
		WHERE ca.id = $1 GROUP BY ca.id, ca.name, ca.owner_id, ca.created_at`, id).Scan(&c.ID, &c.Name, &c.OwnerID, &c.CreatedAt, &c.ImageCount)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	if err != nil {
		return c, fmt.Errorf("get case: %w", err)
	}
	return c, nil
}

// ListCasesForUser returns every case the user can access (owns, is granted on, or shares via a group),
// each annotated with the caller's effective role. Newest first.
func (s *Store) ListCasesForUser(userID string) ([]CaseWithCount, error) {
	rows, err := s.db.Query(`SELECT ca.id, ca.name, ca.owner_id, ca.created_at, COUNT(im.id)
		FROM cases ca LEFT JOIN images im ON im.case_id = ca.id AND im.status = 'indexed'
		WHERE ca.owner_id = $1
		   OR EXISTS (SELECT 1 FROM case_members cm WHERE cm.case_id = ca.id AND cm.user_id = $2)
		   OR EXISTS (SELECT 1 FROM case_group_shares cgs JOIN group_members gm ON gm.group_id = cgs.group_id
		              WHERE cgs.case_id = ca.id AND gm.user_id = $3)
		GROUP BY ca.id, ca.name, ca.owner_id, ca.created_at ORDER BY ca.created_at DESC, ca.id`, userID, userID, userID)
	if err != nil {
		return nil, fmt.Errorf("list cases: %w", err)
	}
	defer rows.Close()
	out := []CaseWithCount{}
	for rows.Next() { // drain fully first — keeps the pool free for the per-case role queries below
		var c CaseWithCount
		if err := rows.Scan(&c.ID, &c.Name, &c.OwnerID, &c.CreatedAt, &c.ImageCount); err != nil {
			return nil, fmt.Errorf("scan case: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for i := range out { // now safe to run per-case role queries
		out[i].Role, _ = s.CaseRole(out[i].ID, userID)
	}
	return out, nil
}

// DeleteCase removes the case row; images, jobs and ACL grants cascade (ON DELETE CASCADE).
func (s *Store) DeleteCase(id string) error {
	res, err := s.db.Exec(`DELETE FROM cases WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("delete case: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- access control ---------------------------------------------------------

var roleRank = map[string]int{"owner": 3, "editor": 2, "viewer": 1}
var rankRole = map[int]string{3: "owner", 2: "editor", 1: "viewer"}

// RoleAtLeast reports whether role grants at least the privileges of min (owner > editor > viewer).
func RoleAtLeast(role, min string) bool { return roleRank[role] >= roleRank[min] }

func (s *Store) AddCaseMember(caseID, userID, role string) error {
	if _, ok := roleRank[role]; !ok || role == "owner" {
		return fmt.Errorf("invalid member role %q", role)
	}
	_, err := s.db.Exec(`INSERT INTO case_members (case_id, user_id, role) VALUES ($1, $2, $3)
		ON CONFLICT(case_id, user_id) DO UPDATE SET role = excluded.role`, caseID, userID, role)
	if err != nil {
		return fmt.Errorf("add case member: %w", err)
	}
	return nil
}

func (s *Store) RemoveCaseMember(caseID, userID string) error {
	_, err := s.db.Exec(`DELETE FROM case_members WHERE case_id = $1 AND user_id = $2`, caseID, userID)
	if err != nil {
		return fmt.Errorf("remove case member: %w", err)
	}
	return nil
}

func (s *Store) ListCaseMembers(caseID string) ([]CaseMember, error) {
	rows, err := s.db.Query(`SELECT u.id, u.name, cm.role FROM case_members cm JOIN users u ON u.id = cm.user_id
		WHERE cm.case_id = $1 ORDER BY u.name`, caseID)
	if err != nil {
		return nil, fmt.Errorf("list case members: %w", err)
	}
	defer rows.Close()
	out := []CaseMember{}
	for rows.Next() {
		var m CaseMember
		if err := rows.Scan(&m.UserID, &m.Name, &m.Role); err != nil {
			return nil, fmt.Errorf("scan case member: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) AddCaseGroupShare(caseID, groupID, role string) error {
	if _, ok := roleRank[role]; !ok || role == "owner" {
		return fmt.Errorf("invalid share role %q", role)
	}
	_, err := s.db.Exec(`INSERT INTO case_group_shares (case_id, group_id, role) VALUES ($1, $2, $3)
		ON CONFLICT(case_id, group_id) DO UPDATE SET role = excluded.role`, caseID, groupID, role)
	if err != nil {
		return fmt.Errorf("add case group share: %w", err)
	}
	return nil
}

func (s *Store) RemoveCaseGroupShare(caseID, groupID string) error {
	_, err := s.db.Exec(`DELETE FROM case_group_shares WHERE case_id = $1 AND group_id = $2`, caseID, groupID)
	if err != nil {
		return fmt.Errorf("remove case group share: %w", err)
	}
	return nil
}

func (s *Store) ListCaseGroupShares(caseID string) ([]CaseGroupShare, error) {
	rows, err := s.db.Query(`SELECT g.id, g.name, cgs.role FROM case_group_shares cgs JOIN groups g ON g.id = cgs.group_id
		WHERE cgs.case_id = $1 ORDER BY g.name`, caseID)
	if err != nil {
		return nil, fmt.Errorf("list case group shares: %w", err)
	}
	defer rows.Close()
	out := []CaseGroupShare{}
	for rows.Next() {
		var sh CaseGroupShare
		if err := rows.Scan(&sh.GroupID, &sh.Name, &sh.Role); err != nil {
			return nil, fmt.Errorf("scan case group share: %w", err)
		}
		out = append(out, sh)
	}
	return out, rows.Err()
}

// CaseRole returns the user's effective role on a case: owner > editor > viewer > "" (no access).
func (s *Store) CaseRole(caseID, userID string) (string, error) {
	var owner string
	err := s.db.QueryRow(`SELECT owner_id FROM cases WHERE id = $1`, caseID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("case role: %w", err)
	}
	best := 0
	if owner == userID {
		best = 3
	}
	var role string
	err = s.db.QueryRow(`SELECT role FROM case_members WHERE case_id = $1 AND user_id = $2`, caseID, userID).Scan(&role)
	if err == nil && roleRank[role] > best {
		best = roleRank[role]
	}
	err = s.db.QueryRow(`SELECT cgs.role FROM case_group_shares cgs JOIN group_members gm ON gm.group_id = cgs.group_id
		WHERE cgs.case_id = $1 AND gm.user_id = $2`, caseID, userID).Scan(&role)
	if err == nil && roleRank[role] > best {
		best = roleRank[role]
	}
	return rankRole[best], nil
}

// --- images -----------------------------------------------------------------

func (s *Store) AddImage(img Image) error {
	if img.CreatedAt == "" {
		img.CreatedAt = now()
	}
	if img.Status == "" {
		img.Status = "indexed"
	}
	_, err := s.db.Exec(`INSERT INTO images (id, case_id, filename, original_name, caption, status, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, img.ID, img.CaseID, img.Filename, img.OriginalName, img.Caption, img.Status, img.CreatedAt)
	if err != nil {
		return fmt.Errorf("add image: %w", err)
	}
	return nil
}

func (s *Store) ImageByID(id string) (Image, error) {
	var im Image
	err := s.db.QueryRow(`SELECT id, case_id, filename, original_name, caption, status, created_at FROM images WHERE id = $1`,
		id).Scan(&im.ID, &im.CaseID, &im.Filename, &im.OriginalName, &im.Caption, &im.Status, &im.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return im, ErrNotFound
	}
	if err != nil {
		return im, fmt.Errorf("image by id: %w", err)
	}
	return im, nil
}

func (s *Store) ImagesByIDs(ids []string) ([]Image, error) {
	if len(ids) == 0 {
		return []Image{}, nil
	}
	ph := make([]string, len(ids)) // $1..$N — pgx has no ? placeholders
	args := make([]any, len(ids))
	for i, id := range ids {
		ph[i] = fmt.Sprintf("$%d", i+1)
		args[i] = id
	}
	query := fmt.Sprintf(`SELECT id, case_id, filename, original_name, caption, status, created_at FROM images WHERE id IN (%s)`, strings.Join(ph, ","))
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("images by ids: %w", err)
	}
	defer rows.Close()
	out := []Image{}
	for rows.Next() {
		var im Image
		if err := rows.Scan(&im.ID, &im.CaseID, &im.Filename, &im.OriginalName, &im.Caption, &im.Status, &im.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan image: %w", err)
		}
		out = append(out, im)
	}
	return out, rows.Err()
}

func (s *Store) CaseImageCount(caseID string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM images WHERE case_id = $1 AND status = 'indexed'`, caseID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("case image count: %w", err)
	}
	return n, nil
}

// CaseImageCountsForUser returns the indexed-image counts for several cases in ONE grouped
// query — the multi-case upload dock polls this while batches run into different cases at
// once, so N single-case COUNT queries per poll would be wasteful. Access is enforced in the
// same statement: cases the user cannot reach (unknown ids, no ownership/grant/group share)
// are simply absent from the map — the caller never learns whether they exist.
func (s *Store) CaseImageCountsForUser(caseIDs []string, userID string) (map[string]int, error) {
	out := map[string]int{}
	if len(caseIDs) == 0 {
		return out, nil
	}
	ph := make([]string, len(caseIDs)) // $1..$N — pgx has no ? placeholders
	args := make([]any, 0, len(caseIDs)+1)
	for i, id := range caseIDs {
		ph[i] = fmt.Sprintf("$%d", i+1)
		args = append(args, id)
	}
	userParam := fmt.Sprintf("$%d", len(caseIDs)+1)
	args = append(args, userID)
	query := fmt.Sprintf(`SELECT ca.id, COUNT(im.id)
		FROM cases ca
		LEFT JOIN images im ON im.case_id = ca.id AND im.status = 'indexed'
		WHERE ca.id IN (%s)
		  AND (ca.owner_id = %s
		    OR EXISTS (SELECT 1 FROM case_members cm WHERE cm.case_id = ca.id AND cm.user_id = %s)
		    OR EXISTS (SELECT 1 FROM case_group_shares cgs JOIN group_members gm ON gm.group_id = cgs.group_id
			       WHERE cgs.case_id = ca.id AND gm.user_id = %s))
		GROUP BY ca.id`, strings.Join(ph, ","), userParam, userParam, userParam)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("case image counts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("scan case count: %w", err)
		}
		out[id] = n
	}
	return out, rows.Err()
}

// ListImagesForCase returns every image in a case (any status), newest first.
func (s *Store) ListImagesForCase(caseID string) ([]Image, error) {
	rows, err := s.db.Query(`SELECT id, case_id, filename, original_name, caption, status, created_at FROM images
		WHERE case_id = $1 ORDER BY created_at DESC, id`, caseID)
	if err != nil {
		return nil, fmt.Errorf("list images: %w", err)
	}
	defer rows.Close()
	out := []Image{}
	for rows.Next() {
		var im Image
		if err := rows.Scan(&im.ID, &im.CaseID, &im.Filename, &im.OriginalName, &im.Caption, &im.Status, &im.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan image: %w", err)
		}
		out = append(out, im)
	}
	return out, rows.Err()
}

// DeleteImage removes one image row and its embedding vector in a single transaction.
// embeddings.id mirrors images.id but has no FK (the embedder service owns that table's
// writes), so both deletes must happen together or the vector would outlive the image and
// keep matching searches. Returns ErrNotFound when the image is not in that case.
func (s *Store) DeleteImage(imgID, caseID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin delete-image: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM embeddings WHERE id = $1`, imgID); err != nil {
		return fmt.Errorf("delete embedding: %w", err)
	}
	res, err := tx.Exec(`DELETE FROM images WHERE id = $1 AND case_id = $2`, imgID, caseID)
	if err != nil {
		return fmt.Errorf("delete image: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete-image: %w", err)
	}
	return nil
}

// --- jobs -------------------------------------------------------------------

func (s *Store) CreateJob(job Job) error {
	ts := now()
	job.CreatedAt, job.UpdatedAt = ts, ts
	if job.Status == "" {
		job.Status = "queued"
	}
	_, err := s.db.Exec(`INSERT INTO jobs (id, case_id, kind, status, total, done, failed, skipped,
		current_file, "error", created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 0, 0, 0, '', $6, $7, $8)`,
		job.ID, job.CaseID, job.Kind, job.Status, job.Total, job.Error, ts, ts)
	if err != nil {
		return fmt.Errorf("create job: %w", err)
	}
	return nil
}

func (s *Store) GetJob(id string) (Job, error) {
	var j Job
	err := s.db.QueryRow(`SELECT id, case_id, kind, status, total, done, failed, skipped,
		current_file, "error", created_at, updated_at FROM jobs WHERE id = $1`,
		id).Scan(&j.ID, &j.CaseID, &j.Kind, &j.Status, &j.Total, &j.Done, &j.Failed, &j.Skipped,
		&j.CurrentFile, &j.Error, &j.CreatedAt, &j.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return j, ErrNotFound
	}
	if err != nil {
		return j, fmt.Errorf("get job: %w", err)
	}
	return j, nil
}

func (s *Store) SetJobRunning(id string) error {
	_, err := s.db.Exec(`UPDATE jobs SET status = 'running', updated_at = $1 WHERE id = $2`, now(), id)
	return err
}

// BumpJobProgress atomically adds to the done/failed counters and records the file just processed.
func (s *Store) BumpJobProgress(id string, deltaDone, deltaFailed int, currentFile string) error {
	_, err := s.db.Exec(`UPDATE jobs SET done = done + $1, failed = failed + $2, current_file = $3, updated_at = $4 WHERE id = $5`,
		deltaDone, deltaFailed, currentFile, now(), id)
	return err
}

func (s *Store) FinishJob(id, status, errMsg string) error {
	_, err := s.db.Exec(`UPDATE jobs SET status = $1, "error" = $2, updated_at = $3 WHERE id = $4`, status, errMsg, now(), id)
	return err
}

// --- api tokens -----------------------------------------------------------------
// Bearer credentials for external pipelines. Only the sha256 of a token is ever stored;
// the raw value is returned exactly once at creation time.

type APIToken struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
}

func randToken() (string, error) { // 32 random bytes → 64 hex chars
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("rand token: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func (s *Store) CreateToken(userID, name string) (string, string, error) {
	tokenID := uuid.NewString()
	raw, err := randToken()
	if err != nil {
		return "", "", err
	}
	if _, err := s.db.Exec(`INSERT INTO api_tokens (id, user_id, name, token_hash, created_at) VALUES ($1, $2, $3, $4, $5)`,
		tokenID, userID, name, auth.HashToken(raw), now()); err != nil {
		return "", "", fmt.Errorf("create token: %w", err)
	}
	return tokenID, raw, nil
}

func (s *Store) ListTokensForUser(userID string) ([]APIToken, error) {
	rows, err := s.db.Query(`SELECT id, name, created_at FROM api_tokens WHERE user_id = $1 ORDER BY created_at`, userID)
	if err != nil {
		return nil, fmt.Errorf("list tokens: %w", err)
	}
	defer rows.Close()
	var out []APIToken
	for rows.Next() {
		var t APIToken
		if err := rows.Scan(&t.ID, &t.Name, &t.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan token: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DeleteToken revokes a token — scoped to its owner so one officer can never revoke
// another's (unknown ids and other users' ids are indistinguishable: ErrNotFound).
func (s *Store) DeleteToken(id, userID string) error {
	res, err := s.db.Exec(`DELETE FROM api_tokens WHERE id = $1 AND user_id = $2`, id, userID)
	if err != nil {
		return fmt.Errorf("delete token: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) GetUserByTokenHash(tokenHash string) (*User, error) {
	var u User
	err := s.db.QueryRow(`SELECT u.id, u.name, u.pass_hash, u.is_admin, u.created_at
		FROM users u JOIN api_tokens t ON t.user_id = u.id WHERE t.token_hash = $1`, tokenHash).
		Scan(&u.ID, &u.Name, &u.PassHash, &u.IsAdmin, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get user by token: %w", err)
	}
	return &u, nil
}
