package netguard

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"time"
)

// Proxy is http.ProxyFromEnvironment for the guarded transports. The dialer's
// Control only sees the address it connects to: behind an egress proxy that is
// the proxy's, and the proxy resolves and reaches the target, so a name that
// points at a metadata address would get through. When a proxy is used, the
// target host is resolved here first and refused if any of its addresses is a
// metadata one. (The proxy resolves the name again; a name that changes its
// answer in between is beyond what a client can check. Keep the metadata
// addresses out of the proxy's reach as well.)
func Proxy(req *http.Request) (*url.URL, error) {
	u, err := http.ProxyFromEnvironment(req)
	if err != nil || u == nil {
		return u, err
	}
	if err := checkHost(req.Context(), req.URL.Hostname()); err != nil {
		return nil, err
	}
	return u, nil
}

// lookup is replaced in tests.
var lookup = net.DefaultResolver.LookupIPAddr

func checkHost(ctx context.Context, host string) error {
	if HostIsMetadata(host) {
		return ErrMetadata
	}
	if net.ParseIP(host) != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	addrs, err := lookup(ctx, host)
	if err != nil {
		// Let the proxy report a name it cannot resolve either.
		return nil
	}
	for _, a := range addrs {
		if IsMetadata(a.IP) {
			return ErrMetadata
		}
	}
	return nil
}
