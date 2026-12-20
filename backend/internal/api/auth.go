package api

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/bayplan/bayplan/internal/crypto"
	"github.com/jackc/pgx/v5"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bayplan/bayplan/internal/audit"
	"github.com/bayplan/bayplan/internal/auth"
	"github.com/bayplan/bayplan/internal/ldap"
	"github.com/bayplan/bayplan/internal/metrics"
	"github.com/bayplan/bayplan/internal/mfa"
	"github.com/bayplan/bayplan/internal/middleware"
	"github.com/bayplan/bayplan/internal/oidc"
	"github.com/bayplan/bayplan/internal/rbac"
	"github.com/bayplan/bayplan/internal/session"
	"github.com/bayplan/bayplan/internal/settings"
)

// AuthHandler groups the local login, session and initial setup endpoints.
// SSO login (OIDC) lives in a separate package/handler (OIDCHandler in
// oidc.go) that resolves to the same session and the same rbac model.
type AuthHandler struct {
	DB           *pgxpool.Pool
	Sessions     *session.Manager
	Logger       *slog.Logger
	LoginLimiter *middleware.IPRateLimiter
	// AccountLimiter counts FAILED logins per username (see Login).
	AccountLimiter *middleware.AccountLimiter
	// PasswordCheckLimiter bounds the password checks of a signed-in user
	// (before their first second factor): its own small budget, so a stolen
	// session can neither lock the owner's sign-in (the login buckets) nor
	// make more than a few binds against their directory account.
	PasswordCheckLimiter *middleware.AccountLimiter
	// CodeLimiter bounds wrong second-factor codes per account (sign-in and
	// profile): a few, then one more every few minutes.
	CodeLimiter *middleware.AccountLimiter
	// Keyring seals the device cookie (device.go).
	Keyring *crypto.Keyring
	SSO     SSOStatus // OIDC provider status, for the login button
	// LDAP, when active, authenticates the names that are not local users.
	LDAP *ldap.Manager
	// MFA holds the TOTP keys; nil disables two-step verification.
	MFA *mfa.Store
	// Settings is read for the two-step verification policy (auth.mfa).
	Settings *settings.Store
	Metrics  *metrics.Metrics
}

// maxAuthBody caps the JSON bodies of the auth, user, profile and group
// mapping endpoints: they carry a handful of short fields, and an unbounded
// decoder on a public route (login, setup) is a free memory sink.
const maxAuthBody = 1 << 16

// SSOStatus is what /api/auth/status needs from the OIDC provider.
type SSOStatus interface {
	Enabled() bool
	Settings() (oidc.Settings, error)
}

type userResponse struct {
	// ID is needed by the frontend to know which user in the list is itself:
	// it used not to be exposed and the UI inferred it by comparing the
	// username, which is correct but fragile.
	ID          int64  `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"displayName,omitempty"`
	Email       string `json:"email,omitempty"`
	// Source is 'local', 'oidc' or 'ldap': the profile fields of an OIDC or
	// LDAP user come from their identity source and the UI must not offer
	// them as editable.
	Source             string `json:"source"`
	Role               string `json:"role"`
	MustChangePassword bool   `json:"mustChangePassword"`
	// MFAEnabled: the user has two-step verification on. MFARequired: the
	// policy requires it, so the profile does not offer turning it off.
	MFAEnabled  bool `json:"mfaEnabled"`
	MFARequired bool `json:"mfaRequired"`
	// MFAMethods: the factors set up ("passkey", "totp"). PasskeysAvailable:
	// the server has a public URL to bind passkeys to (or this is localhost).
	MFAMethods        []string `json:"mfaMethods"`
	PasskeysAvailable bool     `json:"passkeysAvailable"`
	// PasskeyRPID is the host passkeys are bound to: opened by another
	// address (which a GET does not reveal to the server), the UI knows
	// they cannot work here.
	PasskeyRPID string `json:"passkeyRpId,omitempty"`
	// PasskeyOrigin is the one address (scheme, host, port) passkeys work
	// at; the page compares it with its own origin.
	PasskeyOrigin string `json:"passkeyOrigin,omitempty"`
	// RecoveryCodesLeft: unused recovery codes, so the security page can warn
	// before the user runs out.
	RecoveryCodesLeft int `json:"recoveryCodesLeft"`
	// Avatar is the photo URL ("" for the initial); AvatarSource says where
	// it came from: upload, or directory (the LDAP photo or the OIDC picture).
	Avatar       string `json:"avatar"`
	AvatarSource string `json:"avatarSource"`
	// ViaToken: the request came with an API token (Role already reflects the
	// read-only cap if it has one). Scripts use it to know what they are
	// operating with; the frontend never sees it as true.
	ViaToken bool `json:"viaToken,omitempty"`
	// Preferences is the preferences JSON exactly as stored. The backend does
	// not interpret it: the UI is who knows what "density" means, and this way
	// adding a preference touches neither Go nor the database.
	Preferences json.RawMessage `json:"preferences"`
}

