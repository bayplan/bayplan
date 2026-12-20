package mfa

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/jackc/pgx/v5"
)

// Passkeys (WebAuthn) as a second factor. The authenticator keeps the private
// key; Bayplan stores the public key, so a leaked database gives nothing to
// sign in with, and the browser only offers a passkey to the domain it was
// created for, so a look-alike site cannot ask for it (phishing resistance a
// typed code does not have).

// ErrPasskeysUnavailable: no public URL is configured, so there is no domain
// to bind passkeys to.
var ErrPasskeysUnavailable = errors.New("mfa: passkeys need the server's public URL")

// ErrPasskeyClone: the authenticator's signature counter went backwards,
// which is how a cloned hardware key shows. Synced passkeys always send 0 and
// never trigger it.
var ErrPasskeyClone = errors.New("mfa: passkey counter went backwards")

// RelyingParty builds the WebAuthn configuration for this request. The
// relying party is the host of the configured public URL: passkeys are bound
// to it and stop working if the panel moves to another domain. Without a
// public URL, only a browser on localhost gets one (development); any other
// host would let whoever controls the Host header pick the domain.
func RelyingParty(publicURL, requestHost string, requestTLS bool) (*webauthn.WebAuthn, error) {
	var rpID, origin string
	if u, err := url.Parse(strings.TrimSpace(publicURL)); err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http") {
		// Lower case and without the scheme's default port, like browsers
		// write an origin (https://x:443 is sent as https://x).
		rpID, origin = strings.ToLower(u.Hostname()), Origin(u.Scheme, u.Host)
	} else {
		host := requestHost
		if h, _, err := net.SplitHostPort(requestHost); err == nil {
			host = h
		}
		// localhost only: WebAuthn does not accept an IP address as the
		// relying party, so 127.0.0.1 cannot have passkeys.
		if host != "localhost" {
			return nil, ErrPasskeysUnavailable
		}
		// The scheme the browser used: the server's default is HTTPS with a
		// self-signed certificate (https://localhost:8443).
		scheme := "http"
		if requestTLS {
			scheme = "https"
		}
		rpID, origin = host, Origin(scheme, requestHost)
	}
	rp, err := webauthn.New(&webauthn.Config{
		RPID:          rpID,
		RPDisplayName: "Bayplan",
		RPOrigins:     []string{origin},
		// Discoverable credentials are preferred (not required) so the same
		// passkeys can serve a passwordless sign-in later; user
		// verification is preferred, the password already happened.
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementPreferred,
			UserVerification: protocol.VerificationPreferred,
		},
		AttestationPreference: protocol.PreferNoAttestation,
		Timeouts: webauthn.TimeoutsConfig{
			// Same life as the challenge cookie that carries the ceremony
			// (5 minutes), so an open dialog does not expire as "invalid".
			Login:        webauthn.TimeoutConfig{Enforce: true, Timeout: 5 * time.Minute},
			Registration: webauthn.TimeoutConfig{Enforce: true, Timeout: 5 * time.Minute},
		},
	})
	if err != nil {
		// A public URL with an IP address, for instance: WebAuthn needs a
		// domain name.
		return nil, fmt.Errorf("%w: %v", ErrPasskeysUnavailable, err)
	}
	return rp, nil
}

// PasskeyUser adapts a Bayplan user to webauthn.User.
type PasskeyUser struct {
	Handle      []byte
	Name        string
	DisplayName string
	Credentials []webauthn.Credential
}

func (u *PasskeyUser) WebAuthnID() []byte                         { return u.Handle }
func (u *PasskeyUser) WebAuthnName() string                       { return u.Name }
func (u *PasskeyUser) WebAuthnDisplayName() string                { return u.DisplayName }
func (u *PasskeyUser) WebAuthnCredentials() []webauthn.Credential { return u.Credentials }

// Descriptors lists the user's credentials, to exclude them when registering
// one more (no two entries for the same authenticator).
func (u *PasskeyUser) Descriptors() []protocol.CredentialDescriptor {
	out := make([]protocol.CredentialDescriptor, 0, len(u.Credentials))
	for _, c := range u.Credentials {
		out = append(out, c.Descriptor())
	}
	return out
}

