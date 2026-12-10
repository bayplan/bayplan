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
