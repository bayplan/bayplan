// Package netguard holds the one rule every outbound dialer of the server
// applies (webhooks, git clones, registry probes, AI providers): the cloud
// metadata services are never a valid destination, whatever DNS says. It is
// checked on the RESOLVED address, in the dialer's control hook, which is the
// check a hostname cannot bypass.
package netguard

import (
	"context"
	"errors"
	"net"
	"strings"
	"syscall"
)

// metadataHosts are the metadata endpoints that are not link-local and would
// slip past IsLinkLocalUnicast: AWS IMDS over IPv6 and Alibaba Cloud ECS.
var metadataHosts = []net.IP{
	net.ParseIP("fd00:ec2::254"),
	net.ParseIP("100.100.100.200"),
}

// IsMetadata reports whether ip is a link-local address (169.254.0.0/16,
// fe80::/10, including their IPv4-mapped forms) or one of the known
// non-link-local metadata endpoints.
func IsMetadata(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true
	}
	for _, m := range metadataHosts {
		if ip.Equal(m) {
			return true
		}
	}
	return false
}

// ErrMetadata is the error of a connection refused by Control.
var ErrMetadata = errors.New("the address points to a link-local address (cloud metadata); not allowed")

// Control is a net.Dialer ControlContext that refuses a metadata address,
// already resolved: set it on a dialer to apply the rule to everything it
// connects to.
func Control(_ context.Context, _, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	if HostIsMetadata(host) {
		return ErrMetadata
	}
	return nil
}

// HostIsMetadata is IsMetadata for the host part of a dialed address. A zoned
// IPv6 literal (fe80::1%eth0) does not parse with its zone, and link-local is
// exactly where zones appear: the zone is dropped before checking. Every
// dialer hook uses this, not net.ParseIP on the raw host.
func HostIsMetadata(host string) bool {
	host, _, _ = strings.Cut(host, "%")
	ip := net.ParseIP(host)
	return ip != nil && IsMetadata(ip)
}
