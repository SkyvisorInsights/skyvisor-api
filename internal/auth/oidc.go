package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

var ErrInvalidToken = errors.New("invalid identity token")

// Authentication methods recorded on Principal.Method.
const (
	// MethodOIDC is an interactive sign-in. Only these callers may manage
	// tokens or approve OAuth grants.
	MethodOIDC = "oidc"
	// MethodPAT is a user-minted personal access token.
	MethodPAT = "pat"
	// MethodOAuth is a delegated OAuth access token held by a registered
	// client, and is the only method whose Scopes are enforced.
	MethodOAuth = "oauth"
)

type Principal struct {
	Issuer        string `json:"issuer"`
	Subject       string `json:"subject"`
	Email         string `json:"email,omitempty"`
	EmailVerified bool   `json:"email_verified,omitempty"`
	Name          string `json:"name,omitempty"`
	// Method records how the caller authenticated: "oidc" (default), "pat", or
	// "oauth". Only "oidc" callers may manage tokens or approve OAuth grants;
	// see requireOIDC.
	Method string `json:"-"`
	// Scopes are the granted OAuth scopes, set only when Method is "oauth".
	// An empty slice on the "oidc" and "pat" paths means unrestricted: those
	// credentials represent the user directly rather than a delegated grant.
	Scopes []string `json:"-"`
}

// HasScope reports whether the principal may exercise the named scope.
// Credentials that are not delegated OAuth grants carry no scope list and are
// unrestricted, so they satisfy every scope.
func (p Principal) HasScope(scope string) bool {
	if p.Method != "oauth" {
		return true
	}
	for _, s := range p.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

type Verifier interface {
	Verify(context.Context, string) (Principal, error)
}

type OIDCVerifier struct {
	verifier *oidc.IDTokenVerifier
}

func NewOIDCVerifier(ctx context.Context, issuerURL, audience string) (*OIDCVerifier, error) {
	return newOIDCVerifier(ctx, issuerURL, audience, &http.Client{Timeout: 10 * time.Second})
}

func newOIDCVerifier(ctx context.Context, issuerURL, audience string, client *http.Client) (*OIDCVerifier, error) {
	ctx = oidc.ClientContext(ctx, client)
	provider, err := oidc.NewProvider(ctx, issuerURL)
	if err != nil {
		return nil, fmt.Errorf("discover OIDC provider: %w", err)
	}
	return &OIDCVerifier{verifier: provider.Verifier(&oidc.Config{ClientID: audience})}, nil
}

func (v *OIDCVerifier) Verify(ctx context.Context, rawToken string) (Principal, error) {
	token, err := v.verifier.Verify(ctx, rawToken)
	if err != nil {
		return Principal{}, ErrInvalidToken
	}
	var claims struct {
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
		Name          string `json:"name"`
	}
	if err := token.Claims(&claims); err != nil {
		return Principal{}, ErrInvalidToken
	}
	subject := strings.TrimSpace(token.Subject)
	if subject == "" || len(subject) > 255 {
		return Principal{}, ErrInvalidToken
	}
	return Principal{
		Issuer:        token.Issuer,
		Subject:       subject,
		Email:         claims.Email,
		EmailVerified: claims.EmailVerified,
		Name:          claims.Name,
	}, nil
}

type principalContextKey struct{}

func WithPrincipal(ctx context.Context, principal Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, principal)
}

func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	principal, ok := ctx.Value(principalContextKey{}).(Principal)
	return principal, ok && principal.Subject != ""
}

var _ Verifier = (*OIDCVerifier)(nil)
