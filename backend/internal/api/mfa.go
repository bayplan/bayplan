package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/bayplan/bayplan/internal/audit"
	"github.com/bayplan/bayplan/internal/auth"
	"github.com/bayplan/bayplan/internal/crypto"
	"github.com/bayplan/bayplan/internal/ldap"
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
// catch it). This in-memory set is the fast path; the handlers also persist
// the nonce (spendChallengeDB), since the cookie outlives a restart.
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

// inFlight marks the challenges whose guarded step is still running (spent
// by spend, not yet settled or given back): a second request with one of
// them is "busy", not "expired". Entries older than inFlightTTL count as
// done, so a step that never settled cannot leave a challenge busy.
var inFlight sync.Map // nonce -> time.Time

const inFlightTTL = 30 * time.Second

// settleChallenge ends a challenge's in-flight state once its step
// succeeded: from then on a repeat is "expired".
func settleChallenge(c mfaChallenge) { inFlight.Delete(c.Nonce) }

// errChallengeBusy: another request with this challenge is still running.
var errChallengeBusy = errors.New("mfa: challenge in use by another request")

// errChallengeStore: the challenge could not be recorded as spent (the
// database failed): a server error, not an expired challenge.
var errChallengeStore = errors.New("mfa: could not record the challenge")

// spend marks a challenge used before the step it guards runs:
// errChallengeUsed if it already was, errChallengeStore if it cannot be
// recorded. A step that then fails without changing anything gives it back
// (unspendChallenge), so a mistyped code can be tried again.
func (h *AuthHandler) spend(ctx context.Context, c mfaChallenge) error {
	now := time.Now()
	ok, err := h.spendChallengeDB(ctx, c, now)
	switch {
	case err != nil:
		return fmt.Errorf("%w: %v", errChallengeStore, err)
	case !ok:
		if t, running := inFlight.Load(c.Nonce); running && now.Sub(t.(time.Time)) < inFlightTTL {
			return errChallengeBusy
		}
		return errChallengeUsed
	}
	inFlight.Store(c.Nonce, now)
	// Entries past their time count as done anyway: dropped here, so steps
	// that ended without settling cannot grow the map.
	inFlight.Range(func(k, v any) bool {
		if now.Sub(v.(time.Time)) >= inFlightTTL {
			inFlight.Delete(k)
		}
		return true
	})
	return nil
}

