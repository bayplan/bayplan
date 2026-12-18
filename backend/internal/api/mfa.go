package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/bayplan/bayplan/internal/audit"
	"github.com/bayplan/bayplan/internal/crypto"
	"github.com/bayplan/bayplan/internal/mfa"
	"github.com/bayplan/bayplan/internal/middleware"
	"github.com/bayplan/bayplan/internal/session"
	"github.com/bayplan/bayplan/internal/settings"
)

// Two-step verification (TOTP) for password sign-ins, local and LDAP.
//
// A correct password does NOT open a session when a second step is due.
// The login answers {"mfa":"verify"} (or "enroll" when the policy requires
// it and the user has none yet) and sets a short-lived challenge cookie,
// sealed with the keyring like the device cookie, that names the user who
// passed the first step. POST /api/auth/mfa/verify completes it. There is no
// half-authenticated session to guard route by route: until the code is
// checked, the browser holds nothing that any other endpoint accepts.

const (
	mfaCookieName = "bayplan_mfa"
	mfaCookiePath = "/api/auth/mfa"
	// mfaLoginTTL bounds the second step of a sign-in; mfaSetupTTL the time
	// to scan a QR code and type the first code from the profile.
	mfaLoginTTL = 5 * time.Minute
	mfaSetupTTL = 10 * time.Minute
	// mfaContext keeps any other keyring ciphertext from parsing as a
	// challenge, and the reverse.
	mfaContext = "bayplan-mfa-challenge-v1\x00"
	// mfaIssuer labels the entry in the authenticator app.
	mfaIssuer = "Bayplan"
)

// Challenge modes.
const (
	mfaModeVerify = "verify" // sign-in, user has TOTP
	mfaModeEnroll = "enroll" // sign-in, policy requires TOTP, user has none
	mfaModeSetup  = "setup"  // enrollment from the profile, inside a session
	// Inside a session too: a passkey assertion that proves the user before a
	// change to their factors (stepup), and a passkey being registered from
	// the profile (passkey-setup).
	mfaModeStepUp       = "stepup"
	mfaModePasskeySetup = "passkey-setup"
)

// mfaChallenge is the sealed payload. Secret travels only in enroll/setup
// modes: the key being enrolled is not stored until a code proves the app
// has it, and keeping it in the browser (encrypted) avoids a pending-key
// table.
type mfaChallenge struct {
	UserID     int64  `json:"u"`
	Username   string `json:"n"`
	Source     string `json:"s"`
	AccountKey string `json:"a"`
	MustChange bool   `json:"m,omitempty"`
	// KnownDevice: the password step came from a browser with a valid device
	// cookie, which skips the shared per-IP limiter; the second step must
	// skip it too, or failures from others behind the same IP lock the
	// owner out at the code (device.go).
	KnownDevice bool `json:"d,omitempty"`
	// PwdEpoch is the local password's epoch when the challenge was issued:
	// a password change in between voids it, so a sign-in started with the
	// old password cannot be finished (or enroll a key) afterwards.
	PwdEpoch string `json:"p,omitempty"`
	Mode     string `json:"o"`
	Secret   string `json:"k,omitempty"`
	// WebAuthn is the passkey ceremony in flight (its challenge), so the
	// server keeps no table of pending ceremonies either.
	WebAuthn *webauthn.SessionData `json:"w,omitempty"`
	Nonce    string                `json:"r"`
	Exp      int64                 `json:"e"`
}

func sealMFAChallenge(w http.ResponseWriter, keyring *crypto.Keyring, secure bool, c mfaChallenge, ttl time.Duration, now time.Time) error {
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	c.Nonce = hex.EncodeToString(nonce)
	c.Exp = now.Add(ttl).Unix()
	raw, _ := json.Marshal(c)
	keyID, ct, err := keyring.Encrypt(append([]byte(mfaContext), raw...))
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name: mfaCookieName, Value: string(keyID) + "." + base64.RawURLEncoding.EncodeToString(ct),
		Path: mfaCookiePath, MaxAge: int(ttl.Seconds()), HttpOnly: true, Secure: secure, SameSite: http.SameSiteStrictMode,
	})
	return nil
}

