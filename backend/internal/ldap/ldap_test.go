package ldap

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	goldap "github.com/go-ldap/ldap/v3"
)

func validSettings() Settings {
	return Settings{
		Enabled:    true,
		URL:        "ldaps://dc1.example.com",
		BindDN:     "cn=svc,dc=example,dc=com",
		UserBaseDN: "ou=people,dc=example,dc=com",
	}.Normalize().WithDefaults()
}

func TestUserFilterEscapesInjection(t *testing.T) {
	got := UserFilter("(&(objectClass=person)(uid={username}))", "*)(uid=*")
	if strings.Contains(got, "(uid=*)") || !strings.Contains(got, `\2a\29\28uid=\2a`) {
		t.Fatalf("username not escaped: %s", got)
	}
	if _, err := goldap.CompileFilter(got); err != nil {
		t.Fatalf("escaped filter does not compile: %v", err)
	}
}

func TestGroupFilterEscapesDN(t *testing.T) {
	got := GroupFilter("(|(member={dn})(memberUid={username}))", "cn=a(b),dc=x", "ana")
	if !strings.Contains(got, `cn=a\28b\29,dc=x`) || !strings.Contains(got, "memberUid=ana") {
		t.Fatalf("unexpected filter: %s", got)
	}
}

func TestValidate(t *testing.T) {
	cases := map[string]struct {
		mut  func(*Settings)
		want string
	}{
		"ok ldaps":             {func(*Settings) {}, ""},
		"ok starttls":          {func(s *Settings) { s.URL = "ldap://dc1:389"; s.StartTLS = true }, ""},
		"plaintext refused":    {func(s *Settings) { s.URL = "ldap://dc1" }, "in the clear"},
		"plaintext opted in":   {func(s *Settings) { s.URL = "ldap://dc1"; s.AllowPlaintext = true }, ""},
		"starttls on ldaps":    {func(s *Settings) { s.StartTLS = true }, "startTLS only"},
		"bad scheme":           {func(s *Settings) { s.URL = "https://dc1" }, "url must be"},
		"path in url":          {func(s *Settings) { s.URL = "ldaps://dc1/dc=example" }, "path"},
		"no base":              {func(s *Settings) { s.UserBaseDN = "" }, "userBaseDN is required"},
		"bad base":             {func(s *Settings) { s.UserBaseDN = "not a dn" }, "userBaseDN is not a valid DN"},
		"filter without user":  {func(s *Settings) { s.UserFilter = "(uid=ana)" }, "{username}"},
		"broken filter":        {func(s *Settings) { s.UserFilter = "(uid={username}" }, "not a valid LDAP filter"},
		"bad group mode":       {func(s *Settings) { s.GroupMode = "other" }, "groupMode"},
		"search without ref":   {func(s *Settings) { s.GroupMode = GroupModeSearch; s.GroupFilter = "(cn=ops)" }, "{dn} or {username}"},
		"search with username": {func(s *Settings) { s.GroupMode = GroupModeSearch; s.GroupFilter = "(memberUid={username})" }, ""},
		"ca not pem":           {func(s *Settings) { s.CACert = "garbage" }, "PEM"},
		"metadata host":        {func(s *Settings) { s.URL = "ldap://169.254.169.254:80"; s.AllowPlaintext = true }, "metadata"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := validSettings()
			c.mut(&s)
			err := s.Validate()
			if c.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want error containing %q", err, c.want)
			}
		})
	}
}

func TestNormalizeDN(t *testing.T) {
	a := NormalizeDN("CN=Ops Team, OU=Groups,DC=Example,DC=com")
	b := NormalizeDN("cn=ops team,ou=groups,dc=example,dc=com")
	if a != b {
		t.Fatalf("%q != %q", a, b)
	}
	if got := NormalizeDN("  Not A DN  "); got != "not a dn" {
		t.Fatalf("fallback = %q", got)
	}
}

func TestUIDValue(t *testing.T) {
	// objectGUID bytes as AD stores them, rendered the way AD tools show it.
	raw := []byte{0x78, 0x56, 0x34, 0x12, 0x34, 0x12, 0x78, 0x56, 0x9a, 0xbc, 0xde, 0xf0, 0x12, 0x34, 0x56, 0x78}
	if got := uidValue("objectGUID", raw); got != "12345678-1234-5678-9abc-def012345678" {
		t.Fatalf("objectGUID = %s", got)
	}
	if got := uidValue("entryUUID", []byte("4c7d2b1e-0000-1111-2222-333344445555")); got != "4c7d2b1e-0000-1111-2222-333344445555" {
		t.Fatalf("entryUUID = %s", got)
	}
	if got := uidValue("ipaUniqueID", []byte{0x00, 0xff}); got != "hex:00ff" {
		t.Fatalf("binary = %s", got)
	}
	if got := uidValue("entryUUID", nil); got != "" {
		t.Fatalf("empty = %s", got)
	}
}

