package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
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
	// The unique ID attribute keys every directory user (sso_subject): with
	// another one, their next sign-in would look like a new person (a second
	// account, or a clash with their own name) and their tokens would stop.
	// So a change re-keys every user keyed on the old attribute, disabled
	// ones included (the flag stays on their row), by asking the directory
	// for each entry's new value; it is refused if the directory cannot be
	// asked. Users keyed on their DN are re-keyed at their next sign-in.
	// With the defaults applied: settings saved with an empty uidAttr meant
	// entryUUID, and users were keyed on it all the same.
	// Only with settings that passed Validate (the re-key binds with them,
	// and an ldap:// URL without StartTLS would send the password in the
	// clear), so only when LDAP stays on; turning it off does not re-key,
	// so the attribute cannot change at the same time.
	var rekey map[string]string
	var subjectsAtStart []string
	if prev := current.Normalize().WithDefaults().UIDAttr; current.URL != "" && prev != "" && !strings.EqualFold(prev, next.WithDefaults().UIDAttr) {
		var subjects []string
		rows, err := h.DB.Query(r.Context(), `SELECT sso_subject FROM users WHERE source = 'ldap' AND sso_subject NOT LIKE 'ldap:dn:%'`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				rows.Close()
				return nil, err
			}
			subjects = append(subjects, s)
		}
		rows.Close()
		subjectsAtStart = subjects
		if len(subjects) > 0 && !next.Enabled {
			return nil, &ValidationError{Msg: fmt.Sprintf("the unique ID attribute identifies %d directory users and changing it moves them, which needs LDAP on and the directory reachable: keep %s while turning LDAP off", len(subjects), prev)}
		}
		if len(subjects) > 0 {
			// Detached from the request: once the re-key starts, a browser
			// giving up must not leave it half done.
			// Looked up 50 per search (ldap.RekeySubjects); the whole save fits
			// the browser's 90 seconds (api/settings.ts: updateLDAP).
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 60*time.Second)
			defer cancel()
			rekey, err = ldap.RekeySubjects(ctx, ldap.Config{Settings: next.Normalize().WithDefaults(), BindPassword: password}, prev, subjects)
			if err != nil {
				return nil, &ValidationError{Msg: fmt.Sprintf("the unique ID attribute changes how %d directory users are identified, and the directory must be reachable to move them to %s: %v", len(subjects), next.WithDefaults().UIDAttr, err)}
			}
		}
	}
	// The users are re-keyed in the same transaction as the settings are
	// saved, and the new settings take effect (ldap.Manager reloads) only
	// once it has committed: never the new attribute with the old subjects.
	saveCtx := context.WithoutCancel(r.Context())
	err := h.Settings.SetWith(saveCtx, settings.KeyLDAP, next, actor, func(tx pgx.Tx) error {
		// Two phases: the new values of two attributes may overlap (user A's
		// new subject is user B's old one), so every moved row first gets a
		// temporary subject, then its final one. A final subject still held
		// by a row that is not being moved refuses the whole save.
		// A directory user who first signed in while the directory was being
		// asked (under the old attribute) would be left behind: refused, the
		// admin saves again and that user is moved too.
		if !strings.EqualFold(current.Normalize().WithDefaults().UIDAttr, next.WithDefaults().UIDAttr) && current.URL != "" {
			var late int
			if err := tx.QueryRow(saveCtx,
				`SELECT count(*) FROM users WHERE source = 'ldap' AND sso_subject NOT LIKE 'ldap:dn:%' AND NOT (sso_subject = ANY($1))`,
				keysOf(rekey, subjectsAtStart)).Scan(&late); err != nil {
				return err
			}
			if late > 0 {
				return &ValidationError{Msg: fmt.Sprintf("%d directory users signed in for the first time while their identifiers were being moved: save again to move them too", late)}
			}
		}
		moved := map[int64]string{} // row id -> new subject
		for oldSub, newSub := range rekey {
			if oldSub == newSub {
				continue
			}
			var id int64
			err := tx.QueryRow(saveCtx, `UPDATE users SET sso_subject = 'rekey:' || id WHERE source = 'ldap' AND sso_subject = $1 RETURNING id`, oldSub).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			moved[id] = newSub
		}
		for id, newSub := range moved {
			var taken bool
			if err := tx.QueryRow(saveCtx, `SELECT EXISTS (SELECT 1 FROM users WHERE sso_subject = $1)`, newSub).Scan(&taken); err != nil {
				return err
			}
			if taken {
				return &ValidationError{Msg: fmt.Sprintf("two directory users would be identified as %s under %s: the attribute is not unique", newSub, next.WithDefaults().UIDAttr)}
			}
			if _, err := tx.Exec(saveCtx, `UPDATE users SET sso_subject = $2, updated_at = now() WHERE id = $1`, id, newSub); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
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

// keysOf lists the subjects that were looked at for a re-key: those the
// directory mapped and those read at the start (some may be gone).
func keysOf(rekey map[string]string, start []string) []string {
	out := append([]string{}, start...)
	for k, v := range rekey {
		out = append(out, k, v)
	}
	return out
}