func openMFAChallenge(r *http.Request, keyring *crypto.Keyring, now time.Time) (mfaChallenge, bool) {
	var c mfaChallenge
	ck, err := r.Cookie(mfaCookieName)
	if err != nil || keyring == nil {
		return c, false
	}
	keyID, enc, ok := strings.Cut(ck.Value, ".")
	if !ok {
		return c, false
	}
	ct, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return c, false
	}
	raw, err := keyring.Decrypt(crypto.KeyID(keyID), ct)
	if err != nil {
		return c, false
	}
	payload, ok := strings.CutPrefix(string(raw), mfaContext)
	if !ok || json.Unmarshal([]byte(payload), &c) != nil || c.UserID == 0 || now.Unix() >= c.Exp {
		return mfaChallenge{}, false
	}
	return c, true
}

// usedChallenges remembers the nonces of challenges already completed until
// they expire, so a captured cookie plus its answer cannot be replayed within
// the challenge's life (a synced passkey's counter is always 0 and would not
// catch it). In memory: a challenge is only valid for minutes, and a restart
// ends every one of them anyway.
var usedChallenges = struct {
	sync.Mutex
	m map[string]int64
}{m: map[string]int64{}}

// spendChallenge marks a challenge used; false if it already was.
func spendChallenge(c mfaChallenge, now time.Time) bool {
	usedChallenges.Lock()
	defer usedChallenges.Unlock()
	for n, exp := range usedChallenges.m {
		if now.Unix() >= exp {
			delete(usedChallenges.m, n)
		}
	}
	if _, seen := usedChallenges.m[c.Nonce]; seen {
		return false
	}
	usedChallenges.m[c.Nonce] = c.Exp
	return true
}

func challengeSpent(c mfaChallenge) bool {
	usedChallenges.Lock()
	defer usedChallenges.Unlock()
	_, seen := usedChallenges.m[c.Nonce]
	return seen
}

func clearMFAChallenge(w http.ResponseWriter, secure bool) {
	http.SetCookie(w, &http.Cookie{Name: mfaCookieName, Value: "", Path: mfaCookiePath, MaxAge: -1, HttpOnly: true, Secure: secure, SameSite: http.SameSiteStrictMode})
}

// mfaPolicy is the auth.mfa settings section.
type mfaPolicy struct {
	// Require makes every password user (local and LDAP) set up TOTP at
	// their next sign-in, and keeps them from turning it off.
	Require bool `json:"require"`
}

func (h *AuthHandler) mfaRequired(ctx context.Context) bool {
	on, _ := h.mfaPolicy(ctx)
	return on
}

// mfaPolicy reads the policy and its error. The paths that grant access or
// remove a factor use it to fail closed: an unreadable policy must not count
// as "not required".
func (h *AuthHandler) mfaPolicy(ctx context.Context) (bool, error) {
	if h.Settings == nil {
		return false, nil
	}
	var p mfaPolicy
	if err := h.Settings.Get(ctx, settings.KeyMFA, &p); err != nil {
		return false, err
	}
	return p.Require, nil
}