func TestIdentityFromEntry(t *testing.T) {
	s := validSettings()
	e := goldap.NewEntry("uid=ana,ou=people,dc=example,dc=com", map[string][]string{
		"uid": {"ana"}, "cn": {"Ana García"}, "mail": {"ana@example.com"}, "entryUUID": {"u-1"},
	})
	id := identityFromEntry(s, e, "ANA")
	if id.Username != "ana" || id.DisplayName != "Ana García" || id.Email != "ana@example.com" || id.Subject != "ldap:u-1" {
		t.Fatalf("identity = %+v", id)
	}
	// Without the uid attribute the DN stands in, and the typed name fills
	// a missing username attribute.
	e = goldap.NewEntry("uid=bob,ou=people,dc=example,dc=com", map[string][]string{})
	id = identityFromEntry(s, e, "bob")
	if id.Username != "bob" || id.Subject != "ldap:dn:uid=bob,ou=people,dc=example,dc=com" {
		t.Fatalf("fallback identity = %+v", id)
	}
}

func TestNormalizeGroups(t *testing.T) {
	got := normalizeGroups([]string{"CN=B,DC=x", "cn=a,dc=x", "cn=b, dc=x", ""})
	if strings.Join(got, "|") != "cn=a,dc=x|cn=b,dc=x" {
		t.Fatalf("groups = %v", got)
	}
}

// An empty password must never reach the directory: a simple bind with a DN
// and no password is an unauthenticated bind that most servers accept.
func TestAuthenticateRejectsEmptyPasswordWithoutDialing(t *testing.T) {
	cfg := Config{Settings: validSettings()}
	cfg.URL = "ldaps://192.0.2.1:1" // TEST-NET: dialing it would time out, not fail fast
	_, err := Authenticate(context.Background(), cfg, "ana", "")
	if !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("err = %v", err)
	}
}

func TestTLSConfig(t *testing.T) {
	s := validSettings()
	cfg, err := TLSConfig(s)
	if err != nil || cfg.ServerName != "dc1.example.com" || cfg.InsecureSkipVerify {
		t.Fatalf("cfg = %+v, err = %v", cfg, err)
	}
	s.CACert = "-----BEGIN CERTIFICATE-----\nbroken\n-----END CERTIFICATE-----"
	if _, err := TLSConfig(s); err == nil {
		t.Fatal("broken CA accepted")
	}
}

func TestSubjectQuery(t *testing.T) {
	s := validSettings()
	base, _, filter, err := subjectQuery(s, "ldap:4c7d2b1e-0000-1111-2222-333344445555")
	if err != nil || base != s.UserBaseDN || filter != "(&(entryUUID=4c7d2b1e-0000-1111-2222-333344445555)(&(objectClass=person)(uid=*)))" {
		t.Fatalf("entryUUID: %s %s %v", base, filter, err)
	}
	base, scope, filter, err := subjectQuery(s, "ldap:dn:uid=bob,ou=people,dc=example,dc=com")
	if err != nil || base != "uid=bob,ou=people,dc=example,dc=com" || scope != goldap.ScopeBaseObject || filter != "(&(objectClass=person)(uid=*))" {
		t.Fatalf("dn: %s %v", base, err)
	}
	s.UIDAttr = "objectGUID"
	raw := []byte{0x78, 0x56, 0x34, 0x12, 0x34, 0x12, 0x78, 0x56, 0x9a, 0xbc, 0xde, 0xf0, 0x12, 0x34, 0x56, 0x78}
	_, _, filter, err = subjectQuery(s, "ldap:"+uidValue("objectGUID", raw))
	if err != nil || filter != `(&(objectGUID=\78\56\34\12\34\12\78\56\9a\bc\de\f0\12\34\56\78)(&(objectClass=person)(uid=*)))` {
		t.Fatalf("objectGUID round trip: %s %v", filter, err)
	}
	if _, _, _, err := subjectQuery(s, "oidc-sub"); err == nil {
		t.Fatal("non-directory subject accepted")
	}
}

func TestDisabledEntry(t *testing.T) {
	if !disabledEntry(goldap.NewEntry("cn=x", map[string][]string{"userAccountControl": {"514"}}), nil, time.Now()) {
		t.Fatal("AD disabled (514) not detected")
	}
	if disabledEntry(goldap.NewEntry("cn=x", map[string][]string{"userAccountControl": {"512"}}), nil, time.Now()) {
		t.Fatal("AD normal account (512) taken as disabled")
	}
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	locked := func(at string, policy string) *goldap.Entry {
		attrs := map[string][]string{"pwdAccountLockedTime": {at}}
		if policy != "" {
			attrs["pwdPolicySubentry"] = []string{policy}
		}
		return goldap.NewEntry("cn=x", attrs)
	}
	dur := func(d time.Duration) lockoutDuration { return func(string) (time.Duration, bool) { return d, true } }
	if disabledEntry(locked("20261219110000Z", "cn=p"), dur(15*time.Minute), now) {
		t.Fatal("an expired 15-minute lockout taken as disabled")
	}
	if !disabledEntry(locked("20261219115500Z", "cn=p"), dur(15*time.Minute), now) {
		t.Fatal("a lockout still in effect not taken as disabled")
	}
	if !disabledEntry(locked("20261201000000Z", "cn=p"), dur(0), now) {
		t.Fatal("a lockout until an admin unlocks it not taken as disabled")
	}
	if !disabledEntry(locked("20261201000000Z", ""), nil, now) {
		t.Fatal("a lock with an unknown policy not taken as disabled")
	}
	if !disabledEntry(goldap.NewEntry("cn=x", map[string][]string{"pwdAccountLockedTime": {"000001010000Z"}}), nil, time.Now()) {
		t.Fatal("OpenLDAP lock not detected")
	}
}

