package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bayplan/bayplan/internal/ldap"
	"github.com/bayplan/bayplan/internal/settings"
)

// LDAPHandler serves the auth.ldap settings section and its connection test.
// The login itself lives in AuthHandler.Login: LDAP users type their name and
// password in the same form as local ones.
type LDAPHandler struct {
	DB       *pgxpool.Pool
	Logger   *slog.Logger
	Settings *settings.Store
	Manager  *ldap.Manager
}

// ldapPublic is the section as the admin sees it: no bind password, with
// whether one is stored and why LDAP is not active, if it is not.
type ldapPublic struct {
	ldapFields
	BindPasswordSet bool   `json:"bindPasswordSet"`
	Active          bool   `json:"active"`
	LastError       string `json:"lastError,omitempty"`
}

// ldapFields are the settings minus the password, shared by the public view
// and the update body.
type ldapFields struct {
	Enabled            bool   `json:"enabled"`
	DisplayName        string `json:"displayName"`
	URL                string `json:"url"`
	StartTLS           bool   `json:"startTLS"`
	CACert             string `json:"caCert"`
	InsecureSkipVerify bool   `json:"insecureSkipVerify"`
	AllowPlaintext     bool   `json:"allowPlaintext"`
	BindDN             string `json:"bindDN"`
	UserBaseDN         string `json:"userBaseDN"`
	UserFilter         string `json:"userFilter"`
	UsernameAttr       string `json:"usernameAttr"`
	DisplayNameAttr    string `json:"displayNameAttr"`
	EmailAttr          string `json:"emailAttr"`
	UIDAttr            string `json:"uidAttr"`
	PhotoAttr          string `json:"photoAttr"`
	GroupMode          string `json:"groupMode"`
	GroupBaseDN        string `json:"groupBaseDN"`
	GroupFilter        string `json:"groupFilter"`
	NestedGroups       bool   `json:"nestedGroups"`
}

// ldapUpdate: the password travels in the clear only towards the server;
// empty or omitted keeps the stored one. TestUser is only read by the test.
type ldapUpdate struct {
	ldapFields
	BindPassword *string `json:"bindPassword"`
	TestUser     string  `json:"testUser"`
}

func (f ldapFields) settings() ldap.Settings {
	return ldap.Settings{
		Enabled: f.Enabled, DisplayName: f.DisplayName, URL: f.URL, StartTLS: f.StartTLS, CACert: f.CACert,
		InsecureSkipVerify: f.InsecureSkipVerify, AllowPlaintext: f.AllowPlaintext, BindDN: f.BindDN,
		UserBaseDN: f.UserBaseDN, UserFilter: f.UserFilter, UsernameAttr: f.UsernameAttr,
		DisplayNameAttr: f.DisplayNameAttr, EmailAttr: f.EmailAttr, UIDAttr: f.UIDAttr, PhotoAttr: f.PhotoAttr,
		GroupMode: f.GroupMode, GroupBaseDN: f.GroupBaseDN, GroupFilter: f.GroupFilter, NestedGroups: f.NestedGroups,
	}.Normalize().WithDefaults()
}

func fieldsOf(s ldap.Settings) ldapFields {
	return ldapFields{
		Enabled: s.Enabled, DisplayName: s.DisplayName, URL: s.URL, StartTLS: s.StartTLS, CACert: s.CACert,
		InsecureSkipVerify: s.InsecureSkipVerify, AllowPlaintext: s.AllowPlaintext, BindDN: s.BindDN,
		UserBaseDN: s.UserBaseDN, UserFilter: s.UserFilter, UsernameAttr: s.UsernameAttr,
		DisplayNameAttr: s.DisplayNameAttr, EmailAttr: s.EmailAttr, UIDAttr: s.UIDAttr, PhotoAttr: s.PhotoAttr,
		GroupMode: s.GroupMode, GroupBaseDN: s.GroupBaseDN, GroupFilter: s.GroupFilter, NestedGroups: s.NestedGroups,
	}
}

func (h *LDAPHandler) Public(r *http.Request) (any, error) {
	var s ldap.Settings
	if err := h.Settings.Get(r.Context(), settings.KeyLDAP, &s); err != nil {
		return nil, err
	}
	out := ldapPublic{ldapFields: fieldsOf(s.Normalize().WithDefaults()), BindPasswordSet: s.BindPassword.IsSet(), Active: h.Manager.Enabled()}
	if err := h.Manager.LastError(); err != nil {
		out.LastError = err.Error()
	}
	return out, nil
}

