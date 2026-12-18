package ldap

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	goldap "github.com/go-ldap/ldap/v3"
)

// ErrGone: the user's entry is no longer in the directory, or the directory
// marks it disabled (Active Directory) or locked (OpenLDAP password policy).
var ErrGone = errors.New("ldap: directory account gone or disabled")

// Lookup checks a user who is not signing in interactively (an API token):
// it finds the entry by the stable id stored at their last sign-in, and only
// if it still matches the configured user filter (the same gate as the login:
// an admin who narrows the filter, to a group or to enabled accounts, cuts
// tokens off too). It returns the current identity and groups, or ErrGone.
// No password is involved, so it runs as the service account; ErrUnavailable
// when the directory cannot be asked.
func Lookup(ctx context.Context, cfg Config, subject string) (Identity, error) {
	conn, closeConn, err := dial(ctx, cfg.Settings)
	if err != nil {
		return Identity{}, err
	}
	defer closeConn()
	if err := serviceBind(conn, cfg); err != nil {
		return Identity{}, err
	}

	base, scope, filter, err := subjectQuery(cfg.Settings, subject)
	if err != nil {
		return Identity{}, err
	}
	attrs := []string{cfg.UsernameAttr, cfg.DisplayNameAttr, cfg.EmailAttr, cfg.UIDAttr, cfg.PhotoAttr, "userAccountControl", "pwdAccountLockedTime"}
	if cfg.GroupMode == GroupModeMemberOf && !cfg.NestedGroups {
		attrs = append(attrs, "memberOf")
	}
	req := goldap.NewSearchRequest(base, scope, goldap.NeverDerefAliases, 2, int(opTimeout/time.Second), false, filter, compact(attrs), nil)
	res, err := conn.Search(req)
	if goldap.IsErrorWithCode(err, goldap.LDAPResultNoSuchObject) {
		return Identity{}, ErrGone
	}
	if err != nil && !goldap.IsErrorWithCode(err, goldap.LDAPResultSizeLimitExceeded) {
		return Identity{}, fmt.Errorf("%w: lookup: %v", ErrUnavailable, err)
	}
	if res == nil || len(res.Entries) != 1 {
		return Identity{}, ErrGone
	}
	entry := res.Entries[0]
	if disabledEntry(entry) {
		return Identity{}, ErrGone
	}
	ident := identityFromEntry(cfg.Settings, entry, "")
	// The entry found must render to exactly the stored subject: any way
	// the search could reach a different entry ends here.
	if ident.Subject != subject {
		return Identity{}, ErrGone
	}
	groups, err := userGroups(conn, cfg, entry, ident.Username)
	if err != nil {
		return Identity{}, err
	}
	ident.Groups = groups
	return ident, nil
}

// subjectQuery turns a stored subject ("ldap:<uid>", "ldap:hex:<bytes>" or
// "ldap:dn:<dn>") back into a search, ANDed with the login's user filter.
// {username} becomes a presence match: the entry is found by its id, the
// name may have been renamed (or the filter may search mail), and the
// filter's other clauses (a group, enabled accounts) still have to hold.
// objectGUID and other binary ids are matched on their raw bytes.
func subjectQuery(s Settings, subject string) (base string, scope int, filter string, err error) {
	gate := strings.ReplaceAll(s.UserFilter, "{username}", "*")
	rest, ok := strings.CutPrefix(subject, "ldap:")
	if !ok || rest == "" {
		return "", 0, "", fmt.Errorf("ldap: not a directory subject: %q", subject)
	}
	if dn, ok := strings.CutPrefix(rest, "dn:"); ok {
		// Same reach as the login, which only searches under UserBaseDN:
		// narrowing the base also cuts off entries found by their DN.
		if !underBase(dn, s.UserBaseDN) {
			return "", 0, "", ErrGone
		}
		return dn, goldap.ScopeBaseObject, gate, nil
	}
	value := goldap.EscapeFilter(rest)
	var raw []byte
	switch {
	case strings.HasPrefix(rest, "hex:"):
		if raw, err = hex.DecodeString(strings.TrimPrefix(rest, "hex:")); err != nil {
			return "", 0, "", fmt.Errorf("ldap: bad binary id %q", rest)
		}
	case strings.EqualFold(s.UIDAttr, "objectGUID"):
		if raw, err = guidBytes(rest); err != nil {
			return "", 0, "", err
		}
	}
	if raw != nil {
		var b strings.Builder
		for _, c := range raw {
			fmt.Fprintf(&b, "\\%02x", c)
		}
		value = b.String()
	}
	return s.UserBaseDN, goldap.ScopeWholeSubtree, "(&(" + s.UIDAttr + "=" + value + ")" + gate + ")", nil
}

// underBase: dn is base or lies below it.
func underBase(dn, base string) bool {
	d, err := goldap.ParseDN(dn)
	if err != nil {
		return false
	}
	b, err := goldap.ParseDN(base)
	if err != nil {
		return false
	}
	return b.Equal(d) || b.AncestorOf(d)
}

// guidBytes reverses uidValue for objectGUID: the textual GUID back into
// Microsoft's mixed-endian 16 bytes.
func guidBytes(g string) ([]byte, error) {
	h, err := hex.DecodeString(strings.ReplaceAll(g, "-", ""))
	if err != nil || len(h) != 16 {
		return nil, fmt.Errorf("ldap: bad objectGUID %q", g)
	}
	return []byte{h[3], h[2], h[1], h[0], h[5], h[4], h[7], h[6], h[8], h[9], h[10], h[11], h[12], h[13], h[14], h[15]}, nil
}

// disabledEntry: Active Directory's ACCOUNTDISABLE bit, or an OpenLDAP
// password-policy lock.
func disabledEntry(e *goldap.Entry) bool {
	if v := e.GetAttributeValue("userAccountControl"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n&2 != 0 {
			return true
		}
	}
	return e.GetAttributeValue("pwdAccountLockedTime") != ""
}
