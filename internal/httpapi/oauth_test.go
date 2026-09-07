package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/billing"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/oauth"
	"github.com/SkyvisorInsights/skyvisor-api/internal/pats"
	"github.com/SkyvisorInsights/skyvisor-api/internal/trips"
	"github.com/SkyvisorInsights/skyvisor-api/internal/watches"
)

// oauthHarness is a router wired with the OAuth authorization server plus the
// stores it needs, and the redirect URI the fake client registers.
type oauthHarness struct {
	router      http.Handler
	oauthStore  *oauth.MemoryStore
	patStore    *pats.MemoryStore
	redirectURI string
}

const (
	testCodeVerifier = "abcdefghijklmnopqrstuvwxyz0123456789-._~ABCDEF"
	testRedirectURI  = "http://127.0.0.1:9231/callback"
)

func newOAuthHarness() *oauthHarness {
	oauthStore := oauth.NewMemoryStore()
	patStore := pats.NewMemoryStore()
	return &oauthHarness{
		oauthStore:  oauthStore,
		patStore:    patStore,
		redirectURI: testRedirectURI,
		router: New(Dependencies{
			Auth:     fakeVerifier{},
			Accounts: accounts.NewMemoryStore(),
			Trips:    trips.NewMemoryStore(),
			Watches:  watches.NewMemoryStore(),
			PATs:     patStore,
			OAuth:    oauthStore,
			Flights: aviation.StaticSource{
				Flights: map[string]domain.Flight{
					"TP1363": {Number: "TP1363", Status: "scheduled", Airline: "TAP", DepartureIATA: "LIS", ArrivalIATA: "LHR"},
				},
			},
			Billing: billing.New(billing.Config{DevMode: true}),
			OAuthConfig: OAuthConfig{
				PublicBaseURL: "https://api.skyvisor.test",
				WebBaseURL:    "https://app.skyvisor.test",
			},
			Ready: func(context.Context) error { return nil },
		}),
	}
}

func (h *oauthHarness) do(t *testing.T, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	return rec
}

func (h *oauthHarness) postForm(t *testing.T, target string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return h.do(t, req)
}

// registerClient performs dynamic client registration and returns the client_id.
func (h *oauthHarness) registerClient(t *testing.T) string {
	t.Helper()
	body := `{"client_name":"Test Agent","redirect_uris":["` + h.redirectURI + `"]}`
	rec := h.do(t, httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("register = %d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		ClientID string `json:"client_id"`
		Secret   string `json:"client_secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode registration: %v", err)
	}
	if out.ClientID == "" {
		t.Fatal("registration returned no client_id")
	}
	// Open registration must never mint a credential.
	if out.Secret != "" {
		t.Fatal("registration returned a client_secret for a public client")
	}
	return out.ClientID
}

func challenge() string {
	// Precomputed by the oauth package's own helper semantics; recomputing here
	// keeps this test independent of unexported helpers.
	return oauthChallengeFor(testCodeVerifier)
}

// approve runs authorize + consent approval and returns the authorization code.
func (h *oauthHarness) approve(t *testing.T, clientID, scope, token string) string {
	t.Helper()
	body, err := json.Marshal(map[string]string{
		"client_id":      clientID,
		"redirect_uri":   h.redirectURI,
		"code_challenge": challenge(),
		"scope":          scope,
		"state":          "xyz",
	})
	if err != nil {
		t.Fatalf("marshal approval: %v", err)
	}
	rec := h.do(t, authenticatedRequest(http.MethodPost, "/v1/oauth/authorize", string(body), token))
	if rec.Code != http.StatusOK {
		t.Fatalf("approve = %d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		RedirectTo string `json:"redirect_to"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode approval: %v", err)
	}
	parsed, err := url.Parse(out.RedirectTo)
	if err != nil {
		t.Fatalf("parse redirect_to: %v", err)
	}
	if got := parsed.Query().Get("state"); got != "xyz" {
		t.Fatalf("state = %q, want xyz", got)
	}
	code := parsed.Query().Get("code")
	if code == "" {
		t.Fatalf("no code in redirect_to %q", out.RedirectTo)
	}
	return code
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
}

func (h *oauthHarness) redeem(t *testing.T, clientID, code, verifier string) (tokenResponse, *httptest.ResponseRecorder) {
	t.Helper()
	rec := h.postForm(t, "/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"code_verifier": {verifier},
		"client_id":     {clientID},
		"redirect_uri":  {h.redirectURI},
	})
	var out tokenResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode token: %v", err)
		}
	}
	return out, rec
}