// sameDirectory says whether a stored bind password may be reused for next:
// only against the URL, bind DN and transport security it was saved with.
// Otherwise editing the URL to a host of one's choosing would send the stored
// password there, and turning StartTLS or certificate checks off (or swapping
// the CA) would send it in the clear or to an impostor.
func sameDirectory(current, next ldap.Settings) bool {
	c := current.Normalize()
	return strings.EqualFold(c.URL, next.URL) && c.BindDN == next.BindDN &&
		c.StartTLS == next.StartTLS && c.InsecureSkipVerify == next.InsecureSkipVerify &&
		c.AllowPlaintext == next.AllowPlaintext && c.CACert == next.CACert
}

// Apply validates and saves the section. Enabling it also proves the
// directory answers and the service account binds BEFORE persisting: a typo
// must not leave every directory user locked out with a vague error.
func (h *LDAPHandler) Apply(r *http.Request, body json.RawMessage, actor string) (any, error) {
	var in ldapUpdate
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, &ValidationError{Msg: "invalid request body"}
	}
	var current ldap.Settings
	if err := h.Settings.Get(r.Context(), settings.KeyLDAP, &current); err != nil {
		return nil, err
	}
	next := in.settings()
	password := ""
	switch {
	case in.BindPassword != nil && *in.BindPassword != "":
		sec, err := h.Settings.EncryptSecret(*in.BindPassword)
		if err != nil {
			return nil, err
		}
		next.BindPassword, password = sec, *in.BindPassword
	case current.BindPassword.IsSet() && next.BindDN != "":
		if !sameDirectory(current, next) {
			return nil, &ValidationError{Msg: "the stored bind password is only reused against the saved URL, bind DN and TLS settings; type it again to change them"}
		}
		pw, err := h.Settings.DecryptSecret(current.BindPassword)
		if err != nil {
			return nil, err
		}
		next.BindPassword, password = current.BindPassword, pw
	}
	if next.Enabled {
		if err := next.Validate(); err != nil {
			return nil, &ValidationError{Msg: err.Error()}
		}
		if next.BindDN != "" && password == "" {
			return nil, &ValidationError{Msg: "a bind password is required with a bind DN"}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		if _, err := ldap.Check(ctx, ldap.Config{Settings: next, BindPassword: password}, ""); err != nil {
			return nil, &ValidationError{Msg: err.Error()}
		}
	}
	if err := h.Settings.Set(r.Context(), settings.KeyLDAP, next, actor); err != nil {
		return nil, err
	}
	return h.Public(r)
}

// TestSettings: POST /api/settings/ldap/test {...ldap form, testUser}. Binds
// with the service account and, with a test username, finds that user and
// lists their groups (the DNs to paste in group mappings). Nothing is saved.
// See conntest.go.
func (h *LDAPHandler) TestSettings(w http.ResponseWriter, r *http.Request) {
	var in ldapUpdate
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	next := in.settings()
	if err := next.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var current ldap.Settings
	if err := h.Settings.Get(r.Context(), settings.KeyLDAP, &current); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	password := ""
	if in.BindPassword != nil && *in.BindPassword != "" {
		password = *in.BindPassword
	} else if current.BindPassword.IsSet() && next.BindDN != "" {
		if !sameDirectory(current, next) {
			storedSecretElsewhere(w, "URL, bind DN and TLS settings")
			return
		}
		pw, err := h.Settings.DecryptSecret(current.BindPassword)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		password = pw
	}
	if next.BindDN != "" && password == "" {
		http.Error(w, "a bind password is required with a bind DN", http.StatusBadRequest)
		return
	}
	testUser := strings.TrimSpace(in.TestUser)
	respondConnTest(w, r, h.DB, h.Logger, "ldap.test",
		map[string]any{"url": next.URL, "bindDN": next.BindDN, "testUser": testUser}, 20*time.Second,
		func(ctx context.Context) (string, map[string]any, error) {
			res, err := ldap.Check(ctx, ldap.Config{Settings: next, BindPassword: password}, testUser)
			if err != nil {
				// The admin wants the directory's reason, not the sentinel.
				return "", nil, errors.New(strings.TrimPrefix(err.Error(), ldap.ErrUnavailable.Error()+": "))
			}
			if res.User == nil {
				return "service account bind OK", nil, nil
			}
			u := res.User
			// The groups go in the message: they are the DNs the admin pastes
			// into group mappings, and the UI shows the message as is.
			msg := fmt.Sprintf("found %s, no groups", u.DN)
			if len(u.Groups) > 0 {
				shown := u.Groups
				if len(shown) > 20 {
					shown = shown[:20]
				}
				msg = fmt.Sprintf("found %s, %d groups: %s", u.DN, len(u.Groups), strings.Join(shown, " · "))
			}
			return msg, map[string]any{
				"dn": u.DN, "username": u.Username, "displayName": u.DisplayName, "email": u.Email,
				"subject": u.Subject, "groups": u.Groups,
			}, nil
		})
}
