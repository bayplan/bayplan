package api

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bayplan/bayplan/internal/crypto"
)

func challengeRequest(t *testing.T, kr *crypto.Keyring, c mfaChallenge, ttl time.Duration, now time.Time) *http.Request {
	t.Helper()
	rec := httptest.NewRecorder()
	if err := sealMFAChallenge(rec, kr, true, c, ttl, now); err != nil {
		t.Fatal(err)
	}
	cookie := rec.Result().Cookies()[0]
	if cookie.Path != mfaCookiePath || !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie attributes: %+v", cookie)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/auth/mfa/verify", nil)
	req.AddCookie(cookie)
	return req
}

func TestMFAChallengeRoundTrip(t *testing.T) {
	kr := testKeyring(t)
	now := time.Unix(1_800_000_000, 0)
	req := challengeRequest(t, kr, mfaChallenge{UserID: 7, Username: "ana", Source: "ldap", AccountKey: "ana", Mode: mfaModeVerify}, mfaLoginTTL, now)

	c, ok := openMFAChallenge(req, kr, now.Add(4*time.Minute))
	if !ok || c.UserID != 7 || c.Mode != mfaModeVerify || c.Source != "ldap" || c.Nonce == "" {
		t.Fatalf("challenge = %+v, %v", c, ok)
	}
	if _, ok := openMFAChallenge(req, kr, now.Add(mfaLoginTTL)); ok {
		t.Fatal("expired challenge accepted")
	}
}

func TestMFAChallengeRejectsTamperingAndOtherCiphertexts(t *testing.T) {
	kr := testKeyring(t)
	now := time.Unix(1_800_000_000, 0)
	req := challengeRequest(t, kr, mfaChallenge{UserID: 7, Mode: mfaModeVerify}, mfaLoginTTL, now)
	ck, _ := req.Cookie(mfaCookieName)

	// A flipped byte in the ciphertext fails the AEAD check.
	keyID, enc, _ := strings.Cut(ck.Value, ".")
	raw, _ := base64.RawURLEncoding.DecodeString(enc)
	raw[len(raw)-1] ^= 1
	bad := httptest.NewRequest(http.MethodPost, "/", nil)
	bad.AddCookie(&http.Cookie{Name: mfaCookieName, Value: keyID + "." + base64.RawURLEncoding.EncodeToString(raw)})
	if _, ok := openMFAChallenge(bad, kr, now); ok {
		t.Fatal("tampered challenge accepted")
	}

	// A valid keyring ciphertext of something else (a device cookie) is not
	// a challenge.
	rec := httptest.NewRecorder()
	issueDeviceCookie(rec, kr, true, "ana", "epoch", now)
	dev := rec.Result().Cookies()[0]
	other := httptest.NewRequest(http.MethodPost, "/", nil)
	other.AddCookie(&http.Cookie{Name: mfaCookieName, Value: dev.Value})
	if _, ok := openMFAChallenge(other, kr, now); ok {
		t.Fatal("device cookie accepted as a challenge")
	}
}

func TestChallengeSingleUse(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	c := mfaChallenge{Nonce: "n-single-use", Exp: now.Add(mfaLoginTTL).Unix()}
	if !spendChallenge(c, now) {
		t.Fatal("first use refused")
	}
	if spendChallenge(c, now) {
		t.Fatal("second use accepted")
	}
	// Expired entries are dropped, so the set does not grow forever.
	spendChallenge(mfaChallenge{Nonce: "n-other", Exp: now.Add(time.Hour).Unix()}, now.Add(mfaLoginTTL+time.Second))
	usedChallenges.Lock()
	_, kept := usedChallenges.m[c.Nonce]
	usedChallenges.Unlock()
	if kept {
		t.Fatal("expired nonce kept")
	}
}
