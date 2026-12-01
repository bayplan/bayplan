package k8s

import (
	"reflect"
	"sort"
	"strings"
)

// maxChanges caps the paths reported per object: a replaced spec would list
// hundreds, and "…" says there are more.
const maxChanges = 20

// ObjectChanges returns the dotted paths where two versions of the same
// object differ, ignoring what the API server rewrites on every write
// (resourceVersion, generation, managedFields, timestamps) and status, which
// controllers own. Comparing the live object with the result of an apply
// (or a dry-run apply) is a server-side diff: defaults and mutating webhooks
// are already in both, so only what the manifest really changes shows up.
// Lists are compared whole (their path is reported once). Pure.
func ObjectChanges(before, after map[string]any) []string {
	var out []string
	diffValues("", strip(before), strip(after), &out)
	sort.Strings(out)
	if len(out) > maxChanges {
		out = append(out[:maxChanges], "…")
	}
	return out
}

func strip(obj map[string]any) map[string]any {
	out := make(map[string]any, len(obj))
	for k, v := range obj {
		if k == "status" {
			continue
		}
		out[k] = v
	}
	if md, ok := obj["metadata"].(map[string]any); ok {
		m := make(map[string]any, len(md))
		for k, v := range md {
			switch k {
			case "managedFields", "resourceVersion", "generation", "creationTimestamp", "uid", "selfLink":
				continue
			}
			m[k] = v
		}
		out["metadata"] = m
	}
	return out
}

func diffValues(path string, a, b any, out *[]string) {
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if aok && bok {
		keys := map[string]bool{}
		for k := range am {
			keys[k] = true
		}
		for k := range bm {
			keys[k] = true
		}
		for k := range keys {
			p := k
			if path != "" {
				p = path + "." + pathKey(k)
			} else {
				p = pathKey(k)
			}
			diffValues(p, am[k], bm[k], out)
		}
		return
	}
	if !reflect.DeepEqual(a, b) {
		*out = append(*out, path)
	}
}

// pathKey quotes a key that would make the dotted path ambiguous (label and
// annotation keys carry dots and slashes).
func pathKey(k string) string {
	if strings.ContainsAny(k, "./") {
		return "[" + k + "]"
	}
	return k
}