// TestOAuthDiscoveryMetadata checks the two documents a client reads to find
// the authorization server. Every advertised URL must be the external one.
func TestOAuthDiscoveryMetadata(t *testing.T) {
	t.Parallel()
	h := newOAuthHarness()
	rec := h.do(t, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("metadata = %d", rec.Code)
	}
	var meta map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &meta); err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	for key, want := range map[string]string{
		"issuer":                 "https://api.skyvisor.test",
		"authorization_endpoint": "https://api.skyvisor.test/oauth/authorize",
		"token_endpoint":         "https://api.skyvisor.test/oauth/token",
		"registration_endpoint":  "https://api.skyvisor.test/oauth/register",
	} {
		if got, _ := meta[key].(string); got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
	}
	// Only S256 may be advertised: "plain" would defeat the purpose of PKCE.
	methods, _ := meta["code_challenge_methods_supported"].([]any)
	if len(methods) != 1 || methods[0] != "S256" {
		t.Fatalf("code_challenge_methods_supported = %v, want [S256]", methods)
	}
}

// TestOAuthFullFlowIssuesUsableToken walks the path a real MCP client takes and
// confirms the resulting token authenticates against the API.
func TestOAuthFullFlowIssuesUsableToken(t *testing.T) {
	t.Parallel()
	h := newOAuthHarness()
	clientID := h.registerClient(t)

	// The browser is sent to the web app's consent screen, because the API
	// holds no session and cannot know who is signed in.
	authorize := h.do(t, httptest.NewRequest(http.MethodGet,
		"/oauth/authorize?response_type=code&client_id="+clientID+
			"&redirect_uri="+url.QueryEscape(h.redirectURI)+
			"&code_challenge="+challenge()+"&code_challenge_method=S256&state=xyz", nil))
	if authorize.Code != http.StatusFound {
		t.Fatalf("authorize = %d body=%s", authorize.Code, authorize.Body.String())
	}
	location, err := url.Parse(authorize.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	if location.Host != "app.skyvisor.test" || location.Path != "/oauth/consent" {
		t.Fatalf("consent redirect = %s", location.String())
	}
	if location.Query().Get("client_id") != clientID {
		t.Fatalf("consent missing client_id: %s", location.RawQuery)
	}

	code := h.approve(t, clientID, oauth.ScopeRead, "alice-token")
	tok, rec := h.redeem(t, clientID, code, testCodeVerifier)
	if rec.Code != http.StatusOK {
		t.Fatalf("token = %d body=%s", rec.Code, rec.Body.String())
	}
	if tok.TokenType != "Bearer" || tok.AccessToken == "" || tok.RefreshToken == "" {
		t.Fatalf("unexpected token response: %+v", tok)
	}
	if tok.Scope != oauth.ScopeRead {
		t.Fatalf("scope = %q, want %q", tok.Scope, oauth.ScopeRead)
	}
	// Credentials must never be cached by an intermediary.
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}

	// The issued token must actually work against the API.
	me := h.do(t, authenticatedRequest(http.MethodGet, "/v1/me", "", tok.AccessToken))
	if me.Code != http.StatusOK {
		t.Fatalf("me with oauth token = %d body=%s", me.Code, me.Body.String())
	}
}

