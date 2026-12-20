package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bayplan/bayplan/internal/audit"
	"github.com/bayplan/bayplan/internal/auth"
	"github.com/bayplan/bayplan/internal/rbac"
)

// externalIdentity is a user vouched for by an identity source other than
// Bayplan's own passwords: an OIDC provider or an LDAP directory. Both end the
// same way (completeExternalLogin), so a role, a disabled flag or the
// last-admin guard can never behave differently depending on how the user
// signed in.
type externalIdentity struct {
	Source   string // users.source and group_role_mappings.provider: "oidc" or "ldap"
	Subject  string // stable id, unique across sources (LDAP ones carry "ldap:")
	Username string
	Name     string
	Email    string
	Groups   []string
	// Picture is the OIDC picture URL; the server fetches it (syncIdPPicture).
	Picture string
	// Photo is the directory photo (LDAP); with SyncPhoto the stored
	// directory photo follows it, removed when it is empty.
	Photo     []byte
	SyncPhoto bool
	// DNSubject, for LDAP, is the "ldap:dn:" subject of the same entry: a
	// user keyed on it (the entry lacked the ID attribute when they first
	// signed in) is re-keyed to Subject instead of becoming a second user.
	DNSubject string
}

// externalLoginError is a refused login: Reason is the code the UI maps to a
// message (/login?error=… for OIDC, the JSON body for LDAP), Msg and Err go
// to the log.
type externalLoginError struct {
	Reason string
	Msg    string
	Err    error
}

// completeExternalLogin materializes the user and their roles. The user row
// is created first and the role resolved AFTERWARDS: a user may hold a role by
// group (group_role_mappings) or assigned by hand by an admin
// (role_assignments), and the latter requires the users row to exist. That
// way a source that does not emit groups (Google) is still usable: the admin
// grants the role after the first login attempt. Every refusal is audited
// here as login.<source>.
func completeExternalLogin(ctx context.Context, db *pgxpool.Pool, logger *slog.Logger, ip string, id externalIdentity) (int64, *externalLoginError) {
	action := "login." + id.Source

	// Same rule as a local username: the name is outside input, and it ends
	// up in the Impersonate-User header, the logs and the audit CSV.
	if err := auth.ValidateUsername(id.Username); err != nil {
		audit.Log(ctx, db, logger, audit.Entry{
			IP: ip, Action: action, Result: audit.ResultFailure,
			Detail: map[string]any{"subject": id.Subject, "reason": "invalid username"},
		})
		return 0, &externalLoginError{Reason: "invalid_username", Msg: "the username from the identity source is empty, too long or has control characters"}
	}

	if id.DNSubject != "" && id.DNSubject != id.Subject {
		if _, err := db.Exec(ctx,
			`UPDATE users SET sso_subject = $1, updated_at = now()
			 WHERE source = 'ldap' AND sso_subject = $2
			   AND NOT EXISTS (SELECT 1 FROM users WHERE sso_subject = $1)`,
			id.Subject, id.DNSubject); err != nil {
			return 0, &externalLoginError{Reason: "sso_failed", Msg: "failed re-keying the user", Err: err}
		}
	}
	userID, disabled, err := upsertExternalUser(ctx, db, id)
	if err != nil {
		if errors.Is(err, errUsernameConflict) {
			audit.Log(ctx, db, logger, audit.Entry{
				IP: ip, Action: action, Result: audit.ResultFailure,
				Detail: map[string]any{"subject": id.Subject, "username": id.Username},
			})
			return 0, &externalLoginError{Reason: "username_conflict", Msg: "the username is already taken by another user (local, or from another source or subject)", Err: err}
		}
		return 0, &externalLoginError{Reason: "sso_failed", Msg: "failed creating/updating user", Err: err}
	}
	if disabled {
		audit.Log(ctx, db, logger, audit.Entry{
			UserID: &userID, IP: ip, Action: action, Result: audit.ResultDenied,
			Detail: map[string]any{"reason": "account disabled"},
		})
		return 0, &externalLoginError{Reason: "account_disabled", Msg: "user disabled"}
	}

	// The user's 'sso' assignments are replaced with what their groups map to
	// TODAY, also when that is nothing: leaving the group has to take the role
	// away. Manual assignments are not touched (rbac.SyncSSORoleAssignments).
	grants, err := rbac.GrantsFromGroups(ctx, db, id.Source, id.Groups)
	if err != nil {
		return 0, &externalLoginError{Reason: "sso_failed", Msg: "failed querying group_role_mappings", Err: err}
	}
	keptLastAdmin, err := rbac.SyncSSORoleAssignments(ctx, db, userID, grants)
	if err != nil {
		return 0, &externalLoginError{Reason: "sso_failed", Msg: "failed syncing resolved roles", Err: err}
	}
	if keptLastAdmin {
		// The login goes ahead with the admin role their groups no longer
		// give, because they are the last global admin: it has to be left in
		// the audit log.
		audit.Log(ctx, db, logger, audit.Entry{
			UserID: &userID, IP: ip, Action: "rbac.sync", Result: audit.ResultDenied,
			Detail: map[string]any{"reason": "last_admin", "appliedRole": string(rbac.RoleAdmin), "grants": len(grants)},
		})
	}
	// With no mapped group the login is still fine if an admin granted a
	// role by hand, or a cluster-scoped mapping exists.
	hasAny, err := rbac.HasAnyAssignment(ctx, db, userID)
	if err != nil {
		return 0, &externalLoginError{Reason: "sso_failed", Msg: "failed querying assignments", Err: err}
	}
	if !hasAny {
		audit.Log(ctx, db, logger, audit.Entry{
			UserID: &userID, IP: ip, Action: action, Result: audit.ResultDenied,
			Detail: map[string]any{"subject": id.Subject, "reason": "no mapped group and no assigned role"},
		})
		return 0, &externalLoginError{Reason: "no_role_mapped", Msg: "none of the user's groups maps to a role and there is no manual assignment"}
	}
	// The identity source just vouched for the user: their API tokens stay
	// valid from here (identityguard.go).
	// The app's clock, like the token guard's: it compares this time with
	// refusals it timed itself (identityguard.go).
	if _, err := db.Exec(ctx, `UPDATE users SET identity_checked_at = $2 WHERE id = $1`, userID, time.Now()); err != nil {
		logger.Warn("login: failed to record the identity check", "error", err)
	}
	// Photos only once the sign-in is accepted: a refused account must not
	// make the server fetch or store anything.
	if id.SyncPhoto {
		// A broken directory photo must not block the sign-in. With no
		// photo attribute configured Photo is nil, which removes a
		// directory photo stored while one was.
		if err := syncDirectoryAvatar(ctx, db, userID, id.Photo, ""); err != nil {
			logger.Warn("login: directory photo ignored", "user", id.Username, "error", err)
		}
	}
	if id.Source == "oidc" {
		// Fetched in the background: a slow photo host must not delay the
		// sign-in, and the photo shows from the next page load.
		go syncIdPPicture(context.WithoutCancel(ctx), db, logger, userID, id.Picture)
	}
	return userID, nil
}

