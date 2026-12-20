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

	entry, err := findBySubject(conn, cfg, subject)
	if err != nil {
		return Identity{}, err
	}
	ident := identityFromEntry(cfg.Settings, entry, "")
	groups, err := userGroups(conn, cfg, entry, ident.Username)
	if err != nil {
		return Identity{}, err
	}
	ident.Groups = groups
	return ident, nil
}

// VerifyPassword checks the password of the account whose stable id is
// subject: the entry is found by that id (not by a username, which may have
// been renamed or not be what the login filter searches) and bound to with
// its DN. ErrInvalidCredentials for a wrong password or an entry that is
// gone or disabled; ErrUnavailable when the directory cannot be asked.
func VerifyPassword(ctx context.Context, cfg Config, subject, password string, gate BindGate) error {
	if password == "" {
		return ErrInvalidCredentials
	}
	conn, closeConn, err := dial(ctx, cfg.Settings)
	if err != nil {
		return err
	}
	defer closeConn()
	if err := serviceBind(conn, cfg); err != nil {
		return err
	}
	entry, err := findBySubject(conn, cfg, subject)
	if errors.Is(err, ErrGone) {
		return ErrInvalidCredentials
	}
	if err != nil {
		return err
	}
	release := func(bool) {}
	if gate != nil {
		r, ok := gate(NormalizeDN(entry.DN))
		if !ok {
			return ErrRateLimited
		}
		release = r
	}
	if err := conn.Bind(entry.DN, password); err != nil {
		bad := goldap.IsErrorWithCode(err, goldap.LDAPResultInvalidCredentials)
		release(bad)
		if bad {
			return ErrInvalidCredentials
		}
		return fmt.Errorf("%w: bind: %v", ErrUnavailable, err)
	}
	release(false)
	return nil
}

