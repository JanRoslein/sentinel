package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"clip_api/internal/auth"
)

// openTestStore connects to the throwaway Postgres from scripts/test_db.sh in a fresh,
// per-test schema — tests are isolated and parallel-safe. Skips when run without it.
func openTestStore(t *testing.T) *Store {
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
	st, err := Open(dsn + sep + "search_path=" + schemaName)
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func mustUser(t *testing.T, s *Store, id, name string) User {
	t.Helper()
	u := User{ID: id, Name: name, PassHash: "argon2-fake"}
	if err := s.CreateUser(u); err != nil {
		t.Fatalf("CreateUser %s: %v", id, err)
	}
	return u
}

func TestUsers(t *testing.T) {
	s := openTestStore(t)
	mustUser(t, s, "123456", "Off. Doe")

	got, err := s.GetUserByID("123456")
	if err != nil || got.Name != "Off. Doe" || got.PassHash == "" {
		t.Fatalf("GetUserByID: %v %+v", err, got)
	}
	if _, err := s.GetUserByID("999999"); err != ErrNotFound {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	n, _ := s.UserCount()
	if n != 1 {
		t.Fatalf("UserCount = %d, want 1", n)
	}
}

func TestSessions(t *testing.T) {
	s := openTestStore(t)
	mustUser(t, s, "123456", "Off. Doe")

	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)

	if err := s.CreateSession(Session{TokenHash: "h1", UserID: "123456", CSRFToken: "c1", CreatedAt: past, ExpiresAt: future}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	got, err := s.GetSession("h1")
	if err != nil || got.UserID != "123456" || got.CSRFToken != "c1" {
		t.Fatalf("GetSession: %v %+v", err, got)
	}

	// expired sessions are rejected (and cleaned up)
	s.CreateSession(Session{TokenHash: "h2", UserID: "123456", CSRFToken: "c2", CreatedAt: past, ExpiresAt: past})
	if _, err := s.GetSession("h2"); err != ErrNotFound {
		t.Fatalf("expired session must be rejected, got %v", err)
	}

	s.DeleteSession("h1")
	if _, err := s.GetSession("h1"); err != ErrNotFound {
		t.Fatalf("deleted session must be gone, got %v", err)
	}

	// logout-all: deleting a user's sessions removes every one of theirs
	s.CreateSession(Session{TokenHash: "h3", UserID: "123456", CSRFToken: "c3", CreatedAt: past, ExpiresAt: future})
	if err := s.DeleteSessionsForUser("123456"); err != nil {
		t.Fatalf("DeleteSessionsForUser: %v", err)
	}
	if _, err := s.GetSession("h3"); err != ErrNotFound {
		t.Fatalf("user sessions must be gone, got %v", err)
	}
}

func TestGroups(t *testing.T) {
	s := openTestStore(t)
	mustUser(t, s, "123456", "Off. Doe")
	mustUser(t, s, "234567", "Off. Roe")

	if err := s.CreateGroup(Group{ID: "g1", Name: "Harbor team", OwnerID: "123456"}); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	s.AddGroupMember("g1", "234567")

	groups, err := s.ListGroupsForUser("234567")
	if err != nil || len(groups) != 1 {
		t.Fatalf("ListGroupsForUser: %v %+v", err, groups)
	}
	g := groups[0]
	if g.Name != "Harbor team" || len(g.Members) != 2 { // creator auto-added as member
		t.Fatalf("bad group info: %+v", g)
	}

	s.RemoveGroupMember("g1", "234567")
	groups, _ = s.ListGroupsForUser("234567")
	if len(groups) != 0 {
		t.Fatalf("removed member must not see the group: %+v", groups)
	}

	// a user who is neither owner nor member sees nothing
	mustUser(t, s, "345678", "Off. X")
	groups, _ = s.ListGroupsForUser("345678")
	if len(groups) != 0 {
		t.Fatalf("stranger must see no groups: %+v", groups)
	}
}

func TestCaseACL(t *testing.T) {
	s := openTestStore(t)
	mustUser(t, s, "123456", "Owner")
	mustUser(t, s, "234567", "Editor")
	mustUser(t, s, "345678", "Viewer")
	mustUser(t, s, "999999", "Stranger")

	if _, err := s.CreateCase("c1", "Harbor cam 04", "123456"); err != nil {
		t.Fatalf("CreateCase: %v", err)
	}
	s.AddCaseMember("c1", "234567", "editor")
	s.AddCaseMember("c1", "345678", "viewer")

	// group share grants access to all members; the creator is auto-added as a member
	mustUser(t, s, "888888", "Bystander") // unrelated user — must get nothing
	s.CreateGroup(Group{ID: "g1", Name: "Night shift", OwnerID: "999999"})
	mustUser(t, s, "456789", "Off. Groupie")
	s.AddGroupMember("g1", "456789")
	s.AddCaseGroupShare("c1", "g1", "viewer")

	roles := map[string]string{}
	for _, uid := range []string{"123456", "234567", "345678", "456789", "999999", "888888"} {
		r, err := s.CaseRole("c1", uid)
		if err != nil {
			t.Fatalf("CaseRole(%s): %v", uid, err)
		}
		roles[uid] = r
	}
	want := map[string]string{
		"123456": "owner",  // case owner
		"234567": "editor", // direct grant
		"345678": "viewer", // direct grant
		"456789": "viewer", // group member
		"999999": "viewer", // group creator (auto-added as member)
	}
	for uid, r := range want {
		if roles[uid] != r {
			t.Fatalf("role(%s) = %q, want %q (all: %v)", uid, roles[uid], r, roles)
		}
	}
	if roles["888888"] != "" { // unrelated user — no access via any path
		t.Fatalf("unrelated user must have no role, got %q", roles["888888"])
	}

	members, err := s.ListCaseMembers("c1")
	if err != nil || len(members) != 2 {
		t.Fatalf("ListCaseMembers: %v %+v", err, members)
	}
	shares, err := s.ListCaseGroupShares("c1")
	if err != nil || len(shares) != 1 || shares[0].Name != "Night shift" {
		t.Fatalf("ListCaseGroupShares: %v %+v", err, shares)
	}

	s.RemoveCaseMember("c1", "234567")
	if r, _ := s.CaseRole("c1", "234567"); r != "" {
		t.Fatalf("removed member must lose access, got %q", r)
	}
	s.RemoveCaseGroupShare("c1", "g1")
	if r, _ := s.CaseRole("c1", "456789"); r != "" {
		t.Fatalf("group share removal must revoke access, got %q", r)
	}
}

func TestListCasesForUser(t *testing.T) {
	s := openTestStore(t)
	mustUser(t, s, "123456", "Owner")
	mustUser(t, s, "234567", "Member")
	mustUser(t, s, "999999", "Stranger")

	s.CreateCase("cA", "Mine", "123456")
	s.CreateCase("cB", "Shared", "999999")
	s.AddCaseMember("cB", "123456", "viewer")

	list, err := s.ListCasesForUser("123456")
	if err != nil || len(list) != 2 {
		t.Fatalf("ListCasesForUser: %v %+v", err, list)
	}
	byID := map[string]CaseWithCount{}
	for _, c := range list {
		byID[c.ID] = c
	}
	if byID["cA"].Role != "owner" || byID["cB"].Role != "viewer" {
		t.Fatalf("bad roles: %+v", list)
	}

	stranger, _ := s.ListCasesForUser("999999") // sees cB (owns it) but not cA
	if len(stranger) != 1 || stranger[0].ID != "cB" {
		t.Fatalf("stranger must see only own case: %+v", stranger)
	}
}

func TestCreateAndListCases(t *testing.T) {
	s := openTestStore(t)
	mustUser(t, s, "123456", "Off. Doe")
	a, err := s.CreateCase("case-a", "Harbor cam 04", "123456")
	if err != nil {
		t.Fatalf("CreateCase: %v", err)
	}
	if a.ID != "case-a" || a.Name != "Harbor cam 04" || a.CreatedAt == "" {
		t.Fatalf("bad case returned: %+v", a)
	}

	got, err := s.GetCase("case-a")
	if err != nil || got.OwnerID != "123456" || got.ImageCount != 0 {
		t.Fatalf("GetCase: %v %+v", err, got)
	}
	if _, err := s.GetCase("nope"); err != ErrNotFound {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestImages(t *testing.T) {
	s := openTestStore(t)
	mustUser(t, s, "123456", "Off. Doe")
	s.CreateCase("c1", "one", "123456")
	imgs := []Image{
		{ID: "i1", CaseID: "c1", Filename: "a/red.png", Caption: "red"},
		{ID: "i2", CaseID: "c1", Filename: "blue.png", Caption: ""},
	}
	for _, im := range imgs {
		if err := s.AddImage(im); err != nil {
			t.Fatalf("AddImage %s: %v", im.ID, err)
		}
	}

	got, err := s.ImageByID("i1")
	if err != nil || got.Filename != "a/red.png" || got.Status != "indexed" {
		t.Fatalf("ImageByID: %v %+v", err, got)
	}

	multi, err := s.ImagesByIDs([]string{"i2", "i1"})
	if err != nil || len(multi) != 2 {
		t.Fatalf("ImagesByIDs: %v %+v", err, multi)
	}

	n, err := s.CaseImageCount("c1")
	if err != nil || n != 2 {
		t.Fatalf("CaseImageCount: %v %d", err, n)
	}

	gotCase, err := s.GetCase("c1")
	if err != nil || gotCase.ImageCount != 2 {
		t.Fatalf("case count: %v %+v", err, gotCase)
	}
}

func TestDeleteImage(t *testing.T) {
	s := openTestStore(t)
	mustUser(t, s, "123456", "Off. Doe")
	s.CreateCase("c1", "one", "123456")
	s.AddImage(Image{ID: "i1", CaseID: "c1", Filename: "a.png"})
	s.AddImage(Image{ID: "i2", CaseID: "c1", Filename: "b.png"})
	// Embedding rows mirror image ids — in production the embedder service writes them.
	for _, id := range []string{"i1", "i2"} {
		if _, err := s.db.Exec(`INSERT INTO embeddings (id, case_id, vector) VALUES ($1, 'c1', $2::public.vector)`, id, "[0.1,0.2,0.3]"); err != nil {
			t.Fatalf("seed embedding %s: %v", id, err)
		}
	}

	if err := s.DeleteImage("i1", "c1"); err != nil {
		t.Fatalf("DeleteImage: %v", err)
	}
	if _, err := s.ImageByID("i1"); err != ErrNotFound {
		t.Fatalf("image row must be gone, got %v", err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM embeddings WHERE id = 'i1'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("embedding row must be deleted with the image (count=%d, err=%v)", n, err)
	}

	// Sibling image and its vector are untouched.
	if _, err := s.ImageByID("i2"); err != nil {
		t.Fatalf("sibling image must survive: %v", err)
	}
	s.db.QueryRow(`SELECT count(*) FROM embeddings WHERE id = 'i2'`).Scan(&n)
	if n != 1 {
		t.Fatalf("sibling embedding must survive (count=%d)", n)
	}

	// Wrong case scope: ErrNotFound and nothing is deleted.
	if err := s.DeleteImage("i2", "other-case"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound for wrong case, got %v", err)
	}
	if _, err := s.ImageByID("i2"); err != nil {
		t.Fatalf("image must survive a scoped-out delete: %v", err)
	}
	s.db.QueryRow(`SELECT count(*) FROM embeddings WHERE id = 'i2'`).Scan(&n)
	if n != 1 {
		t.Fatalf("embedding must survive a scoped-out delete (count=%d)", n)
	}
}

func TestJobLifecycle(t *testing.T) {
	s := openTestStore(t)
	mustUser(t, s, "123456", "Off. Doe")
	s.CreateCase("c1", "one", "123456")
	job := Job{ID: "j1", CaseID: "c1", Kind: "bulk_index", Status: "queued", Total: 3}
	if err := s.CreateJob(job); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	j, _ := s.GetJob("j1")
	if j.Status != "queued" || j.CreatedAt == "" || j.UpdatedAt == "" {
		t.Fatalf("bad job after create: %+v", j)
	}

	s.SetJobRunning("j1")
	s.BumpJobProgress("j1", 1, 0, "a.png")
	s.BumpJobProgress("j1", 0, 1, "b.png")
	j, _ = s.GetJob("j1")
	if j.Status != "running" || j.Done != 1 || j.Failed != 1 || j.CurrentFile != "b.png" {
		t.Fatalf("bad job after bumps: %+v", j)
	}

	s.FinishJob("j1", "done", "")
	j, _ = s.GetJob("j1")
	if j.Status != "done" {
		t.Fatalf("want done, got %+v", j)
	}
	if _, err := s.GetJob("nope"); err != ErrNotFound {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestDeleteCaseCascades(t *testing.T) {
	s := openTestStore(t)
	mustUser(t, s, "123456", "Owner")
	mustUser(t, s, "234567", "Member")
	s.CreateCase("c1", "doomed", "123456")
	s.AddImage(Image{ID: "i1", CaseID: "c1", Filename: "a.png"})
	s.CreateJob(Job{ID: "j1", CaseID: "c1", Kind: "bulk_index", Total: 1})
	s.AddCaseMember("c1", "234567", "editor")

	if err := s.DeleteCase("c1"); err != nil {
		t.Fatalf("DeleteCase: %v", err)
	}
	if _, err := s.GetCase("c1"); err != ErrNotFound {
		t.Fatalf("case must be gone, got %v", err)
	}
	if _, err := s.ImageByID("i1"); err != ErrNotFound {
		t.Fatalf("images must cascade-delete, got %v", err)
	}
	if _, err := s.GetJob("j1"); err != ErrNotFound {
		t.Fatalf("jobs must cascade-delete, got %v", err)
	}
	list, _ := s.ListCasesForUser("234567")
	if len(list) != 0 {
		t.Fatalf("member must lose access after deletion: %+v", list)
	}
}

func TestAPITokens(t *testing.T) {
	s := openTestStore(t)
	mustUser(t, s, "123456", "Off. Doe")

	id, raw, err := s.CreateToken("123456", "pipeline")
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(raw) {
		t.Fatalf("raw token must be 64 hex chars, got %q", raw)
	}

	// the hash of the raw token resolves back to the owning user
	u, err := s.GetUserByTokenHash(auth.HashToken(raw))
	if err != nil || u == nil || u.ID != "123456" {
		t.Fatalf("GetUserByTokenHash: %v %+v", err, u)
	}

	// the list shows name + id but never the raw token or its hash
	list, err := s.ListTokensForUser("123456")
	if err != nil || len(list) != 1 {
		t.Fatalf("ListTokensForUser: %v %+v", err, list)
	}
	if list[0].ID != id || list[0].Name != "pipeline" {
		t.Fatalf("token row mismatch: %+v", list[0])
	}

	// a second token is a different secret
	id2, raw2, err := s.CreateToken("123456", "ci")
	if err != nil || raw2 == raw || id2 == id {
		t.Fatalf("second token must differ: %v %q==%q", err, raw2, raw)
	}

	// deleting a token revokes it (owner-scoped)
	if err := s.DeleteToken(id, "123456"); err != nil {
		t.Fatalf("DeleteToken: %v", err)
	}
	if _, err := s.GetUserByTokenHash(auth.HashToken(raw)); err != ErrNotFound {
		t.Fatalf("deleted token must not resolve, got %v", err)
	}
	if list, _ := s.ListTokensForUser("123456"); len(list) != 1 || list[0].ID != id2 {
		t.Fatalf("list after delete: %+v", list)
	}

	// tokens are per-user
	mustUser(t, s, "234567", "Stranger")
	if list, _ := s.ListTokensForUser("234567"); len(list) != 0 {
		t.Fatalf("tokens must be per-user: %+v", list)
	}

	// a stranger cannot revoke someone else's token — indistinguishable from an unknown id
	if err := s.DeleteToken(id2, "234567"); err != ErrNotFound {
		t.Fatalf("cross-owner delete must be a no-op (ErrNotFound), got %v", err)
	}
}

func TestDeleteUserStore(t *testing.T) {
	s := openTestStore(t)

	admin := User{ID: "123456", Name: "Off. Admin", PassHash: "argon2-fake", IsAdmin: true}
	if err := s.CreateUser(admin); err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}
	mustUser(t, s, "654321", "Off. Victim")

	// the victim owns one case (two indexed images) and one group; they also hold a session + token
	s.CreateCase("c1", "victim case", "654321")
	s.AddImage(Image{ID: "i1", CaseID: "c1", Filename: "a.png"})
	s.AddImage(Image{ID: "i2", CaseID: "c1", Filename: "b.png"})
	s.CreateGroup(Group{ID: "g1", Name: "Victim team", OwnerID: "654321"})

	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	s.CreateSession(Session{TokenHash: "vh", UserID: "654321", CSRFToken: "vc", CreatedAt: past, ExpiresAt: future})
	if _, _, err := s.CreateToken("654321", "victim-token"); err != nil {
		t.Fatalf("CreateToken: %v", err)
	}

	if n, _ := s.AdminCount(); n != 1 {
		t.Fatalf("AdminCount = %d, want 1", n)
	}
	caseIDs, err := s.ListOwnedCaseIDs("654321")
	if err != nil || len(caseIDs) != 1 || caseIDs[0] != "c1" {
		t.Fatalf("ListOwnedCaseIDs: %v %+v", err, caseIDs)
	}
	groupIDs, err := s.ListOwnedGroupIDs("654321")
	if err != nil || len(groupIDs) != 1 || groupIDs[0] != "g1" {
		t.Fatalf("ListOwnedGroupIDs: %v %+v", err, groupIDs)
	}

	stats, err := s.PerUserStats()
	if err != nil || len(stats) != 2 {
		t.Fatalf("PerUserStats: %v %+v", err, stats)
	}
	byID := map[string]UserStat{}
	for _, us := range stats {
		byID[us.ID] = us
	}
	if byID["654321"].Cases != 1 || byID["654321"].Images != 2 {
		t.Fatalf("victim stats = %+v, want 1 case / 2 images", byID["654321"])
	}
	if byID["123456"].Cases != 0 || byID["123456"].Images != 0 {
		t.Fatalf("admin stats = %+v, want zero counts", byID["123456"])
	}

	// reassign the group to the admin (what the handler does before deleting the owner) — the new
	// owner must be able to see it (a membership row is added automatically)
	if err := s.ReassignGroupOwner("g1", "123456"); err != nil {
		t.Fatalf("ReassignGroupOwner: %v", err)
	}
	g, _ := s.ListGroupsForUser("123456")
	if len(g) != 1 || g[0].ID != "g1" || g[0].OwnerID != "123456" {
		t.Fatalf("reassigned group must be visible to the new owner: %+v", g)
	}

	// delete the case first (non-cascading FK), then the user
	s.DeleteCase("c1")
	if err := s.DeleteUser("654321"); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	if _, err := s.GetUserByID("654321"); err != ErrNotFound {
		t.Fatalf("user must be gone, got %v", err)
	}
	if _, err := s.GetSession("vh"); err != ErrNotFound {
		t.Fatalf("sessions must cascade-delete with the user, got %v", err)
	}
	var n int
	s.db.QueryRow(`SELECT count(*) FROM api_tokens WHERE user_id = '654321'`).Scan(&n)
	if n != 0 {
		t.Fatalf("tokens must cascade-delete with the user (count=%d)", n)
	}
	if err := s.DeleteUser("654321"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete must be ErrNotFound, got %v", err)
	}

	cases, images, err := s.SystemCaseTotals()
	if err != nil || cases != 0 || images != 0 {
		t.Fatalf("SystemCaseTotals = %d/%d (%v), want 0/0", cases, images, err)
	}
	if n, _ := s.GroupCount(); n != 1 {
		t.Fatalf("GroupCount = %d, want 1 (reassigned group survives)", n)
	}
	if n, _ := s.TokenCount(); n != 0 {
		t.Fatalf("TokenCount = %d, want 0", n)
	}
}
