// Package oidc implements SSO login with any OpenID Connect provider (Entra ID,
// Keycloak, Okta, Google…): Authorization Code + PKCE, ID token verification,
// identity and group extraction with configurable claim names, and the
// Microsoft Graph fallback when Entra ID cannot fit the groups in the token. It
// replaces the old entra package, which only supported a Microsoft tenant fixed
// through environment variables.
//
// It ends in the same place as local login: a session created with
// session.Manager.Create and a role resolved via rbac.
package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/bayplan/bayplan/internal/netguard"
)

// Config is what is needed to build a Provider. It comes from settings (see
// Manager), not from the environment.
type Config struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	RedirectURL  string
	Scopes       []string
	// UsernameClaim is the claim used as users.username. Empty =
	// preferred_username, falling back to email and finally to the subject.
	UsernameClaim string
	// GroupsClaim is the claim carrying the group list. Empty = the provider
	// emits no groups and only users with a manually assigned role get in.
	GroupsClaim string
}

// Provider bundles a provider's OAuth2 client and ID token verifier. OIDC
// discovery makes a network call, so it is built once (per configuration) and
// reused on every login.
type Provider struct {
	OAuth2   oauth2.Config
	Verifier *gooidc.IDTokenVerifier
	cfg      Config
}

// New discovers the issuer's configuration and prepares the OAuth2 client for
// Authorization Code + PKCE.
func New(ctx context.Context, cfg Config) (*Provider, error) {
	issuer := strings.TrimRight(strings.TrimSpace(cfg.Issuer), "/")
	oidcProvider, err := gooidc.NewProvider(ctx, issuer)
	if err != nil {
		return nil, fmt.Errorf("oidc: failed discovering configuration of %q: %w", issuer, err)
	}

	scopes := cfg.Scopes
	if len(scopes) == 0 {
		scopes = []string{gooidc.ScopeOpenID, "profile", "email"}
	}
	if !containsScope(scopes, gooidc.ScopeOpenID) {
		scopes = append([]string{gooidc.ScopeOpenID}, scopes...)
	}

	oauth2Cfg := oauth2.Config{
		ClientID:     cfg.ClientID,
		ClientSecret: cfg.ClientSecret,
		RedirectURL:  cfg.RedirectURL,
		Endpoint:     oidcProvider.Endpoint(),
		Scopes:       scopes,
	}
	verifier := oidcProvider.Verifier(&gooidc.Config{ClientID: cfg.ClientID})

	return &Provider{OAuth2: oauth2Cfg, Verifier: verifier, cfg: cfg}, nil
}

// Discover only checks that the issuer publishes its discovery document. The
// Settings validation uses it to reject a misspelled issuer before saving it,
// without needing the client secret.
func Discover(ctx context.Context, issuer string) error {
	_, err := gooidc.NewProvider(ctx, strings.TrimRight(strings.TrimSpace(issuer), "/"))
	if err != nil {
		return fmt.Errorf("oidc: issuer %q does not answer OIDC discovery: %w", issuer, err)
	}
	return nil
}

func containsScope(scopes []string, want string) bool {
	for _, s := range scopes {
		if s == want {
			return true
		}
	}
	return false
}

// AuthCodeURL builds the authorization URL with PKCE S256.
func (p *Provider) AuthCodeURL(state, codeChallenge string) string {
	return p.OAuth2.AuthCodeURL(state,
		oauth2.SetAuthURLParam("code_challenge", codeChallenge),
		oauth2.SetAuthURLParam("code_challenge_method", "S256"),
	)
}

// Exchange swaps the authorization code for tokens, including the PKCE
// code_verifier.
func (p *Provider) Exchange(ctx context.Context, code, codeVerifier string) (*oauth2.Token, error) {
	return p.OAuth2.Exchange(ctx, code, oauth2.SetAuthURLParam("code_verifier", codeVerifier))
}

// IsMicrosoftIssuer says whether the issuer is Entra ID, the only provider for
// which the group fallback via Microsoft Graph makes sense.
func IsMicrosoftIssuer(issuer string) bool {
	return strings.Contains(issuer, "login.microsoftonline.com") || strings.Contains(issuer, "sts.windows.net")
}

// ParseClaims verifies the ID token and extracts the identity according to the
// configured claim names. It is the only place that knows the token's shape.
func (p *Provider) ParseClaims(ctx context.Context, rawIDToken string) (IDClaims, error) {
	idToken, err := p.Verifier.Verify(ctx, rawIDToken)
	if err != nil {
		return IDClaims{}, fmt.Errorf("oidc: failed verifying id_token: %w", err)
	}
	var raw map[string]json.RawMessage
	if err := idToken.Claims(&raw); err != nil {
		return IDClaims{}, fmt.Errorf("oidc: failed decoding claims: %w", err)
	}
	return ExtractClaims(raw, idToken.Subject, p.cfg.UsernameClaim, p.cfg.GroupsClaim), nil
}

// errMetadata: the address resolves to the cloud metadata range.
var errMetadata = errors.New("oidc: the address points to a link-local address (cloud metadata); not allowed")