// LoadPasskeyUser reads the user and their passkeys. With ensureHandle it
// creates the user handle first: 64 random bytes, not the internal id, so the
// authenticator never learns Bayplan's user numbering.
func (s *Store) LoadPasskeyUser(ctx context.Context, userID int64, ensureHandle bool) (*PasskeyUser, error) {
	u := &PasskeyUser{}
	if ensureHandle {
		h := make([]byte, 64)
		if _, err := rand.Read(h); err != nil {
			return nil, err
		}
		if _, err := s.DB.Exec(ctx, `UPDATE users SET webauthn_handle = $2 WHERE id = $1 AND webauthn_handle IS NULL`, userID, h); err != nil {
			return nil, err
		}
	}
	var display *string
	if err := s.DB.QueryRow(ctx, `SELECT username, display_name, webauthn_handle FROM users WHERE id = $1`, userID).Scan(&u.Name, &display, &u.Handle); err != nil {
		return nil, err
	}
	u.DisplayName = u.Name
	if display != nil && *display != "" {
		u.DisplayName = *display
	}
	rows, err := s.DB.Query(ctx,
		`SELECT credential_id, public_key, sign_count, transports, aaguid, backup_eligible, backup_state, attestation_type
		   FROM webauthn_credentials WHERE user_id = $1 ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			c          webauthn.Credential
			count      int64
			transports []string
		)
		if err := rows.Scan(&c.ID, &c.PublicKey, &count, &transports, &c.Authenticator.AAGUID, &c.Flags.BackupEligible, &c.Flags.BackupState, &c.AttestationType); err != nil {
			return nil, err
		}
		c.Authenticator.SignCount = uint32(count)
		c.Flags.UserPresent = true
		for _, t := range transports {
			c.Transport = append(c.Transport, protocol.AuthenticatorTransport(t))
		}
		u.Credentials = append(u.Credentials, c)
	}
	return u, rows.Err()
}

// AddPasskey stores a newly registered credential. With onlyIfNone it refuses
// a user who already has a factor (the sign-in enrollment). Recovery codes are
// issued if this is the user's first factor, and returned.
func (s *Store) AddPasskey(ctx context.Context, userID int64, name string, c *webauthn.Credential, onlyIfNone bool) ([]string, error) {
	codes, err := GenerateRecoveryCodes()
	if err != nil {
		return nil, err
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockForEnrollment(ctx, tx, userID, onlyIfNone); err != nil {
		return nil, err
	}
	transports := make([]string, 0, len(c.Transport))
	for _, t := range c.Transport {
		transports = append(transports, string(t))
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO webauthn_credentials (user_id, credential_id, public_key, sign_count, transports, aaguid, backup_eligible, backup_state, attestation_type, name)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		userID, c.ID, c.PublicKey, int64(c.Authenticator.SignCount), transports, c.Authenticator.AAGUID,
		c.Flags.BackupEligible, c.Flags.BackupState, c.AttestationType, cleanName(name)); err != nil {
		return nil, fmt.Errorf("mfa: add passkey: %w", err)
	}
	codes, err = firstFactorCodes(ctx, tx, userID, codes)
	if err != nil {
		return nil, err
	}
	return codes, tx.Commit(ctx)
}

// TouchPasskey records a successful use: the new signature counter, the
// backup state (a passkey may start syncing later) and the time.
func (s *Store) TouchPasskey(ctx context.Context, userID int64, c *webauthn.Credential) error {
	_, err := s.DB.Exec(ctx,
		`UPDATE webauthn_credentials SET sign_count = $3, backup_state = $4, last_used_at = now()
		 WHERE user_id = $1 AND credential_id = $2`,
		userID, c.ID, int64(c.Authenticator.SignCount), c.Flags.BackupState)
	return err
}

// PasskeyInfo is a passkey as the profile lists it.
type PasskeyInfo struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
	// Synced: a passkey kept in a cloud keychain (iCloud, Google…), usable
	// from the user's other devices; false for a hardware key.
	Synced bool `json:"synced"`
}

func (s *Store) ListPasskeys(ctx context.Context, userID int64) ([]PasskeyInfo, error) {
	rows, err := s.DB.Query(ctx,
		`SELECT id, name, created_at, last_used_at, backup_state FROM webauthn_credentials WHERE user_id = $1 ORDER BY created_at`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (PasskeyInfo, error) {
		var p PasskeyInfo
		err := r.Scan(&p.ID, &p.Name, &p.CreatedAt, &p.LastUsedAt, &p.Synced)
		return p, err
	})
}

// ErrPasskeyNotFound covers another user's passkey too.
var ErrPasskeyNotFound = errors.New("mfa: passkey not found")

func (s *Store) RenamePasskey(ctx context.Context, userID, id int64, name string) error {
	tag, err := s.DB.Exec(ctx, `UPDATE webauthn_credentials SET name = $3 WHERE id = $2 AND user_id = $1`, userID, id, cleanName(name))
	if err == nil && tag.RowsAffected() != 1 {
		return ErrPasskeyNotFound
	}
	return err
}

// DeletePasskey removes one passkey. The recovery codes go too if it was the
// user's last factor.
func (s *Store) DeletePasskey(ctx context.Context, userID, id int64, keepOne bool) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockForEnrollment(ctx, tx, userID, false); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM webauthn_credentials WHERE id = $2 AND user_id = $1`, userID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrPasskeyNotFound
	}
	if err := checkKeepOne(ctx, tx, userID, keepOne); err != nil {
		return err
	}
	if err := dropCodesIfNoFactor(ctx, tx, userID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ShortID is what the audit log keeps of a credential id: enough to tell
// passkeys apart, not the identifier itself.
func ShortID(id []byte) string {
	h := hex.EncodeToString(id)
	if len(h) > 12 {
		h = h[:12]
	}
	return h
}

func cleanName(name string) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 0x20 {
			return -1
		}
		return r
	}, name))
	if name == "" {
		name = "Passkey"
	}
	if r := []rune(name); len(r) > 60 {
		name = string(r[:60])
	}
	return name
}

// Origin renders scheme://host[:port] the way a browser sends it: lower
// case, the scheme's default port left out.
func Origin(scheme, host string) string {
	scheme, host = strings.ToLower(scheme), strings.ToLower(host)
	if h, port, err := net.SplitHostPort(host); err == nil && ((scheme == "https" && port == "443") || (scheme == "http" && port == "80")) {
		host = h
		// An IPv6 literal keeps its brackets, as browsers write it.
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
	}
	return scheme + "://" + host
}
