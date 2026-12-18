package ldap

import (
	"context"
	"log/slog"
	"sync"

	"github.com/bayplan/bayplan/internal/settings"
)

// Manager keeps the active configuration, with the bind password decrypted,
// and reloads it when the auth.ldap section changes, like oidc.Manager. It
// does not hold connections: each login dials, so a directory restart or a
// changed certificate is picked up without anything to invalidate.
type Manager struct {
	store  *settings.Store
	logger *slog.Logger

	mu      sync.RWMutex
	cfg     Config
	active  bool
	lastErr error
}

func NewManager(store *settings.Store, logger *slog.Logger) *Manager {
	m := &Manager{store: store, logger: logger}
	store.Subscribe(func(key string) {
		if key == settings.KeyLDAP {
			m.Reload(context.Background())
		}
	})
	return m
}

// Reload re-reads the section. A failure (undecryptable password, invalid
// settings stored by hand) disables LDAP login and leaves the error for the
// Settings UI; it never brings the process down.
func (m *Manager) Reload(ctx context.Context) {
	var s Settings
	if err := m.store.Get(ctx, settings.KeyLDAP, &s); err != nil {
		m.set(Config{Settings: s}, false, err)
		return
	}
	s = s.Normalize().WithDefaults()
	if !s.Enabled {
		m.set(Config{Settings: s}, false, nil)
		return
	}
	if err := s.Validate(); err != nil {
		m.set(Config{Settings: s}, false, err)
		return
	}
	pw := ""
	if s.BindPassword.IsSet() {
		var err error
		if pw, err = m.store.DecryptSecret(s.BindPassword); err != nil {
			m.set(Config{Settings: s}, false, err)
			return
		}
	}
	m.set(Config{Settings: s, BindPassword: pw}, true, nil)
}

func (m *Manager) set(cfg Config, active bool, err error) {
	m.mu.Lock()
	m.cfg, m.active, m.lastErr = cfg, active, err
	m.mu.Unlock()
	switch {
	case err != nil:
		m.logger.Error("ldap: login unavailable", "url", cfg.URL, "error", err)
	case active:
		m.logger.Info("ldap: login enabled", "url", cfg.URL)
	}
}

// Current returns the configuration if LDAP login is enabled and valid.
func (m *Manager) Current() (Config, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg, m.active
}

// Enabled says whether LDAP login is active.
func (m *Manager) Enabled() bool {
	_, ok := m.Current()
	return ok
}

// DisplayName is the label the login screen shows, "" for the default.
func (m *Manager) DisplayName() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.active {
		return ""
	}
	return m.cfg.DisplayName
}

// LastError is the reason LDAP is not active, if it is enabled and failed.
func (m *Manager) LastError() error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.lastErr
}