var errUsernameConflict = errors.New("username already in use by another user")

// upsertExternalUser creates the user on their first login or updates them on
// later ones, indexed by sso_subject (never by email or username, which can
// change). Returns errUsernameConflict if the username collides with an
// existing user of another origin (e.g. a local one with the same name). Name
// and email are refreshed on EVERY login: the identity source is the source
// of truth for these users (which is why PATCH /api/auth/profile rejects
// them). They are stored as NULL when the source does not carry them.
func upsertExternalUser(ctx context.Context, pool *pgxpool.Pool, id externalIdentity) (userID int64, disabled bool, err error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("%s: user upsert failed: %w", id.Source, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The unique index is case-sensitive; names are not, to the people and
	// directories using them: "Ana" from a directory must not become a
	// second account next to another user "ana". The check and the insert
	// run under a lock on the lower-cased name, so two creations racing
	// cannot both pass it (lockUsername).
	if err := lockUsername(ctx, tx, id.Username); err != nil {
		return 0, false, fmt.Errorf("%s: user upsert failed: %w", id.Source, err)
	}
	var clash bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM users WHERE lower(username) = lower($1) AND sso_subject IS DISTINCT FROM $2)
		    AND NOT EXISTS (SELECT 1 FROM users WHERE sso_subject = $2)`,
		id.Username, id.Subject).Scan(&clash); err != nil {
		return 0, false, fmt.Errorf("%s: user lookup failed: %w", id.Source, err)
	}
	if clash {
		return 0, false, fmt.Errorf("%w: %s", errUsernameConflict, id.Username)
	}
	err = tx.QueryRow(ctx,
		`INSERT INTO users (username, source, sso_subject, display_name, email)
		 VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''))
		 ON CONFLICT (sso_subject) DO UPDATE SET
		     updated_at = now(),
		     display_name = NULLIF($4, ''),
		     email = NULLIF($5, '')
		 WHERE users.source = EXCLUDED.source
		 RETURNING id, disabled`,
		id.Username, id.Source, id.Subject, id.Name, id.Email,
	).Scan(&userID, &disabled)
	// No row back: the subject belongs to a user of another source (an OIDC
	// subject that happens to start with "ldap:", say). Never take that
	// account over; report it like a username clash.
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, fmt.Errorf("%w: subject of a %s user taken by another source", errUsernameConflict, id.Source)
	}
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" { // unique_violation
			return 0, false, fmt.Errorf("%w: %s", errUsernameConflict, id.Username)
		}
		return 0, false, fmt.Errorf("%s: user upsert failed: %w", id.Source, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, false, fmt.Errorf("%s: user upsert failed: %w", id.Source, err)
	}
	return userID, disabled, nil
}

// lockUsername serializes, until the end of tx, the creations of users whose
// names are equal ignoring case: the case-insensitive uniqueness check is a
// read, and the index only enforces the exact spelling.
func lockUsername(ctx context.Context, tx pgx.Tx, username string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('bayplan:username:' || lower($1), 0))`, username)
	return err
}
