package crypto

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadOrCreateKeyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "encryption-key")
	active, first, err := LoadOrCreateKeyFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if active != "V1" {
		t.Fatalf("a new key file must be V1, got %q", active)
	}
	if _, err := NewKeyring(active, first); err != nil {
		t.Fatalf("generated key is not usable: %v", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", st.Mode().Perm())
	}
	// A new file keeps the bare format, the one the docs `cat` into
	// ENCRYPTION_KEY_V1.
	raw, _ := os.ReadFile(path)
	if strings.TrimSpace(string(raw)) != first["V1"] {
		t.Fatal("a new key file must hold the bare key")
	}
	_, second, err := LoadOrCreateKeyFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if first["V1"] != second["V1"] {
		t.Fatal("the key changed between two loads")
	}

	if err := os.WriteFile(path, []byte("not-a-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadOrCreateKeyFile(path); err == nil {
		t.Fatal("a corrupt key file must be an error, never silently replaced")
	}
}

// TestWriteKeyFileKeepsIDs covers a restore of an instance whose active key is
// not V1: the file must give back the same ids, or the restored rows (tagged
// with their key_id) cannot be decrypted.
func TestWriteKeyFileKeepsIDs(t *testing.T) {
	k1 := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	k2 := base64.StdEncoding.EncodeToString([]byte("fedcba9876543210fedcba9876543210"))
	dir := t.TempDir()

	path := filepath.Join(dir, "rotated")
	if err := WriteKeyFile(path, "V2", map[KeyID]string{"V1": k1, "V2": k2}); err != nil {
		t.Fatal(err)
	}
	active, keys, err := LoadOrCreateKeyFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if active != "V2" || keys["V1"] != k1 || keys["V2"] != k2 || len(keys) != 2 {
		t.Fatalf("got active %q and %d keys, want V2 with V1 and V2", active, len(keys))
	}
	if err := WriteKeyFile(path, "V2", map[KeyID]string{"V2": k2}); err == nil {
		t.Fatal("an existing key file must never be overwritten")
	}

	// A lone V1 keeps the legacy bare format.
	legacy := filepath.Join(dir, "legacy")
	if err := WriteKeyFile(legacy, "V1", map[KeyID]string{"V1": k1}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(legacy)
	if strings.TrimSpace(string(raw)) != k1 {
		t.Fatal("a lone V1 key must be written bare")
	}

	// Lower-case ids are the same ids (ENCRYPTION_KEY_ACTIVE_ID is upper-cased).
	lower := filepath.Join(dir, "lower")
	if err := os.WriteFile(lower, []byte("v3:"+k2+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if active, _, err := LoadOrCreateKeyFile(lower); err != nil || active != "V3" {
		t.Fatalf("got %q, %v; want V3", active, err)
	}
}
