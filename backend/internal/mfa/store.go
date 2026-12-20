package mfa

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bayplan/bayplan/internal/crypto"
)

// ErrInvalidCode is a wrong, expired, replayed or already used code.
var ErrInvalidCode = errors.New("mfa: invalid code")

// ErrNotEnrolled is a check against a user without the factor asked for.
var ErrNotEnrolled = errors.New("mfa: not enrolled")

// ErrAlreadyEnrolled is an enrollment that would replace or bypass a factor
// the user already has.
var ErrAlreadyEnrolled = errors.New("mfa: already enrolled")

// secretContext prefixes the sealed TOTP key: the keyring seals other values
// too, and nothing else must ever decrypt into a usable TOTP key.
const secretContext = "bayplan-totp-v1\x00"

// Store keeps the second factors: TOTP keys (users.totp_secret_encrypted,
// sealed with the keyring and covered by `bayplan reencrypt`), passkeys
// (webauthn_credentials, public keys, see webauthn.go) and the recovery
// codes, which belong to the user and not to one factor.
type Store struct {
	DB      *pgxpool.Pool
	Keyring *crypto.Keyring
}

// Methods a check can succeed with, for the audit log.
const (
	MethodTOTP     = "totp"
	MethodRecovery = "recovery"
	MethodPasskey  = "passkey"
)

// Factors is what a user has set up.
type Factors struct {
	TOTP     bool
	Passkeys int
}

// Any says whether the user has a second factor at all.
func (f Factors) Any() bool { return f.TOTP || f.Passkeys > 0 }

// Methods lists them for the UI, passkey first (the preferred one).
func (f Factors) Methods() []string {
	out := []string{}
	if f.Passkeys > 0 {
		out = append(out, MethodPasskey)
	}
	if f.TOTP {
		out = append(out, MethodTOTP)
	}
	return out
}

const factorsQuery = `SELECT totp_enabled_at IS NOT NULL,
	        (SELECT count(*) FROM webauthn_credentials WHERE user_id = $1)
	   FROM users WHERE id = $1`

// Factors reads what the user has set up.
func (s *Store) Factors(ctx context.Context, userID int64) (Factors, error) {
	var f Factors
	err := s.DB.QueryRow(ctx, factorsQuery, userID).Scan(&f.TOTP, &f.Passkeys)
	return f, err
}

// Enabled says whether the user has any second factor.
func (s *Store) Enabled(ctx context.Context, userID int64) (bool, error) {
	f, err := s.Factors(ctx, userID)
	return f.Any(), err
}

// RemainingRecoveryCodes counts the unused codes.
func (s *Store) RemainingRecoveryCodes(ctx context.Context, userID int64) (int, error) {
	var n int
	err := s.DB.QueryRow(ctx, `SELECT count(*) FROM totp_recovery_codes WHERE user_id = $1 AND used_at IS NULL`, userID).Scan(&n)
	return n, err
}

// Enable stores the key the user just proved they hold (step is the one
// their code matched, so it cannot be replayed at the next sign-in). It only
// enrolls a user WITHOUT a TOTP key: an enrollment challenge issued before the
// user turned TOTP on elsewhere (or a second setup dialog) must not replace
// the factor they have, which would hand it to whoever holds that challenge.
// ErrAlreadyEnrolled otherwise; the check and the write are one statement.
// With onlyIfNone, it also refuses when the user has a passkey: that is the
// sign-in enrollment, which is only for users with no factor at all.
// Recovery codes are issued with the user's FIRST factor and returned; nil
// when the user already had them.
func (s *Store) Enable(ctx context.Context, userID int64, secret []byte, step int64, onlyIfNone bool) ([]string, error) {
	keyID, ct, err := s.Keyring.Encrypt(append([]byte(secretContext), secret...))
	if err != nil {
		return nil, err
	}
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
	tag, err := tx.Exec(ctx,
		`UPDATE users SET totp_secret_encrypted = $2, totp_key_id = $3, totp_enabled_at = now(), totp_last_step = $4, updated_at = now()
		 WHERE id = $1 AND totp_enabled_at IS NULL`,
		userID, ct, string(keyID), step)
	if err != nil {
		return nil, fmt.Errorf("mfa: enable: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return nil, ErrAlreadyEnrolled
	}
	codes, err = firstFactorCodes(ctx, tx, userID, codes)
	if err != nil {
		return nil, err
	}
	return codes, tx.Commit(ctx)
}

// lockForEnrollment takes the user's row lock, so two enrollments cannot
// interleave, and with onlyIfNone refuses a user who already has a factor.
func lockForEnrollment(ctx context.Context, tx pgx.Tx, userID int64, onlyIfNone bool) error {
	var f Factors
	if err := tx.QueryRow(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, userID).Scan(new(int)); err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, factorsQuery, userID).Scan(&f.TOTP, &f.Passkeys); err != nil {
		return err
	}
	if onlyIfNone && f.Any() {
		return ErrAlreadyEnrolled
	}
	return nil
}

