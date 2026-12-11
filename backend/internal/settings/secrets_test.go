package settings

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/bayplan/bayplan/internal/crypto"
)

// TestWithActiveKey covers a section saved from a cache that predates a
// `bayplan reencrypt`: its old-key secret must reach the DB under the active
// key, or removing the old key afterwards would lose it.
func TestWithActiveKey(t *testing.T) {
	k1 := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	k2 := base64.StdEncoding.EncodeToString([]byte("fedcba9876543210fedcba9876543210"))
	old, err := crypto.NewKeyring("V1", map[string]string{"V1": k1})
	if err != nil {
		t.Fatal(err)
	}
	kr, err := crypto.NewKeyring("V2", map[string]string{"V1": k1, "V2": k2})
	if err != nil {
		t.Fatal(err)
	}
	keyID, ct, err := old.Encrypt([]byte("hunter2"))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(SMTP{Host: "smtp.example", Password: Secret{KeyID: keyID, Ciphertext: ct}})

	out, err := withActiveKey(raw, kr)
	if err != nil {
		t.Fatal(err)
	}
	var got SMTP
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got.Password.KeyID != "V2" || got.Host != "smtp.example" {
		t.Fatalf("got key %q host %q, want V2 and the other fields intact", got.Password.KeyID, got.Host)
	}
	plain, err := kr.Decrypt(got.Password.KeyID, got.Password.Ciphertext)
	if err != nil || string(plain) != "hunter2" {
		t.Fatalf("re-encrypted secret does not decrypt to the original: %v", err)
	}

	// Already under the active key: written as it came.
	again, err := withActiveKey(out, kr)
	if err != nil || string(again) != string(out) {
		t.Fatalf("a section already under the active key must not change: %v", err)
	}
}
