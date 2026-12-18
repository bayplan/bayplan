package mfa

import (
	"strings"
	"testing"
	"time"
)

// RFC 6238 appendix B, SHA-1 key, truncated to 6 digits (the RFC lists 8;
// the 6-digit code is its last six).
func TestCodeRFC6238Vectors(t *testing.T) {
	secret := []byte("12345678901234567890")
	for unix, want := range map[int64]string{
		59:         "287082",
		1111111109: "081804",
		1111111111: "050471",
		1234567890: "005924",
		2000000000: "279037",
	} {
		if got := Code(secret, Step(time.Unix(unix, 0))); got != want {
			t.Errorf("T=%d: got %s, want %s", unix, got, want)
		}
	}
}

func TestVerifyWindowAndReplay(t *testing.T) {
	secret := []byte("12345678901234567890")
	now := time.Unix(1234567890, 0)
	cur := Step(now)

	step, ok := Verify(secret, Code(secret, cur), now, 0)
	if !ok || step != cur {
		t.Fatalf("current code refused: %d %v", step, ok)
	}
	if _, ok := Verify(secret, Code(secret, cur), now, cur); ok {
		t.Fatal("replayed code accepted")
	}
	if _, ok := Verify(secret, Code(secret, cur-1), now, 0); !ok {
		t.Fatal("previous period refused (clock skew)")
	}
	if _, ok := Verify(secret, Code(secret, cur+1), now, 0); !ok {
		t.Fatal("next period refused (clock skew)")
	}
	if _, ok := Verify(secret, Code(secret, cur-2), now, 0); ok {
		t.Fatal("code two periods old accepted")
	}
	// An older code than the last accepted one is refused even inside the
	// window: otherwise the code before a used one could still be replayed.
	if _, ok := Verify(secret, Code(secret, cur-1), now, cur); ok {
		t.Fatal("code older than the last accepted step accepted")
	}
	if _, ok := Verify(secret, " "+Code(secret, cur)[:3]+" "+Code(secret, cur)[3:], now, 0); !ok {
		t.Fatal("spaces inside the code not ignored")
	}
	for _, bad := range []string{"", "12345", "1234567", "abcdef"} {
		if _, ok := Verify(secret, bad, now, 0); ok {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestSecretRoundTripAndURI(t *testing.T) {
	s, err := GenerateSecret()
	if err != nil || len(s) != secretBytes {
		t.Fatalf("secret %v %v", s, err)
	}
	back, err := DecodeSecret(strings.ToLower(EncodeSecret(s)))
	if err != nil || string(back) != string(s) {
		t.Fatal("base32 round trip failed")
	}
	uri := OTPAuthURI("Bayplan", "ana garcía", s)
	if !strings.HasPrefix(uri, "otpauth://totp/Bayplan:ana%20garc%C3%ADa?") || !strings.Contains(uri, "issuer=Bayplan") || !strings.Contains(uri, "secret="+EncodeSecret(s)) {
		t.Fatalf("uri = %s", uri)
	}
	png, err := QRDataURL(uri)
	if err != nil || !strings.HasPrefix(png, "data:image/png;base64,") {
		t.Fatalf("qr: %v", err)
	}
}

func TestRecoveryCodes(t *testing.T) {
	codes, err := GenerateRecoveryCodes()
	if err != nil || len(codes) != RecoveryCodeCount {
		t.Fatalf("codes %v %v", codes, err)
	}
	seen := map[string]bool{}
	for _, c := range codes {
		if len(c) != 14 || c[4] != '-' || c[9] != '-' || strings.ContainsAny(c, "0189bilo") {
			t.Fatalf("bad code %q", c)
		}
		if seen[c] {
			t.Fatalf("duplicate %q", c)
		}
		seen[c] = true
		if !LooksLikeRecoveryCode(c) {
			t.Fatalf("%q not recognised as a recovery code", c)
		}
	}
	if HashRecoveryCode("ABCD-efgh-jkmn") != HashRecoveryCode(" abcd efgh jkmn ") {
		t.Fatal("hash depends on case or separators")
	}
	if LooksLikeRecoveryCode("123 456") {
		t.Fatal("TOTP code taken for a recovery code")
	}
}
