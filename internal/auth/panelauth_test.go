package auth

import (
	"strconv"
	"strings"
	"testing"
)

func TestHashPanelPasswordRoundtrip(t *testing.T) {
	enc, err := HashPanelPassword("correct-horse-battery", 0)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if !strings.HasPrefix(enc, "pbkdf2_sha256$") {
		t.Fatalf("envelope prefix missing: %q", enc)
	}
	if !VerifyPanelPassword("correct-horse-battery", enc) {
		t.Fatal("correct password rejected")
	}
	if VerifyPanelPassword("wrong-password-x", enc) {
		t.Fatal("wrong password accepted")
	}
	// 两次哈希盐不同 → 信封不同（防彩虹表）。
	enc2, _ := HashPanelPassword("correct-horse-battery", 0)
	if enc == enc2 {
		t.Fatal("same password produced identical envelope (salt reused?)")
	}
}

func TestVerifyPanelPasswordTamper(t *testing.T) {
	enc, _ := HashPanelPassword("correct-horse-battery", 0)
	cases := map[string]string{
		"hash flipped":       flipLast(enc),
		"rounds lowered":     lowerRounds(enc),
		"not envelope":       "plain-text-password",
		"empty":              "",
		"wrong algo":         "pbkdf2_sha1$210000$aa$bb",
		"rounds below floor": "pbkdf2_sha256$100$0011223344556677$" + strings.Repeat("ab", 32),
	}
	for name, bad := range cases {
		if VerifyPanelPassword("correct-horse-battery", bad) {
			t.Errorf("%s: tampered envelope accepted", name)
		}
	}
}

func TestPanelPasswordConfigured(t *testing.T) {
	enc, _ := HashPanelPassword("correct-horse-battery", 0)
	if !PanelPasswordConfigured(enc) {
		t.Fatal("valid envelope reported unconfigured")
	}
	for _, bad := range []string{"", "junk", "pbkdf2_sha256$x$a$b"} {
		if PanelPasswordConfigured(bad) {
			t.Errorf("bad envelope %q reported configured", bad)
		}
	}
}

func TestHashPanelPasswordValidation(t *testing.T) {
	if _, err := HashPanelPassword("short", 0); err == nil {
		t.Fatal("short password accepted")
	}
	// rounds 夹紧：低于下限抬到下限，高于上限压到上限。
	enc, err := HashPanelPassword("correct-horse-battery", 1)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if !strings.Contains(enc, "$"+strconv.Itoa(panelRoundsFloor)+"$") {
		t.Fatalf("rounds not clamped to floor: %q", enc)
	}
	enc, err = HashPanelPassword("correct-horse-battery", panelRoundsCeil+1)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if !strings.Contains(enc, "$"+strconv.Itoa(panelRoundsCeil)+"$") {
		t.Fatalf("rounds not clamped to ceil: %q", enc)
	}
}

func flipLast(enc string) string {
	b := []byte(enc)
	if b[len(b)-1] == 'a' {
		b[len(b)-1] = 'b'
	} else {
		b[len(b)-1] = 'a'
	}
	return string(b)
}

func lowerRounds(enc string) string {
	parts := strings.Split(enc, "$")
	parts[1] = "100" // 低于 parseEnvelope 的下限
	return strings.Join(parts, "$")
}
