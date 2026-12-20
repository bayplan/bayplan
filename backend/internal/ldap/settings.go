// Package ldap authenticates Bayplan users against an LDAP directory (Active
// Directory, OpenLDAP, FreeIPA…) with the usual search-then-bind flow: a
// service account finds the user's entry, the user's own password is checked
// with a bind as that entry, and their groups are read so the same
// group_role_mappings that serve OIDC can grant them roles.
package ldap

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	goldap "github.com/go-ldap/ldap/v3"

	"github.com/bayplan/bayplan/internal/netguard"
	"github.com/bayplan/bayplan/internal/settings"
)

// Group modes: memberOf reads the attribute on the user's entry (AD, OpenLDAP
// with the memberof overlay); search looks the groups up with groupFilter
// (posixGroup/groupOfNames directories without memberOf).
const (
	GroupModeMemberOf = "memberOf"
	GroupModeSearch   = "search"
)

// Settings is the auth.ldap section as stored in the settings table. The bind
// password is encrypted with the keyring and never leaves towards the frontend.
type Settings struct {
	Enabled     bool   `json:"enabled"`
	DisplayName string `json:"displayName"`
	// URL is ldaps://host[:port] or ldap://host[:port]. A plain ldap:// URL
	// needs StartTLS, or AllowPlaintext set on purpose.
	URL      string `json:"url"`
	StartTLS bool   `json:"startTLS"`
	// CACert is an optional PEM bundle added to the system roots: internal
	// directories are usually signed by a private CA.
	CACert             string `json:"caCert,omitempty"`
	InsecureSkipVerify bool   `json:"insecureSkipVerify"`
	// AllowPlaintext accepts ldap:// without StartTLS. Passwords then cross
	// the network in the clear: only for a lab or a loopback directory.
	AllowPlaintext bool `json:"allowPlaintext"`

	// BindDN and BindPassword are the service account that searches. An empty
	// BindDN searches anonymously, which few directories allow.
	BindDN       string          `json:"bindDN"`
	BindPassword settings.Secret `json:"bindPassword"`

	UserBaseDN string `json:"userBaseDN"`
	// UserFilter must contain {username}, which is replaced escaped.
	UserFilter      string `json:"userFilter"`
	UsernameAttr    string `json:"usernameAttr"`
	DisplayNameAttr string `json:"displayNameAttr"`
	EmailAttr       string `json:"emailAttr"`
	// UIDAttr is the entry's stable identifier (entryUUID, objectGUID,
	// ipaUniqueID): the user keeps their Bayplan account across renames.
	UIDAttr string `json:"uidAttr"`
	// PhotoAttr holds the user's photo (thumbnailPhoto in AD, jpegPhoto in
	// OpenLDAP); empty reads none.
	PhotoAttr string `json:"photoAttr"`

	GroupMode   string `json:"groupMode"`
	GroupBaseDN string `json:"groupBaseDN"`
	// GroupFilter, in search mode, may use {dn} (the user's DN) and
	// {username}; both are replaced escaped.
	GroupFilter string `json:"groupFilter"`
	// NestedGroups resolves transitive membership with Active Directory's
	// LDAP_MATCHING_RULE_IN_CHAIN; ignored by other directories.
	NestedGroups bool `json:"nestedGroups"`
}

// WithDefaults fills in the attribute names a blank form leaves empty, with
// the OpenLDAP conventions (the UI's Active Directory preset sends its own).
func (s Settings) WithDefaults() Settings {
	def := func(v *string, d string) {
		if strings.TrimSpace(*v) == "" {
			*v = d
		}
	}
	def(&s.UserFilter, "(&(objectClass=person)(uid={username}))")
	def(&s.UsernameAttr, "uid")
	def(&s.DisplayNameAttr, "cn")
	def(&s.EmailAttr, "mail")
	def(&s.UIDAttr, "entryUUID")
	def(&s.GroupMode, GroupModeMemberOf)
	def(&s.GroupFilter, "(member={dn})")
	return s
}

// Normalize trims every free-text field, so a pasted DN with a trailing space
// does not silently match nothing.
func (s Settings) Normalize() Settings {
	for _, f := range []*string{&s.DisplayName, &s.URL, &s.BindDN, &s.UserBaseDN, &s.UserFilter, &s.UsernameAttr,
		&s.DisplayNameAttr, &s.EmailAttr, &s.UIDAttr, &s.PhotoAttr, &s.GroupMode, &s.GroupBaseDN, &s.GroupFilter} {
		*f = strings.TrimSpace(*f)
	}
	s.URL = strings.TrimRight(s.URL, "/")
	// The scheme in lower case, so every check reads it the same way.
	if i := strings.Index(s.URL, "://"); i > 0 {
		s.URL = strings.ToLower(s.URL[:i]) + s.URL[i:]
	}
	s.CACert = strings.TrimSpace(s.CACert)
	return s
}

