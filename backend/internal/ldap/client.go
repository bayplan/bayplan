package ldap

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	goldap "github.com/go-ldap/ldap/v3"

	"github.com/bayplan/bayplan/internal/netguard"
)

// ErrInvalidCredentials covers every way the user's own input fails: no
// entry, more than one entry, wrong password, empty password, or an account
// the directory refuses to bind (disabled, expired). One error for all, like
// the local login, so the response does not reveal which users exist.
var ErrInvalidCredentials = errors.New("ldap: invalid credentials")

// ErrUnavailable wraps failures that are not the user's: the directory is
// unreachable, the TLS handshake fails, or the service account is rejected.
var ErrUnavailable = errors.New("ldap: directory unavailable")

// opTimeout bounds each network operation (dial, bind, search): a directory
// that stops answering must not hold a login request open.
const opTimeout = 10 * time.Second

// maxGroups caps the groups read per user. AD's default MaxPageSize is 1000;
// a user in more groups than that is not something a role mapping needs.
const maxGroups = 1000

// Config is Settings with the bind password decrypted, ready to use.
type Config struct {
	Settings
	BindPassword string
}

// Identity is the authenticated user as the directory describes them.
type Identity struct {
	DN string
	// Subject is the stable identifier: "ldap:" + the uidAttr value, or
	// "ldap:dn:" + the DN when the entry lacks it.
	Subject     string
	Username    string
	DisplayName string
	Email       string
	// Groups are normalized DNs (NormalizeDN), sorted.
	Groups []string
	// Photo is the raw photo attribute, if configured and set.
	Photo []byte `json:"-"`
}

// Authenticate runs the search-then-bind flow. An empty password is rejected
// before anything else: most directories treat a simple bind with a DN and no
// password as an anonymous bind and report success (RFC 4513 5.1.2), which
// would let anyone in as anyone.
func Authenticate(ctx context.Context, cfg Config, username, password string) (Identity, error) {
	if password == "" || strings.TrimSpace(username) == "" {
		return Identity{}, ErrInvalidCredentials
	}
	conn, closeConn, err := dial(ctx, cfg.Settings)
	if err != nil {
		return Identity{}, err
	}
	defer closeConn()

	if err := serviceBind(conn, cfg); err != nil {
		return Identity{}, err
	}
	entry, err := findUser(conn, cfg.Settings, username)
	if err != nil {
		return Identity{}, err
	}
	if err := conn.Bind(entry.DN, password); err != nil {
		if goldap.IsErrorWithCode(err, goldap.LDAPResultInvalidCredentials) {
			return Identity{}, ErrInvalidCredentials
		}
		return Identity{}, fmt.Errorf("%w: user bind: %v", ErrUnavailable, err)
	}
	ident := identityFromEntry(cfg.Settings, entry, username)

	groups, err := userGroups(conn, cfg, entry, ident.Username)
	if err != nil {
		return Identity{}, err
	}
	ident.Groups = groups
	return ident, nil
}

// CheckResult is what "Test connection" reports.
type CheckResult struct {
	// User is set when a test username was given and found.
	User *Identity `json:"user,omitempty"`
}

// Check binds with the service account and, with a test username, finds that
// user and reads their groups, without their password.
func Check(ctx context.Context, cfg Config, testUser string) (CheckResult, error) {
	conn, closeConn, err := dial(ctx, cfg.Settings)
	if err != nil {
		return CheckResult{}, err
	}
	defer closeConn()
	if err := serviceBind(conn, cfg); err != nil {
		return CheckResult{}, err
	}
	if strings.TrimSpace(testUser) == "" {
		return CheckResult{}, nil
	}
	entry, err := findUser(conn, cfg.Settings, testUser)
	if errors.Is(err, ErrInvalidCredentials) {
		return CheckResult{}, fmt.Errorf("no single entry matches %q with the user filter under %s", testUser, cfg.UserBaseDN)
	}
	if err != nil {
		return CheckResult{}, err
	}
	ident := identityFromEntry(cfg.Settings, entry, testUser)
	groups, err := userGroups(conn, cfg, entry, ident.Username)
	if err != nil {
		return CheckResult{}, err
	}
	ident.Groups = groups
	return CheckResult{User: &ident}, nil
}