func (h *AuthHandler) currentUserResponse(r *http.Request, userID int64, username string, mustChange bool) (userResponse, error) {
	resp := userResponse{ID: userID, Username: username, MustChangePassword: mustChange}

	var displayName, email *string
	var preferences []byte
	err := h.DB.QueryRow(r.Context(),
		`SELECT display_name, email, source, preferences FROM users WHERE id = $1`, userID,
	).Scan(&displayName, &email, &resp.Source, &preferences)
	if err != nil {
		return userResponse{}, err
	}
	if displayName != nil {
		resp.DisplayName = *displayName
	}
	if email != nil {
		resp.Email = *email
	}
	resp.Preferences = preferences
	resp.MFARequired = resp.Source != "oidc" && h.mfaRequired(r.Context())
	if resp.Avatar, resp.AvatarSource, err = readAvatarInfo(r.Context(), h.DB, userID); err != nil {
		return userResponse{}, err
	}
	resp.MFAMethods = []string{}
	if h.MFA != nil {
		f, err := h.MFA.Factors(r.Context(), userID)
		if err != nil {
			return userResponse{}, err
		}
		resp.MFAEnabled, resp.MFAMethods = f.Any(), f.Methods()
		if f.Any() {
			if n, err := h.MFA.RemainingRecoveryCodes(r.Context(), userID); err == nil {
				resp.RecoveryCodesLeft = n
			}
		}
		// Opened by another address than the public URL, passkeys are set up
		// all the same: the page compares its own address with the RP ID
		// (a GET carries no Origin, so this answer must not depend on it).
		rp, rpErr := h.relyingParty(r)
		if rp != nil && (rpErr == nil || errors.Is(rpErr, errPasskeysWrongAddress)) {
			resp.PasskeysAvailable = true
			resp.PasskeyRPID = rp.Config.RPID
			if len(rp.Config.RPOrigins) > 0 {
				resp.PasskeyOrigin = rp.Config.RPOrigins[0]
			}
		}
	}

	role, err := rbac.EffectiveGlobalRole(r.Context(), h.DB, userID)
	if err != nil {
		if errors.Is(err, rbac.ErrNoRole) {
			return resp, nil
		}
		return userResponse{}, err
	}
	resp.Role = string(role)
	return resp, nil
}

// localName returns the local user's own spelling of a typed name: the exact
// match, or the only local user whose name differs in case. Otherwise the
// typed name, unchanged.
func (h *AuthHandler) localName(ctx context.Context, typed string) (string, error) {
	rows, err := h.DB.Query(ctx, `SELECT username FROM users WHERE lower(username) = lower($1) AND source = 'local' ORDER BY (username = $1) DESC LIMIT 2`, typed)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return "", err
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	switch {
	case len(names) > 0 && names[0] == typed:
		return typed, nil
	case len(names) == 1:
		return names[0], nil
	}
	return typed, nil
}

// directoryEpoch is the device-cookie epoch of an enabled LDAP user known by
// that name: derived from their stable subject, since Bayplan does not hold
// their password ("" if there is no such user).
func (h *AuthHandler) directoryEpoch(ctx context.Context, username string) (string, error) {
	// Ignoring case, like the sign-in: "Ana" is the stored "ana". Only a
	// single match counts (a name typed as an alias, mail say, is not known).
	var subjects []string
	rows, err := h.DB.Query(ctx, `SELECT sso_subject FROM users WHERE lower(username) = lower($1) AND source = 'ldap' AND NOT disabled LIMIT 2`, username)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return "", err
		}
		subjects = append(subjects, s)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(subjects) != 1 {
		return "", nil
	}
	return PasswordEpoch("directory:" + subjects[0]), nil
}