// Validate checks the settings before they are saved or tested. It does not
// touch the network.
func (s Settings) Validate() error {
	u, err := url.Parse(s.URL)
	if err != nil || u.Host == "" || (u.Scheme != "ldap" && u.Scheme != "ldaps") {
		return errors.New("url must be ldaps://host[:port] or ldap://host[:port]")
	}
	if netguard.HostIsMetadata(u.Hostname()) {
		return errors.New("url points to the cloud metadata address; not allowed")
	}
	if u.Path != "" || u.RawQuery != "" {
		return errors.New("url must not carry a path or query: put the base DN in userBaseDN")
	}
	if u.Scheme == "ldaps" && s.StartTLS {
		return errors.New("startTLS only applies to ldap:// URLs")
	}
	if u.Scheme == "ldap" && !s.StartTLS && !s.AllowPlaintext {
		return errors.New("ldap:// sends passwords in the clear: use ldaps://, enable startTLS, or allow plaintext explicitly")
	}
	if s.UserBaseDN == "" {
		return errors.New("userBaseDN is required")
	}
	if _, err := goldap.ParseDN(s.UserBaseDN); err != nil {
		return fmt.Errorf("userBaseDN is not a valid DN: %w", err)
	}
	if s.BindDN != "" {
		if _, err := goldap.ParseDN(s.BindDN); err != nil {
			return fmt.Errorf("bindDN is not a valid DN: %w", err)
		}
	}
	if !strings.Contains(s.UserFilter, "{username}") {
		return errors.New("userFilter must contain {username}")
	}
	if _, err := goldap.CompileFilter(UserFilter(s.UserFilter, "probe")); err != nil {
		return fmt.Errorf("userFilter is not a valid LDAP filter: %w", err)
	}
	for name, v := range map[string]string{"usernameAttr": s.UsernameAttr, "uidAttr": s.UIDAttr} {
		if v == "" {
			return fmt.Errorf("%s is required", name)
		}
	}
	switch s.GroupMode {
	case GroupModeMemberOf:
	case GroupModeSearch:
		if !strings.Contains(s.GroupFilter, "{dn}") && !strings.Contains(s.GroupFilter, "{username}") {
			return errors.New("groupFilter must contain {dn} or {username}")
		}
		if _, err := goldap.CompileFilter(GroupFilter(s.GroupFilter, "cn=probe", "probe")); err != nil {
			return fmt.Errorf("groupFilter is not a valid LDAP filter: %w", err)
		}
	default:
		return errors.New("groupMode must be 'memberOf' or 'search'")
	}
	if s.GroupBaseDN != "" {
		if _, err := goldap.ParseDN(s.GroupBaseDN); err != nil {
			return fmt.Errorf("groupBaseDN is not a valid DN: %w", err)
		}
	}
	if s.CACert != "" && !strings.Contains(s.CACert, "-----BEGIN CERTIFICATE-----") {
		return errors.New("caCert must be a PEM certificate bundle")
	}
	return nil
}

// UserFilter replaces {username} with the escaped username: without
// EscapeFilter a username like `*)(uid=*` would turn the search into "any
// user" (LDAP injection).
func UserFilter(tpl, username string) string {
	return strings.ReplaceAll(tpl, "{username}", goldap.EscapeFilter(username))
}

// GroupFilter replaces {dn} and {username}, both escaped.
func GroupFilter(tpl, dn, username string) string {
	// One pass: a DN that itself contains "{username}" must not have the
	// username spliced into it.
	return strings.NewReplacer("{dn}", goldap.EscapeFilter(dn), "{username}", goldap.EscapeFilter(username)).Replace(tpl)
}

// NormalizeDN is the form group DNs are compared in, both from the directory
// and in group_role_mappings: parsed and re-encoded (so spacing and escaping
// variants match) and lowercased (the attributes groups are named by compare
// case-insensitively). A string that does not parse is only trimmed and
// lowercased.
func NormalizeDN(dn string) string {
	parsed, err := goldap.ParseDN(strings.TrimSpace(dn))
	if err != nil || len(parsed.RDNs) == 0 {
		return strings.ToLower(strings.TrimSpace(dn))
	}
	return strings.ToLower(parsed.String())
}