// requiredOrFail answers 500 when the policy cannot be read; ok=false then.
func (h *AuthHandler) requiredOrFail(w http.ResponseWriter, r *http.Request) (required, ok bool) {
	required, err := h.mfaPolicy(r.Context())
	if err != nil {
		h.Logger.Error("mfa: failed to read the two-step policy", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return false, false
	}
	return required, true
}

// enrollmentOffer is what a client needs to add the key to an app.
type enrollmentOffer struct {
	Secret  string `json:"secret"`
	OTPAuth string `json:"otpauth"`
	QR      string `json:"qr"`
}

func newEnrollment(account string) ([]byte, enrollmentOffer, error) {
	secret, err := mfa.GenerateSecret()
	if err != nil {
		return nil, enrollmentOffer{}, err
	}
	uri := mfa.OTPAuthURI(mfaIssuer, account, secret)
	qr, err := mfa.QRDataURL(uri)
	if err != nil {
		return nil, enrollmentOffer{}, err
	}
	return secret, enrollmentOffer{Secret: mfa.EncodeSecret(secret), OTPAuth: uri, QR: qr}, nil
}

// pendingLogin is a user who passed the password step.
type pendingLogin struct {
	UserID     int64
	Username   string
	Source     string // "local" or "ldap"
	AccountKey string
	MustChange bool
	IP         string
	// KnownDevice: signed in from a browser with a valid device cookie.
	KnownDevice bool
}

// finishPasswordLogin opens the session, or asks for the second step first.
// A user with passkeys gets the assertion options in the same answer, so the
// browser can ask for the fingerprint right away; one without any factor
// under the policy gets both ways to enroll.
func (h *AuthHandler) finishPasswordLogin(w http.ResponseWriter, r *http.Request, p pendingLogin) {
	if h.MFA != nil {
		f, err := h.MFA.Factors(r.Context(), p.UserID)
		if err != nil {
			h.Logger.Error("login: failed to read the 2FA state", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		c := mfaChallenge{UserID: p.UserID, Username: p.Username, Source: p.Source, AccountKey: p.AccountKey, MustChange: p.MustChange, KnownDevice: p.KnownDevice}
		if p.Source == "local" {
			epoch, err := h.passwordEpoch(r.Context(), p.Username)
			if err != nil {
				h.Logger.Error("login: failed to read the password epoch", "error", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			c.PwdEpoch = epoch
		}
		required, ok := h.requiredOrFail(w, r)
		if !ok {
			return
		}
		rp, rpErr := h.relyingParty(r)
		switch {
		case f.Any():
			c.Mode = mfaModeVerify
			resp := map[string]any{"mfa": mfaModeVerify, "methods": f.Methods()}
			if f.Passkeys > 0 && rpErr == nil {
				user, err := h.MFA.LoadPasskeyUser(r.Context(), p.UserID, false)
				if err == nil {
					if assertion, sd, err := rp.BeginLogin(user); err == nil {
						c.WebAuthn = sd
						resp["passkey"] = assertion
					} else {
						h.Logger.Warn("login: passkey options failed", "error", err)
					}
				}
			}
			if !h.sealOrFail(w, c, mfaLoginTTL) {
				return
			}
			writeJSON(w, http.StatusOK, resp)
			return
		case required:
			secret, offer, err := newEnrollment(p.Username)
			if err != nil {
				h.Logger.Error("login: failed to prepare 2FA enrollment", "error", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			c.Mode, c.Secret = mfaModeEnroll, mfa.EncodeSecret(secret)
			resp := map[string]any{"mfa": mfaModeEnroll, "methods": []string{mfa.MethodTOTP}, "enrollment": offer}
			if rpErr == nil {
				if creation, sd, err := h.beginPasskeyRegistration(r, rp, p.UserID); err == nil {
					c.WebAuthn = sd
					resp["passkeyCreation"] = creation
					resp["methods"] = []string{mfa.MethodPasskey, mfa.MethodTOTP}
				} else {
					h.Logger.Warn("login: passkey registration options failed", "error", err)
				}
			}
			if !h.sealOrFail(w, c, mfaLoginTTL) {
				return
			}
			writeJSON(w, http.StatusOK, resp)
			return
		}
	}
	h.openSession(w, r, p, nil)
}

func (h *AuthHandler) sealOrFail(w http.ResponseWriter, c mfaChallenge, ttl time.Duration) bool {
	if err := sealMFAChallenge(w, h.Keyring, h.Sessions.CookieSecure, c, ttl, time.Now()); err != nil {
		h.Logger.Error("mfa: failed to seal the challenge", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return false
	}
	return true
}

// openSession is the end of every password sign-in. recoveryCodes, when a
// sign-in just enrolled TOTP, go back once with the user.
func (h *AuthHandler) openSession(w http.ResponseWriter, r *http.Request, p pendingLogin, recoveryCodes []string) {
	if err := h.Sessions.Create(r.Context(), w, r, p.UserID); err != nil {
		h.Logger.Error("login: failed to create session", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if p.Source == "local" {
		if epoch, err := h.passwordEpoch(r.Context(), p.Username); err == nil {
			issueDeviceCookie(w, h.Keyring, h.Sessions.CookieSecure, p.AccountKey, epoch, time.Now())
		}
	}
	h.Metrics.RecordLogin("success")
	resp, err := h.currentUserResponse(r, p.UserID, p.Username, p.MustChange)
	if err != nil {
		h.Logger.Error("login: failed to resolve role", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if recoveryCodes != nil {
		writeJSON(w, http.StatusOK, struct {
			userResponse
			RecoveryCodes []string `json:"recoveryCodes"`
		}{resp, recoveryCodes})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// MFAVerify: POST /api/auth/mfa/verify {code}. The second step of a sign-in:
// a TOTP code or a recovery code, or in enroll mode the first code from the
// app being set up. Limited per IP and per user like the password step.
func (h *AuthHandler) MFAVerify(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code string `json:"code"`
	}
	c, ok := h.secondStepStart(w, r, &body)
	if !ok {
		return
	}
	now := time.Now()
	var (
		method string
		codes  []string
		err    error
	)
	switch c.Mode {
	case mfaModeVerify:
		method, err = h.MFA.Check(r.Context(), c.UserID, body.Code, now)
	case mfaModeEnroll:
		method = mfa.MethodTOTP
		codes, err = h.enrollWithCode(r.Context(), c, body.Code, now, true)
	default:
		err = mfa.ErrInvalidCode
	}
	h.secondStepFinish(w, r, c, method, codes, err)
}

// mfaBucket is the per-account limiter key of the second step: the resolved
// username, not what was typed, so the aliases an LDAP filter may accept
// (uid, mail) share one budget of code guesses.
func mfaBucket(c mfaChallenge) string {
	return "mfa:" + strings.ToLower(c.Username)
}

// secondStepStart reads the body and the challenge and charges the limiters.
// false when it already answered.
func (h *AuthHandler) secondStepStart(w http.ResponseWriter, r *http.Request, body any) (mfaChallenge, bool) {
	if !jsonBody(w, r) {
		return mfaChallenge{}, false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAuthBody)).Decode(body); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return mfaChallenge{}, false
	}
	c, ok := openMFAChallenge(r, h.Keyring, time.Now())
	if !ok || (c.Mode != mfaModeVerify && c.Mode != mfaModeEnroll) || h.MFA == nil || challengeSpent(c) {
		// Expired or missing: the UI goes back to the password step.
		http.Error(w, "mfa_expired", http.StatusUnauthorized)
		return mfaChallenge{}, false
	}
	if c.Source == "local" {
		if epoch, err := h.passwordEpoch(r.Context(), c.Username); err != nil || epoch != c.PwdEpoch {
			clearMFAChallenge(w, h.Sessions.CookieSecure)
			http.Error(w, "mfa_expired", http.StatusUnauthorized)
			return mfaChallenge{}, false
		}
	}
	if !c.KnownDevice && h.LoginLimiter != nil && !h.LoginLimiter.Allow(r) {
		http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
		return mfaChallenge{}, false
	}
	if h.AccountLimiter != nil && !h.AccountLimiter.Acquire(mfaBucket(c)) {
		http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
		return mfaChallenge{}, false
	}
	return c, true
}

// secondStepFinish releases the account limiter (charging only a wrong
// factor), audits, and opens the session on success.
func (h *AuthHandler) secondStepFinish(w http.ResponseWriter, r *http.Request, c mfaChallenge, method string, codes []string, err error) {
	if h.AccountLimiter != nil {
		h.AccountLimiter.Release(mfaBucket(c), errors.Is(err, mfa.ErrInvalidCode) || errors.Is(err, mfa.ErrPasskeyClone))
	}
	ip := middleware.ClientIP(r)
	switch {
	case errors.Is(err, mfa.ErrInvalidCode), errors.Is(err, mfa.ErrPasskeyClone):
		audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{
			UserID: &c.UserID, IP: ip, Action: "login.mfa", Result: audit.ResultFailure,
			Detail: map[string]any{"mode": c.Mode, "method": method},
		})
		h.Metrics.RecordLogin("failure")
		if method == mfa.MethodPasskey {
			http.Error(w, "invalid_passkey", http.StatusUnauthorized)
			return
		}
		http.Error(w, "invalid_code", http.StatusUnauthorized)
		return
	case errors.Is(err, mfa.ErrNotEnrolled), errors.Is(err, mfa.ErrAlreadyEnrolled):
		// Reset by an admin between the two steps, or enrolled meanwhile
		// from another sign-in: the challenge is stale, start over.
		clearMFAChallenge(w, h.Sessions.CookieSecure)
		http.Error(w, "mfa_expired", http.StatusUnauthorized)
		return
	case err != nil:
		h.Logger.Error("login: 2FA check failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// The account may have been disabled while the code was being typed.
	var disabled bool
	if err := h.DB.QueryRow(r.Context(), `SELECT disabled FROM users WHERE id = $1`, c.UserID).Scan(&disabled); err != nil || disabled {
		clearMFAChallenge(w, h.Sessions.CookieSecure)
		http.Error(w, "account_disabled", http.StatusForbidden)
		return
	}

	if !spendChallenge(c, time.Now()) {
		// Two requests raced with the same challenge: only the first wins.
		clearMFAChallenge(w, h.Sessions.CookieSecure)
		http.Error(w, "mfa_expired", http.StatusUnauthorized)
		return
	}
	clearMFAChallenge(w, h.Sessions.CookieSecure)
	audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{UserID: &c.UserID, IP: ip, Action: "login.mfa", Result: audit.ResultSuccess, Detail: map[string]any{"method": method, "mode": c.Mode}})
	if c.Mode == mfaModeEnroll {
		audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{UserID: &c.UserID, IP: ip, Action: "auth.mfa_enabled", Result: audit.ResultSuccess, Detail: map[string]any{"at": "sign-in", "method": method}})
	}
	if method == mfa.MethodRecovery {
		left, _ := h.MFA.RemainingRecoveryCodes(r.Context(), c.UserID)
		audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{UserID: &c.UserID, IP: ip, Action: "auth.mfa_recovery_used", Result: audit.ResultSuccess, Detail: map[string]any{"remaining": left}})
	}
	p := pendingLogin{UserID: c.UserID, Username: c.Username, Source: c.Source, AccountKey: c.AccountKey, MustChange: c.MustChange, IP: ip}
	h.openSession(w, r, p, codes)
}

// enrollWithCode checks the first code against the key in the challenge and
// stores it. ErrInvalidCode for a wrong code.
func (h *AuthHandler) enrollWithCode(ctx context.Context, c mfaChallenge, code string, now time.Time, onlyIfNone bool) ([]string, error) {
	secret, err := mfa.DecodeSecret(c.Secret)
	if err != nil || len(secret) == 0 {
		return nil, mfa.ErrInvalidCode
	}
	step, ok := mfa.Verify(secret, code, now, 0)
	if !ok {
		return nil, mfa.ErrInvalidCode
	}
	return h.MFA.Enable(ctx, c.UserID, secret, step, onlyIfNone)
}

// mfaSelf resolves the session user for the profile endpoints: cookie
// sessions only (an API token must not manage the second factor of the
// account it acts for) and not OIDC users, whose provider owns their MFA.
func (h *AuthHandler) mfaSelf(w http.ResponseWriter, r *http.Request) (*session.Session, bool) {
	sess, ok := h.requireCookieSession(w, r)
	if !ok {
		return nil, false
	}
	if h.MFA == nil {
		http.Error(w, "two-step verification is not available", http.StatusNotFound)
		return nil, false
	}
	var source string
	if err := h.DB.QueryRow(r.Context(), `SELECT source FROM users WHERE id = $1`, sess.UserID).Scan(&source); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return nil, false
	}
	if source == "oidc" {
		http.Error(w, "two-step verification of an SSO account is managed by its identity provider", http.StatusConflict)
		return nil, false
	}
	return sess, true
}

// MFASetup: POST /api/auth/mfa/setup {proof}. A new key for the profile's
// "Set up" dialog; nothing is stored until MFAEnable gets a code from it. A
// user who already has a passkey proves it first (step-up): a stolen session
// must not be able to add a factor of its own.
func (h *AuthHandler) MFASetup(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.mfaSelf(w, r)
	if !ok {
		return
	}
	var proof factorProof
	if !decodeOptional(w, r, &proof) {
		return
	}
	f, err := h.MFA.Factors(r.Context(), sess.UserID)
	if err != nil || f.TOTP {
		http.Error(w, "the authenticator app is already set up; turn it off first", http.StatusConflict)
		return
	}
	if f.Any() && !h.checkOwnFactor(w, r, sess, proof) {
		return
	}
	secret, offer, err := newEnrollment(sess.Username)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	c := mfaChallenge{UserID: sess.UserID, Username: sess.Username, Mode: mfaModeSetup, Secret: mfa.EncodeSecret(secret)}
	if err := sealMFAChallenge(w, h.Keyring, h.Sessions.CookieSecure, c, mfaSetupTTL, time.Now()); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, offer)
}

type mfaCodeBody struct {
	Code string `json:"code"`
}

func decodeCode(w http.ResponseWriter, r *http.Request) (string, bool) {
	var b mfaCodeBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAuthBody)).Decode(&b); err != nil || strings.TrimSpace(b.Code) == "" {
		http.Error(w, "a code is required", http.StatusBadRequest)
		return "", false
	}
	return b.Code, true
}

// MFAEnable: POST /api/auth/mfa/enable {code}. Turns TOTP on with the key
// from MFASetup and returns the recovery codes, once.
func (h *AuthHandler) MFAEnable(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.mfaSelf(w, r)
	if !ok {
		return
	}
	code, ok := decodeCode(w, r)
	if !ok {
		return
	}
	c, ok := openMFAChallenge(r, h.Keyring, time.Now())
	if !ok || c.Mode != mfaModeSetup || c.UserID != sess.UserID {
		http.Error(w, "the setup expired; start again", http.StatusConflict)
		return
	}
	// Guesses at the first code are limited per account, like every other
	// code check (checkOwnCode); the shared per-IP login limiter is left to
	// sign-ins, so profile changes do not lock out colleagues behind a NAT.
	bucket := "mfa:" + strings.ToLower(strings.TrimSpace(sess.Username))
	if h.AccountLimiter != nil && !h.AccountLimiter.Acquire(bucket) {
		http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
		return
	}
	codes, err := h.enrollWithCode(r.Context(), c, code, time.Now(), false)
	if h.AccountLimiter != nil {
		h.AccountLimiter.Release(bucket, errors.Is(err, mfa.ErrInvalidCode))
	}
	if errors.Is(err, mfa.ErrAlreadyEnrolled) {
		clearMFAChallenge(w, h.Sessions.CookieSecure)
		http.Error(w, "two-step verification is already on; turn it off first", http.StatusConflict)
		return
	}
	if errors.Is(err, mfa.ErrInvalidCode) {
		http.Error(w, "invalid_code", http.StatusUnprocessableEntity)
		return
	}
	if err != nil {
		h.Logger.Error("mfa.enable: failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	clearMFAChallenge(w, h.Sessions.CookieSecure)
	audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{UserID: &sess.UserID, IP: middleware.ClientIP(r), Action: "auth.mfa_enabled", Result: audit.ResultSuccess, Detail: map[string]any{"at": "profile"}})
	writeJSON(w, http.StatusOK, map[string]any{"recoveryCodes": codes})
}

// factorProof is a fresh proof of the user's second factor: a code (TOTP or
// recovery) or a passkey assertion answering a stepup challenge.
type factorProof struct {
	Code      string          `json:"code"`
	Assertion json.RawMessage `json:"assertion"`
}

func decodeProof(w http.ResponseWriter, r *http.Request) (factorProof, bool) {
	var p factorProof
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAuthBody)).Decode(&p); err != nil || (strings.TrimSpace(p.Code) == "" && len(p.Assertion) == 0) {
		http.Error(w, "a code or a passkey is required", http.StatusBadRequest)
		return p, false
	}
	return p, true
}

// decodeOptional reads a JSON body that may be empty.
func decodeOptional(w http.ResponseWriter, r *http.Request, v any) bool {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAuthBody)).Decode(v)
	if err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return false
	}
	return true
}

// checkOwnFactor verifies a second factor of the session user before a change
// to their factors: a stolen session alone must not be able to remove or add
// one. Limited per account; only a wrong factor is charged.
func (h *AuthHandler) checkOwnFactor(w http.ResponseWriter, r *http.Request, sess *session.Session, proof factorProof) bool {
	bucket := "mfa:" + strings.ToLower(strings.TrimSpace(sess.Username))
	if h.AccountLimiter != nil && !h.AccountLimiter.Acquire(bucket) {
		http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
		return false
	}
	var err error
	if len(proof.Assertion) > 0 {
		err = h.checkStepUpPasskey(r, sess, proof.Assertion)
		clearMFAChallenge(w, h.Sessions.CookieSecure)
	} else {
		_, err = h.MFA.Check(r.Context(), sess.UserID, proof.Code, time.Now())
	}
	if h.AccountLimiter != nil {
		h.AccountLimiter.Release(bucket, errors.Is(err, mfa.ErrInvalidCode) || errors.Is(err, mfa.ErrPasskeyClone))
	}
	switch {
	case errors.Is(err, mfa.ErrInvalidCode), errors.Is(err, mfa.ErrPasskeyClone):
		http.Error(w, "invalid_code", http.StatusUnprocessableEntity)
		return false
	case errors.Is(err, mfa.ErrNotEnrolled):
		http.Error(w, "two-step verification is not on", http.StatusConflict)
		return false
	case err != nil:
		h.Logger.Error("mfa: check failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return false
	}
	return true
}

// MFADisable: POST /api/auth/mfa/disable {code|assertion}. Turns the
// authenticator app off; passkeys stay. Refused when it is the user's last
// factor and the policy requires one.
func (h *AuthHandler) MFADisable(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.mfaSelf(w, r)
	if !ok {
		return
	}
	f, err := h.MFA.Factors(r.Context(), sess.UserID)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	required, ok := h.requiredOrFail(w, r)
	if !ok {
		return
	}
	if required && f.Passkeys == 0 {
		http.Error(w, "mfa_required", http.StatusForbidden)
		return
	}
	proof, ok := decodeProof(w, r)
	if !ok || !h.checkOwnFactor(w, r, sess, proof) {
		return
	}
	if err := h.MFA.DisableTOTP(r.Context(), sess.UserID); err != nil {
		h.Logger.Error("mfa.disable: failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{UserID: &sess.UserID, IP: middleware.ClientIP(r), Action: "auth.mfa_disabled", Result: audit.ResultSuccess, Detail: map[string]any{"method": mfa.MethodTOTP}})
	w.WriteHeader(http.StatusNoContent)
}

// MFARecoveryCodes: POST /api/auth/mfa/recovery-codes {code|assertion}. A new set of
// recovery codes; the previous ones stop working.
func (h *AuthHandler) MFARecoveryCodes(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.mfaSelf(w, r)
	if !ok {
		return
	}
	proof, ok := decodeProof(w, r)
	if !ok || !h.checkOwnFactor(w, r, sess, proof) {
		return
	}
	codes, err := h.MFA.RegenerateRecoveryCodes(r.Context(), sess.UserID)
	if err != nil {
		h.Logger.Error("mfa.recovery: failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{UserID: &sess.UserID, IP: middleware.ClientIP(r), Action: "auth.mfa_recovery_regenerated", Result: audit.ResultSuccess})
	writeJSON(w, http.StatusOK, map[string]any{"recoveryCodes": codes})
}

// ResetMFA: POST /api/users/{id}/mfa/reset. For a user who lost their phone
// and their recovery codes: removes their TOTP key, passkeys and codes and closes their
// sessions. With the policy on, they set it up again at their next sign-in.
func (h *UsersHandler) ResetMFA(w http.ResponseWriter, r *http.Request) {
	userID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	var username string
	if err := h.DB.QueryRow(r.Context(), `SELECT username FROM users WHERE id = $1`, userID).Scan(&username); err != nil {
		http.Error(w, "user not found", http.StatusNotFound)
		return
	}
	store := &mfa.Store{DB: h.DB}
	if err := store.Reset(r.Context(), userID); err != nil {
		h.Logger.Error("users.mfa_reset: failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if err := session.RevokeAllForUser(context.WithoutCancel(r.Context()), h.DB, userID); err != nil {
		h.Logger.Error("users.mfa_reset: failed to revoke sessions", "error", err)
	}
	h.auditUser(r, "user.mfa_reset", audit.ResultSuccess, userID, username, nil)
	w.WriteHeader(http.StatusNoContent)
}