// TLSConfig builds the client TLS configuration: system roots plus the
// optional private CA. TLS 1.2 stays allowed because the other end is the
// customer's directory, and many domain controllers in service today do not
// offer 1.3; a Bayplan-side 1.3 floor would only lock them out.
func TLSConfig(s Settings) (*tls.Config, error) {
	u, err := url.Parse(s.URL)
	if err != nil {
		return nil, err
	}
	cfg := &tls.Config{
		ServerName:         u.Hostname(),
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: s.InsecureSkipVerify, //nolint:gosec // opt-in, flagged in the UI
	}
	if s.CACert != "" {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM([]byte(s.CACert)) {
			return nil, errors.New("caCert has no valid PEM certificate")
		}
		cfg.RootCAs = pool
	}
	return cfg, nil
}

func dial(ctx context.Context, s Settings) (*goldap.Conn, func(), error) {
	tlsCfg, err := TLSConfig(s)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	conn, err := goldap.DialURL(s.URL,
		// netguard.Control: like every outbound connection, never to the
		// cloud metadata address, checked on the resolved IP.
		goldap.DialWithDialer(&net.Dialer{Timeout: opTimeout, ControlContext: netguard.Control}),
		goldap.DialWithTLSConfig(tlsCfg))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	conn.SetTimeout(opTimeout)
	// go-ldap takes no context: closing the connection is what aborts an
	// operation in flight when the request goes away.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	closeConn := func() {
		stop()
		_ = conn.Close()
	}
	if s.StartTLS && strings.HasPrefix(s.URL, "ldap://") {
		if err := conn.StartTLS(tlsCfg); err != nil {
			closeConn()
			return nil, nil, fmt.Errorf("%w: StartTLS: %v", ErrUnavailable, err)
		}
	}
	return conn, closeConn, nil
}

// serviceBind authenticates the search account. Without a bind DN the
// connection stays anonymous.
func serviceBind(conn *goldap.Conn, cfg Config) error {
	if cfg.BindDN == "" {
		return nil
	}
	if err := conn.Bind(cfg.BindDN, cfg.BindPassword); err != nil {
		return fmt.Errorf("%w: service account bind failed: %v", ErrUnavailable, err)
	}
	return nil
}

func findUser(conn *goldap.Conn, s Settings, username string) (*goldap.Entry, error) {
	attrs := []string{s.UsernameAttr, s.DisplayNameAttr, s.EmailAttr, s.UIDAttr, s.PhotoAttr}
	if s.GroupMode == GroupModeMemberOf && !s.NestedGroups {
		attrs = append(attrs, "memberOf")
	}
	req := goldap.NewSearchRequest(s.UserBaseDN, goldap.ScopeWholeSubtree, goldap.NeverDerefAliases,
		2, int(opTimeout/time.Second), false, UserFilter(s.UserFilter, username), compact(attrs), nil)
	res, err := conn.Search(req)
	if err != nil && !goldap.IsErrorWithCode(err, goldap.LDAPResultSizeLimitExceeded) {
		if goldap.IsErrorWithCode(err, goldap.LDAPResultNoSuchObject) {
			// Directories also answer noSuchObject when the base exists but
			// the service account may not read it.
			return nil, fmt.Errorf("%w: userBaseDN %s does not exist or the service account cannot read it", ErrUnavailable, s.UserBaseDN)
		}
		return nil, fmt.Errorf("%w: user search: %v", ErrUnavailable, err)
	}
	// Exactly one: zero is an unknown user, two or more means the filter is
	// ambiguous and binding as "the first" could log in the wrong person.
	if res == nil || len(res.Entries) != 1 {
		return nil, ErrInvalidCredentials
	}
	return res.Entries[0], nil
}