func TestSubjectQueryBinaryID(t *testing.T) {
	s := validSettings()
	s.UIDAttr = "objectSid"
	_, _, filter, err := subjectQuery(s, "ldap:"+uidValue("objectSid", []byte{0x01, 0x05, 0x00, 0xff}))
	if err != nil || filter != `(&(objectSid=\01\05\00\ff)(&(objectClass=person)(uid=*)))` {
		t.Fatalf("binary id: %s %v", filter, err)
	}
}

func TestUIDValueHexPrefixIsUnambiguous(t *testing.T) {
	if got := uidValue("uid", []byte("hex:626f62")); got != "hex:6865783a363236663632" {
		t.Fatalf("text id starting with hex: not encoded: %s", got)
	}
	s := validSettings()
	s.UIDAttr = "uid"
	_, _, filter, err := subjectQuery(s, "ldap:"+uidValue("uid", []byte("hex:626f62")))
	if err != nil || !strings.Contains(filter, `(uid=\68\65\78\3a\36\32\36\66\36\32)`) {
		t.Fatalf("lookup does not target the literal value: %s %v", filter, err)
	}
}

func TestUIDValueDNPrefixIsUnambiguous(t *testing.T) {
	if got := uidValue("uid", []byte("dn:cn=victim,dc=x")); !strings.HasPrefix(got, "hex:") {
		t.Fatalf("text id starting with dn: kept as text: %s", got)
	}
}

func TestSubjectQueryDNOutsideBase(t *testing.T) {
	s := validSettings()
	if _, _, _, err := subjectQuery(s, "ldap:dn:uid=c,ou=contractors,dc=elsewhere,dc=com"); !errors.Is(err, ErrGone) {
		t.Fatalf("DN outside the user base accepted: %v", err)
	}
}

func TestUnderBaseIgnoresCase(t *testing.T) {
	if !underBase("uid=bob,ou=people,dc=example,dc=com", "OU=People,DC=Example,DC=com") {
		t.Fatal("upper-case base rejected a lower-case DN below it")
	}
	if !underBase("ou=people,dc=example,dc=com", "OU=People,DC=Example,DC=com") {
		t.Fatal("the base itself rejected")
	}
	if underBase("uid=c,ou=contractors,dc=example,dc=com", "OU=People,DC=Example,DC=com") {
		t.Fatal("DN outside the base accepted")
	}
}

func TestPlainSchemeIgnoresCase(t *testing.T) {
	for raw, want := range map[string]bool{"ldap://dc:389": true, "LDAP://dc:389": true, "Ldap://dc": true, "ldaps://dc:636": false, "LDAPS://dc": false} {
		if got := plainScheme(raw); got != want {
			t.Errorf("%s: got %v", raw, got)
		}
	}
}

func TestSubjectQueryUnparsableIsGone(t *testing.T) {
	s := validSettings()
	s.UIDAttr = "objectGUID"
	for _, sub := range []string{"ldap:not-a-guid", "ldap:hex:zz", "oidc-sub"} {
		if _, _, _, err := subjectQuery(s, sub); !errors.Is(err, ErrGone) {
			t.Errorf("%s: %v, want ErrGone", sub, err)
		}
	}
}

func TestRangedValues(t *testing.T) {
	plain := goldap.NewEntry("cn=u", map[string][]string{"memberOf": {"cn=a"}})
	if v, n := rangedValues(plain, "memberOf"); len(v) != 1 || n != -1 {
		t.Fatalf("plain: %v %d", v, n)
	}
	first := goldap.NewEntry("cn=u", map[string][]string{"memberOf;range=0-1499": {"cn=a", "cn=b"}})
	if v, n := rangedValues(first, "memberOf"); len(v) != 2 || n != 1500 {
		t.Fatalf("first range: %v %d", v, n)
	}
	last := goldap.NewEntry("cn=u", map[string][]string{"memberOf;range=1500-*": {"cn=c"}})
	if v, n := rangedValues(last, "memberOf"); len(v) != 1 || n != -1 {
		t.Fatalf("last range: %v %d", v, n)
	}
}