// findBySubject finds the one enabled entry whose id renders to subject and
// that the login filter still accepts; ErrGone otherwise.
func findBySubject(conn *goldap.Conn, cfg Config, subject string) (*goldap.Entry, error) {
	base, scope, filter, err := subjectQuery(cfg.Settings, subject)
	if err != nil {
		return nil, err
	}
	attrs := []string{cfg.UsernameAttr, cfg.DisplayNameAttr, cfg.EmailAttr, cfg.UIDAttr, cfg.PhotoAttr, "userAccountControl", "pwdAccountLockedTime", "pwdPolicySubentry"}
	if cfg.GroupMode == GroupModeMemberOf && !cfg.NestedGroups {
		attrs = append(attrs, "memberOf")
	}
	req := goldap.NewSearchRequest(base, scope, goldap.NeverDerefAliases, 2, int(opTimeout/time.Second), false, filter, compact(attrs), nil)
	res, err := conn.Search(req)
	notFound := goldap.IsErrorWithCode(err, goldap.LDAPResultNoSuchObject)
	if err != nil && !notFound && !goldap.IsErrorWithCode(err, goldap.LDAPResultSizeLimitExceeded) {
		return nil, fmt.Errorf("%w: lookup: %v", ErrUnavailable, err)
	}
	if notFound || res == nil || len(res.Entries) == 0 {
		// "Not there" only counts once the user base itself can be read:
		// directories also answer noSuchObject (or nothing) when the service
		// account lost access to it or the OU is being moved, and that must
		// not cut off every token at once (it falls under the grace period).
		if err := baseReadable(conn, cfg.Settings); err != nil {
			return nil, err
		}
		return nil, ErrGone
	}
	if len(res.Entries) != 1 {
		return nil, ErrGone
	}
	entry := res.Entries[0]
	if disabledEntry(entry, policyLockout(conn), time.Now()) {
		return nil, ErrGone
	}
	// The entry found must be exactly the stored one: any way the search
	// could reach a different entry ends here. A DN subject is matched on
	// the DN (the entry may since have gained the ID attribute; the user is
	// re-keyed at their next sign-in).
	if dn, isDN := strings.CutPrefix(subject, "ldap:dn:"); isDN {
		if NormalizeDN(entry.DN) != dn {
			return nil, ErrGone
		}
	} else if identityFromEntry(cfg.Settings, entry, "").Subject != subject {
		return nil, ErrGone
	}
	return entry, nil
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
		return "", 0, "", fmt.Errorf("%w: not a directory subject: %q", ErrGone, subject)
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
			return "", 0, "", fmt.Errorf("%w: bad binary id %q", ErrGone, rest)
		}
	case strings.EqualFold(s.UIDAttr, "objectGUID"):
		// A subject stored under another uidAttr (the setting changed):
		// it cannot name an entry any more.
		if raw, err = guidBytes(rest); err != nil {
			return "", 0, "", fmt.Errorf("%w: %v", ErrGone, err)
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

// underBase: dn is base or lies below it. Case-insensitive: stored DN
// subjects are normalized to lower case, a configured base often is not
// (OU=Users,DC=Corp).
func underBase(dn, base string) bool {
	d, err := goldap.ParseDN(dn)
	if err != nil {
		return false
	}
	b, err := goldap.ParseDN(base)
	if err != nil {
		return false
	}
	return b.EqualFold(d) || b.AncestorOfFold(d)
}

// baseReadable says whether the service account can see anything under the
// user base (one entry is enough; an ACL may grant the children but not the
// base entry itself): ErrUnavailable when it cannot, so a lost permission
// is not taken for every user being gone.
func baseReadable(conn *goldap.Conn, s Settings) error {
	req := goldap.NewSearchRequest(s.UserBaseDN, goldap.ScopeWholeSubtree, goldap.NeverDerefAliases,
		1, int(opTimeout/time.Second), false, "(objectClass=*)", []string{"1.1"}, nil)
	res, err := conn.Search(req)
	if err != nil && !goldap.IsErrorWithCode(err, goldap.LDAPResultSizeLimitExceeded) {
		return fmt.Errorf("%w: user base not readable: %v", ErrUnavailable, err)
	}
	if res == nil || len(res.Entries) == 0 {
		return fmt.Errorf("%w: user base not readable", ErrUnavailable)
	}
	return nil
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

// lockoutDuration reads pwdLockoutDuration from a password policy entry;
// false when it cannot be read.
type lockoutDuration func(policyDN string) (time.Duration, bool)

// policyLockout reads the duration from the directory, as the service
// account.
func policyLockout(conn *goldap.Conn) lockoutDuration {
	return func(policyDN string) (time.Duration, bool) {
		req := goldap.NewSearchRequest(policyDN, goldap.ScopeBaseObject, goldap.NeverDerefAliases,
			1, int(opTimeout/time.Second), false, "(objectClass=*)", []string{"pwdLockoutDuration"}, nil)
		res, err := conn.Search(req)
		if err != nil || len(res.Entries) != 1 {
			return 0, false
		}
		v := res.Entries[0].GetAttributeValue("pwdLockoutDuration")
		if v == "" {
			// Not set means 0 in ppolicy: locked until an admin unlocks it.
			return 0, true
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return 0, false
		}
		return time.Duration(n) * time.Second, true
	}
}

// disabledEntry: Active Directory's ACCOUNTDISABLE bit, or an OpenLDAP
// password-policy lock still in effect. The lock time stays on the entry
// after a temporary lockout expires (until the next good bind), and anyone
// typing wrong passwords can cause one: only a lock that still holds, by
// the policy's pwdLockoutDuration (0 or unset = until an admin unlocks it),
// counts; with no readable policy, every lock counts.
func disabledEntry(e *goldap.Entry, duration lockoutDuration, now time.Time) bool {
	if v := e.GetAttributeValue("userAccountControl"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n&2 != 0 {
			return true
		}
	}
	locked := e.GetAttributeValue("pwdAccountLockedTime")
	switch {
	case locked == "":
		return false
	case locked == "000001010000Z": // administrative, permanent
		return true
	}
	at, ok := generalizedTime(locked)
	if !ok {
		return true
	}
	if policy := e.GetAttributeValue("pwdPolicySubentry"); policy != "" && duration != nil {
		if d, ok := duration(policy); ok {
			return d == 0 || now.Before(at.Add(d))
		}
	}
	// The policy cannot be read (or the default one applies): the lock
	// counts. Letting it lapse by a guess could hand a permanently locked
	// account its tokens back; the owner clears it with a good sign-in.
	return true
}

// generalizedTime parses an LDAP GeneralizedTime as OpenLDAP writes it
// (YYYYMMDDHHMMSS, optional fraction, Z).
func generalizedTime(v string) (time.Time, bool) {
	for _, layout := range []string{"20060102150405Z", "20060102150405.999999999Z", "20060102150405Z0700", "20060102150405.999999999Z0700"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// rekeyBatch is how many ids one re-key search asks for at once.
const rekeyBatch = 50

// RekeySubjects finds, in the directory cfg points at, the entries of
// subjects stored under the previous ID attribute (oldUIDAttr) and returns
// their subjects under cfg's attribute: old -> new. An entry that is gone is
// left out (its user is refused anyway). Entries are found by their id
// alone, not through the login filter (a user out of the login group right
// now is re-keyed too), several per search. ErrUnavailable when the
// directory cannot be asked.
func RekeySubjects(ctx context.Context, cfg Config, oldUIDAttr string, subjects []string) (map[string]string, error) {
	conn, closeConn, err := dial(ctx, cfg.Settings)
	if err != nil {
		return nil, err
	}
	defer closeConn()
	if err := serviceBind(conn, cfg); err != nil {
		return nil, err
	}
	old := cfg.Settings
	old.UIDAttr = oldUIDAttr
	old.UserFilter = "(objectClass=*)"
	attrs := compact([]string{oldUIDAttr, cfg.UIDAttr})
	out := map[string]string{}
	record := func(entries []*goldap.Entry, want map[string]bool) {
		for _, e := range entries {
			oldSub := identityFromEntry(old, e, "").Subject
			if want[oldSub] {
				out[oldSub] = identityFromEntry(cfg.Settings, e, "").Subject
			}
		}
	}
	var batch []string
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		want := map[string]bool{}
		var clauses strings.Builder
		for _, sub := range batch {
			_, _, f, err := subjectQuery(old, sub)
			if err != nil {
				continue // cannot name an entry any more
			}
			want[sub] = true
			clauses.WriteString(f)
		}
		batch = batch[:0]
		if len(want) == 0 {
			return nil
		}
		req := goldap.NewSearchRequest(old.UserBaseDN, goldap.ScopeWholeSubtree, goldap.NeverDerefAliases,
			len(want)*2, int(opTimeout/time.Second), false, "(|"+clauses.String()+")", attrs, nil)
		res, err := conn.Search(req)
		if err != nil && !goldap.IsErrorWithCode(err, goldap.LDAPResultNoSuchObject) {
			return fmt.Errorf("%w: re-key lookup: %v", ErrUnavailable, err)
		}
		if res != nil {
			record(res.Entries, want)
		}
		return nil
	}
	for _, sub := range subjects {
		if strings.HasPrefix(sub, "ldap:dn:") {
			base, scope, filter, err := subjectQuery(old, sub)
			if err != nil {
				continue
			}
			req := goldap.NewSearchRequest(base, scope, goldap.NeverDerefAliases, 1, int(opTimeout/time.Second), false, filter, attrs, nil)
			res, err := conn.Search(req)
			if goldap.IsErrorWithCode(err, goldap.LDAPResultNoSuchObject) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("%w: re-key lookup: %v", ErrUnavailable, err)
			}
			record(res.Entries, map[string]bool{sub: true})
			continue
		}
		batch = append(batch, sub)
		if len(batch) == rekeyBatch {
			if err := flush(); err != nil {
				return nil, err
			}
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return out, nil
}
