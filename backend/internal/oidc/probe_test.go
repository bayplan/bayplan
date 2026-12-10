package oidc

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"golang.org/x/oauth2"
)

// What the impossible code exchange answers decides the connection test: the
// client is accepted only when the provider got past it to complain about
// the code.
func TestClassifyProbeExchange(t *testing.T) {
	rerr := func(code, desc string) error {
		return &oauth2.RetrieveError{Response: &http.Response{StatusCode: 400}, ErrorCode: code, ErrorDescription: desc}
	}
	if msg, err := classifyProbeExchange(rerr("invalid_grant", "AADSTS70000")); err != nil || !strings.Contains(msg, "accepted") {
		t.Errorf("invalid_grant: expected accepted, got %q, %v", msg, err)
	}
	// invalid_request can be answered before the client is authenticated, so
	// it must not be reported as accepted credentials.
	if msg, err := classifyProbeExchange(rerr("invalid_request", "redirect_uri mismatch")); err != nil || !strings.Contains(msg, "not confirmed") {
		t.Errorf("invalid_request: expected not confirmed, got %q, %v", msg, err)
	}
	for _, e := range []error{rerr("invalid_client", "Invalid client credentials"), rerr("unauthorized_client", "")} {
		if _, err := classifyProbeExchange(e); err == nil || !strings.Contains(err.Error(), "rejects the client") {
			t.Errorf("%v: expected client rejected, got %v", e, err)
		}
	}
	if _, err := classifyProbeExchange(errors.New("dial tcp: connection refused")); err == nil {
		t.Error("network error must fail")
	}
	if _, err := classifyProbeExchange(nil); err == nil {
		t.Error("an accepted fake code must fail")
	}
	if msg, err := classifyProbeExchange(rerr("temporarily_unavailable", "")); err != nil || !strings.Contains(msg, "not confirmed") {
		t.Errorf("unknown code: got %q, %v", msg, err)
	}
}