// TestOAuthReadOnlyScopeBlocksActions is the scope check that makes a
// read-only grant meaningful.
func TestOAuthReadOnlyScopeBlocksActions(t *testing.T) {
	t.Parallel()
	h := newOAuthHarness()
	clientID := h.registerClient(t)

	readOnly, rec := h.redeem(t, clientID, h.approve(t, clientID, oauth.ScopeRead, "alice-token"), testCodeVerifier)
	if rec.Code != http.StatusOK {
		t.Fatalf("token = %d body=%s", rec.Code, rec.Body.String())
	}

	// Reads are permitted.
	read := h.do(t, authenticatedRequest(http.MethodGet, "/v1/flights/TP1363", "", readOnly.AccessToken))
	if read.Code != http.StatusOK {
		t.Fatalf("read with read scope = %d body=%s", read.Code, read.Body.String())
	}

	// Writes are not, and the challenge names the scope that would suffice.
	write := h.do(t, authenticatedRequest(http.MethodPost, "/v1/trips",
		`{"name":"X","segments":[{"flight_number":"TP1363"}]}`, readOnly.AccessToken))
	if write.Code != http.StatusForbidden {
		t.Fatalf("write with read scope = %d body=%s", write.Code, write.Body.String())
	}
	if !strings.Contains(write.Header().Get("WWW-Authenticate"), "insufficient_scope") {
		t.Fatalf("WWW-Authenticate = %q", write.Header().Get("WWW-Authenticate"))
	}

	// The same flow with the act scope granted does permit the write.
	acting, rec := h.redeem(t, clientID, h.approve(t, clientID, oauth.ScopeAct, "alice-token"), testCodeVerifier)
	if rec.Code != http.StatusOK {
		t.Fatalf("act token = %d body=%s", rec.Code, rec.Body.String())
	}
	if acting.Scope != oauth.ScopeRead+" "+oauth.ScopeAct {
		t.Fatalf("act scope = %q", acting.Scope)
	}
	allowed := h.do(t, authenticatedRequest(http.MethodPost, "/v1/trips",
		`{"name":"X","segments":[{"flight_number":"TP1363"}]}`, acting.AccessToken))
	if allowed.Code != http.StatusCreated {
		t.Fatalf("write with act scope = %d body=%s", allowed.Code, allowed.Body.String())
	}
}

func TestOAuthTokenRejectsPKCEMismatch(t *testing.T) {
	t.Parallel()
	h := newOAuthHarness()
	clientID := h.registerClient(t)
	code := h.approve(t, clientID, oauth.ScopeRead, "alice-token")

	_, rec := h.redeem(t, clientID, code, "zzzz"+testCodeVerifier[4:])
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("pkce mismatch = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "invalid_grant") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestOAuthTokenRejectsCodeReplayAndRevokesGrant(t *testing.T) {
	t.Parallel()
	h := newOAuthHarness()
	clientID := h.registerClient(t)
	code := h.approve(t, clientID, oauth.ScopeRead, "alice-token")

	first, rec := h.redeem(t, clientID, code, testCodeVerifier)
	if rec.Code != http.StatusOK {
		t.Fatalf("first redemption = %d body=%s", rec.Code, rec.Body.String())
	}

	// Replaying the code is refused.
	_, replay := h.redeem(t, clientID, code, testCodeVerifier)
	if replay.Code != http.StatusBadRequest {
		t.Fatalf("replay = %d body=%s", replay.Code, replay.Body.String())
	}

	// A replay may mean the code was intercepted, so the tokens already
	// issued from it are revoked rather than left live.
	me := h.do(t, authenticatedRequest(http.MethodGet, "/v1/me", "", first.AccessToken))
	if me.Code != http.StatusUnauthorized {
		t.Fatalf("token after replay = %d, want 401 (grant should be revoked)", me.Code)
	}
}

func TestOAuthTokenRejectsWrongClientAndRedirect(t *testing.T) {
	t.Parallel()
	h := newOAuthHarness()
	clientID := h.registerClient(t)
	other := h.registerClient(t)

	// A code issued to one client must not be redeemable by another.
	code := h.approve(t, clientID, oauth.ScopeRead, "alice-token")
	_, rec := h.redeem(t, other, code, testCodeVerifier)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("cross-client redemption = %d body=%s", rec.Code, rec.Body.String())
	}

	// A mismatched redirect_uri at redemption is refused too.
	code = h.approve(t, clientID, oauth.ScopeRead, "alice-token")
	mismatch := h.postForm(t, "/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"code_verifier": {testCodeVerifier},
		"client_id":     {clientID},
		"redirect_uri":  {"http://127.0.0.1:9999/callback"},
	})
	if mismatch.Code != http.StatusBadRequest {
		t.Fatalf("redirect mismatch = %d body=%s", mismatch.Code, mismatch.Body.String())
	}
}

