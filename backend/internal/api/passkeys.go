package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/bayplan/bayplan/internal/audit"
	"github.com/bayplan/bayplan/internal/mfa"
	"github.com/bayplan/bayplan/internal/middleware"
	"github.com/bayplan/bayplan/internal/session"
	"github.com/bayplan/bayplan/internal/settings"
)

// Passkeys as a second factor (see internal/mfa/webauthn.go). Every ceremony
// keeps its challenge in the sealed challenge cookie (mfa.go), like the TOTP
// enrollment keeps its key: no table of pending ceremonies.

// maxPasskeyBody caps a WebAuthn response: client data, authenticator data, a
// signature or an attestation object, a few kilobytes at most.
const maxPasskeyBody = 1 << 16

// errPasskeysWrongAddress: a public URL is set, but the panel was opened by
// another address, where the browser refuses that relying party.
var errPasskeysWrongAddress = fmt.Errorf("%w: opened at another address than the public URL", mfa.ErrPasskeysUnavailable)

// passkeysUnavailableReason is the code the UI translates for a relying
// party that cannot be built here.
func passkeysUnavailableReason(err error) string {
	if errors.Is(err, errPasskeysWrongAddress) {
		return "passkeys_wrong_address"
	}
	return "passkeys_unavailable"
}

// relyingParty is the WebAuthn configuration for this request, bound to the
// server's public URL (mfa.RelyingParty).
func (h *AuthHandler) relyingParty(r *http.Request) (*webauthn.WebAuthn, error) {
	var srv settings.Server
	if h.Settings != nil {
		_ = h.Settings.Get(r.Context(), settings.KeyServer, &srv)
	}
	rp, err := mfa.RelyingParty(srv.PublicURL, r.Host, r.TLS != nil)
	if err != nil {
		return nil, err
	}
	// Opened by another address than the public URL, the browser refuses
	// that relying party: said up front (the login points to the recovery
	// codes) instead of failing in the browser's dialog. Judged by the
	// browser's Origin, not the Host header, which a reverse proxy may
	// rewrite.
	if o := r.Header.Get("Origin"); o != "" && srv.PublicURL != "" {
		// The whole origin (host and port): the same host on another port
		// is another origin, which the browser's answer would not match.
		if ou, err := url.Parse(o); err == nil && ou.Host != "" && len(rp.Config.RPOrigins) > 0 && mfa.Origin(ou.Scheme, ou.Host) != rp.Config.RPOrigins[0] {
			// The relying party comes back too: the account page still
			// shows which address passkeys belong to.
			return rp, errPasskeysWrongAddress
		}
	}
	return rp, nil
}

func (h *AuthHandler) beginPasskeyRegistration(r *http.Request, rp *webauthn.WebAuthn, userID int64) (*protocol.CredentialCreation, *webauthn.SessionData, error) {
	user, err := h.MFA.LoadPasskeyUser(r.Context(), userID, true)
	if err != nil {
		return nil, nil, err
	}
	return rp.BeginRegistration(user, webauthn.WithExclusions(user.Descriptors()))
}

// verifyAssertion checks a passkey assertion against the ceremony in the
// challenge and records the use. ErrInvalidCode for any failure the user
// caused (wrong passkey, other domain, expired); ErrPasskeyClone for a
// counter that went backwards.
func (h *AuthHandler) verifyAssertion(r *http.Request, userID int64, sd *webauthn.SessionData, raw []byte) (*webauthn.Credential, error) {
	if sd == nil {
		return nil, mfa.ErrInvalidCode
	}
	rp, err := h.relyingParty(r)
	if err != nil {
		return nil, err
	}
	user, err := h.MFA.LoadPasskeyUser(r.Context(), userID, false)
	if err != nil {
		return nil, err
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(raw)
	if err != nil {
		return nil, mfa.ErrInvalidCode
	}
	cred, err := rp.ValidateLogin(user, *sd, parsed)
	if err != nil {
		h.Logger.Info("mfa: passkey assertion refused", "error", err)
		return nil, mfa.ErrInvalidCode
	}
	if cred.Authenticator.CloneWarning {
		audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{
			UserID: &userID, IP: middleware.ClientIP(r), Action: "auth.passkey_clone_warning", Result: audit.ResultDenied,
			Detail: map[string]any{"credential": mfa.ShortID(cred.ID)},
		})
		return nil, mfa.ErrPasskeyClone
	}
	if err := h.MFA.TouchPasskey(r.Context(), userID, cred); err != nil {
		return nil, err
	}
	return cred, nil
}

