package registries

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A plain-HTTP registry with token auth advertises an http realm on its own
// host: accepted in plain-HTTP mode, refused over https mode (and a realm on
// another host is refused in both).
func TestPlainHTTPOwnRealm(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/":
			if r.Header.Get("Authorization") == "" {
				w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="reg"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/token":
			_, _ = w.Write([]byte(`{"token":"t"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	if err := ValidatePlainHTTP(context.Background(), &Registry{Server: host, Username: "u", Password: "p"}); err != nil {
		t.Fatalf("plain-HTTP registry with its own http realm: %v", err)
	}
}
