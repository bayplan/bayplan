package api

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bayplan/bayplan/internal/audit"
	"github.com/bayplan/bayplan/internal/k8s"
	"github.com/bayplan/bayplan/internal/middleware"
	"github.com/bayplan/bayplan/internal/notify"
	"github.com/bayplan/bayplan/internal/settings"
)

// SettingsHandler exposes the hot-editable instance configuration (see
// internal/settings). Only a global admin reads and writes it.
type SettingsHandler struct {
	DB     *pgxpool.Pool
	Logger *slog.Logger
	Store  *settings.Store
	// OIDC is optional: if present, its sections are served and edited from
	// here (see settings_oidc.go). Nil while there is no configurable provider.
	OIDC OIDCSettingsSource
	// LDAP is the directory login section (ldap.go); nil hides it.
	LDAP OIDCSettingsSource
	// TLSMode is how the binary serves HTTPS itself ("" = it does not; see
	// tlsserve). The UI uses it to explain whether agents get a CA on their own.
	TLSMode string
	// AgentCA is the CA the server already puts in the agent manifests on its
	// own (built-in self-signed HTTPS or the chart's cert-manager CA), if any.
	AgentCA func() []byte
}

// OIDCSettingsSource is what SettingsHandler needs from the identity provider
// to show and apply its configuration, without coupling this file to the oidc
// package.
type OIDCSettingsSource interface {
	// Public returns the OIDC configuration with the secret masked.
	Public(r *http.Request) (any, error)
	// Apply validates and saves the configuration received from the admin.
	Apply(r *http.Request, body json.RawMessage, actor string) (any, error)
}

type settingsResponse struct {
	Server settings.Server `json:"server"`
	// ServerVersion and DefaultAgentImage are informative: the UI shows which
	// agent image will be used if agentImage is left empty.
	ServerVersion     string             `json:"serverVersion"`
	DefaultAgentImage string             `json:"defaultAgentImage"`
	TLSMode           string             `json:"tlsMode"`
	AgentCAAuto       bool               `json:"agentCAAuto"`
	OIDC              any                `json:"oidc,omitempty"`
	LDAP              any                `json:"ldap,omitempty"`
	MFA               mfaPolicy          `json:"mfa"`
	SMTP              smtpResponse       `json:"smtp"`
	Costs             settings.Costs     `json:"costs"`
	AI                aiSettingsResponse `json:"ai"`
	// GitOps: the global scope with the defaults filled in, so the form shows
	// what is in force; per-cluster overrides as stored.
	GitOps settings.GitOps `json:"gitops"`
}

// smtpResponse masks the password, just like OIDC with its client secret.
type smtpResponse struct {
	Host               string `json:"host"`
	Port               int    `json:"port"`
	Username           string `json:"username"`
	PasswordSet        bool   `json:"passwordSet"`
	From               string `json:"from"`
	StartTLS           bool   `json:"startTLS"`
	InsecureSkipVerify bool   `json:"insecureSkipVerify"`
}

func toSMTPResponse(s settings.SMTP) smtpResponse {
	return smtpResponse{Host: s.Host, Port: s.Port, Username: s.Username, PasswordSet: s.Password.IsSet(), From: s.From, StartTLS: s.StartTLS, InsecureSkipVerify: s.InsecureSkipVerify}
}

// smtpInput: the password travels in the clear only towards the server; empty
// or omitted keeps the current one.
type smtpInput struct {
	Host               string  `json:"host"`
	Port               int     `json:"port"`
	Username           string  `json:"username"`
	Password           *string `json:"password"`
	From               string  `json:"from"`
	StartTLS           bool    `json:"startTLS"`
	InsecureSkipVerify bool    `json:"insecureSkipVerify"`
}

