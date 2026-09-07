// Package oauth implements the thin OAuth 2.1 authorization server that lets
// MCP clients connect without a human pasting a token.
//
// Skyvisor is not a general-purpose identity provider: it owns no passwords and
// runs no login of its own. Authorization reuses the OIDC login the web app
// already performs, and the tokens this package authorizes are minted through
// the existing pats store, so account resolution, metering and revocation stay
// on one code path. What lives here is the protocol surface: dynamic client
// registration, single-use authorization codes, and PKCE.
package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/url"
	"strings"
	"time"
)

// Scopes. Deliberately coarse: a delegated agent either reads or also acts.
// Finer scopes are easy to add later and impossible to take away, so the
// initial grant stays small.
const (
	ScopeRead = "skyvisor:read"
	ScopeAct  = "skyvisor:act"
)

// CodeTTL bounds how long an authorization code is redeemable. OAuth 2.1
// recommends at most 60 seconds; the code crosses only a browser redirect, so
// it never needs longer.
const CodeTTL = 60 * time.Second

// AccessTokenTTL and RefreshTokenTTL bound the issued grant. A short access
// token limits the blast radius of a leak; the refresh token is what keeps the
// connector working without sending the user back through consent.
const (
	AccessTokenTTL  = time.Hour
	RefreshTokenTTL = 90 * 24 * time.Hour
)

var (
	ErrClientNotFound = errors.New("oauth client not found")
	ErrInvalidCode    = errors.New("authorization code is unknown or expired")
	// ErrCodeReplayed is returned when a code that was already redeemed is
	// presented again. This is not an ordinary failure: it means either a
	// buggy client or an intercepted code, so the caller revokes the grant.
	ErrCodeReplayed = errors.New("authorization code has already been redeemed")
	ErrInvalidInput = errors.New("invalid registration input")
)

// Client is a dynamically registered public client. No secret is stored:
// registration is open, so issuing credentials would mint secrets for
// unauthenticated callers. Every client authenticates by PKCE instead.
type Client struct {
	ClientID                string    `json:"client_id"`
	ClientName              string    `json:"client_name"`
	RedirectURIs            []string  `json:"redirect_uris"`
	GrantTypes              []string  `json:"grant_types"`
	ResponseTypes           []string  `json:"response_types"`
	TokenEndpointAuthMethod string    `json:"token_endpoint_auth_method"`
	Scope                   string    `json:"scope"`
	SoftwareID              string    `json:"software_id,omitempty"`
	SoftwareVersion         string    `json:"software_version,omitempty"`
	CreatedAt               time.Time `json:"client_id_issued_at_time"`
}

// AllowsRedirect reports whether uri is registered for this client.
//
// The comparison is exact. Prefix or wildcard matching is the classic
// redirect_uri vulnerability: it lets an attacker who controls any path or
// subdomain under a registered origin receive authorization codes. Clients
// register the exact URI they will use, so exactness costs them nothing.
func (c Client) AllowsRedirect(uri string) bool {
	for _, registered := range c.RedirectURIs {
		if subtle.ConstantTimeCompare([]byte(registered), []byte(uri)) == 1 {
			return true
		}
	}
	return false
}

// RegisterInput is an RFC 7591 dynamic client registration request, reduced to
// the fields this server honours.
type RegisterInput struct {
	ClientName      string   `json:"client_name"`
	RedirectURIs    []string `json:"redirect_uris"`
	Scope           string   `json:"scope"`
	SoftwareID      string   `json:"software_id"`
	SoftwareVersion string   `json:"software_version"`
	GrantTypes      []string `json:"grant_types"`
	ResponseTypes   []string `json:"response_types"`
	// TokenEndpointAuthMethod is accepted so a compliant client's request
	// parses, but only "none" is honoured; see Validate.
	TokenEndpointAuthMethod string `json:"token_endpoint_auth_method"`
}

const (
	maxClientNameLength = 120
	maxRedirectURIs     = 10
	maxRedirectURILen   = 2000
)

// Validate normalizes a registration request and rejects what this server will
// not issue for.
func (in *RegisterInput) Validate() error {
	in.ClientName = strings.TrimSpace(in.ClientName)
	if in.ClientName == "" {
		in.ClientName = "Unnamed MCP client"
	}
	if len(in.ClientName) > maxClientNameLength {
		in.ClientName = in.ClientName[:maxClientNameLength]
	}
	if len(in.RedirectURIs) == 0 {
		return errInput("redirect_uris is required")
	}
	if len(in.RedirectURIs) > maxRedirectURIs {
		return errInput("too many redirect_uris")
	}
	cleaned := make([]string, 0, len(in.RedirectURIs))
	for _, raw := range in.RedirectURIs {
		uri := strings.TrimSpace(raw)
		if uri == "" || len(uri) > maxRedirectURILen {
			return errInput("redirect_uris entries must be non-empty absolute URIs")
		}
		if err := validateRedirectURI(uri); err != nil {
			return err
		}
		cleaned = append(cleaned, uri)
	}
	in.RedirectURIs = cleaned

	if in.TokenEndpointAuthMethod != "" && in.TokenEndpointAuthMethod != "none" {
		return errInput("only public clients are supported; token_endpoint_auth_method must be \"none\"")
	}
	in.TokenEndpointAuthMethod = "none"

	scope, err := NormalizeScope(in.Scope)
	if err != nil {
		return err
	}
	in.Scope = scope

	for _, gt := range in.GrantTypes {
		if gt != "authorization_code" && gt != "refresh_token" {
			return errInput("unsupported grant_type: " + gt)
		}
	}
	if len(in.GrantTypes) == 0 {
		in.GrantTypes = []string{"authorization_code", "refresh_token"}
	}
	for _, rt := range in.ResponseTypes {
		if rt != "code" {
			return errInput("unsupported response_type: " + rt)
		}
	}
	if len(in.ResponseTypes) == 0 {
		in.ResponseTypes = []string{"code"}
	}
	return nil
}

