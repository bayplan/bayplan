package dockerenv

import "testing"

func TestHasTagOrDigest(t *testing.T) {
	for ref, want := range map[string]bool{
		"nginx":                      false,
		"nginx:1.27":                 true,
		"registry:5000/app":          false,
		"registry:5000/app:v1":       true,
		"ghcr.io/org/app@sha256:abc": true,
		"docker.io/library/redis":    false,
	} {
		if got := hasTagOrDigest(ref); got != want {
			t.Errorf("hasTagOrDigest(%q) = %v, want %v", ref, got, want)
		}
	}
}
