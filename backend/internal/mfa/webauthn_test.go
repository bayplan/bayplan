package mfa

import (
	"errors"
	"strings"
	"testing"
)

func TestRelyingParty(t *testing.T) {
	cases := []struct {
		publicURL, host string
		rpID, origin    string
		err             error
	}{
		{"https://bayplan.example.com", "evil.example.net", "bayplan.example.com", "https://bayplan.example.com", nil},
		{"https://bayplan.example.com:8443/", "x", "bayplan.example.com", "https://bayplan.example.com:8443", nil},
		{"http://localhost:8080", "localhost:5173", "localhost", "http://localhost:8080", nil},
		// No public URL: only a localhost browser gets passkeys; any other
		// Host header would let the client pick the domain.
		{"", "localhost:8080", "localhost", "http://localhost:8080", nil},
		{"", "127.0.0.1:8080", "", "", ErrPasskeysUnavailable},
		{"", "bayplan.example.com", "", "", ErrPasskeysUnavailable},
		{"not a url", "bayplan.example.com", "", "", ErrPasskeysUnavailable},
		{"http://10.0.0.5:8080", "10.0.0.5:8080", "", "", ErrPasskeysUnavailable},
	}
	for _, c := range cases {
		rp, err := RelyingParty(c.publicURL, c.host, false)
		if c.err != nil {
			if !errors.Is(err, c.err) {
				t.Errorf("%q/%q: err = %v, want %v", c.publicURL, c.host, err, c.err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%q/%q: %v", c.publicURL, c.host, err)
		}
		if rp.Config.RPID != c.rpID || len(rp.Config.RPOrigins) != 1 || rp.Config.RPOrigins[0] != c.origin {
			t.Errorf("%q/%q: rp = %s %v", c.publicURL, c.host, rp.Config.RPID, rp.Config.RPOrigins)
		}
	}
}

func TestFactors(t *testing.T) {
	if (Factors{}).Any() || len((Factors{}).Methods()) != 0 {
		t.Fatal("no factors")
	}
	if m := (Factors{TOTP: true, Passkeys: 2}).Methods(); strings.Join(m, ",") != "passkey,totp" {
		t.Fatalf("methods = %v (passkey must come first)", m)
	}
	if !(Factors{Passkeys: 1}).Any() || !(Factors{TOTP: true}).Any() {
		t.Fatal("one factor is enough")
	}
}

func TestCleanName(t *testing.T) {
	if cleanName("  ") != "Passkey" || cleanName("Mac\x00 de Ana\n") != "Mac de Ana" || len([]rune(cleanName(strings.Repeat("ñ", 80)))) != 60 {
		t.Fatal("cleanName")
	}
}

func TestOriginDropsDefaultPort(t *testing.T) {
	for in, want := range map[[2]string]string{
		{"https", "Bayplan.Example.com:443"}: "https://bayplan.example.com",
		{"http", "x:80"}:                     "http://x",
		{"https", "x:8443"}:                  "https://x:8443",
		{"http", "localhost:8080"}:           "http://localhost:8080",
		{"https", "[2001:db8::1]:443"}:       "https://[2001:db8::1]",
	} {
		if got := Origin(in[0], in[1]); got != want {
			t.Errorf("%v: %s, want %s", in, got, want)
		}
	}
}

func TestRelyingPartyLocalhostHTTPS(t *testing.T) {
	rp, err := RelyingParty("", "localhost:8443", true)
	if err != nil || rp.Config.RPOrigins[0] != "https://localhost:8443" {
		t.Fatalf("localhost over TLS: %v %v", rp, err)
	}
}
