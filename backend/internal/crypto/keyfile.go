package crypto

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// LegacyKeyFileID is the key id of a key file holding a bare key, the only
// format there was before ids were stored: every such file was generated (or
// restored) as V1.
const LegacyKeyFileID KeyID = "V1"

// LoadOrCreateKeyFile returns the keys stored at path (and the active id),
// creating the file (0600, one random key, V1) the first time. It exists for
// the all-in-one mode (one container, one volume), where nobody hands the
// server a key through the environment: the key lives in the data volume,
// next to the data. That is weaker than keeping it apart from the database
// backup, which is why the environment keys still win when they are set.
//
// Format: either a bare base64 key (= V1, what a new volume gets), or one
// `<ID>:<base64 key>` line per key with the active one first. The second form
// is written by a restore whose keys are not just V1: the rows of the dump
// carry their key id, so loading a V2 key as V1 would leave them undecryptable.
func LoadOrCreateKeyFile(path string) (KeyID, map[KeyID]string, error) {
	raw, err := os.ReadFile(path)
	if err == nil {
		return parseKeyFile(path, string(raw))
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", nil, fmt.Errorf("crypto: failed to read %s: %w", path, err)
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", nil, fmt.Errorf("crypto: failed to generate key: %w", err)
	}
	key := base64.StdEncoding.EncodeToString(buf)
	created, err := writeKeyFile(path, LegacyKeyFileID, map[KeyID]string{LegacyKeyFileID: key})
	if err != nil {
		return "", nil, err
	}
	if !created {
		// O_EXCL lost the race against another process: use its key.
		return LoadOrCreateKeyFile(path)
	}
	return LegacyKeyFileID, map[KeyID]string{LegacyKeyFileID: key}, nil
}

// WriteKeyFile stores keys at path (0600) without overwriting an existing
// file. A lone V1 key keeps the bare format, so the file stays usable as
// `ENCRYPTION_KEY_V1="$(cat encryption-key)"`.
func WriteKeyFile(path string, active KeyID, keys map[KeyID]string) error {
	if _, ok := keys[active]; !ok {
		return fmt.Errorf("crypto: the active key %q is not in the key set", active)
	}
	created, err := writeKeyFile(path, active, keys)
	if err != nil {
		return err
	}
	if !created {
		return fmt.Errorf("crypto: %s already exists", path)
	}
	return nil
}

func writeKeyFile(path string, active KeyID, keys map[KeyID]string) (created bool, err error) {
	var content string
	if active == LegacyKeyFileID && len(keys) == 1 {
		content = keys[active] + "\n"
	} else {
		ids := make([]string, 0, len(keys))
		for id := range keys {
			if id != active {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		for _, id := range append([]string{active}, ids...) {
			content += id + ":" + keys[id] + "\n"
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, fmt.Errorf("crypto: %w", err)
	}
	// O_EXCL: two processes starting at once must not each write their own key.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, fmt.Errorf("crypto: failed to create %s: %w", path, err)
	}
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		return false, fmt.Errorf("crypto: failed to write %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return false, fmt.Errorf("crypto: failed to write %s: %w", path, err)
	}
	return true, nil
}

// parseKeyFile reads either format. Errors never quote the content: it is key
// material.
func parseKeyFile(path, content string) (KeyID, map[KeyID]string, error) {
	bad := fmt.Errorf("crypto: %s does not hold a base64 32-byte key (or <ID>:<key> lines)", path)
	var lines []string
	for _, l := range strings.Split(content, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	valid := func(k string) bool {
		dec, err := base64.StdEncoding.DecodeString(k)
		return err == nil && len(dec) == 32
	}
	// The base64 alphabet has no ':', so a bare key is never mistaken for an
	// <ID>:<key> line.
	if len(lines) == 1 && !strings.Contains(lines[0], ":") {
		if !valid(lines[0]) {
			return "", nil, bad
		}
		return LegacyKeyFileID, map[KeyID]string{LegacyKeyFileID: lines[0]}, nil
	}
	if len(lines) == 0 {
		return "", nil, bad
	}
	var active KeyID
	keys := map[KeyID]string{}
	for _, l := range lines {
		id, key, ok := strings.Cut(l, ":")
		// Upper case, like ENCRYPTION_KEY_<ID> in internal/config: "v2" and
		// "V2" are the same key id.
		id = strings.ToUpper(strings.TrimSpace(id))
		key = strings.TrimSpace(key)
		if !ok || id == "" || !valid(key) {
			return "", nil, bad
		}
		if _, dup := keys[id]; dup {
			return "", nil, fmt.Errorf("crypto: %s repeats key id %q", path, id)
		}
		if active == "" {
			active = id
		}
		keys[id] = key
	}
	return active, keys, nil
}
