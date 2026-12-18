package api

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bayplan/bayplan/internal/audit"
	"github.com/bayplan/bayplan/internal/ldap"
	"github.com/bayplan/bayplan/internal/rbac"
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
}

func (g *IdentityGuard) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

// Check is session.Manager.TokenGuard.
func (g *IdentityGuard) Check(ctx context.Context, userID int64) error {
	var (
		source, username string
		subject          *string
		checked          *time.Time
	)
	if err := g.DB.QueryRow(ctx, `SELECT source, username, sso_subject, identity_checked_at FROM users WHERE id = $1`, userID).Scan(&source, &username, &subject, &checked); err != nil {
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
		if checked != nil && now.Sub(*checked) < ldapRecheck {
			return nil
		}
		_, err, _ := g.flight.Do(strconv.FormatInt(userID, 10), func() (any, error) {
			return nil, g.recheckLDAP(ctx, userID, username, subject, checked, now)
		})
		return err
	default:
		return nil
	}
}

func (g *IdentityGuard) recheckLDAP(ctx context.Context, userID int64, username string, subject *string, checked *time.Time, now time.Time) error {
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
		return errIdentityStale
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ident, err := ldap.Lookup(ctx, cfg, *subject, username)
	switch {
	case errors.Is(err, ldap.ErrGone):
		g.refuse(ctx, userID, "directory account gone or disabled")
		return errIdentityStale
	case err != nil:
		if checked != nil && now.Sub(*checked) < ldapGrace {
			g.Logger.Warn("api token: directory unreachable, within grace", "user", userID, "error", err)
			return nil
		}
		g.refuse(ctx, userID, "directory unreachable for more than 24 hours")
		return errIdentityStale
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
		return errIdentityStale
	}
	_, err = g.DB.Exec(ctx, `UPDATE users SET identity_checked_at = $2 WHERE id = $1`, userID, now)
	return err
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
