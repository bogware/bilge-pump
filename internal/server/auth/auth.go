// Package auth provides password hashing (argon2id), API token and session
// token generation, role checks and OIDC single sign-on for the server.
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

// Roles, in increasing order of privilege.
const (
	RoleViewer   = "viewer"
	RoleOperator = "operator"
	RoleAdmin    = "admin"
)

var roleRank = map[string]int{RoleViewer: 1, RoleOperator: 2, RoleAdmin: 3}

// ValidRole reports whether r is a known role.
func ValidRole(r string) bool { _, ok := roleRank[r]; return ok }

// Allows reports whether role has at least the privileges of need.
func Allows(role, need string) bool {
	return roleRank[role] >= roleRank[need] && roleRank[role] > 0
}

// MinRole returns the less privileged of two roles (used to cap API token
// roles to their owner's role).
func MinRole(a, b string) string {
	if roleRank[a] <= roleRank[b] {
		return a
	}
	return b
}

// Argon2id parameters (OWASP recommended baseline).
const (
	argonTime    = 3
	argonMemory  = 64 * 1024
	argonThreads = 2
	argonKeyLen  = 32
	saltLen      = 16
)

// MinPasswordLength for local accounts.
const MinPasswordLength = 12

// ErrWeakPassword is returned for passwords that fail policy.
var ErrWeakPassword = fmt.Errorf("password must be at least %d characters", MinPasswordLength)

// CheckPasswordPolicy validates a new password.
func CheckPasswordPolicy(pw, username string) error {
	if len([]rune(pw)) < MinPasswordLength {
		return ErrWeakPassword
	}
	if username != "" && strings.EqualFold(pw, username) {
		return errors.New("password must not equal the username")
	}
	return nil
}

// HashPassword returns an encoded argon2id hash:
// $argon2id$v=19$m=65536,t=3,p=2$<salt>$<key>
func HashPassword(pw string) (string, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(pw), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	enc := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads, enc.EncodeToString(salt), enc.EncodeToString(key)), nil
}

// dummyHash is verified against for unknown users so login timing does not
// reveal whether an account exists.
var dummyHash, _ = HashPassword("bilge-pump-dummy-password-for-timing")

// VerifyPassword checks pw against an encoded hash in constant time. An
// empty hash always fails (but still spends the hashing time).
func VerifyPassword(encoded, pw string) bool {
	if encoded == "" {
		encoded = dummyHash
		pw += "\x00never-matches"
	}
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var mem, tm uint32
	var th uint8
	for _, kv := range strings.Split(parts[3], ",") {
		k, v, _ := strings.Cut(kv, "=")
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil {
			return false
		}
		switch k {
		case "m":
			mem = uint32(n)
		case "t":
			tm = uint32(n)
		case "p":
			if n > 255 {
				return false
			}
			th = uint8(n)
		}
	}
	if mem == 0 || tm == 0 || th == 0 || mem > 1<<22 || tm > 64 {
		return false
	}
	enc := base64.RawStdEncoding
	salt, err := enc.DecodeString(parts[4])
	if err != nil {
		return false
	}
	want, err := enc.DecodeString(parts[5])
	if err != nil || len(want) == 0 || len(want) > 128 {
		return false
	}
	got := argon2.IDKey([]byte(pw), salt, tm, mem, th, uint32(len(want))) //nolint:gosec // G115: key length is a small decoded hash (checked above)
	return subtle.ConstantTimeCompare(got, want) == 1
}

// RandomString returns n random bytes encoded as URL-safe base64 (no padding).
func RandomString(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// RandomID returns a 16-byte hex identifier.
func RandomID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// GeneratePassword returns a random password suitable for one-time use.
func GeneratePassword() string { return RandomString(18) }

// Hash returns hex(sha256(s)); used for session and API token storage.
func Hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// TokenPrefix is the literal prefix of API tokens.
const TokenPrefix = "bilge_pump_"

// NewAPIToken returns a plaintext token "bilge_pump_<prefix>_<secret>", its
// display prefix and storage hash.
func NewAPIToken() (plaintext, prefix, hash string) {
	prefix = strings.ToLower(hex.EncodeToString([]byte(RandomString(6)))[:8])
	plaintext = TokenPrefix + prefix + "_" + RandomString(32)
	return plaintext, prefix, Hash(plaintext)
}

// LooksLikeAPIToken reports whether s has the API token shape.
func LooksLikeAPIToken(s string) bool {
	if !strings.HasPrefix(s, TokenPrefix) {
		return false
	}
	rest := s[len(TokenPrefix):]
	p, secret, ok := strings.Cut(rest, "_")
	return ok && len(p) == 8 && len(secret) >= 32
}

// Sign returns base64url(HMAC-SHA256(key, msg)).
func Sign(key []byte, msg string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(msg))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// SignedValue returns "msg.sig".
func SignedValue(key []byte, msg string) string { return msg + "." + Sign(key, msg) }

// VerifySigned checks a "msg.sig" value and returns msg.
func VerifySigned(key []byte, v string) (string, bool) {
	i := strings.LastIndexByte(v, '.')
	if i <= 0 {
		return "", false
	}
	msg, sig := v[:i], v[i+1:]
	if !hmac.Equal([]byte(sig), []byte(Sign(key, msg))) {
		return "", false
	}
	return msg, true
}

// Lockout returns how long an account is locked after n consecutive
// failures: none for the first 4, then exponential from 1 minute up to 1 hour.
func Lockout(failures int) time.Duration {
	if failures < 5 {
		return 0
	}
	d := time.Minute << min(failures-5, 6)
	if d > time.Hour {
		d = time.Hour
	}
	return d
}