// TestOAuthAuthorizeRejectsUnregisteredRedirect covers the rule that an
// unregistered redirect_uri is reported to the user, never redirected to.
func TestOAuthAuthorizeRejectsUnregisteredRedirect(t *testing.T) {
	t.Parallel()
	h := newOAuthHarness()
	clientID := h.registerClient(t)

	rec := h.do(t, httptest.NewRequest(http.MethodGet,
		"/oauth/authorize?response_type=code&client_id="+clientID+
			"&redirect_uri="+url.QueryEscape("http://evil.example.com/cb")+
			"&code_challenge="+challenge()+"&code_challenge_method=S256", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unregistered redirect = %d body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Fatalf("must not redirect to unregistered URI, got %q", loc)
	}

	// An unknown client is likewise never redirected.
	unknown := h.do(t, httptest.NewRequest(http.MethodGet,
		"/oauth/authorize?response_type=code&client_id=svc_nope&redirect_uri="+
			url.QueryEscape(h.redirectURI)+"&code_challenge="+challenge()+"&code_challenge_method=S256", nil))
	if unknown.Code != http.StatusBadRequest {
		t.Fatalf("unknown client = %d", unknown.Code)
	}
}

// TestOAuthAuthorizeRedirectsProtocolErrors covers the other half of the rule:
// once the redirect target is proven registered, errors go there with state.
func TestOAuthAuthorizeRedirectsProtocolErrors(t *testing.T) {
	t.Parallel()
	h := newOAuthHarness()
	clientID := h.registerClient(t)

	rec := h.do(t, httptest.NewRequest(http.MethodGet,
		"/oauth/authorize?response_type=code&client_id="+clientID+
			"&redirect_uri="+url.QueryEscape(h.redirectURI)+
			"&code_challenge="+challenge()+"&code_challenge_method=plain&state=xyz", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("plain challenge method = %d, want redirect with error", rec.Code)
	}
	location, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	if location.Query().Get("error") != "invalid_request" {
		t.Fatalf("error = %q", location.Query().Get("error"))
	}
	if location.Query().Get("state") != "xyz" {
		t.Fatalf("state not preserved: %s", location.RawQuery)
	}
}

func TestOAuthRefreshRotationInvalidatesPriorToken(t *testing.T) {
	t.Parallel()
	h := newOAuthHarness()
	clientID := h.registerClient(t)
	first, rec := h.redeem(t, clientID, h.approve(t, clientID, oauth.ScopeRead, "alice-token"), testCodeVerifier)
	if rec.Code != http.StatusOK {
		t.Fatalf("token = %d body=%s", rec.Code, rec.Body.String())
	}

	refreshed := h.postForm(t, "/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {first.RefreshToken},
		"client_id":     {clientID},
	})
	if refreshed.Code != http.StatusOK {
		t.Fatalf("refresh = %d body=%s", refreshed.Code, refreshed.Body.String())
	}
	var second tokenResponse
	if err := json.Unmarshal(refreshed.Body.Bytes(), &second); err != nil {
		t.Fatalf("decode refresh: %v", err)
	}
	if second.AccessToken == "" || second.RefreshToken == first.RefreshToken {
		t.Fatalf("refresh did not rotate: %+v", second)
	}

	// The rotated-away refresh token must stop working, so a captured one has
	// a bounded useful life.
	reuse := h.postForm(t, "/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {first.RefreshToken},
		"client_id":     {clientID},
	})
	if reuse.Code != http.StatusBadRequest {
		t.Fatalf("reused refresh token = %d body=%s", reuse.Code, reuse.Body.String())
	}

	// The new access token works.
	me := h.do(t, authenticatedRequest(http.MethodGet, "/v1/me", "", second.AccessToken))
	if me.Code != http.StatusOK {
		t.Fatalf("me after refresh = %d body=%s", me.Code, me.Body.String())
	}
}

func TestOAuthRefreshRejectsWrongClient(t *testing.T) {
	t.Parallel()
	h := newOAuthHarness()
	clientID := h.registerClient(t)
	other := h.registerClient(t)
	first, _ := h.redeem(t, clientID, h.approve(t, clientID, oauth.ScopeRead, "alice-token"), testCodeVerifier)

	rec := h.postForm(t, "/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {first.RefreshToken},
		"client_id":     {other},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("cross-client refresh = %d body=%s", rec.Code, rec.Body.String())
	}
}

// TestRefreshTokenIsNotABearerToken stops the longest-lived credential in the
// system from being usable directly against the API.
func TestRefreshTokenIsNotABearerToken(t *testing.T) {
	t.Parallel()
	h := newOAuthHarness()
	clientID := h.registerClient(t)
	first, _ := h.redeem(t, clientID, h.approve(t, clientID, oauth.ScopeRead, "alice-token"), testCodeVerifier)

	rec := h.do(t, authenticatedRequest(http.MethodGet, "/v1/me", "", first.RefreshToken))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("refresh token as bearer = %d body=%s", rec.Code, rec.Body.String())
	}
}