// Get returns every section with the secrets masked. Admin only.
func (h *SettingsHandler) Get(w http.ResponseWriter, r *http.Request) {
	var resp settingsResponse
	if err := h.Store.Get(r.Context(), settings.KeyServer, &resp.Server); err != nil {
		h.Logger.Error("settings.get: failed reading server", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	var smtp settings.SMTP
	if err := h.Store.Get(r.Context(), settings.KeySMTP, &smtp); err != nil {
		h.Logger.Error("settings.get: failed reading smtp", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	resp.SMTP = toSMTPResponse(smtp)
	resp.ServerVersion = settings.ServerVersion
	resp.DefaultAgentImage = settings.DefaultAgentImage()
	resp.TLSMode = h.TLSMode
	resp.AgentCAAuto = h.AgentCA != nil && len(h.AgentCA()) > 0
	if err := h.Store.Get(r.Context(), settings.KeyCosts, &resp.Costs); err != nil {
		h.Logger.Error("settings.get: failed reading costs", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	var aiSettings settings.AI
	if err := h.Store.Get(r.Context(), settings.KeyAI, &aiSettings); err != nil {
		h.Logger.Error("settings.get: failed reading ai", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	resp.AI = toAISettingsResponse(aiSettings)
	var g settings.GitOps
	if err := h.Store.Get(r.Context(), settings.KeyGitOps, &g); err != nil {
		h.Logger.Error("settings.get: failed reading gitops", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	eff := k8s.MergeOriginConfig(g.OwnNamespaces, g.PlatformNamespaces, g.OwnName, g.PlatformName, g.Override)
	g.GitOpsScope = settings.GitOpsScope{OwnNamespaces: eff.OwnNamespaces, PlatformNamespaces: eff.PlatformNamespaces, OwnName: eff.OwnName, PlatformName: eff.PlatformName, Override: eff.Override}
	resp.GitOps = g
	if h.OIDC != nil {
		oidc, err := h.OIDC.Public(r)
		if err != nil {
			h.Logger.Error("settings.get: failed reading oidc", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		resp.OIDC = oidc
	}
	if err := h.Store.Get(r.Context(), settings.KeyMFA, &resp.MFA); err != nil {
		h.Logger.Error("settings.get: failed reading mfa", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if h.LDAP != nil {
		l, err := h.LDAP.Public(r)
		if err != nil {
			h.Logger.Error("settings.get: failed reading ldap", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		resp.LDAP = l
	}
	writeJSON(w, http.StatusOK, resp)
}

// Update saves one section: PUT /api/settings/{key}. Each section validates its
// own; an unknown key is 404 and not "save whatever comes", so that a typo in
// the client does not create phantom sections.
func (h *SettingsHandler) Update(w http.ResponseWriter, r *http.Request) {
	sess, ok := middleware.SessionFromContext(r.Context())
	if !ok {
		http.Error(w, "not authenticated", http.StatusUnauthorized)
		return
	}
	key := r.PathValue("key")

	var body json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	var (
		stored any
		detail map[string]any
	)
	switch key {
	case settings.KeyServer:
		var s settings.Server
		if err := json.Unmarshal(body, &s); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		s.PublicURL = strings.TrimRight(strings.TrimSpace(s.PublicURL), "/")
		s.AgentImage = strings.TrimSpace(s.AgentImage)
		if s.PublicURL != "" {
			u, err := url.Parse(s.PublicURL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				http.Error(w, "publicURL must be an absolute http(s) URL", http.StatusBadRequest)
				return
			}
		}
		s.AgentCACert = strings.TrimSpace(s.AgentCACert)
		if s.AgentCACert != "" && !validCertPEM(s.AgentCACert) {
			http.Error(w, "agentCACert must be one or more PEM certificates", http.StatusBadRequest)
			return
		}
		if err := h.Store.Set(r.Context(), key, s, sess.Username); err != nil {
			h.Logger.Error("settings.update: failed saving server", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		stored = s
		detail = map[string]any{"publicURL": s.PublicURL, "agentCACert": s.AgentCACert != ""}

	case settings.KeyCosts:
		var c settings.Costs
		if err := json.Unmarshal(body, &c); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		c.Currency = strings.TrimSpace(c.Currency)
		if c.CPUCoreHour < 0 || c.MemoryGiBHour < 0 || c.CPUCoreHour > 1e6 || c.MemoryGiBHour > 1e6 {
			http.Error(w, "prices must be non-negative numbers", http.StatusBadRequest)
			return
		}
		if len(c.Currency) > 8 {
			http.Error(w, "currency too long", http.StatusBadRequest)
			return
		}
		if c.Currency == "" {
			c.Currency = "EUR"
		}
		if err := h.Store.Set(r.Context(), key, c, sess.Username); err != nil {
			h.Logger.Error("settings.update: failed saving costs", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		stored = c
		detail = map[string]any{"cpuCoreHour": c.CPUCoreHour, "memoryGiBHour": c.MemoryGiBHour, "currency": c.Currency}

	case settings.KeySMTP:
		var in smtpInput
		if err := json.Unmarshal(body, &in); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		var current settings.SMTP
		if err := h.Store.Get(r.Context(), key, &current); err != nil {
			h.Logger.Error("settings.update: failed reading smtp", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		s, newPassword, err := smtpFromInput(in, current)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// Saved, every mail and the test use these values: the same rule as
		// the test of an unsaved form.
		if newPassword == nil && s.Password.IsSet() && smtpPasswordElsewhere(s, current) {
			storedSecretElsewhere(w, "server")
			return
		}
		if newPassword != nil {
			sec, err := h.Store.EncryptSecret(*newPassword)
			if err != nil {
				h.Logger.Error("settings.update: failed encrypting smtp password", "error", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			s.Password = sec
		}
		if err := h.Store.Set(r.Context(), key, s, sess.Username); err != nil {
			h.Logger.Error("settings.update: failed saving smtp", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		stored = toSMTPResponse(s)
		detail = map[string]any{"host": s.Host, "from": s.From}

	case settings.KeyAI:
		var in aiSettingsInput
		if err := json.Unmarshal(body, &in); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		var current settings.AI
		if err := h.Store.Get(r.Context(), key, &current); err != nil {
			h.Logger.Error("settings.update: failed reading ai", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		a, err := buildAISettings(in, current, h.Store.EncryptSecret)
		var verr *ValidationError
		if errors.As(err, &verr) {
			http.Error(w, verr.Msg, http.StatusBadRequest)
			return
		}
		if err != nil {
			h.Logger.Error("settings.update: failed preparing ai", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if err := h.Store.Set(r.Context(), key, a, sess.Username); err != nil {
			h.Logger.Error("settings.update: failed saving ai", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		stored = toAISettingsResponse(a)
		// Never the key, not even whether it changed in a way that hints at it.
		detail = map[string]any{"enabled": a.Enabled, "provider": a.Provider, "model": a.Model, "baseURL": a.BaseURL, "minRole": a.EffectiveMinRole(), "dailyLimitPerUser": a.EffectiveDailyLimit(), "apiKeyChanged": in.ClearAPIKey || (in.APIKey != nil && *in.APIKey != "")}

	case settings.KeyGitOps:
		var g settings.GitOps
		if err := json.Unmarshal(body, &g); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		if err := normalizeGitOps(&g); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := h.Store.Set(r.Context(), key, g, sess.Username); err != nil {
			h.Logger.Error("settings.update: failed saving gitops", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		stored = g
		detail = map[string]any{"ownNamespaces": g.OwnNamespaces, "platformNamespaces": g.PlatformNamespaces, "override": g.Override, "clusters": len(g.Clusters)}

	case settings.KeyOIDC:
		if h.OIDC == nil {
			http.Error(w, "section not available", http.StatusNotFound)
			return
		}
		out, err := h.OIDC.Apply(r, body, sess.Username)
		if err != nil {
			var ve *ValidationError
			if errors.As(err, &ve) {
				http.Error(w, ve.Error(), http.StatusBadRequest)
				return
			}
			h.Logger.Error("settings.update: failed saving oidc", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		stored = out
		detail = map[string]any{"section": key}

	case settings.KeyMFA:
		var p mfaPolicy
		if err := json.Unmarshal(body, &p); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		if err := h.Store.Set(r.Context(), key, p, sess.Username); err != nil {
			h.Logger.Error("settings.update: failed saving mfa", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		stored = p
		detail = map[string]any{"require": p.Require}

	case settings.KeyLDAP:
		if h.LDAP == nil {
			http.Error(w, "section not available", http.StatusNotFound)
			return
		}
		out, err := h.LDAP.Apply(r, body, sess.Username)
		if err != nil {
			var ve *ValidationError
			if errors.As(err, &ve) {
				http.Error(w, ve.Error(), http.StatusBadRequest)
				return
			}
			h.Logger.Error("settings.update: failed saving ldap", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		stored = out
		detail = map[string]any{"section": key}

	default:
		http.Error(w, "unknown section", http.StatusNotFound)
		return
	}

	audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{
		UserID: &sess.UserID, ActorUsername: sess.Username, IP: middleware.ClientIP(r),
		Action: "settings.update", Resource: key, Result: audit.ResultSuccess, Detail: detail,
	})
	writeJSON(w, http.StatusOK, stored)
}

// gitopsNamespaceRe is a namespace name (DNS-1123 label).
var gitopsNamespaceRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// normalizeGitOps trims and validates the "gitops" section: namespaces are
// DNS labels (at most 20 per list, no duplicates), names short plain text,
// cluster keys numeric ids. A namespace in both lists of the same scope would
// make the classification depend on the order of the checks: refused. Pure.
func normalizeGitOps(g *settings.GitOps) error {
	scope := func(where string, s *settings.GitOpsScope) error {
		for _, list := range []*[]string{&s.OwnNamespaces, &s.PlatformNamespaces} {
			if *list == nil {
				continue
			}
			if len(*list) > 20 {
				return fmt.Errorf("%s: at most 20 namespaces per list", where)
			}
			seen := map[string]bool{}
			clean := make([]string, 0, len(*list))
			for _, ns := range *list {
				ns = strings.TrimSpace(ns)
				if ns == "" || seen[ns] {
					continue
				}
				if !gitopsNamespaceRe.MatchString(ns) {
					return fmt.Errorf("%s: %q is not a namespace name", where, ns)
				}
				seen[ns] = true
				clean = append(clean, ns)
			}
			*list = clean
		}
		for _, ns := range s.OwnNamespaces {
			for _, p := range s.PlatformNamespaces {
				if ns == p {
					return fmt.Errorf("%s: %q cannot be both the team's GitOps and the platform's", where, ns)
				}
			}
		}
		s.OwnName, s.PlatformName = strings.TrimSpace(s.OwnName), strings.TrimSpace(s.PlatformName)
		if len(s.OwnName) > 64 || len(s.PlatformName) > 64 {
			return fmt.Errorf("%s: names are at most 64 characters", where)
		}
		s.Override = strings.TrimSpace(s.Override)
		if s.Override != "" && !k8s.ValidOverride(s.Override) {
			return fmt.Errorf("%s: override must be %q, %q or %q", where, k8s.OverrideAdmins, k8s.OverrideAdminsNotPlatform, k8s.OverrideNobody)
		}
		return nil
	}
	if err := scope("global", &g.GitOpsScope); err != nil {
		return err
	}
	if len(g.Clusters) > 200 {
		return errors.New("too many cluster overrides")
	}
	for id, c := range g.Clusters {
		if n, err := strconv.ParseInt(id, 10, 64); err != nil || n <= 0 {
			return fmt.Errorf("cluster override %q: the key must be a cluster id", id)
		}
		if err := scope("cluster "+id, &c); err != nil {
			return err
		}
		g.Clusters[id] = c
	}
	return nil
}

// ValidationError is an input validation error of the admin: it is returned to
// the client as is (400), unlike an internal failure.
type ValidationError struct{ Msg string }

func (e *ValidationError) Error() string { return e.Msg }

// validCertPEM reports whether s holds at least one parseable certificate and
// nothing but certificates: a private key pasted by mistake must not end up in
// every agent manifest.
func validCertPEM(s string) bool {
	rest := []byte(s)
	n := 0
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return false
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return false
		}
		n++
	}
	return n > 0 && len(bytes.TrimSpace(rest)) == 0
}

// smtpFromInput applies the form over the saved configuration with the same
// rules as Update: port range, From required with a host, a blank password
// keeps the stored one and no username means no password. The plaintext
// password, when the form brings one, is returned apart because it never goes
// into settings.SMTP's serialized form.
// smtpPasswordElsewhere reports whether cfg, keeping the stored password,
// points it at another server or over weaker transport security than saved.
func smtpPasswordElsewhere(cfg, current settings.SMTP) bool {
	return !strings.EqualFold(cfg.Host, current.Host) || cfg.EffectivePort() != current.EffectivePort() ||
		cfg.StartTLS != current.StartTLS || (cfg.InsecureSkipVerify && !current.InsecureSkipVerify)
}

func smtpFromInput(in smtpInput, current settings.SMTP) (cfg settings.SMTP, newPassword *string, err error) {
	cfg = settings.SMTP{
		Host: strings.TrimSpace(in.Host), Port: in.Port, Username: strings.TrimSpace(in.Username),
		From: strings.TrimSpace(in.From), StartTLS: in.StartTLS, InsecureSkipVerify: in.InsecureSkipVerify,
		Password: current.Password,
	}
	if in.Port < 0 || in.Port > 65535 {
		return cfg, nil, errors.New("invalid port")
	}
	if cfg.Host != "" && cfg.From == "" {
		return cfg, nil, errors.New("from is required when there is an SMTP server")
	}
	if in.Password != nil && *in.Password != "" {
		newPassword = in.Password
	}
	if cfg.Username == "" {
		cfg.Password, newPassword = settings.Secret{}, nil
	}
	return cfg, newPassword, nil
}

// TestSMTP: POST /api/settings/smtp/test {...smtp, to}. Sends the test
// message with the configuration of the FORM (saved or not) to "to", or to
// the admin's own email. See conntest.go for the contract.
func (h *SettingsHandler) TestSMTP(w http.ResponseWriter, r *http.Request) {
	var in struct {
		smtpInput
		To string `json:"to"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	var current settings.SMTP
	if err := h.Store.Get(r.Context(), settings.KeySMTP, &current); err != nil {
		h.Logger.Error("settings.smtp.test: failed reading smtp", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	cfg, newPassword, err := smtpFromInput(in.smtpInput, current)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !cfg.Configured() {
		http.Error(w, "host and from are required", http.StatusBadRequest)
		return
	}
	if newPassword != nil {
		cfg.SetPassword(*newPassword)
	} else if cfg.Password.IsSet() {
		if smtpPasswordElsewhere(cfg, current) {
			storedSecretElsewhere(w, "server")
			return
		}
		pw, err := h.Store.DecryptSecret(cfg.Password)
		if err != nil {
			h.Logger.Error("settings.smtp.test: failed decrypting password", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		cfg.SetPassword(pw)
	}
	to := strings.TrimSpace(in.To)
	if to == "" {
		if sess, ok := middleware.SessionFromContext(r.Context()); ok {
			var email *string
			_ = h.DB.QueryRow(r.Context(), `SELECT email FROM users WHERE id = $1`, sess.UserID).Scan(&email)
			if email != nil {
				to = *email
			}
		}
	}
	addr, err := mail.ParseAddress(to)
	if err != nil {
		http.Error(w, "a valid recipient address is required", http.StatusBadRequest)
		return
	}
	// The bare address: "Ops <ops@example.com>" is a valid input, but RCPT TO
	// takes only the mailbox and the server would answer a syntax error.
	to = addr.Address
	respondConnTest(w, r, h.DB, h.Logger, "smtp.test",
		map[string]any{"host": cfg.Host, "port": cfg.EffectivePort(), "to": to}, 20*time.Second,
		func(ctx context.Context) (string, map[string]any, error) {
			if err := notify.SendTestEmail(ctx, cfg, to); err != nil {
				return "", nil, err
			}
			return "sent to " + to, map[string]any{"to": to}, nil
		})
}