// MFAPasskey: POST /api/auth/mfa/passkey {credential}. The second step of a
// sign-in with a passkey; the options came with the login answer.
func (h *AuthHandler) MFAPasskey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Credential json.RawMessage `json:"credential"`
	}
	c, ok := h.secondStepStart(w, r, &body)
	if !ok {
		return
	}
	// Spent first, given back on a refused assertion (see MFAVerify).
	if err := h.spend(r.Context(), c); err != nil {
		h.secondStepFinish(w, r, c, mfa.MethodPasskey, nil, err)
		return
	}
	err := mfa.ErrInvalidCode
	if c.Mode == mfaModeVerify {
		_, err = h.verifyAssertion(r, c.UserID, c.WebAuthn, body.Credential)
	}
	if err != nil {
		h.unspendChallenge(context.WithoutCancel(r.Context()), c)
	}
	h.secondStepFinish(w, r, c, mfa.MethodPasskey, nil, err)
}

// MFAPasskeyEnroll: POST /api/auth/mfa/passkey/enroll {name, credential}.
// Enrollment at sign-in when the policy requires a second factor and the
// user chose a passkey; answers like the TOTP enrollment, recovery codes
// included.
func (h *AuthHandler) MFAPasskeyEnroll(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name       string          `json:"name"`
		Credential json.RawMessage `json:"credential"`
	}
	c, ok := h.secondStepStart(w, r, &body)
	if !ok {
		return
	}
	// Spent first, given back if nothing was stored (see MFAVerify).
	if err := h.spend(r.Context(), c); err != nil {
		h.secondStepFinish(w, r, c, mfa.MethodPasskey, nil, err)
		return
	}
	var (
		codes []string
		err   = mfa.ErrInvalidCode
	)
	if c.Mode == mfaModeEnroll {
		var cred *webauthn.Credential
		if cred, err = h.createCredential(r, c.UserID, c.WebAuthn, body.Credential); err == nil {
			if codes, err = h.MFA.AddPasskey(r.Context(), c.UserID, body.Name, cred, true); err == nil {
				h.auditPasskey(r, c.UserID, "auth.passkey_added", cred.ID, body.Name)
			}
		}
	}
	if err != nil {
		h.unspendChallenge(context.WithoutCancel(r.Context()), c)
	}
	h.secondStepFinish(w, r, c, mfa.MethodPasskey, codes, err)
}

func (h *AuthHandler) createCredential(r *http.Request, userID int64, sd *webauthn.SessionData, raw []byte) (*webauthn.Credential, error) {
	if sd == nil {
		return nil, mfa.ErrInvalidCode
	}
	rp, err := h.relyingParty(r)
	if err != nil {
		return nil, err
	}
	user, err := h.MFA.LoadPasskeyUser(r.Context(), userID, false)
	if err != nil {
		return nil, err
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(raw)
	if err != nil {
		return nil, mfa.ErrInvalidCode
	}
	cred, err := rp.CreateCredential(user, *sd, parsed)
	if err != nil {
		h.Logger.Info("mfa: passkey registration refused", "error", err)
		return nil, mfa.ErrInvalidCode
	}
	return cred, nil
}

func (h *AuthHandler) auditPasskey(r *http.Request, userID int64, action string, credID []byte, name string) {
	detail := map[string]any{"name": name}
	if credID != nil {
		detail["credential"] = mfa.ShortID(credID)
	}
	audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{UserID: &userID, IP: middleware.ClientIP(r), Action: action, Result: audit.ResultSuccess, Detail: detail})
}

