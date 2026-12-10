package oidc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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
	// nor as a success: an unconfirmed answer is a failed test.
	if _, err := classifyProbeExchange(rerr("invalid_request", "redirect_uri mismatch")); err == nil || !strings.Contains(err.Error(), "could not be confirmed") {
		t.Errorf("invalid_request: expected not confirmed, got %v", err)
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
	for _, code := range []string{"temporarily_unavailable", "access_denied"} {
		if _, err := classifyProbeExchange(rerr(code, "")); err == nil || !strings.Contains(err.Error(), "could not be confirmed") {
			t.Errorf("%s: expected not confirmed, got %v", code, err)
		}
	}
}

// A provider that only takes client_secret_basic answers the body style with
// invalid_client: the test must still report the client as accepted, from
// the header attempt.
func TestCheckClientBasicOnlyProvider(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"issuer":"` + srv.URL + `","authorization_endpoint":"` + srv.URL + `/auth","token_endpoint":"` + srv.URL + `/token","jwks_uri":"` + srv.URL + `/jwks"}`))
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			if id, sec, ok := r.BasicAuth(); ok && id == "app" && sec == "s3cr3t" {
				_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
				return
			}
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if msg, err := CheckClient(context.Background(), srv.URL, "app", "s3cr3t", srv.URL+"/cb"); err != nil || !strings.Contains(msg, "accepted") {
		t.Fatalf("right secret: got %q, %v", msg, err)
	}
	if _, err := CheckClient(context.Background(), srv.URL, "app", "wrong", srv.URL+"/cb"); err == nil || !strings.Contains(err.Error(), "rejects the client") {
		t.Fatalf("wrong secret: got %v", err)
	}
}

// A provider that rejects the made-up code before checking the client answers
// invalid_grant whatever the secret: the control exchange (a secret that
// cannot be right) also gets invalid_grant, so nothing is confirmed.
func TestCheckClientCodeFirstProvider(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"issuer":"` + srv.URL + `","authorization_endpoint":"` + srv.URL + `/auth","token_endpoint":"` + srv.URL + `/token","jwks_uri":"` + srv.URL + `/jwks"}`))
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"AADSTS9002313: Invalid request"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if _, err := CheckClient(context.Background(), srv.URL, "app", "s3cr3t", srv.URL+"/cb"); err == nil || !strings.Contains(err.Error(), "could not be confirmed") {
		t.Fatalf("code-first provider: got %v", err)
	}
}

// A transient error on the control exchange (here a 429) is not a client
// rejection: the credentials stay unconfirmed instead of turning green.
func TestCheckClientControlNeedsClientRejection(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"issuer":"` + srv.URL + `","authorization_endpoint":"` + srv.URL + `/auth","token_endpoint":"` + srv.URL + `/token","jwks_uri":"` + srv.URL + `/jwks"}`))
		case "/token":
			_, sec, _ := r.BasicAuth()
			if strings.Contains(sec+r.FormValue("client_secret"), "control") {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if _, err := CheckClient(context.Background(), srv.URL, "app", "wrong", srv.URL+"/cb"); err == nil || !strings.Contains(err.Error(), "could not be confirmed") {
		t.Fatalf("429 on the control: got %v", err)
	}
}