// firstFactorCodes stores codes when the user has no recovery codes yet and
// returns them; otherwise it keeps the existing set and returns nil.
func firstFactorCodes(ctx context.Context, tx pgx.Tx, userID int64, codes []string) ([]string, error) {
	var have bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM totp_recovery_codes WHERE user_id = $1)`, userID).Scan(&have); err != nil {
		return nil, err
	}
	if have {
		return nil, nil
	}
	if err := replaceRecoveryCodes(ctx, tx, userID, codes); err != nil {
		return nil, err
	}
	return codes, nil
}

// DisableTOTP removes the TOTP key. The recovery codes go too only when no
// passkey remains: they belong to the user's second factor as a whole.
func (s *Store) DisableTOTP(ctx context.Context, userID int64, keepOne bool) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockForEnrollment(ctx, tx, userID, false); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE users SET totp_secret_encrypted = NULL, totp_key_id = NULL, totp_enabled_at = NULL, totp_last_step = 0, updated_at = now() WHERE id = $1`,
		userID); err != nil {
		return fmt.Errorf("mfa: disable: %w", err)
	}
	if err := checkKeepOne(ctx, tx, userID, keepOne); err != nil {
		return err
	}
	if err := dropCodesIfNoFactor(ctx, tx, userID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ErrLastFactor: the change would leave no factor while the policy requires one.
var ErrLastFactor = errors.New("mfa: the last factor cannot be removed while two-step verification is required")

// checkKeepOne, inside a transaction that locked the user row, refuses a
// removal that left no factor: two removals racing each other both pass the
// handler's earlier check, but not this one.
func checkKeepOne(ctx context.Context, tx pgx.Tx, userID int64, keepOne bool) error {
	if !keepOne {
		return nil
	}
	var f Factors
	if err := tx.QueryRow(ctx, factorsQuery, userID).Scan(&f.TOTP, &f.Passkeys); err != nil {
		return err
	}
	if !f.Any() {
		return ErrLastFactor
	}
	return nil
}

func dropCodesIfNoFactor(ctx context.Context, tx pgx.Tx, userID int64) error {
	_, err := tx.Exec(ctx,
		`DELETE FROM totp_recovery_codes WHERE user_id = $1
		   AND NOT EXISTS (SELECT 1 FROM users WHERE id = $1 AND totp_enabled_at IS NOT NULL)
		   AND NOT EXISTS (SELECT 1 FROM webauthn_credentials WHERE user_id = $1)`, userID)
	if err != nil {
		return fmt.Errorf("mfa: recovery codes: %w", err)
	}
	return nil
}

// Reset removes every second factor of the user: TOTP, passkeys and recovery
// codes. The admin reset and `bayplan reset-mfa`.
func (s *Store) Reset(ctx context.Context, userID int64) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx,
		`UPDATE users SET totp_secret_encrypted = NULL, totp_key_id = NULL, totp_enabled_at = NULL, totp_last_step = 0, updated_at = now() WHERE id = $1`,
		userID); err != nil {
		return fmt.Errorf("mfa: reset: %w", err)
	}
	for _, q := range []string{
		`DELETE FROM webauthn_credentials WHERE user_id = $1`,
		`DELETE FROM totp_recovery_codes WHERE user_id = $1`,
	} {
		if _, err := tx.Exec(ctx, q, userID); err != nil {
			return fmt.Errorf("mfa: reset: %w", err)
		}
	}
	return tx.Commit(ctx)
}

