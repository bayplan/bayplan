package settings

import (
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/bayplan/bayplan/internal/crypto"
)

// RewriteSecrets re-encrypts with the active key, in place, the {keyId,
// ciphertext} objects (the serialized Secret) of a JSON document decoded into
// any. It returns how many it changed and how many it could not decrypt
// (left untouched: they were already unusable). It is pure (no DB) so it can
// be tested; `bayplan reencrypt` and Store.Set both use it.
func RewriteSecrets(doc any, kr *crypto.Keyring) (changed, skipped int, err error) {
	switch v := doc.(type) {
	case map[string]any:
		if isSecret(v) {
			keyID, _ := v["keyId"].(string)
			if keyID == kr.ActiveID() || keyID == "" {
				return 0, 0, nil
			}
			ctB64, _ := v["ciphertext"].(string)
			ct, err := base64.StdEncoding.DecodeString(ctB64)
			if err != nil {
				return 0, 0, fmt.Errorf("ciphertext is not base64: %w", err)
			}
			if len(ct) == 0 {
				return 0, 0, nil
			}
			plain, err := kr.Decrypt(keyID, ct)
			if err != nil {
				return 0, 1, nil
			}
			newID, enc, err := kr.Encrypt(plain)
			if err != nil {
				return 0, 0, err
			}
			v["keyId"] = newID
			v["ciphertext"] = base64.StdEncoding.EncodeToString(enc)
			return 1, 0, nil
		}
		for _, child := range v {
			c, s, err := RewriteSecrets(child, kr)
			if err != nil {
				return changed, skipped, err
			}
			changed += c
			skipped += s
		}
	case []any:
		for _, child := range v {
			c, s, err := RewriteSecrets(child, kr)
			if err != nil {
				return changed, skipped, err
			}
			changed += c
			skipped += s
		}
	}
	return changed, skipped, nil
}

// isSecret recognizes the serialized form of Secret: exactly the two keys. A
// user object with those same keys plus others is not touched.
func isSecret(m map[string]any) bool {
	if len(m) != 2 {
		return false
	}
	_, a := m["keyId"].(string)
	_, b := m["ciphertext"].(string)
	return a && b
}

// withActiveKey returns raw with every Secret under a non-active key
// re-encrypted with the active one. Handlers merge a partial save over the
// cached section, and that cache may still hold ciphertexts from before a
// `bayplan reencrypt` run by another process: writing them back verbatim would
// undo the rotation, and once the old key is removed those secrets would be
// lost. Re-encrypting on every write makes the rotation stick whatever the
// cache holds.
func withActiveKey(raw []byte, kr *crypto.Keyring) ([]byte, error) {
	if kr == nil {
		return raw, nil
	}
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	changed, _, err := RewriteSecrets(doc, kr)
	if err != nil || changed == 0 {
		return raw, err
	}
	return json.Marshal(doc)
}
