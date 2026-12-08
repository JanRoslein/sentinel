package auth

import (
	"strings"
	"testing"
	"time"
)

func TestHashVerifyRoundtrip(t *testing.T) {
	const pw = "correct horse battery staple"
	phc, err := HashPassword(pw)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !VerifyPassword(phc, pw) {
		t.Fatal("correct password must verify")
	}
	if VerifyPassword(phc, "wrong password") {
		t.Fatal("wrong password must not verify")
	}
}

func TestHashFormatAndUniqueness(t *testing.T) {
	h1, err := HashPassword("same-password")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	h2, _ := HashPassword("same-password")
	if h1 == h2 {
		t.Fatal("two hashes of the same password must differ (random salt)")
	}
	if !strings.HasPrefix(h1, "$argon2id$v=19$m=65536,t=3,p=4$") {
		t.Fatalf("bad PHC prefix: %s", h1)
	}
	parts := strings.Split(h1, "$")
	if len(parts) != 6 || len(parts[4]) < 10 || len(parts[5]) < 20 {
		t.Fatalf("malformed PHC string: %q (parts=%d)", h1, len(parts))
	}
}

func TestVerifyRejectsGarbage(t *testing.T) {
	for _, phc := range []string{
		"",
		"not-a-phc-string",
		"$argon2i$v=19$m=65536,t=3,p=4$abc$def", // wrong variant
		"$argon2id$v=19$m=0,t=3,p=4$abc$def",    // zero memory
		"$argon2id$v=19$m=65536,t=3,p=4$!!!bad-base64$def",
	} {
		if VerifyPassword(phc, "x") {
			t.Fatalf("VerifyPassword(%q) must be false", phc)
		}
	}
}

func TestNewSession(t *testing.T) {
	s, err := NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if len(s.Token) != 64 || len(s.CSRFToken) != 64 {
		t.Fatalf("bad token lengths: token=%d csrf=%d", len(s.Token), len(s.CSRFToken))
	}
	if s.TokenHash != HashToken(s.Token) {
		t.Fatal("TokenHash must be sha256 of Token")
	}
	if s.Token == s.CSRFToken {
		t.Fatal("token and CSRF token must be independent secrets")
	}
	want := time.Now().Add(SessionTTL)
	if d := want.Sub(s.ExpiresAt); d > time.Minute || d < -time.Minute {
		t.Fatalf("ExpiresAt = %v, want ~%v", s.ExpiresAt, want)
	}

	s2, _ := NewSession()
	if s2.Token == s.Token || s2.CSRFToken == s.CSRFToken {
		t.Fatal("two sessions must have independent secrets")
	}
}