// probeHTTPClient: the connection test's client, guarded against link-local
// addresses after DNS resolution (a name pointing there does not slip by).
func probeHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		ControlContext: func(_ context.Context, _, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if ip := net.ParseIP(host); ip != nil && netguard.IsMetadata(ip) {
				return errMetadata
			}
			return nil
		},
	}
	return &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DialContext: dialer.DialContext, Proxy: http.ProxyFromEnvironment}}
}

// probeCode is an authorization code no provider ever issued: exchanging it
// can only fail, and HOW it fails tells whether the client was accepted.
const probeCode = "bayplan-connection-test-invalid-code"

// CheckClient checks the issuer's discovery AND the client credentials,
// without a user: it exchanges a code that cannot exist. A provider checks the
// client before the code, so "invalid_grant" means the client id and secret
// were accepted, while "invalid_client"/"unauthorized_client" means they were
// not. Discover alone (what saving does) cannot catch a wrong secret, which
// otherwise only shows up as a failed login.
func CheckClient(ctx context.Context, issuer, clientID, clientSecret, redirectURL string) (string, error) {
	// Discovery and the token endpoint it names go through a client that
	// refuses cloud metadata addresses at connect time, like every other
	// outbound integration: the test reports what the endpoint answered.
	client := probeHTTPClient()
	ctx = gooidc.ClientContext(ctx, client)
	ctx = context.WithValue(ctx, oauth2.HTTPClient, client)
	issuer = strings.TrimRight(strings.TrimSpace(issuer), "/")
	p, err := gooidc.NewProvider(ctx, issuer)
	if err != nil {
		return "", fmt.Errorf("oidc: issuer %q does not answer OIDC discovery: %w", issuer, err)
	}
	// Both ways of sending the client credentials, explicitly. With the
	// auto-detected style oauth2 retries in the body after a header failure
	// and returns that second error: a provider that only takes
	// client_secret_basic (the OIDC default) answers invalid_grant to the
	// header and invalid_client to the body, and the test would report a
	// working client as rejected. Accepted if either style gets past the client.
	exchange := func(style oauth2.AuthStyle, secret string) error {
		ep := p.Endpoint()
		ep.AuthStyle = style
		cfg := oauth2.Config{ClientID: clientID, ClientSecret: secret, RedirectURL: redirectURL, Endpoint: ep}
		_, err := cfg.Exchange(ctx, probeCode)
		return err
	}
	var first error
	for _, style := range []oauth2.AuthStyle{oauth2.AuthStyleInHeader, oauth2.AuthStyleInParams} {
		msg, err := classifyProbeExchange(exchange(style, clientSecret))
		if err == nil {
			// invalid_grant proves the client only if the provider judges the
			// client before the code. Some reject a malformed code first and
			// answer invalid_grant whatever the secret: a control exchange
			// with a secret that cannot be right must be REJECTED AS A CLIENT.
			// Anything else (invalid_grant again, a network error, a 429)
			// leaves the credentials unconfirmed.
			if !isClientRejection(exchange(style, clientSecret+"-bayplan-control")) {
				return "", errors.New("oidc: discovery OK, but the client credentials could not be confirmed (the provider did not reject a wrong secret as a client)")
			}
			return msg, nil
		}
		if first == nil {
			first = err
		}
	}
	return "", first
}

// isClientRejection: the token endpoint refused the client itself.
func isClientRejection(err error) bool {
	var re *oauth2.RetrieveError
	return errors.As(err, &re) && (re.ErrorCode == "invalid_client" || re.ErrorCode == "unauthorized_client")
}

// classifyProbeExchange turns the error of the impossible exchange into the
// test result. Pure, so the provider-specific cases are unit tested.
func classifyProbeExchange(err error) (string, error) {
	if err == nil {
		// A provider that accepted a made-up code is broken or not OIDC.
		return "", fmt.Errorf("oidc: the token endpoint accepted an invalid code")
	}
	var re *oauth2.RetrieveError
	if !errors.As(err, &re) {
		return "", fmt.Errorf("oidc: token endpoint unreachable: %w", err)
	}
	desc := strings.TrimSpace(re.ErrorDescription)
	switch re.ErrorCode {
	// Only invalid_grant proves the client authenticated: the code is judged
	// after the client. invalid_request may come before client authentication
	// (redirect_uri or PKCE checks), so it falls to "not confirmed" below.
	case "invalid_grant":
		return "discovery OK, client credentials accepted", nil
	case "invalid_client", "unauthorized_client":
		if desc == "" {
			desc = re.ErrorCode
		}
		return "", fmt.Errorf("oidc: the provider rejects the client id or secret: %s", desc)
	case "":
		return "", fmt.Errorf("oidc: token endpoint answered HTTP %d", re.Response.StatusCode)
	}
	// Anything else neither proves nor disproves the credentials, and some
	// providers answer a wrong secret with access_denied: not reported as OK,
	// or a broken secret would be saved under a green result.
	if desc != "" {
		desc = ": " + desc
	}
	return "", fmt.Errorf("oidc: discovery OK, but the client credentials could not be confirmed (the provider answered %s%s)", re.ErrorCode, desc)
}
