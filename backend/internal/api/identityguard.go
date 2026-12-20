package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bayplan/bayplan/internal/audit"
	"github.com/bayplan/bayplan/internal/ldap"
	"github.com/bayplan/bayplan/internal/rbac"
	"github.com/bayplan/bayplan/internal/session"
)

// API tokens of directory and SSO users. An interactive sign-in asks the
// identity source every time; a token never does, so on its own a token
// would outlive the user's removal from the directory or from their groups.
// IdentityGuard closes that gap:
//   - LDAP: every ldapRecheck the directory is asked again (service account,
//     by the stable id). An entry that is gone, disabled (AD) or locked
//     (OpenLDAP) refuses the token; otherwise the group roles are re-synced,
//     so leaving a group takes its role away from the token too. While the
//     directory cannot be reached, tokens keep working for ldapGrace after
//     the last successful check, then stop.
//   - OIDC: the provider cannot be asked without the user, so a token only
//     works within oidcMaxAge of their last interactive sign-in.
const (
	ldapRecheck = 15 * time.Minute
	ldapGrace   = 24 * time.Hour
	oidcMaxAge  = 30 * 24 * time.Hour
)

var errIdentityStale = errors.New("the identity source no longer vouches for this user")

// errDirectoryRefused: the directory itself said no (entry gone, disabled or
// filtered out). Only this is remembered (denied): a refusal for a passing
// reason (settings briefly unreadable, no role yet) is asked again next time.
var errDirectoryRefused = fmt.Errorf("%w: refused by the directory", errIdentityStale)

// errNoRole and errLDAPInactive are remembered too, but only while their
// cause holds: a role granted (by hand, or a new LDAP group mapping) or LDAP
// coming back ends them at once (stillDenied).
var (
	errNoRole       = fmt.Errorf("%w: no role", errIdentityStale)
	errLDAPInactive = fmt.Errorf("%w: LDAP login is not active", errIdentityStale)
	// errDirectoryDown: unreachable past the grace period. Remembered like a
	// refusal, so an outage does not cost each request a connect timeout.
	errDirectoryDown = fmt.Errorf("%w: directory unreachable past the grace period", errIdentityStale)
)

// noRoleError is errNoRole with the highest group mapping id visible when
// the roles were read: a mapping with a higher id lifts the refusal.
type noRoleError struct{ maxMapping int64 }

func (e *noRoleError) Error() string { return errNoRole.Error() }
func (e *noRoleError) Unwrap() error { return errNoRole }

type denial struct {
	at time.Time // app clock: compared with identity_checked_at (also app clock)
	// maxMapping: the highest group_role_mappings id visible when the roles
	// were read. A mapping committed later has a higher id even if its
	// transaction started earlier (created_at would not tell).
	maxMapping int64
	cause      error
}

type IdentityGuard struct {
	DB     *pgxpool.Pool
	Logger *slog.Logger
	LDAP   *ldap.Manager
	now    func() time.Time

	// One directory lookup per user at a time: a script firing a burst of
	// requests when the check is due must not open a connection for each.
	flight singleflight.Group
	// refused remembers when a refusal was last audited per user, so a
	// script retrying a dead token does not flood the audit log.
	refused sync.Map
	// failed remembers the last directory check that could not reach the
	// directory: within the grace period, requests do not try again for
	// ldapRecheck, so an outage does not add a connect timeout to each one.
	failed sync.Map
	// denied remembers when the directory last refused a user: for
	// ldapRecheck their tokens are refused without asking it again, so a
	// script hammering a dead token does not load the domain controllers.
	// A later interactive sign-in (identity_checked_at after it) lifts it.
	denied sync.Map
}

type ldapStep int

const (
	ldapAllow    ldapStep = iota // recently vouched for, or within grace after a failed check
	ldapDeny                     // recently refused by the directory
	ldapRecheckN                 // ask the directory now
)

// ldapDecision is what Check does for an LDAP user without asking anything:
// checked is identity_checked_at, failedAt the last unreachable-directory
// check, deniedAt the last refusal (zero when none).
func ldapDecision(now time.Time, checked *time.Time, failedAt, deniedAt time.Time) ldapStep {
	if !deniedAt.IsZero() && now.Sub(deniedAt) < ldapRecheck && (checked == nil || !checked.After(deniedAt)) {
		return ldapDeny
	}
	if checked != nil && now.Sub(*checked) < ldapRecheck {
		return ldapAllow
	}
	if !failedAt.IsZero() && now.Sub(failedAt) < ldapRecheck && checked != nil && now.Sub(*checked) < ldapGrace {
		return ldapAllow
	}
	return ldapRecheckN
}

func loadTime(m *sync.Map, userID int64) time.Time {
	if v, ok := m.Load(userID); ok {
		return v.(time.Time)
	}
	return time.Time{}
}

func (g *IdentityGuard) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

// Check is session.Manager.TokenGuard: a refusal comes back as
// session.ErrTokenNotFound (401); any other error is a server failure (500),
// so a database hiccup does not make a valid token look revoked.
func (g *IdentityGuard) Check(ctx context.Context, userID int64) error {
	err := g.check(ctx, userID)
	if errors.Is(err, errIdentityStale) {
		return fmt.Errorf("%w: %v", session.ErrTokenNotFound, err)
	}
	return err
}