// spendChallengeDB marks a challenge used, in memory and in the database;
// false if it already was, an error if it cannot be recorded.
func (h *AuthHandler) spendChallengeDB(ctx context.Context, c mfaChallenge, now time.Time) (bool, error) {
	if !spendChallenge(c, now) {
		return false, nil
	}
	if h.DB == nil {
		return true, nil
	}
	_, _ = h.DB.Exec(ctx, `DELETE FROM mfa_spent_challenges WHERE expires_at < now()`)
	tag, err := h.DB.Exec(ctx, `INSERT INTO mfa_spent_challenges (nonce, expires_at) VALUES ($1, to_timestamp($2)) ON CONFLICT (nonce) DO NOTHING`, c.Nonce, c.Exp)
	if err != nil {
		// Not recorded, so not spent: the step it guards is refused and may
		// be tried again.
		usedChallenges.Lock()
		delete(usedChallenges.m, c.Nonce)
		usedChallenges.Unlock()
		h.Logger.Error("mfa: failed to record a challenge", "error", err)
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// unspendChallenge undoes spendChallengeDB when the step it guarded failed
// before changing anything, so the user can retry it.
func (h *AuthHandler) unspendChallenge(ctx context.Context, c mfaChallenge) {
	inFlight.Delete(c.Nonce)
	usedChallenges.Lock()
	delete(usedChallenges.m, c.Nonce)
	usedChallenges.Unlock()
	if h.DB != nil {
		_, _ = h.DB.Exec(ctx, `DELETE FROM mfa_spent_challenges WHERE nonce = $1`, c.Nonce)
	}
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
			// Passkeys are bound to the public URL's host: without it (or
			// opened by another address) they cannot be offered. Said so, so
			// the screen can point to the recovery codes instead of only
			// asking for a code the user may not have.
			if f.Passkeys > 0 && resp["passkey"] == nil {
				resp["passkeyUnavailable"] = true
				if rpErr != nil {
					h.Logger.Warn("login: a user's passkeys cannot be offered", "user", p.Username, "error", rpErr)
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
	epochOf := map[string]func(context.Context, string) (string, error){"local": h.passwordEpoch, "ldap": h.directoryEpoch}[p.Source]
	if epochOf != nil {
		if epoch, err := epochOf(r.Context(), p.Username); err == nil && epoch != "" {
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
	// Spent before the code is used up (a recovery code, the TOTP step) or
	// a key is stored, given back if the step fails: a used factor is never
	// left behind a challenge that could not be recorded.
	if err := h.spend(r.Context(), c); err != nil {
		h.secondStepFinish(w, r, c, "", nil, err)
		return
	}
	switch c.Mode {
	case mfaModeVerify:
		method, err = h.MFA.Check(r.Context(), c.UserID, body.Code, now)
	case mfaModeEnroll:
		method = mfa.MethodTOTP
		codes, err = h.enrollWithCode(r.Context(), c, body.Code, now, true)
	default:
		err = mfa.ErrInvalidCode
	}
	if err != nil {
		h.unspendChallenge(context.WithoutCancel(r.Context()), c)
	}
	h.secondStepFinish(w, r, c, method, codes, err)
}

// mfaBucket is the per-account limiter key of the second step: the resolved
// username, not what was typed, so the aliases an LDAP filter may accept
// (uid, mail) share one budget of code guesses.
func mfaBucket(c mfaChallenge) string {
	// From a browser that already signed in as this user, a bucket of its
	// own: someone holding only the password cannot use up the owner's.
	if c.KnownDevice {
		return "mfa-device:" + strings.ToLower(c.Username)
	}
	return "mfa:" + strings.ToLower(c.Username)
}

// codeLimiter bounds the guesses at a second-factor code: far stricter than
// the password limiter, since a 6-digit code is the whole secret.
func (h *AuthHandler) codeLimiter() *middleware.AccountLimiter {
	if h.CodeLimiter != nil {
		return h.CodeLimiter
	}
	return h.AccountLimiter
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
	if !ok || (c.Mode != mfaModeVerify && c.Mode != mfaModeEnroll) || h.MFA == nil {
		// Expired or missing: the UI goes back to the password step.
		http.Error(w, "mfa_expired", http.StatusUnauthorized)
		return mfaChallenge{}, false
	}
	// A disabled account goes no further: in enroll mode the factor would
	// otherwise be stored before secondStepFinish refuses the sign-in, its
	// recovery codes never shown.
	var disabled bool
	if err := h.DB.QueryRow(r.Context(), `SELECT disabled FROM users WHERE id = $1`, c.UserID).Scan(&disabled); errors.Is(err, pgx.ErrNoRows) {
		// Deleted meanwhile: the challenge is for nobody now.
		clearMFAChallenge(w, h.Sessions.CookieSecure)
		http.Error(w, "mfa_expired", http.StatusUnauthorized)
		return mfaChallenge{}, false
	} else if err != nil {
		h.Logger.Error("mfa: failed to read the account state", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return mfaChallenge{}, false
	}
	if disabled {
		clearMFAChallenge(w, h.Sessions.CookieSecure)
		http.Error(w, "account_disabled", http.StatusForbidden)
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
	if lim := h.codeLimiter(); lim != nil && !lim.Acquire(mfaBucket(c)) {
		http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
		return mfaChallenge{}, false
	}
	return c, true
}

// secondStepFinish releases the account limiter (charging only a wrong
// factor), audits, and opens the session on success.
func (h *AuthHandler) secondStepFinish(w http.ResponseWriter, r *http.Request, c mfaChallenge, method string, codes []string, err error) {
	if lim := h.codeLimiter(); lim != nil {
		lim.Release(mfaBucket(c), errors.Is(err, mfa.ErrInvalidCode) || errors.Is(err, mfa.ErrPasskeyClone))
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
	case errors.Is(err, errChallengeBusy):
		// Another request with this challenge is in flight (a passkey
		// dialog and a typed code at once). The cookie is kept: if the
		// other one fails it gives the challenge back.
		http.Error(w, "mfa_busy", http.StatusConflict)
		return
	case errors.Is(err, errChallengeUsed):
		// Already completed (a repeat after a lost answer, say): back to
		// the password step.
		clearMFAChallenge(w, h.Sessions.CookieSecure)
		http.Error(w, "mfa_expired", http.StatusUnauthorized)
		return
	case errors.Is(err, mfa.ErrPasskeysUnavailable):
		http.Error(w, passkeysUnavailableReason(err), http.StatusConflict)
		return
	case errors.Is(err, errChallengeStore):
		h.Logger.Error("mfa: second step failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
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
	if err := h.DB.QueryRow(r.Context(), `SELECT disabled FROM users WHERE id = $1`, c.UserID).Scan(&disabled); errors.Is(err, pgx.ErrNoRows) {
		// Deleted meanwhile: the challenge is for nobody now.
		clearMFAChallenge(w, h.Sessions.CookieSecure)
		http.Error(w, "mfa_expired", http.StatusUnauthorized)
		return
	} else if err != nil {
		h.Logger.Error("mfa: failed to read the account state", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if disabled {
		clearMFAChallenge(w, h.Sessions.CookieSecure)
		http.Error(w, "account_disabled", http.StatusForbidden)
		return
	}

	clearMFAChallenge(w, h.Sessions.CookieSecure)
	settleChallenge(c)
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
	// The caller spent the challenge first and gives it back on an error.
	return h.MFA.Enable(ctx, c.UserID, secret, step, onlyIfNone)
}

// errChallengeUsed: the challenge was already completed (or could not be
// recorded as such).
var errChallengeUsed = errors.New("mfa: challenge already used")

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
	if err != nil {
		h.Logger.Error("mfa.setup: failed to read the factors", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if f.TOTP {
		http.Error(w, "the authenticator app is already set up; turn it off first", http.StatusConflict)
		return
	}
	if !h.checkEnrollProof(w, r, sess, f, proof) {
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
	// Not the sign-in's "mfa:" bucket: guesses made with a stolen session
	// must not stop the owner from signing in (and cutting it off).
	bucket := "mfacheck:" + strconv.FormatInt(sess.UserID, 10)
	if lim := h.codeLimiter(); lim != nil && !lim.Acquire(bucket) {
		http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
		return
	}
	// One activation per proven setup: a copy of the challenge cookie must
	// not turn the same key back on after the user removed it.
	err := h.spend(r.Context(), c)
	var codes []string
	if err == nil {
		if codes, err = h.enrollWithCode(r.Context(), c, code, time.Now(), false); err != nil {
			h.unspendChallenge(context.WithoutCancel(r.Context()), c)
		}
	}
	if lim := h.codeLimiter(); lim != nil {
		lim.Release(bucket, errors.Is(err, mfa.ErrInvalidCode))
	}
	if errors.Is(err, errChallengeStore) {
		h.Logger.Error("mfa.enable: failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if errors.Is(err, errChallengeBusy) {
		http.Error(w, "mfa_busy", http.StatusConflict)
		return
	}
	if errors.Is(err, errChallengeUsed) {
		clearMFAChallenge(w, h.Sessions.CookieSecure)
		http.Error(w, "the setup expired; start again", http.StatusConflict)
		return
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
	settleChallenge(c)
	audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{UserID: &sess.UserID, IP: middleware.ClientIP(r), Action: "auth.mfa_enabled", Result: audit.ResultSuccess, Detail: map[string]any{"at": "profile"}})
	writeJSON(w, http.StatusOK, map[string]any{"recoveryCodes": codes})
}

// factorProof is a fresh proof of the user's second factor: a code (TOTP or
// recovery) or a passkey assertion answering a stepup challenge.
type factorProof struct {
	Code      string          `json:"code"`
	Assertion json.RawMessage `json:"assertion"`
	// Password proves the user before their FIRST factor, when there is no
	// factor to prove yet (checkFirstFactorPassword).
	Password string `json:"password"`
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

// checkEnrollProof guards adding a factor from the profile: with one already,
// that factor is proved; without any, the account password. Either way a
// stolen session alone cannot plant a factor that would lock the owner out.
func (h *AuthHandler) checkEnrollProof(w http.ResponseWriter, r *http.Request, sess *session.Session, f mfa.Factors, proof factorProof) bool {
	if f.Any() {
		// A page that thought there was no factor yet sent a password
		// (a factor was added in another tab): said so, without charging
		// the limiter for a code that was never typed.
		if strings.TrimSpace(proof.Code) == "" && len(proof.Assertion) == 0 {
			http.Error(w, "factor_required", http.StatusUnprocessableEntity)
			return false
		}
		// Not a recovery code: the proof is spent when the setup starts, and
		// a setup the user then cancels (a dismissed passkey dialog, a closed
		// QR) would burn one of the few codes for nothing. The app's code or
		// a passkey; a user left with only recovery codes turns the lost
		// factor off with one and adds the new one with their password.
		// Except when the policy requires a factor: then the lost one cannot
		// be turned off first, and the recovery code is the only way back.
		if code := strings.TrimSpace(proof.Code); code != "" && mfa.LooksLikeRecoveryCode(code) {
			required, ok := h.requiredOrFail(w, r)
			if !ok {
				return false
			}
			if !required {
				http.Error(w, "recovery_not_for_enroll", http.StatusUnprocessableEntity)
				return false
			}
		}
		return h.checkOwnFactor(w, r, sess, proof)
	}
	return h.checkFirstFactorPassword(w, r, sess, proof.Password)
}

// checkFirstFactorPassword verifies the session user's own password: the
// local hash, or a bind against the directory for an LDAP user, whose entry
// must still be the account's own (same stable id). Limited per account.
func (h *AuthHandler) checkFirstFactorPassword(w http.ResponseWriter, r *http.Request, sess *session.Session, password string) bool {
	if password == "" {
		http.Error(w, "password_required", http.StatusUnprocessableEntity)
		return false
	}
	limiter := h.PasswordCheckLimiter
	if limiter == nil {
		limiter = h.AccountLimiter
	}
	bucket := "pwcheck:" + strconv.FormatInt(sess.UserID, 10)
	if limiter != nil && !limiter.Acquire(bucket) {
		http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
		return false
	}
	ok, unavailable, err := h.verifyOwnPassword(r.Context(), sess, password)
	if limiter != nil {
		limiter.Release(bucket, !ok && !unavailable && err == nil)
	}
	switch {
	case err != nil:
		h.Logger.Error("mfa: password check failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return false
	case unavailable:
		http.Error(w, "the directory is not available, try again later", http.StatusServiceUnavailable)
		return false
	case !ok:
		http.Error(w, "invalid_password", http.StatusUnprocessableEntity)
		return false
	}
	return true
}

// verifyOwnPassword checks the session user's password: the local hash, or a
// bind against the directory found by the account's stable id (the directory
// may have renamed it, or the login filter may search another attribute).
func (h *AuthHandler) verifyOwnPassword(ctx context.Context, sess *session.Session, password string) (ok, unavailable bool, err error) {
	var (
		source, hash string
		subject      *string
	)
	if err := h.DB.QueryRow(ctx, `SELECT source, COALESCE(password_hash, ''), sso_subject FROM users WHERE id = $1`, sess.UserID).Scan(&source, &hash, &subject); err != nil {
		return false, false, err
	}
	switch source {
	case "local":
		return hash != "" && auth.VerifyPassword(hash, password), false, nil
	case "ldap":
		var cfg ldap.Config
		active := false
		if h.LDAP != nil {
			cfg, active = h.LDAP.Current()
		}
		if !active || subject == nil {
			return false, true, nil
		}
		err := ldap.VerifyPassword(ctx, cfg, *subject, password, nil)
		switch {
		case err == nil:
			return true, false, nil
		case errors.Is(err, ldap.ErrInvalidCredentials):
			return false, false, nil
		default:
			return false, true, nil
		}
	}
	return false, false, nil
}

// checkOwnFactor verifies a second factor of the session user before a change
// to their factors: a stolen session alone must not be able to remove or add
// one. Limited per account; only a wrong factor is charged.
func (h *AuthHandler) checkOwnFactor(w http.ResponseWriter, r *http.Request, sess *session.Session, proof factorProof) bool {
	// Not the sign-in's "mfa:" bucket: guesses made with a stolen session
	// must not stop the owner from signing in (and cutting it off).
	bucket := "mfacheck:" + strconv.FormatInt(sess.UserID, 10)
	if lim := h.codeLimiter(); lim != nil && !lim.Acquire(bucket) {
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
	if lim := h.codeLimiter(); lim != nil {
		lim.Release(bucket, errors.Is(err, mfa.ErrInvalidCode) || errors.Is(err, mfa.ErrPasskeyClone))
	}
	switch {
	case (errors.Is(err, mfa.ErrInvalidCode) || errors.Is(err, mfa.ErrPasskeyClone)) && len(proof.Assertion) > 0:
		http.Error(w, "invalid_passkey", http.StatusUnprocessableEntity)
		return false
	case errors.Is(err, mfa.ErrInvalidCode), errors.Is(err, mfa.ErrPasskeyClone):
		http.Error(w, "invalid_code", http.StatusUnprocessableEntity)
		return false
	case errors.Is(err, errChallengeBusy):
		http.Error(w, "mfa_busy", http.StatusConflict)
		return false
	case errors.Is(err, mfa.ErrNotEnrolled):
		http.Error(w, "two-step verification is not on", http.StatusConflict)
		return false
	case errors.Is(err, mfa.ErrPasskeysUnavailable):
		http.Error(w, passkeysUnavailableReason(err), http.StatusConflict)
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
	if !f.TOTP {
		http.Error(w, "the authenticator app is not set up", http.StatusConflict)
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
	if err := h.MFA.DisableTOTP(r.Context(), sess.UserID, required); errors.Is(err, mfa.ErrLastFactor) {
		http.Error(w, "mfa_required", http.StatusForbidden)
		return
	} else if err != nil {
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
	// Not on oneself: the profile asks for the current factor before removing
	// it, and this path would let a stolen admin session skip that proof.
	if sess, _ := middleware.SessionFromContext(r.Context()); sess != nil && sess.UserID == userID {
		h.auditUserDenied(r, "user.mfa_reset", userID, "", "self")
		http.Error(w, "use your account page to change your own two-step verification", http.StatusConflict)
		return
	}
	var username string
	if err := h.DB.QueryRow(r.Context(), `SELECT username FROM users WHERE id = $1`, userID).Scan(&username); err != nil {
		http.Error(w, "user not found", http.StatusNotFound)
		return
	}
	// Sessions and tokens go first: if that fails nothing has changed and
	// the admin can simply try again (the reset is still on offer). Only
	// then are the factors removed.
	if err := session.RevokeAllForUser(context.WithoutCancel(r.Context()), h.DB, userID); err != nil {
		h.Logger.Error("users.mfa_reset: failed to revoke sessions", "error", err)
		h.auditUser(r, "user.mfa_reset", audit.ResultFailure, userID, username, map[string]any{"error": "sessions not revoked"})
		http.Error(w, "the sessions could not be closed; nothing was changed, try again", http.StatusInternalServerError)
		return
	}
	store := &mfa.Store{DB: h.DB}
	if err := store.Reset(r.Context(), userID); err != nil {
		h.Logger.Error("users.mfa_reset: failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.auditUser(r, "user.mfa_reset", audit.ResultSuccess, userID, username, nil)
	w.WriteHeader(http.StatusNoContent)
}
