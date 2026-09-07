// Package pats issues and authenticates long-lived personal access tokens
// (PATs) for the remote MCP connector. Tokens look like svr_pat_<random>;
// only a SHA-256 hash is persisted and the plaintext is returned exactly once.
package pats

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// Token kinds. A row is either a user-minted personal access token or one half
// of an OAuth grant; all three live in one table so authentication, account
// resolution, metering and revocation share a single code path.
const (
	KindPAT          = "pat"
	KindOAuthAccess  = "oauth_access"
	KindOAuthRefresh = "oauth_refresh"
)

// Prefix identifies PAT bearer tokens so the API auth middleware can route
// them away from OIDC JWT verification.
const Prefix = "svr_pat_"

// OAuth-issued tokens carry their own prefixes so the kind is legible in logs
// and so a refresh token presented as a bearer is rejected by shape rather
// than by a database lookup.
const (
	PrefixOAuthAccess  = "svr_oat_"
	PrefixOAuthRefresh = "svr_ort_"
)

// prefixes maps every issued token prefix to its kind.
var prefixes = map[string]string{
	Prefix:             KindPAT,
	PrefixOAuthAccess:  KindOAuthAccess,
	PrefixOAuthRefresh: KindOAuthRefresh,
}

// prefixForKind is the inverse of prefixes.
var prefixForKind = map[string]string{
	KindPAT:          Prefix,
	KindOAuthAccess:  PrefixOAuthAccess,
	KindOAuthRefresh: PrefixOAuthRefresh,
}

var (
	ErrNotFound    = errors.New("personal access token not found")
	ErrInvalid     = errors.New("personal access token is invalid, revoked, or expired")
	ErrInvalidKind = errors.New("invalid token kind or client pairing")
)

// Token is the persisted metadata for one PAT. The plaintext never appears
// here; CreateResult carries it once.
type Token struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Kind       string     `json:"kind,omitempty"`
	ClientID   string     `json:"client_id,omitempty"`
	Scope      string     `json:"scope,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

// CreateResult pairs the stored metadata with the one-time plaintext.
type CreateResult struct {
	Token     Token  `json:"token"`
	Plaintext string `json:"plaintext"`
}

// Identity is the snapshot of the owning identity, matching what the OIDC
// verifier would produce so account resolution behaves identically.
type Identity struct {
	Issuer  string
	Subject string
	// AccountID is the owning account. The OIDC path resolves this from the
	// identities table; carrying it here lets the OAuth token endpoint mint a
	// refresh replacement without a second lookup.
	AccountID string
	// Kind is one of the Kind* constants, so the auth middleware can reject a
	// refresh token presented as a bearer.
	Kind string
	// Scope is the granted OAuth scope string, empty for user-minted PATs.
	Scope string
	// ClientID owns the token for OAuth kinds, empty for user-minted PATs.
	// The token endpoint checks it so one client cannot refresh another's
	// grant even if it somehow obtains the refresh token.
	ClientID string
	// TokenID identifies the authenticating row, for refresh rotation.
	TokenID string
}

// CreateInput describes a new token. A zero TTL means no expiry.
type CreateInput struct {
	AccountID string
	Issuer    string
	Subject   string
	Name      string
	TTL       time.Duration
	// Kind defaults to KindPAT when empty.
	Kind string
	// ClientID is required for OAuth kinds and must be empty for KindPAT.
	ClientID string
	// Scope is the granted OAuth scope string, ignored for KindPAT.
	Scope string
	// RotatedFrom links a refresh replacement to the token it supersedes.
	RotatedFrom string
}

type Store interface {
	Create(context.Context, CreateInput) (CreateResult, error)
	List(ctx context.Context, accountID string) ([]Token, error)
	Revoke(ctx context.Context, accountID, tokenID string) error
	// RevokeByID revokes without an account scope, for the OAuth revocation
	// endpoint where the caller proves possession of the token itself.
	RevokeByID(ctx context.Context, tokenID string) error
	// Authenticate resolves a plaintext token to its owning identity,
	// updating last_used_at. Returns ErrInvalid for unknown, revoked, or
	// expired tokens.
	Authenticate(ctx context.Context, plaintext string) (Identity, error)
}

// IsPAT reports whether a bearer token is one this package issued, of any
// kind, so the auth middleware routes it away from OIDC JWT verification.
func IsPAT(token string) bool {
	_, ok := KindFromToken(token)
	return ok
}

// KindFromToken reports the kind encoded in a token's prefix.
func KindFromToken(token string) (string, bool) {
	for prefix, kind := range prefixes {
		if strings.HasPrefix(token, prefix) {
			return kind, true
		}
	}
	return "", false
}

func newPlaintext(kind string) (string, error) {
	prefix, ok := prefixForKind[kind]
	if !ok {
		return "", ErrInvalidKind
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(buf), nil
}

// normalizeKind defaults a blank kind to KindPAT and validates the pairing of
// kind and client_id that the database also enforces.
func normalizeKind(input CreateInput) (CreateInput, error) {
	if input.Kind == "" {
		input.Kind = KindPAT
	}
	if _, ok := prefixForKind[input.Kind]; !ok {
		return input, ErrInvalidKind
	}
	if input.Kind == KindPAT && input.ClientID != "" {
		return input, ErrInvalidKind
	}
	if input.Kind != KindPAT && input.ClientID == "" {
		return input, ErrInvalidKind
	}
	return input, nil
}

func hash(plaintext string) []byte {
	sum := sha256.Sum256([]byte(plaintext))
	return sum[:]
}