// TestOAuthTokenCannotManageTokensOrApproveGrants is the privilege-escalation
// guard: a delegated connector must not be able to widen its own access.
func TestOAuthTokenCannotManageTokensOrApproveGrants(t *testing.T) {
	t.Parallel()
	h := newOAuthHarness()
	clientID := h.registerClient(t)
	tok, _ := h.redeem(t, clientID, h.approve(t, clientID, oauth.ScopeAct, "alice-token"), testCodeVerifier)

	// Minting a PAT would produce a credential outliving the grant.
	mint := h.do(t, authenticatedRequest(http.MethodPost, "/v1/pats", `{"name":"escalate"}`, tok.AccessToken))
	if mint.Code != http.StatusForbidden {
		t.Fatalf("oauth token minted a PAT: %d body=%s", mint.Code, mint.Body.String())
	}

	// Approving a grant would let a connector authorize itself or another.
	body := `{"client_id":"` + clientID + `","redirect_uri":"` + h.redirectURI +
		`","code_challenge":"` + challenge() + `","scope":"` + oauth.ScopeAct + `"}`
	approve := h.do(t, authenticatedRequest(http.MethodPost, "/v1/oauth/authorize", body, tok.AccessToken))
	if approve.Code != http.StatusForbidden {
		t.Fatalf("oauth token approved a grant: %d body=%s", approve.Code, approve.Body.String())
	}
}

// TestPATStillAuthenticates guards the pre-existing connector path against
// regression from sharing a table with OAuth tokens.
func TestPATStillAuthenticates(t *testing.T) {
	t.Parallel()
	h := newOAuthHarness()

	// Bootstrap the account, then mint a PAT as the signed-in user.
	if rec := h.do(t, authenticatedRequest(http.MethodGet, "/v1/me", "", "alice-token")); rec.Code != http.StatusOK {
		t.Fatalf("me = %d", rec.Code)
	}
	mint := h.do(t, authenticatedRequest(http.MethodPost, "/v1/pats", `{"name":"laptop"}`, "alice-token"))
	if mint.Code != http.StatusCreated {
		t.Fatalf("create pat = %d body=%s", mint.Code, mint.Body.String())
	}
	var out struct {
		Plaintext string `json:"plaintext"`
	}
	if err := json.Unmarshal(mint.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode pat: %v", err)
	}
	if !strings.HasPrefix(out.Plaintext, pats.Prefix) {
		t.Fatalf("pat prefix changed: %q", out.Plaintext)
	}

	me := h.do(t, authenticatedRequest(http.MethodGet, "/v1/me", "", out.Plaintext))
	if me.Code != http.StatusOK {
		t.Fatalf("me with pat = %d body=%s", me.Code, me.Body.String())
	}

	// A PAT is not a delegated grant, so it is not scope-restricted.
	write := h.do(t, authenticatedRequest(http.MethodPost, "/v1/trips",
		`{"name":"X","segments":[{"flight_number":"TP1363"}]}`, out.Plaintext))
	if write.Code != http.StatusCreated {
		t.Fatalf("pat write = %d body=%s", write.Code, write.Body.String())
	}
}

func TestOAuthRevocationEndpoint(t *testing.T) {
	t.Parallel()
	h := newOAuthHarness()
	clientID := h.registerClient(t)
	tok, _ := h.redeem(t, clientID, h.approve(t, clientID, oauth.ScopeRead, "alice-token"), testCodeVerifier)

	rec := h.postForm(t, "/oauth/revoke", url.Values{"token": {tok.AccessToken}})
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d body=%s", rec.Code, rec.Body.String())
	}
	me := h.do(t, authenticatedRequest(http.MethodGet, "/v1/me", "", tok.AccessToken))
	if me.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token = %d, want 401", me.Code)
	}

	// RFC 7009: an unknown token is still a success, so this is not an oracle.
	unknown := h.postForm(t, "/oauth/revoke", url.Values{"token": {"svr_oat_deadbeef"}})
	if unknown.Code != http.StatusOK {
		t.Fatalf("unknown token revoke = %d", unknown.Code)
	}
}

// TestOAuthRoutesNotMountedWithoutConfig confirms the feature stays off rather
// than advertising endpoints that would redirect nowhere.
func TestOAuthRoutesNotMountedWithoutConfig(t *testing.T) {
	t.Parallel()
	router := New(Dependencies{
		Auth:     fakeVerifier{},
		Accounts: accounts.NewMemoryStore(),
		PATs:     pats.NewMemoryStore(),
		OAuth:    oauth.NewMemoryStore(),
		Ready:    func(context.Context) error { return nil },
	})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("metadata without config = %d, want 404", rec.Code)
	}
}