// passwordEpoch is the device-cookie epoch of a local, enabled user's
// current password, "" if there is no such user.
func (h *AuthHandler) passwordEpoch(ctx context.Context, username string) (string, error) {
	var hash *string
	err := h.DB.QueryRow(ctx, `SELECT password_hash FROM users WHERE username = $1 AND source = 'local' AND NOT disabled`, username).Scan(&hash)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && hash == nil) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return PasswordEpoch(*hash), nil
}

// jsonBody requires Content-Type: application/json on the two routes that
// create a session without one (login, setup): a cross-site <form> can only
// send text/plain or form encodings, so this is what stops a login-CSRF that
// would leave the attacker's session in the victim's browser. The CSRF
// middleware cannot do it, there is no cookie yet.
func jsonBody(w http.ResponseWriter, r *http.Request) bool {
	ct := r.Header.Get("Content-Type")
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	if !strings.EqualFold(strings.TrimSpace(ct), "application/json") {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return false
	}
	return true
}

// Login authenticates a local username+password and opens a session. Rate
// limited by IP to hinder brute force; every attempt (success or failure) is
// audited.
func (h *AuthHandler) Login(w http.ResponseWriter, r *http.Request) {
	if !jsonBody(w, r) {
		return
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAuthBody)).Decode(&body); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	// A browser that already logged in as this user (device cookie) skips
	// both limiters. Behind a proxy that is not in TRUSTED_PROXIES every
	// client shares the proxy's IP, and one attacker emptying that bucket
	// would otherwise lock everybody out.
	// The cookie gets a bucket of its own instead: it must not buy unlimited
	// guesses either.
	accountKey := strings.ToLower(strings.TrimSpace(body.Username))
	// Without a genuine device cookie there is nothing to exempt: the
	// per-IP limit is applied before any database work, so a throttled
	// flood costs no queries (any cookie value would not do: it has to
	// open with the keyring).
	_, genuine := parseDevice(r, h.Keyring)
	ipChecked := false
	if !genuine && h.LoginLimiter != nil {
		if !h.LoginLimiter.Allow(r) {
			http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
			return
		}
		ipChecked = true
	}
	// Where the login goes is decided first: a local user's device cookie
	// must not lift the limits of a directory login that differs only in
	// case ("Ana" in the directory, "ana" local).
	ldapCfg, useLDAP, err := h.ldapFor(r.Context(), body.Username)
	if err != nil {
		h.Logger.Error("login: failed to check the local user", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// The local account this name means, ignoring case like the rest of
	// the name checks ("Ana" signs in as local "ana").
	localName := body.Username
	if !useLDAP {
		if localName, err = h.localName(r.Context(), body.Username); err != nil {
			h.Logger.Error("login: failed to resolve the username", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
	}
	// A directory user's browser is remembered too (directoryEpoch): their
	// sign-ins would otherwise share every bucket with whoever types wrong
	// passwords for their name.
	epochOf := h.passwordEpoch
	if useLDAP {
		epochOf = h.directoryEpoch
	}
	epoch, err := epochOf(r.Context(), localName)
	if err != nil {
		h.Logger.Error("login: failed to read the password epoch", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	device := knownDevice(r, h.Keyring, accountKey, epoch, time.Now())
	if device == "" && !ipChecked && h.LoginLimiter != nil && !h.LoginLimiter.Allow(r) {
		http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
		return
	}
	// Second bucket per account, independent of the IP: X-Forwarded-For is
	// only as trustworthy as TRUSTED_PROXIES, and a user inside those ranges
	// could pick a fresh IP per attempt.
	// A browser that already logged in as this user skips it, so failures by
	// others cannot lock the owner out (device.go).
	bucket := accountKey
	if device != "" {
		bucket = "device:" + device
	}
	reserved := false
	if h.AccountLimiter != nil {
		if !h.AccountLimiter.Acquire(bucket) {
			http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
			return
		}
		reserved = true
	}

	ip := middleware.ClientIP(r)

	// A local account always wins: the bootstrap admin and break-glass users
	// keep working while the directory is down, and a directory entry cannot
	// take over a local name. Everyone else goes to LDAP when it is active.
	if useLDAP {
		h.ldapLogin(w, r, ldapCfg, body.Username, body.Password, bucket, reserved, ip, device != "")
		return
	}

	user, err := auth.Authenticate(r.Context(), h.DB, localName, body.Password)
	if reserved {
		h.AccountLimiter.Release(bucket, err != nil)
	}
	if err != nil {
		audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{
			IP: ip, Action: "login.local", Result: audit.ResultFailure,
			Detail: map[string]any{"username": body.Username},
		})
		h.Metrics.RecordLogin("failure")
		http.Error(w, "invalid credentials", http.StatusUnauthorized)
		return
	}

	// login.local success records the password step; with two-step
	// verification on, login.mfa records the second one (mfa.go).
	audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{
		UserID: &user.ID, IP: ip, Action: "login.local", Result: audit.ResultSuccess,
	})
	h.finishPasswordLogin(w, r, pendingLogin{
		UserID: user.ID, Username: user.Username, Source: "local", AccountKey: accountKey,
		MustChange: user.MustChangePassword, IP: ip, KnownDevice: device != "",
	})
}

// ldapFor says whether this login goes to the directory: LDAP is active and
// the name is not a local user.
func (h *AuthHandler) ldapFor(ctx context.Context, username string) (ldap.Config, bool, error) {
	if h.LDAP == nil {
		return ldap.Config{}, false, nil
	}
	cfg, ok := h.LDAP.Current()
	if !ok {
		return ldap.Config{}, false, nil
	}
	var local bool
	// Case-insensitive: directories match names that way, so "Ana" must not
	// reach the directory (and become a second account) next to local "ana".
	// Exact spelling first (a pair "ana"/"Ana" created before names were
	// compared this way keeps working for both); otherwise a local name
	// that only differs in case wins unless a directory user has one too.
	if err := h.DB.QueryRow(ctx, `SELECT CASE
		  WHEN EXISTS (SELECT 1 FROM users WHERE username = $1 AND source = 'local') THEN TRUE
		  WHEN EXISTS (SELECT 1 FROM users WHERE username = $1 AND source = 'ldap') THEN FALSE
		  ELSE EXISTS (SELECT 1 FROM users WHERE lower(username) = lower($1) AND source = 'local')
		       AND NOT EXISTS (SELECT 1 FROM users WHERE lower(username) = lower($1) AND source = 'ldap')
		END`, username).Scan(&local); err != nil {
		return ldap.Config{}, false, err
	}
	return cfg, !local, nil
}

// ldapTimeout bounds the whole directory round trip of one login (dial,
// service bind, search, user bind, groups), each step already capped by the
// ldap package.
const ldapTimeout = 25 * time.Second

// ldapLogin authenticates against the directory and finishes like an OIDC
// login (completeExternalLogin). Wrong credentials answer 401 like a local
// login; a refusal after a good password (no role, disabled, name conflict)
// answers 403 with the reason code the login screen translates; a directory
// outage answers 503 and does not count against the account limiter, since it
// says nothing about the password.
func (h *AuthHandler) ldapLogin(w http.ResponseWriter, r *http.Request, cfg ldap.Config, username, password, bucket string, reserved bool, ip string, knownDevice bool) {
	ctx, cancel := context.WithTimeout(r.Context(), ldapTimeout)
	// A second bucket per directory entry, whatever name was typed: a user
	// filter that accepts aliases (uid, mail) must not give each its own
	// budget of guesses. Skipped from a known device, like the first one.
	var gate ldap.BindGate
	if h.AccountLimiter != nil && !strings.HasPrefix(bucket, "device:") {
		gate = func(entryDN string) (func(bool), bool) {
			key := "ldap-entry:" + entryDN
			if !h.AccountLimiter.Acquire(key) {
				return nil, false
			}
			return func(failed bool) { h.AccountLimiter.Release(key, failed) }, true
		}
	}
	ident, err := ldap.AuthenticateGated(ctx, cfg, username, password, gate)
	cancel()
	if reserved {
		h.AccountLimiter.Release(bucket, errors.Is(err, ldap.ErrInvalidCredentials))
	}
	switch {
	case errors.Is(err, ldap.ErrRateLimited):
		audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{
			IP: ip, Action: "login.ldap", Result: audit.ResultFailure,
			Detail: map[string]any{"username": username, "reason": "rate limited"},
		})
		h.Metrics.RecordLogin("failure")
		http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
		return
	case errors.Is(err, ldap.ErrInvalidCredentials):
		audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{
			IP: ip, Action: "login.ldap", Result: audit.ResultFailure,
			Detail: map[string]any{"username": username},
		})
		h.Metrics.RecordLogin("failure")
		http.Error(w, "invalid credentials", http.StatusUnauthorized)
		return
	case err != nil:
		h.Logger.Error("login: LDAP directory unavailable", "error", err)
		audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{
			IP: ip, Action: "login.ldap", Result: audit.ResultFailure,
			Detail: map[string]any{"username": username, "reason": "directory unavailable"},
		})
		h.Metrics.RecordLogin("failure")
		http.Error(w, "directory_unavailable", http.StatusServiceUnavailable)
		return
	}

	userID, lerr := completeExternalLogin(r.Context(), h.DB, h.Logger, ip, externalIdentity{
		Source: "ldap", Subject: ident.Subject, Username: ident.Username,
		Name: ident.DisplayName, Email: ident.Email, Groups: ident.Groups,
		Photo: ident.Photo, SyncPhoto: true, DNSubject: "ldap:dn:" + ldap.NormalizeDN(ident.DN),
	})
	if lerr != nil {
		if lerr.Err != nil {
			h.Logger.Error("login: LDAP "+lerr.Msg, "error", lerr.Err)
		} else {
			h.Logger.Warn("login: LDAP " + lerr.Msg)
		}
		h.Metrics.RecordLogin("failure")
		status := http.StatusForbidden
		if lerr.Reason == "sso_failed" {
			status = http.StatusInternalServerError
		}
		http.Error(w, lerr.Reason, status)
		return
	}

	audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{
		UserID: &userID, IP: ip, Action: "login.ldap", Result: audit.ResultSuccess,
	})
	// The stored name, not the directory's current spelling: the account
	// keeps its name across a directory rename, and everything after (the
	// second step, its limiter, the session) must use the same one.
	storedName := ident.Username
	if err := h.DB.QueryRow(r.Context(), `SELECT username FROM users WHERE id = $1`, userID).Scan(&storedName); err != nil {
		h.Logger.Warn("login: failed to read the stored username", "error", err)
	}
	h.finishPasswordLogin(w, r, pendingLogin{
		UserID: userID, Username: storedName, Source: "ldap", KnownDevice: knownDevice,
		AccountKey: strings.ToLower(strings.TrimSpace(username)), IP: ip,
	})
}