func identityFromEntry(s Settings, e *goldap.Entry, typed string) Identity {
	ident := Identity{
		DN:          e.DN,
		Username:    strings.TrimSpace(e.GetAttributeValue(s.UsernameAttr)),
		DisplayName: strings.TrimSpace(e.GetAttributeValue(s.DisplayNameAttr)),
		Email:       strings.TrimSpace(e.GetAttributeValue(s.EmailAttr)),
	}
	if ident.Username == "" {
		// The directory's spelling wins when it has one, so "Ana" and "ana"
		// are the same Bayplan user; the typed name only fills a gap.
		ident.Username = strings.TrimSpace(typed)
	}
	if s.PhotoAttr != "" {
		ident.Photo = e.GetRawAttributeValue(s.PhotoAttr)
	}
	if uid := uidValue(s.UIDAttr, e.GetRawAttributeValue(s.UIDAttr)); uid != "" {
		ident.Subject = "ldap:" + uid
	} else {
		ident.Subject = "ldap:dn:" + NormalizeDN(e.DN)
	}
	return ident
}

// uidValue renders the identifier attribute. objectGUID is 16 raw bytes in
// Microsoft's mixed-endian layout and is shown the way AD tools show it;
// other binary values go as hex, text values as they are.
func uidValue(attr string, raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	if strings.EqualFold(attr, "objectGUID") && len(raw) == 16 {
		b := raw
		return fmt.Sprintf("%02x%02x%02x%02x-%02x%02x-%02x%02x-%02x%02x-%02x%02x%02x%02x%02x%02x",
			b[3], b[2], b[1], b[0], b[5], b[4], b[7], b[6], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
	}
	// A text value that itself starts with "hex:" or "dn:" is hex-encoded
	// as well: those prefixes mark the other subject forms, and a user able
	// to set their own id to "dn:<someone's DN>" would otherwise take the
	// subject of an entry without an id, and with it that user's account.
	if lower := strings.ToLower(strings.TrimSpace(string(raw))); utf8.Valid(raw) &&
		!strings.ContainsFunc(string(raw), func(r rune) bool { return r < 0x20 }) &&
		!strings.HasPrefix(lower, "hex:") && !strings.HasPrefix(lower, "dn:") {
		return strings.TrimSpace(string(raw))
	}
	// Tagged, so the token recheck knows to match the raw bytes again.
	return "hex:" + hex.EncodeToString(raw)
}

// userGroups reads the user's groups with the configured mode. The search
// runs as the service account again: after the user's bind the connection
// carries the user's rights, which may not include reading groups.
func userGroups(conn *goldap.Conn, cfg Config, entry *goldap.Entry, username string) ([]string, error) {
	if cfg.GroupMode == GroupModeMemberOf && !cfg.NestedGroups {
		return normalizeGroups(entry.GetAttributeValues("memberOf")), nil
	}
	if err := serviceBind(conn, cfg); err != nil {
		return nil, err
	}
	base := cfg.GroupBaseDN
	if base == "" {
		base = cfg.UserBaseDN
	}
	filter := GroupFilter(cfg.GroupFilter, entry.DN, username)
	if cfg.NestedGroups {
		// LDAP_MATCHING_RULE_IN_CHAIN: every group the user is in, directly
		// or through other groups, evaluated by the domain controller.
		filter = "(member:1.2.840.113556.1.4.1941:=" + goldap.EscapeFilter(entry.DN) + ")"
	}
	req := goldap.NewSearchRequest(base, goldap.ScopeWholeSubtree, goldap.NeverDerefAliases,
		maxGroups, int(opTimeout/time.Second), false, filter, []string{"1.1"}, nil)
	res, err := conn.Search(req)
	if err != nil && !goldap.IsErrorWithCode(err, goldap.LDAPResultSizeLimitExceeded) {
		return nil, fmt.Errorf("%w: group search: %v", ErrUnavailable, err)
	}
	var dns []string
	if res != nil {
		for _, e := range res.Entries {
			dns = append(dns, e.DN)
		}
	}
	return normalizeGroups(dns), nil
}

func normalizeGroups(dns []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, dn := range dns {
		n := NormalizeDN(dn)
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func compact(in []string) []string {
	out := in[:0]
	for _, s := range in {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}
