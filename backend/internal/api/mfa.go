package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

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
	Mode       string `json:"o"`
	Secret     string `json:"k,omitempty"`
	Nonce      string `json:"r"`
	Exp        int64  `json:"e"`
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
	if h.Settings == nil {
		return false
	}
	var p mfaPolicy
	_ = h.Settings.Get(ctx, settings.KeyMFA, &p)
	return p.Require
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
}

// finishPasswordLogin opens the session, or asks for the second step first.
func (h *AuthHandler) finishPasswordLogin(w http.ResponseWriter, r *http.Request, p pendingLogin) {
	if h.MFA != nil {
		enabled, err := h.MFA.Enabled(r.Context(), p.UserID)
		if err != nil {
			h.Logger.Error("login: failed to read the 2FA state", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		c := mfaChallenge{UserID: p.UserID, Username: p.Username, Source: p.Source, AccountKey: p.AccountKey, MustChange: p.MustChange}
		switch {
		case enabled:
			c.Mode = mfaModeVerify
			if err := sealMFAChallenge(w, h.Keyring, h.Sessions.CookieSecure, c, mfaLoginTTL, time.Now()); err != nil {
				h.Logger.Error("login: failed to seal the 2FA challenge", "error", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"mfa": mfaModeVerify})
			return
		case h.mfaRequired(r.Context()):
			secret, offer, err := newEnrollment(p.Username)
			if err != nil {
				h.Logger.Error("login: failed to prepare 2FA enrollment", "error", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			c.Mode, c.Secret = mfaModeEnroll, mfa.EncodeSecret(secret)
			if err := sealMFAChallenge(w, h.Keyring, h.Sessions.CookieSecure, c, mfaLoginTTL, time.Now()); err != nil {
				h.Logger.Error("login: failed to seal the 2FA challenge", "error", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"mfa": mfaModeEnroll, "enrollment": offer})
			return
		}
	}
	h.openSession(w, r, p, nil)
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
	if !jsonBody(w, r) {
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAuthBody)).Decode(&body); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	now := time.Now()
	c, ok := openMFAChallenge(r, h.Keyring, now)
	if !ok || c.Mode == mfaModeSetup || h.MFA == nil {
		// Expired or missing: the UI goes back to the password step.
		http.Error(w, "mfa_expired", http.StatusUnauthorized)
		return
	}
	if h.LoginLimiter != nil && !h.LoginLimiter.Allow(r) {
		http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
		return
	}
	bucket := "mfa:" + c.AccountKey
	if h.AccountLimiter != nil {
		if !h.AccountLimiter.Acquire(bucket) {
			http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
			return
		}
	}
	ip := middleware.ClientIP(r)
	p := pendingLogin{UserID: c.UserID, Username: c.Username, Source: c.Source, AccountKey: c.AccountKey, MustChange: c.MustChange, IP: ip}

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
		codes, err = h.enrollWithCode(r.Context(), c, body.Code, now)
	default:
		err = mfa.ErrInvalidCode
	}
	if h.AccountLimiter != nil {
		h.AccountLimiter.Release(bucket, errors.Is(err, mfa.ErrInvalidCode))
	}
	switch {
	case errors.Is(err, mfa.ErrInvalidCode):
		audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{
			UserID: &c.UserID, IP: ip, Action: "login.mfa", Result: audit.ResultFailure,
			Detail: map[string]any{"mode": c.Mode},
		})
		h.Metrics.RecordLogin("failure")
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

	clearMFAChallenge(w, h.Sessions.CookieSecure)
	detail := map[string]any{"method": method, "mode": c.Mode}
	audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{UserID: &c.UserID, IP: ip, Action: "login.mfa", Result: audit.ResultSuccess, Detail: detail})
	if c.Mode == mfaModeEnroll {
		audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{UserID: &c.UserID, IP: ip, Action: "auth.mfa_enabled", Result: audit.ResultSuccess, Detail: map[string]any{"at": "sign-in"}})
	}
	if method == mfa.MethodRecovery {
		left, _ := h.MFA.RemainingRecoveryCodes(r.Context(), c.UserID)
		audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{UserID: &c.UserID, IP: ip, Action: "auth.mfa_recovery_used", Result: audit.ResultSuccess, Detail: map[string]any{"remaining": left}})
	}
	h.openSession(w, r, p, codes)
}

// enrollWithCode checks the first code against the key in the challenge and
// stores it. ErrInvalidCode for a wrong code.
func (h *AuthHandler) enrollWithCode(ctx context.Context, c mfaChallenge, code string, now time.Time) ([]string, error) {
	secret, err := mfa.DecodeSecret(c.Secret)
	if err != nil || len(secret) == 0 {
		return nil, mfa.ErrInvalidCode
	}
	step, ok := mfa.Verify(secret, code, now, 0)
	if !ok {
		return nil, mfa.ErrInvalidCode
	}
	return h.MFA.Enable(ctx, c.UserID, secret, step)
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

// MFASetup: POST /api/auth/mfa/setup. A new key for the profile's "Set up"
// dialog; nothing is stored until MFAEnable gets a code from it.
func (h *AuthHandler) MFASetup(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.mfaSelf(w, r)
	if !ok {
		return
	}
	if on, err := h.MFA.Enabled(r.Context(), sess.UserID); err != nil || on {
		http.Error(w, "two-step verification is already on; turn it off first", http.StatusConflict)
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
	codes, err := h.enrollWithCode(r.Context(), c, code, time.Now())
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

// checkOwnCode verifies a code of the session user before a change to their
// second factor: a stolen session alone must not be able to remove it.
func (h *AuthHandler) checkOwnCode(w http.ResponseWriter, r *http.Request, sess *session.Session, code string) bool {
	userID := sess.UserID
	bucket := "mfa:" + strings.ToLower(strings.TrimSpace(sess.Username))
	if h.AccountLimiter != nil && !h.AccountLimiter.Acquire(bucket) {
		http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
		return false
	}
	_, err := h.MFA.Check(r.Context(), userID, code, time.Now())
	if h.AccountLimiter != nil {
		h.AccountLimiter.Release(bucket, errors.Is(err, mfa.ErrInvalidCode))
	}
	switch {
	case errors.Is(err, mfa.ErrInvalidCode):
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

// MFADisable: POST /api/auth/mfa/disable {code}. Refused while the policy
// requires two-step verification.
func (h *AuthHandler) MFADisable(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.mfaSelf(w, r)
	if !ok {
		return
	}
	if h.mfaRequired(r.Context()) {
		http.Error(w, "mfa_required", http.StatusForbidden)
		return
	}
	code, ok := decodeCode(w, r)
	if !ok || !h.checkOwnCode(w, r, sess, code) {
		return
	}
	if err := h.MFA.Disable(r.Context(), sess.UserID); err != nil {
		h.Logger.Error("mfa.disable: failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{UserID: &sess.UserID, IP: middleware.ClientIP(r), Action: "auth.mfa_disabled", Result: audit.ResultSuccess})
	w.WriteHeader(http.StatusNoContent)
}

// MFARecoveryCodes: POST /api/auth/mfa/recovery-codes {code}. A new set of
// recovery codes; the previous ones stop working.
func (h *AuthHandler) MFARecoveryCodes(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.mfaSelf(w, r)
	if !ok {
		return
	}
	code, ok := decodeCode(w, r)
	if !ok || !h.checkOwnCode(w, r, sess, code) {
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
// and their recovery codes: removes their key and codes and closes their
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
	if err := store.Disable(r.Context(), userID); err != nil {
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