// Me returns the user of the current session.
func (h *AuthHandler) Me(w http.ResponseWriter, r *http.Request) {
	sess, ok := middleware.SessionFromContext(r.Context())
	if !ok {
		http.Error(w, "not authenticated", http.StatusUnauthorized)
		return
	}
	resp, err := h.currentUserResponse(r, sess.UserID, sess.Username, sess.MustChangePassword)
	if err != nil {
		h.Logger.Error("me: failed to resolve role", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	resp.ViaToken = sess.ViaToken
	if resp.Role != "" {
		resp.Role = string(middleware.CapRoleFromContext(r.Context(), rbac.Role(resp.Role)))
	}
	writeJSON(w, http.StatusOK, resp)
}

// Logout revokes the current session and clears the cookies.
func (h *AuthHandler) Logout(w http.ResponseWriter, r *http.Request) {
	sess, _ := middleware.SessionFromContext(r.Context())
	if err := h.Sessions.Revoke(r.Context(), r); err != nil {
		h.Logger.Error("logout: failed to revoke session", "error", err)
	}
	h.Sessions.ClearCookies(w)
	if sess != nil {
		audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{
			UserID: &sess.UserID, IP: middleware.ClientIP(r), Action: "logout", Result: audit.ResultSuccess,
		})
	}
	w.WriteHeader(http.StatusNoContent)
}

// Status exposes whether an initial setup is pending, so the frontend can
// decide whether to show the setup screen instead of the login one.
func (h *AuthHandler) Status(w http.ResponseWriter, r *http.Request) {
	pending, err := auth.SetupPending(r.Context(), h.DB)
	if err != nil {
		h.Logger.Error("status: failed to check pending setup", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	resp := map[string]any{"setupPending": pending, "ssoEnabled": false, "ldapEnabled": false}
	if h.LDAP != nil && h.LDAP.Enabled() {
		resp["ldapEnabled"] = true
		if name := h.LDAP.DisplayName(); name != "" {
			resp["ldapDisplayName"] = name
		}
	}
	if h.SSO != nil && h.SSO.Enabled() {
		resp["ssoEnabled"] = true
		if s, _ := h.SSO.Settings(); s.DisplayName != "" {
			resp["ssoDisplayName"] = s.DisplayName
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// Setup consumes the one-time setup token from the first start and sets the
// admin password, leaving the admin logged in.
func (h *AuthHandler) Setup(w http.ResponseWriter, r *http.Request) {
	if !jsonBody(w, r) {
		return
	}
	var body struct {
		Token       string `json:"token"`
		NewPassword string `json:"newPassword"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAuthBody)).Decode(&body); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	userID, err := auth.CompleteSetup(r.Context(), h.DB, body.Token, body.NewPassword)
	switch {
	case err == nil:
	case errors.Is(err, auth.ErrInvalidOrExpiredToken):
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	case errors.Is(err, auth.ErrWeakPassword):
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	default:
		// Anything else is a DB failure: its text (wrapped pgx error) is for
		// the log, not for an unauthenticated caller.
		h.Logger.Error("setup: failed to complete setup", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if err := h.Sessions.Create(r.Context(), w, r, userID); err != nil {
		h.Logger.Error("setup: failed to create session", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{
		UserID: &userID, IP: middleware.ClientIP(r), Action: "auth.setup_completed", Result: audit.ResultSuccess,
	})

	// The bootstrap user is "admin" today, but the response must not assume
	// it: read the real name.
	var username string
	if err := h.DB.QueryRow(r.Context(), `SELECT username FROM users WHERE id = $1`, userID).Scan(&username); err != nil {
		h.Logger.Error("setup: failed to read user", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	resp, err := h.currentUserResponse(r, userID, username, false)
	if err != nil {
		h.Logger.Error("setup: failed to resolve role", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// ChangePassword lets an authenticated user change their own password,
// verifying the current one. It revokes the user's other active sessions (the
// current one is re-issued) to force closing sessions open on other devices
// after the change.
func (h *AuthHandler) ChangePassword(w http.ResponseWriter, r *http.Request) {
	// Cookie sessions only, like token management: a token (read-only or not)
	// must never turn into a full browser session, and this handler hands one
	// out. The login limiter applies too, otherwise it would be an unthrottled
	// oracle for the current password.
	sess, ok := h.requireCookieSession(w, r)
	if !ok {
		return
	}
	if h.LoginLimiter != nil && !h.LoginLimiter.Allow(r) {
		http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
		return
	}

	var body struct {
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAuthBody)).Decode(&body); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	if err := auth.ChangePassword(r.Context(), h.DB, sess.UserID, body.CurrentPassword, body.NewPassword); err != nil {
		switch {
		case errors.Is(err, auth.ErrInvalidCredentials):
			http.Error(w, err.Error(), http.StatusUnauthorized)
		case errors.Is(err, auth.ErrWeakPassword):
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		default:
			h.Logger.Error("change-password: failed", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
		return
	}

	// A password change is how a user cuts off a stolen session or token:
	// if that part fails, say so instead of answering success. Detached so a
	// closed tab does not cancel it halfway.
	if err := session.RevokeAllForUser(context.WithoutCancel(r.Context()), h.DB, sess.UserID); err != nil {
		h.Logger.Error("change-password: failed to revoke sessions", "error", err)
		audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{
			UserID: &sess.UserID, IP: middleware.ClientIP(r), Action: "auth.password_changed", Result: audit.ResultFailure,
			Detail: map[string]any{"error": "password changed, but other sessions and API tokens were not revoked"},
		})
		http.Error(w, "the password was changed, but other sessions and API tokens could not be revoked: try again", http.StatusInternalServerError)
		return
	}
	if err := h.Sessions.Create(r.Context(), w, r, sess.UserID); err != nil {
		h.Logger.Error("change-password: failed to create new session", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{
		UserID: &sess.UserID, IP: middleware.ClientIP(r), Action: "auth.password_changed", Result: audit.ResultSuccess,
	})

	resp, err := h.currentUserResponse(r, sess.UserID, sess.Username, false)
	if err != nil {
		h.Logger.Error("change-password: failed to resolve role", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
