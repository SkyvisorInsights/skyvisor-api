package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

func challengeFor(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

const testVerifier = "abcdefghijklmnopqrstuvwxyz0123456789-._~ABCDEF"

func TestVerifyPKCE(t *testing.T) {
	t.Parallel()
	challenge := challengeFor(testVerifier)

	if !VerifyPKCE(testVerifier, challenge) {
		t.Fatal("matching verifier rejected")
	}
	// The whole point of PKCE: a different verifier must not redeem a code.
	if VerifyPKCE("zzzz"+testVerifier[4:], challenge) {
		t.Fatal("mismatched verifier accepted")
	}
	// A verifier below the RFC 7636 minimum has too little entropy to be
	// protective, so it is refused rather than hashed.
	if VerifyPKCE("short", challengeFor("short")) {
		t.Fatal("short verifier accepted")
	}
	if VerifyPKCE(strings.Repeat("a", 129), challengeFor(strings.Repeat("a", 129))) {
		t.Fatal("over-long verifier accepted")
	}
	if VerifyPKCE("has spaces and !!", challengeFor("has spaces and !!")) {
		t.Fatal("verifier with illegal characters accepted")
	}
}

func TestValidCodeChallenge(t *testing.T) {
	t.Parallel()
	if !ValidCodeChallenge(challengeFor(testVerifier)) {
		t.Fatal("valid challenge rejected")
	}
	for _, bad := range []string{"", "tooshort", strings.Repeat("a", 44), "!!!" + strings.Repeat("a", 40)} {
		if ValidCodeChallenge(bad) {
			t.Fatalf("invalid challenge accepted: %q", bad)
		}
	}
}

func TestNormalizeScope(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in, want string
		wantErr  bool
	}{
		{in: "", want: ScopeRead},
		{in: ScopeRead, want: ScopeRead},
		{in: ScopeAct, want: ScopeRead + " " + ScopeAct},
		{in: ScopeRead + " " + ScopeAct, want: ScopeRead + " " + ScopeAct},
		{in: ScopeAct + " " + ScopeAct, want: ScopeRead + " " + ScopeAct},
		{in: "skyvisor:admin", wantErr: true},
		{in: ScopeRead + " nonsense", wantErr: true},
	} {
		got, err := NormalizeScope(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("NormalizeScope(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("NormalizeScope(%q) error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("NormalizeScope(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRegisterInputValidate(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		in      RegisterInput
		wantErr bool
	}{
		"https redirect": {in: RegisterInput{RedirectURIs: []string{"https://app.example.com/cb"}}},
		"loopback http":  {in: RegisterInput{RedirectURIs: []string{"http://127.0.0.1:9231/callback"}}},
		"localhost http": {in: RegisterInput{RedirectURIs: []string{"http://localhost:9231/callback"}}},
		"private scheme": {in: RegisterInput{RedirectURIs: []string{"com.example.app:/oauth"}}},
		// Plaintext to a public host would expose the code in transit.
		"remote http":      {in: RegisterInput{RedirectURIs: []string{"http://evil.example.com/cb"}}, wantErr: true},
		"no redirect":      {in: RegisterInput{}, wantErr: true},
		"relative":         {in: RegisterInput{RedirectURIs: []string{"/callback"}}, wantErr: true},
		"fragment":         {in: RegisterInput{RedirectURIs: []string{"https://app.example.com/cb#x"}}, wantErr: true},
		"bare scheme":      {in: RegisterInput{RedirectURIs: []string{"mcp:/oauth"}}, wantErr: true},
		"confidential":     {in: RegisterInput{RedirectURIs: []string{"https://a.example.com/cb"}, TokenEndpointAuthMethod: "client_secret_basic"}, wantErr: true},
		"bad grant":        {in: RegisterInput{RedirectURIs: []string{"https://a.example.com/cb"}, GrantTypes: []string{"password"}}, wantErr: true},
		"bad respone type": {in: RegisterInput{RedirectURIs: []string{"https://a.example.com/cb"}, ResponseTypes: []string{"token"}}, wantErr: true},
		"bad scope":        {in: RegisterInput{RedirectURIs: []string{"https://a.example.com/cb"}, Scope: "root"}, wantErr: true},
	} {
		in := tc.in
		err := in.Validate()
		if tc.wantErr && err == nil {
			t.Fatalf("%s: expected error", name)
		}
		if !tc.wantErr && err != nil {
			t.Fatalf("%s: unexpected error: %v", name, err)
		}
	}
}

func TestClientAllowsRedirectIsExact(t *testing.T) {
	t.Parallel()
	c := Client{RedirectURIs: []string{"https://app.example.com/cb"}}
	if !c.AllowsRedirect("https://app.example.com/cb") {
		t.Fatal("registered URI rejected")
	}
	// Prefix matching is the classic redirect_uri vulnerability: any of these
	// would hand an attacker the authorization code.
	for _, bad := range []string{
		"https://app.example.com/cb/../evil",
		"https://app.example.com/cb2",
		"https://app.example.com/cb?next=https://evil.example.com",
		"https://evil.example.com/cb",
		"http://app.example.com/cb",
	} {
		if c.AllowsRedirect(bad) {
			t.Fatalf("unregistered URI accepted: %s", bad)
		}
	}
}

func newTestCode(t *testing.T, store *MemoryStore) string {
	t.Helper()
	code, err := store.CreateCode(context.Background(), CodeInput{
		ClientID:      "svc_test",
		AccountID:     "acct-1",
		Issuer:        "https://issuer.test",
		Subject:       "oidc|alice",
		RedirectURI:   "https://app.example.com/cb",
		CodeChallenge: challengeFor(testVerifier),
		Scope:         ScopeRead,
	})
	if err != nil {
		t.Fatalf("create code: %v", err)
	}
	return code
}

func TestConsumeCodeIsSingleUse(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	code := newTestCode(t, store)

	granted, err := store.ConsumeCode(context.Background(), code)
	if err != nil {
		t.Fatalf("first redemption: %v", err)
	}
	if granted.AccountID != "acct-1" || granted.Scope != ScopeRead {
		t.Fatalf("unexpected grant: %+v", granted)
	}

	// A second redemption must not merely fail: it must be reported as a
	// replay, which is what triggers revoking the grant.
	replayed, err := store.ConsumeCode(context.Background(), code)
	if !errors.Is(err, ErrCodeReplayed) {
		t.Fatalf("second redemption error = %v, want ErrCodeReplayed", err)
	}
	if replayed.AccountID != "acct-1" || replayed.ClientID != "svc_test" {
		t.Fatalf("replay must identify the grant to revoke, got %+v", replayed)
	}
}

func TestConsumeCodeRejectsExpired(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	code := newTestCode(t, store)

	// Move the clock past the code's lifetime.
	store.now = func() time.Time { return time.Now().UTC().Add(CodeTTL + time.Second) }

	if _, err := store.ConsumeCode(context.Background(), code); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("expired code error = %v, want ErrInvalidCode", err)
	}
}

func TestConsumeCodeRejectsUnknown(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	if _, err := store.ConsumeCode(context.Background(), "svr_code_nope"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("unknown code error = %v, want ErrInvalidCode", err)
	}
}

func TestDeleteExpiredCodes(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	newTestCode(t, store)
	store.now = func() time.Time { return time.Now().UTC().Add(CodeTTL + time.Second) }
	n, err := store.DeleteExpiredCodes(context.Background())
	if err != nil {
		t.Fatalf("delete expired: %v", err)
	}
	if n != 1 {
		t.Fatalf("deleted %d, want 1", n)
	}
}

func TestGetClientUnknown(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	if _, err := store.GetClient(context.Background(), "svc_missing"); !errors.Is(err, ErrClientNotFound) {
		t.Fatalf("error = %v, want ErrClientNotFound", err)
	}
}
