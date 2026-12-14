package auth

import (
	"strings"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
)

func TestPasswordHashing(t *testing.T) {
	h, err := HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$") {
		t.Fatalf("unexpected encoding %q", h)
	}
	if !VerifyPassword(h, "correct horse battery") {
		t.Fatal("valid password rejected")
	}
	if VerifyPassword(h, "wrong password!!") {
		t.Fatal("invalid password accepted")
	}
	if VerifyPassword("", "") || VerifyPassword("garbage", "x") {
		t.Fatal("malformed hash accepted")
	}
	h2, _ := HashPassword("correct horse battery")
	if h == h2 {
		t.Fatal("salt not random")
	}
}

func TestPasswordPolicy(t *testing.T) {
	if CheckPasswordPolicy("short", "") == nil {
		t.Fatal("short password accepted")
	}
	if CheckPasswordPolicy("example-user-1", "EXAMPLE-USER-1") == nil {
		t.Fatal("password equal to username accepted")
	}
	if err := CheckPasswordPolicy("a-long-enough-pass", "x"); err != nil {
		t.Fatal(err)
	}
}

func TestRoles(t *testing.T) {
	cases := []struct {
		role, need string
		ok         bool
	}{
		{RoleAdmin, RoleViewer, true}, {RoleAdmin, RoleAdmin, true},
		{RoleOperator, RoleAdmin, false}, {RoleViewer, RoleOperator, false},
		{"", RoleViewer, false}, {"bogus", RoleViewer, false},
	}
	for _, c := range cases {
		if Allows(c.role, c.need) != c.ok {
			t.Errorf("Allows(%q,%q) != %v", c.role, c.need, c.ok)
		}
	}
	if MinRole(RoleAdmin, RoleViewer) != RoleViewer {
		t.Fatal("MinRole")
	}
}

func TestAPIToken(t *testing.T) {
	pt, prefix, hash := NewAPIToken()
	if !LooksLikeAPIToken(pt) || !strings.Contains(pt, prefix) || Hash(pt) != hash {
		t.Fatalf("bad token %q %q", pt, prefix)
	}
	if LooksLikeAPIToken("bilge_pump_short") {
		t.Fatal("malformed token accepted")
	}
}

func TestSigned(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	v := SignedValue(key, "hello")
	if m, ok := VerifySigned(key, v); !ok || m != "hello" {
		t.Fatal("signature rejected")
	}
	if _, ok := VerifySigned(key, v+"x"); ok {
		t.Fatal("tampered value accepted")
	}
	if _, ok := VerifySigned([]byte("other-key-other-key-other-key-00"), v); ok {
		t.Fatal("wrong key accepted")
	}
}

func TestLockout(t *testing.T) {
	if Lockout(4) != 0 || Lockout(5) != time.Minute || Lockout(6) != 2*time.Minute || Lockout(50) != time.Hour {
		t.Fatal("lockout schedule")
	}
}

func TestRoleForGroups(t *testing.T) {
	cfg := config.OIDC{AdminGroups: []string{"bilge-pump-admins"}, OperatorGroups: []string{"ops"}, DefaultRole: ""}
	if RoleForGroups(cfg, []string{"ops", "Bilge-Pump-Admins"}) != RoleAdmin {
		t.Fatal("admin mapping")
	}
	if RoleForGroups(cfg, []string{"ops"}) != RoleOperator {
		t.Fatal("operator mapping")
	}
	if RoleForGroups(cfg, []string{"other"}) != "" {
		t.Fatal("default deny")
	}
}