// validateRedirectURI enforces the transport rules from RFC 8252: a redirect
// must be absolute, must not carry a fragment, and must be either HTTPS, a
// loopback HTTP address, or a private-use scheme such as an app's own.
func validateRedirectURI(uri string) error {
	parsed, err := url.Parse(uri)
	if err != nil {
		return errInput("redirect_uri is not a valid URI: " + uri)
	}
	if !parsed.IsAbs() {
		return errInput("redirect_uri must be absolute: " + uri)
	}
	if parsed.Fragment != "" {
		return errInput("redirect_uri must not contain a fragment: " + uri)
	}
	switch parsed.Scheme {
	case "https":
		if parsed.Host == "" {
			return errInput("redirect_uri must include a host: " + uri)
		}
		return nil
	case "http":
		// Plaintext is acceptable only to loopback, where it never leaves the
		// user's machine. Anything else would expose the code in transit.
		if isLoopbackHost(parsed.Hostname()) {
			return nil
		}
		return errInput("http redirect_uri is only allowed for loopback addresses: " + uri)
	default:
		// Private-use scheme (native app). RFC 8252 wants it dotted, which
		// also stops a client claiming a bare scheme like "mcp:".
		if strings.Contains(parsed.Scheme, ".") {
			return nil
		}
		return errInput("private-use redirect_uri scheme must contain a dot: " + uri)
	}
}

func isLoopbackHost(host string) bool {
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}

// NormalizeScope validates a requested scope string and returns it with
// duplicates removed and a deterministic order. An empty request defaults to
// read-only: a client that asks for nothing gets the least it could mean.
func NormalizeScope(requested string) (string, error) {
	fields := strings.Fields(requested)
	if len(fields) == 0 {
		return ScopeRead, nil
	}
	var act bool
	for _, f := range fields {
		switch f {
		case ScopeRead:
		case ScopeAct:
			act = true
		default:
			return "", errInput("unsupported scope: " + f)
		}
	}
	// Acting implies reading; granting act alone would produce a token that
	// can write but not read back what it wrote.
	if act {
		return ScopeRead + " " + ScopeAct, nil
	}
	return ScopeRead, nil
}

// ScopeList splits a scope string into its members.
func ScopeList(scope string) []string {
	return strings.Fields(scope)
}

// CodeInput describes an authorization code about to be issued. It is built
// only after the user has approved the grant through the web consent screen.
type CodeInput struct {
	ClientID      string
	AccountID     string
	Issuer        string
	Subject       string
	RedirectURI   string
	CodeChallenge string
	Scope         string
	Resource      string
}

// AuthorizationCode is a redeemed code's payload, returned by ConsumeCode.
type AuthorizationCode struct {
	ClientID      string
	AccountID     string
	Issuer        string
	Subject       string
	RedirectURI   string
	CodeChallenge string
	Scope         string
	Resource      string
}

// Store persists registered clients and in-flight authorization codes.
type Store interface {
	RegisterClient(ctx context.Context, in RegisterInput) (Client, error)
	GetClient(ctx context.Context, clientID string) (Client, error)
	// CreateCode issues a single-use code and returns its plaintext.
	CreateCode(ctx context.Context, in CodeInput) (string, error)
	// ConsumeCode atomically marks a code redeemed and returns its payload.
	// It returns ErrCodeReplayed when the code was already redeemed, so the
	// caller can revoke the grant rather than merely refusing.
	ConsumeCode(ctx context.Context, code string) (AuthorizationCode, error)
	// DeleteExpiredCodes prunes codes past their expiry.
	DeleteExpiredCodes(ctx context.Context) (int64, error)
}

// VerifyPKCE checks a code_verifier against the stored S256 challenge.
//
// Only S256 is accepted. The "plain" method offers no protection against an
// attacker who has already intercepted the authorization request, which is the
// exact threat PKCE exists to address.
func VerifyPKCE(verifier, challenge string) bool {
	if !ValidCodeVerifier(verifier) {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(challenge)) == 1
}

// ValidCodeVerifier enforces the RFC 7636 length and character rules.
func ValidCodeVerifier(verifier string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	for _, r := range verifier {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case r == '-', r == '.', r == '_', r == '~':
		default:
			return false
		}
	}
	return true
}

// ValidCodeChallenge checks that a challenge is a plausible base64url-encoded
// SHA-256 digest, so a malformed one is refused at the authorize step rather
// than silently never matching at the token step.
func ValidCodeChallenge(challenge string) bool {
	if len(challenge) != 43 {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(challenge)
	return err == nil
}

func newClientID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "svc_" + hex.EncodeToString(buf), nil
}

func newCode() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "svr_code_" + hex.EncodeToString(buf), nil
}

func hashCode(code string) []byte {
	sum := sha256.Sum256([]byte(code))
	return sum[:]
}

func errInput(msg string) error {
	return errors.Join(ErrInvalidInput, errors.New(msg))
}
