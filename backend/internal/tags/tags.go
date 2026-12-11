// Package tags holds the tags the panel keeps for clusters and for the objects
// of their caches: `key` or `key=value`, one value per key, stored in the
// panel's database (see "Tags" in docs/ARCHITECTURE.md).
package tags

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// MaxPerTarget caps the tags of one cluster or object: tags are for grouping,
// and a long list stops being readable in a row of the UI.
const MaxPerTarget = 20

// Tag is one tag. An empty Value is a plain tag ("critical").
type Tag struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

func (t Tag) String() string {
	if t.Value == "" {
		return t.Key
	}
	return t.Key + "=" + t.Value
}

// The syntax is the one of Kubernetes label keys and values, so a tag reads
// like a label and can be typed in a selector without quoting: no spaces, no
// '=', ',' or '!'. Keys are lowercase (normalized), values keep their case.
var (
	keyNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,61}[a-z0-9])?$`)
	prefixRe  = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
	valueRe   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]{0,61}[A-Za-z0-9])?$`)
)

// ErrInvalid is wrapped by every validation error.
var ErrInvalid = errors.New("invalid tag")

func validKey(k string) bool {
	if prefix, name, ok := strings.Cut(k, "/"); ok {
		return prefixRe.MatchString(prefix) && keyNameRe.MatchString(name)
	}
	return keyNameRe.MatchString(k)
}

// Normalize validates a tag set and returns it sorted by key, with the keys
// lowercased. Duplicate keys are an error rather than "last wins": silently
// dropping one of two values the user typed would lose data.
func Normalize(in []Tag) ([]Tag, error) {
	if len(in) > MaxPerTarget {
		return nil, fmt.Errorf("%w: at most %d tags", ErrInvalid, MaxPerTarget)
	}
	out := make([]Tag, 0, len(in))
	seen := map[string]bool{}
	for _, t := range in {
		k := strings.ToLower(strings.TrimSpace(t.Key))
		v := strings.TrimSpace(t.Value)
		if !validKey(k) {
			return nil, fmt.Errorf("%w: key %q (letters, digits, '-', '_', '.', at most 63, optional prefix/)", ErrInvalid, t.Key)
		}
		if v != "" && !valueRe.MatchString(v) {
			return nil, fmt.Errorf("%w: value %q of %q (letters, digits, '-', '_', '.', at most 63)", ErrInvalid, t.Value, k)
		}
		if seen[k] {
			return nil, fmt.Errorf("%w: duplicate key %q", ErrInvalid, k)
		}
		seen[k] = true
		out = append(out, Tag{Key: k, Value: v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// Equal says whether two normalized sets are the same.
func Equal(a, b []Tag) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Strings renders a set as ["key", "key=value"], for the audit log.
func Strings(ts []Tag) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.String()
	}
	return out
}

// Term is one condition of a selector.
type Term struct {
	Key   string
	Value string
	// Op: "exists" (key), "!exists" (!key), "=" (key=value), "!=" (key!=value).
	Op string
}

// Selector is a list of terms that must all hold (AND).
type Selector []Term

// ParseSelector parses "env=prod,critical,!deprecated,team!=payments". The
// syntax is the subset of Kubernetes label selectors that a tag needs; the
// frontend mirrors it in lib/tags.ts. An empty string is an empty selector,
// which matches everything.
func ParseSelector(s string) (Selector, error) {
	var sel Selector
	for _, raw := range strings.Split(s, ",") {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		var t Term
		switch {
		case strings.HasPrefix(p, "!"):
			t = Term{Key: p[1:], Op: "!exists"}
		case strings.Contains(p, "!="):
			k, v, _ := strings.Cut(p, "!=")
			t = Term{Key: k, Value: v, Op: "!="}
		case strings.Contains(p, "="):
			k, v, _ := strings.Cut(p, "=")
			t = Term{Key: k, Value: v, Op: "="}
		default:
			t = Term{Key: p, Op: "exists"}
		}
		t.Key = strings.ToLower(strings.TrimSpace(t.Key))
		t.Value = strings.TrimSpace(t.Value)
		if !validKey(t.Key) {
			return nil, fmt.Errorf("%w: selector key %q", ErrInvalid, t.Key)
		}
		if t.Value != "" && !valueRe.MatchString(t.Value) {
			return nil, fmt.Errorf("%w: selector value %q", ErrInvalid, t.Value)
		}
		sel = append(sel, t)
	}
	return sel, nil
}

// Matches says whether a tag set satisfies every term.
func (s Selector) Matches(ts []Tag) bool {
	for _, t := range s {
		v, ok := lookup(ts, t.Key)
		switch t.Op {
		case "exists":
			if !ok {
				return false
			}
		case "!exists":
			if ok {
				return false
			}
		case "=":
			if !ok || v != t.Value {
				return false
			}
		case "!=":
			// Like Kubernetes: an object without the key satisfies key!=value.
			if ok && v == t.Value {
				return false
			}
		}
	}
	return true
}

func lookup(ts []Tag, key string) (string, bool) {
	for _, t := range ts {
		if t.Key == key {
			return t.Value, true
		}
	}
	return "", false
}
