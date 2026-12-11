package backup

import (
	"context"
	"errors"
	"testing"

	"github.com/bayplan/bayplan/internal/netguard"
)

// An S3 endpoint at a cloud metadata address is refused at connect time, and
// the error says why (not the SDK's retried "StatusCode: 0").
func TestProbeRefusesMetadataEndpoint(t *testing.T) {
	err := Probe(context.Background(), &Target{Endpoint: "http://169.254.169.254", Bucket: "b", Region: "us-east-1", AccessKeyID: "a", SecretAccessKey: "s"})
	if !errors.Is(err, netguard.ErrMetadata) {
		t.Fatalf("want ErrMetadata, got %v", err)
	}
}
