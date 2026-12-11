package helm

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bayplan/bayplan/internal/netguard"
)

// A Helm repo URL at a cloud metadata address is refused at connect time.
func TestProbeRefusesMetadataURL(t *testing.T) {
	r, err := NewRepos(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.Probe(ctx, Repo{URL: "http://169.254.169.254/latest"}, ""); !errors.Is(err, netguard.ErrMetadata) {
		t.Fatalf("want ErrMetadata, got %v", err)
	}
}

func TestSameOrigin(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"https://charts.example.com/stable", "https://charts.example.com/stable/x-1.0.0.tgz", true},
		{"https://charts.example.com", "https://CHARTS.example.com/x.tgz", true},
		{"https://charts.example.com", "https://cdn.example.net/x.tgz", false},
		{"https://charts.example.com", "http://charts.example.com/x.tgz", false},
		{"https://charts.example.com", "https://charts.example.com:8443/x.tgz", false},
	}
	for _, c := range cases {
		if got := sameOrigin(c.a, c.b); got != c.want {
			t.Errorf("sameOrigin(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