// RegenerateRecoveryCodes replaces the user's recovery codes.
func (s *Store) RegenerateRecoveryCodes(ctx context.Context, userID int64) ([]string, error) {
	codes, err := GenerateRecoveryCodes()
	if err != nil {
		return nil, err
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := replaceRecoveryCodes(ctx, tx, userID, codes); err != nil {
		return nil, err
	}
	return codes, tx.Commit(ctx)
}

func replaceRecoveryCodes(ctx context.Context, tx pgx.Tx, userID int64, codes []string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM totp_recovery_codes WHERE user_id = $1`, userID); err != nil {
		return fmt.Errorf("mfa: recovery codes: %w", err)
	}
	for _, c := range codes {
		if _, err := tx.Exec(ctx, `INSERT INTO totp_recovery_codes (user_id, code_hash) VALUES ($1, $2)`, userID, HashRecoveryCode(c)); err != nil {
			return fmt.Errorf("mfa: recovery codes: %w", err)
		}
	}
	return nil
}

// Check verifies a TOTP code or a recovery code (told apart by length) and
// consumes it: the matched step is recorded, or the recovery code marked
// used, in the same transaction that read it with FOR UPDATE, so two
// requests racing with the same code cannot both succeed.
func (s *Store) Check(ctx context.Context, userID int64, input string, now time.Time) (string, error) {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		ct       []byte
		keyID    *string
		lastStep int64
		totpOn   bool
	)
	err = tx.QueryRow(ctx,
		`SELECT totp_secret_encrypted, totp_key_id, totp_last_step, totp_enabled_at IS NOT NULL FROM users WHERE id = $1 FOR UPDATE`,
		userID).Scan(&ct, &keyID, &lastStep, &totpOn)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotEnrolled
	}
	if err != nil {
		return "", err
	}

	if LooksLikeRecoveryCode(input) {
		tag, err := tx.Exec(ctx,
			`UPDATE totp_recovery_codes SET used_at = now() WHERE user_id = $1 AND code_hash = $2 AND used_at IS NULL`,
			userID, HashRecoveryCode(input))
		if err != nil {
			return "", err
		}
		if tag.RowsAffected() != 1 {
			return "", ErrInvalidCode
		}
		return MethodRecovery, tx.Commit(ctx)
	}

	if !totpOn || keyID == nil {
		// A recovery code above works for passkey-only users too; a
		// six-digit code needs TOTP.
		var f Factors
		if err := tx.QueryRow(ctx, factorsQuery, userID).Scan(&f.TOTP, &f.Passkeys); err == nil && f.Any() {
			return "", ErrInvalidCode
		}
		return "", ErrNotEnrolled
	}
	secret, err := s.open(*keyID, ct)
	if err != nil {
		return "", err
	}
	step, ok := Verify(secret, input, now, lastStep)
	if !ok {
		return "", ErrInvalidCode
	}
	if _, err := tx.Exec(ctx, `UPDATE users SET totp_last_step = $2 WHERE id = $1`, userID, step); err != nil {
		return "", err
	}
	return MethodTOTP, tx.Commit(ctx)
}

func (s *Store) open(keyID string, ct []byte) ([]byte, error) {
	raw, err := s.Keyring.Decrypt(crypto.KeyID(keyID), ct)
	if err != nil {
		return nil, fmt.Errorf("mfa: decrypt key: %w", err)
	}
	secret, ok := bytes.CutPrefix(raw, []byte(secretContext))
	if !ok {
		return nil, errors.New("mfa: stored key has no TOTP context")
	}
	return secret, nil
}
