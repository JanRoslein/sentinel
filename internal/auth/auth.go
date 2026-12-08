// Package auth provides password hashing (argon2id), session bearer tokens and CSRF tokens.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

// argon2id parameters — OWASP-recommended minimums for interactive logins.
const (
	argonTime    = 3
	argonMemory  = 64 * 1024 // 64 MiB
	argonThreads = 4
	argonKeyLen  = 32
	argonSaltLen = 16
)

// SessionTTL is how long a login session stays valid.
const SessionTTL = 12 * time.Hour

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("crypto/rand: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// HashPassword returns an argon2id PHC string ($argon2id$v=19$m=…,t=…,p=4$<salt>$<hash>).
func HashPassword(pw string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("crypto/rand: %w", err)
	}
	hash := argon2.IDKey([]byte(pw), salt, argonTime, uint32(argonMemory), uint8(argonThreads), argonKeyLen)
	encSalt := base64.RawStdEncoding.EncodeToString(salt)
	encHash := base64.RawStdEncoding.EncodeToString(hash)
	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s", argonMemory, argonTime, argonThreads, encSalt, encHash), nil
}

// VerifyPassword checks pw against a PHC string in constant time. Parameters are parsed from
// the stored string, so future parameter upgrades do not require re-hashing existing rows.
func VerifyPassword(phc, pw string) bool {
	parts := strings.Split(phc, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var m uint32
	var t, p int
	for _, kv := range strings.Split(parts[3], ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return false
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return false
		}
		switch k {
		case "m":
			m = uint32(n)
		case "t":
			t = n
		case "p":
			p = n
		default:
			return false
		}
	}
	if m == 0 || t <= 0 || p <= 0 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(expected) == 0 {
		return false
	}
	actual := argon2.IDKey([]byte(pw), salt, uint32(t), m, uint8(p), uint32(len(expected)))
	return subtle.ConstantTimeCompare(actual, expected) == 1
}

// Session is a freshly minted login session. Token goes into the cookie; only its hash is stored.
type Session struct {
	Token     string // raw bearer token (cookie value) — never persisted
	TokenHash string // sha256 hex of Token — what the DB stores
	CSRFToken string // must be echoed in X-CSRF-Token on state-changing requests
	ExpiresAt time.Time
}

// NewSession mints a session with 256-bit token and CSRF secrets.
func NewSession() (Session, error) {
	token, err := randomHex(32)
	if err != nil {
		return Session{}, err
	}
	csrf, err := randomHex(32)
	if err != nil {
		return Session{}, err
	}
	return Session{Token: token, TokenHash: HashToken(token), CSRFToken: csrf, ExpiresAt: time.Now().Add(SessionTTL)}, nil
}

// HashToken is the one-way mapping from cookie value to stored lookup key.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