func (g *IdentityGuard) check(ctx context.Context, userID int64) error {
	var (
		source  string
		subject *string
		checked *time.Time
	)
	if err := g.DB.QueryRow(ctx, `SELECT source, sso_subject, identity_checked_at FROM users WHERE id = $1`, userID).Scan(&source, &subject, &checked); errors.Is(err, pgx.ErrNoRows) {
		return errIdentityStale // deleted since the token was read
	} else if err != nil {
		return err
	}
	now := g.clock()
	switch source {
	case "oidc":
		if checked == nil || now.Sub(*checked) > oidcMaxAge {
			g.refuse(ctx, userID, "no interactive sign-in within the last 30 days")
			return errIdentityStale
		}
		return nil
	case "ldap":
		var deniedAt time.Time
		if v, ok := g.denied.Load(userID); ok {
			d := v.(denial)
			still, err := g.stillDenied(ctx, userID, d)
			if err != nil {
				return err
			}
			if still {
				deniedAt = d.at
			}
		}
		switch ldapDecision(now, checked, loadTime(&g.failed, userID), deniedAt) {
		case ldapAllow:
			return nil
		case ldapDeny:
			return errIdentityStale
		}
		_, err, _ := g.flight.Do(strconv.FormatInt(userID, 10), func() (any, error) {
			// Detached from the request that happened to start it: its
			// cancellation must not fail the requests waiting on the result.
			err := g.recheckLDAP(context.WithoutCancel(ctx), userID, subject, checked, now)
			if errors.Is(err, errDirectoryRefused) || errors.Is(err, errNoRole) || errors.Is(err, errLDAPInactive) || errors.Is(err, errDirectoryDown) {
				d := denial{at: now, cause: err}
				// "No role" is lifted by a mapping committed after the roles
				// were read: one with an id above noRoleError's cutoff.
				var nr *noRoleError
				if errors.As(err, &nr) {
					d.maxMapping = nr.maxMapping
				}
				g.denied.Store(userID, d)
			} else if err == nil {
				g.denied.Delete(userID)
			}
			return nil, err
		})
		return err
	default:
		return nil
	}
}

func (g *IdentityGuard) recheckLDAP(ctx context.Context, userID int64, subject *string, checked *time.Time, now time.Time) error {
	var (
		cfg ldap.Config
		ok  bool
	)
	if g.LDAP != nil {
		cfg, ok = g.LDAP.Current()
	}
	if !ok || subject == nil {
		// LDAP turned off: nothing can vouch for the user any more.
		g.refuse(ctx, userID, "LDAP login is not active")
		return errLDAPInactive
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// The lookup alone is bounded: the audit and DB writes after it must not
	// fail because the lookup used up its time.
	ident, err := ldap.Lookup(lookupCtx, cfg, *subject)
	switch {
	case errors.Is(err, ldap.ErrGone):
		g.refuse(ctx, userID, "directory account gone or disabled")
		// The last good check no longer counts: an outage right after a
		// refusal must not hand the tokens back through the grace period.
		if _, uerr := g.DB.Exec(ctx, `UPDATE users SET identity_checked_at = NULL WHERE id = $1`, userID); uerr != nil {
			g.Logger.Warn("api token: failed to clear the identity check", "user", userID, "error", uerr)
		}
		return errDirectoryRefused
	case err != nil:
		if checked != nil && now.Sub(*checked) < ldapGrace {
			g.Logger.Warn("api token: directory unreachable, within grace", "user", userID, "error", err)
			g.failed.Store(userID, now)
			return nil
		}
		g.refuse(ctx, userID, "directory unreachable for more than 24 hours")
		return errDirectoryDown
	}
	g.failed.Delete(userID)
	// The newest mapping visible before the groups are mapped: one with a
	// higher id lifts a "no role" refusal (stillDenied).
	var maxMapping int64
	if err := g.DB.QueryRow(ctx, `SELECT COALESCE(max(id), 0) FROM group_role_mappings`).Scan(&maxMapping); err != nil {
		return err
	}
	grants, err := rbac.GrantsFromGroups(ctx, g.DB, "ldap", ident.Groups)
	if err != nil {
		return err
	}
	if _, err := rbac.SyncSSORoleAssignments(ctx, g.DB, userID, grants); err != nil {
		return err
	}
	// Same end as a sign-in: without any role (by group or by hand) the
	// token is refused, not just left with nothing to do.
	hasAny, err := rbac.HasAnyAssignment(ctx, g.DB, userID)
	if err != nil {
		return err
	}
	if !hasAny {
		g.refuse(ctx, userID, "no mapped group and no assigned role")
		return &noRoleError{maxMapping: maxMapping}
	}
	_, err = g.DB.Exec(ctx, `UPDATE users SET identity_checked_at = $2 WHERE id = $1`, userID, now)
	return err
}

// stillDenied says whether a remembered refusal still holds without asking
// the directory: a directory refusal does (for ldapRecheck); "LDAP not
// active" only while it is not; "no role" only while the user has no role
// and no LDAP group mapping was added since (one cheap query).
func (g *IdentityGuard) stillDenied(ctx context.Context, userID int64, d denial) (bool, error) {
	switch {
	case errors.Is(d.cause, errLDAPInactive):
		if g.LDAP == nil {
			return true, nil
		}
		_, active := g.LDAP.Current()
		return !active, nil
	case errors.Is(d.cause, errNoRole):
		var changed bool
		err := g.DB.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM role_assignments WHERE user_id = $1)
			     OR EXISTS (SELECT 1 FROM group_role_mappings WHERE provider = 'ldap' AND id > $2)`,
			userID, d.maxMapping).Scan(&changed)
		return !changed, err
	default:
		return true, nil
	}
}

func (g *IdentityGuard) refuse(ctx context.Context, userID int64, reason string) {
	now := g.clock()
	if last, ok := g.refused.Load(userID); ok && now.Sub(last.(time.Time)) < 10*time.Minute {
		return
	}
	g.refused.Store(userID, now)
	audit.Log(ctx, g.DB, g.Logger, audit.Entry{
		UserID: &userID, Action: "token.refused", Result: audit.ResultDenied,
		Detail: map[string]any{"reason": reason},
	})
}