// MFAStepUp: POST /api/auth/mfa/stepup. Passkey assertion options to prove
// the user before a change to their factors; the answer goes in the
// "assertion" of that change. passkey is null when the user has none.
func (h *AuthHandler) MFAStepUp(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.mfaSelf(w, r)
	if !ok {
		return
	}
	f, err := h.MFA.Factors(r.Context(), sess.UserID)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	resp := map[string]any{"methods": f.Methods(), "passkey": nil}
	if f.Passkeys > 0 {
		rp, err := h.relyingParty(r)
		if err == nil {
			user, err := h.MFA.LoadPasskeyUser(r.Context(), sess.UserID, false)
			if err == nil {
				if assertion, sd, err := rp.BeginLogin(user); err == nil {
					c := mfaChallenge{UserID: sess.UserID, Username: sess.Username, Mode: mfaModeStepUp, WebAuthn: sd}
					if !h.sealOrFail(w, c, mfaLoginTTL) {
						return
					}
					resp["passkey"] = assertion
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *AuthHandler) checkStepUpPasskey(r *http.Request, sess *session.Session, raw []byte) error {
	c, ok := openMFAChallenge(r, h.Keyring, time.Now())
	if !ok || c.Mode != mfaModeStepUp || c.UserID != sess.UserID {
		return mfa.ErrInvalidCode
	}
	// Spent first, given back on a refused assertion.
	switch err := h.spend(r.Context(), c); {
	case errors.Is(err, errChallengeUsed):
		return mfa.ErrInvalidCode
	case err != nil:
		return err // busy (not charged as a wrong factor), or a server error
	}
	if _, err := h.verifyAssertion(r, sess.UserID, c.WebAuthn, raw); err != nil {
		h.unspendChallenge(context.WithoutCancel(r.Context()), c)
		return err
	}
	settleChallenge(c)
	return nil
}

// ListPasskeys: GET /api/auth/mfa/passkeys.
func (h *AuthHandler) ListPasskeys(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.mfaSelf(w, r)
	if !ok {
		return
	}
	list, err := h.MFA.ListPasskeys(r.Context(), sess.UserID)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if list == nil {
		list = []mfa.PasskeyInfo{}
	}
	writeJSON(w, http.StatusOK, list)
}

// BeginPasskey: POST /api/auth/mfa/passkeys/begin {code|assertion}.
// Registration options for one more passkey. A user who already has a
// factor proves it first.
func (h *AuthHandler) BeginPasskey(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.mfaSelf(w, r)
	if !ok {
		return
	}
	var proof factorProof
	if !decodeOptional(w, r, &proof) {
		return
	}
	rp, err := h.relyingParty(r)
	if errors.Is(err, errPasskeysWrongAddress) {
		http.Error(w, "passkeys_wrong_address", http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, "passkeys_unavailable", http.StatusConflict)
		return
	}
	f, err := h.MFA.Factors(r.Context(), sess.UserID)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !h.checkEnrollProof(w, r, sess, f, proof) {
		return
	}
	creation, sd, err := h.beginPasskeyRegistration(r, rp, sess.UserID)
	if err != nil {
		h.Logger.Error("mfa: passkey registration options failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	c := mfaChallenge{UserID: sess.UserID, Username: sess.Username, Mode: mfaModePasskeySetup, WebAuthn: sd}
	// The life of the WebAuthn ceremony (5 minutes, mfa.RelyingParty), not
	// of an app setup: past it the browser's answer is refused anyway.
	if !h.sealOrFail(w, c, mfaLoginTTL) {
		return
	}
	writeJSON(w, http.StatusOK, creation)
}

// FinishPasskey: POST /api/auth/mfa/passkeys/finish {name, credential}.
// Stores the passkey; recovery codes come back if it is the first factor.
func (h *AuthHandler) FinishPasskey(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.mfaSelf(w, r)
	if !ok {
		return
	}
	var body struct {
		Name       string          `json:"name"`
		Credential json.RawMessage `json:"credential"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPasskeyBody)).Decode(&body); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	c, ok := openMFAChallenge(r, h.Keyring, time.Now())
	if !ok || c.Mode != mfaModePasskeySetup || c.UserID != sess.UserID {
		http.Error(w, "the setup expired; start again", http.StatusConflict)
		return
	}
	cred, err := h.createCredential(r, sess.UserID, c.WebAuthn, body.Credential)
	if errors.Is(err, mfa.ErrInvalidCode) {
		http.Error(w, "invalid_passkey", http.StatusUnprocessableEntity)
		return
	}
	if errors.Is(err, mfa.ErrPasskeysUnavailable) {
		http.Error(w, passkeysUnavailableReason(err), http.StatusConflict)
		return
	}
	if err != nil {
		h.Logger.Error("mfa: passkey registration failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// One passkey per proven setup: a copy of the challenge cookie (it is
	// only deleted in the browser that finished) must not register more.
	switch err := h.spend(r.Context(), c); {
	case errors.Is(err, errChallengeBusy):
		http.Error(w, "mfa_busy", http.StatusConflict)
		return
	case errors.Is(err, errChallengeUsed):
		http.Error(w, "the setup expired; start again", http.StatusConflict)
		return
	case err != nil:
		h.Logger.Error("mfa: passkey registration failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	codes, err := h.MFA.AddPasskey(r.Context(), sess.UserID, body.Name, cred, false)
	if err != nil {
		// Nothing was registered: the same setup may be finished again.
		h.unspendChallenge(context.WithoutCancel(r.Context()), c)
		h.Logger.Error("mfa: storing the passkey failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	clearMFAChallenge(w, h.Sessions.CookieSecure)
	settleChallenge(c)
	h.auditPasskey(r, sess.UserID, "auth.passkey_added", cred.ID, body.Name)
	writeJSON(w, http.StatusOK, map[string]any{"recoveryCodes": codes})
}

func passkeyID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return 0, false
	}
	return id, true
}

// RenamePasskey: PATCH /api/auth/mfa/passkeys/{id} {name}.
func (h *AuthHandler) RenamePasskey(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.mfaSelf(w, r)
	if !ok {
		return
	}
	id, ok := passkeyID(w, r)
	if !ok {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAuthBody)).Decode(&body); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if err := h.MFA.RenamePasskey(r.Context(), sess.UserID, id, body.Name); errors.Is(err, mfa.ErrPasskeyNotFound) {
		http.Error(w, "passkey not found", http.StatusNotFound)
		return
	} else if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.auditPasskey(r, sess.UserID, "auth.passkey_renamed", nil, body.Name)
	w.WriteHeader(http.StatusNoContent)
}

// DeletePasskey: POST /api/auth/mfa/passkeys/{id}/delete {code|assertion}.
// A POST and not a DELETE because it carries the proof. Refused when it is
// the user's last factor and the policy requires one.
func (h *AuthHandler) DeletePasskey(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.mfaSelf(w, r)
	if !ok {
		return
	}
	id, ok := passkeyID(w, r)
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
	if required && !f.TOTP && f.Passkeys <= 1 {
		http.Error(w, "mfa_required", http.StatusForbidden)
		return
	}
	proof, ok := decodeProof(w, r)
	if !ok || !h.checkOwnFactor(w, r, sess, proof) {
		return
	}
	if err := h.MFA.DeletePasskey(r.Context(), sess.UserID, id, required); errors.Is(err, mfa.ErrPasskeyNotFound) {
		http.Error(w, "passkey not found", http.StatusNotFound)
		return
	} else if errors.Is(err, mfa.ErrLastFactor) {
		http.Error(w, "mfa_required", http.StatusForbidden)
		return
	} else if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.auditPasskey(r, sess.UserID, "auth.passkey_removed", nil, strconv.FormatInt(id, 10))
	w.WriteHeader(http.StatusNoContent)
}
