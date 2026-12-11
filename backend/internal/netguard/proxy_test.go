package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
)

func TestProxyRefusesMetadataTargets(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://proxy.example:3128")
	t.Setenv("HTTP_PROXY", "http://proxy.example:3128")
	t.Setenv("NO_PROXY", "")
	old := lookup
	t.Cleanup(func() { lookup = old })
	lookup = func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host == "metadata.attacker.example" {
			return []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}}, nil
		}
		return []net.IPAddr{{IP: net.ParseIP("203.0.113.7")}}, nil
	}
	for url, wantErr := range map[string]bool{
		"https://metadata.attacker.example/index.yaml": true,
		"http://169.254.169.254/latest/":               true,
		"https://[fd00:ec2::254]/":                     true,
		"https://charts.example.com/index.yaml":        false,
	} {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		u, err := Proxy(req)
		if wantErr != errors.Is(err, ErrMetadata) {
			t.Errorf("%s: err=%v, want metadata error=%v", url, err, wantErr)
		}
		if !wantErr && (u == nil || u.Host != "proxy.example:3128") {
			t.Errorf("%s: proxy %v", url, u)
		}
	}
}
