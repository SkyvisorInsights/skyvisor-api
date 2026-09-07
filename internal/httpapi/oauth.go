package httpapi

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/auth"
	"github.com/SkyvisorInsights/skyvisor-api/internal/oauth"
	"github.com/SkyvisorInsights/skyvisor-api/internal/pats"
	"github.com/go-chi/chi/v5"
)

// OAuthConfig carries the origins the authorization server advertises and
// redirects to. Both are required for the OAuth routes to be mounted.
type OAuthConfig struct {
	// PublicBaseURL is this API's externally reachable origin.
	PublicBaseURL string
	// WebBaseURL is the web app's origin, which hosts the consent screen.
	WebBaseURL string
}

func (c OAuthConfig) usable() bool {
	return strings.TrimSpace(c.PublicBaseURL) != "" && strings.TrimSpace(c.WebBaseURL) != ""
}

// writeOAuthError emits the error shape from RFC 6749 §5.2, which is not the
// shape the rest of this API uses. MCP clients parse these fields, so the
// envelope has to be the standard one rather than the house style.
func writeOAuthError(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Content-Type", "application/json")
	// Token responses must not be cached: they carry credentials.
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(map[string]string{
		"error":             code,
		"error_description": description,
	}); err != nil {
		slog.Error("write oauth error", "error", err)
	}
}

// authorizationServerMetadata serves RFC 8414 discovery. An MCP client reads
// this to learn where to register and where to send the user, so every URL
// here must be the externally reachable one.
func authorizationServerMetadata(cfg OAuthConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		base := cfg.PublicBaseURL
		w.Header().Set("Cache-Control", "public, max-age=3600")
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                                     base,
			"authorization_endpoint":                     base + "/oauth/authorize",
			"token_endpoint":                             base + "/oauth/token",
			"registration_endpoint":                      base + "/oauth/register",
			"revocation_endpoint":                        base + "/oauth/revoke",
			"scopes_supported":                           []string{oauth.ScopeRead, oauth.ScopeAct},
			"response_types_supported":                   []string{"code"},
			"grant_types_supported":                      []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported":           []string{"S256"},
			"token_endpoint_auth_methods_supported":      []string{"none"},
			"revocation_endpoint_auth_methods_supported": []string{"none"},
			"service_documentation":                      cfg.WebBaseURL + "/mcp",
		})
	}
}

// registerClient implements RFC 7591 dynamic client registration.
//
// The endpoint is deliberately unauthenticated: one-click connect exists
// precisely so that a client nobody has heard of can register itself. That
// makes it the one open write endpoint on the API, so it is IP rate limited by
// the caller and issues no secret — every client is public and proves itself
// with PKCE at redemption time.
func registerClient(store oauth.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input oauth.RegisterInput
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&input); err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "Request body must be a JSON object")
			return
		}
		client, err := store.RegisterClient(r.Context(), input)
		if errors.Is(err, oauth.ErrInvalidInput) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", err.Error())
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "register oauth client", "error", err)
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "Unable to register the client")
			return
		}
		slog.InfoContext(r.Context(), "oauth client registered",
			"client_id", client.ClientID, "client_name", client.ClientName)
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusCreated, map[string]any{
			"client_id":                  client.ClientID,
			"client_name":                client.ClientName,
			"redirect_uris":              client.RedirectURIs,
			"grant_types":                client.GrantTypes,
			"response_types":             client.ResponseTypes,
			"token_endpoint_auth_method": client.TokenEndpointAuthMethod,
			"scope":                      client.Scope,
			"client_id_issued_at":        client.CreatedAt.Unix(),
		})
	}
}

// authorizeRequest is the validated set of parameters carried from
// /oauth/authorize through the consent screen and back to the approval
// endpoint.
type authorizeRequest struct {
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	State         string
	Scope         string
	Resource      string
}

// parseAuthorizeRequest validates an authorization request against the
// registered client.
//
// The two-stage error handling matters and is required by RFC 6749 §4.1.2.1:
// while client_id or redirect_uri are still untrusted, an error must be shown
// to the user directly, because redirecting would send it to an address the
// client never registered. Only once the redirect target is proven registered
// may errors be delivered there. redirectable reports which stage failed.
func parseAuthorizeRequest(r *http.Request, store oauth.Store) (req authorizeRequest, client oauth.Client, redirectable bool, errCode, errDesc string) {
	q := r.URL.Query()
	req = authorizeRequest{
		ClientID:      strings.TrimSpace(q.Get("client_id")),
		RedirectURI:   strings.TrimSpace(q.Get("redirect_uri")),
		CodeChallenge: strings.TrimSpace(q.Get("code_challenge")),
		State:         q.Get("state"),
		Scope:         q.Get("scope"),
		Resource:      strings.TrimSpace(q.Get("resource")),
	}
	if req.ClientID == "" {
		return req, client, false, "invalid_request", "client_id is required"
	}
	client, err := store.GetClient(r.Context(), req.ClientID)
	if errors.Is(err, oauth.ErrClientNotFound) {
		return req, client, false, "invalid_client", "Unknown client_id"
	}
	if err != nil {
		return req, client, false, "server_error", "Unable to load the client"
	}
	if req.RedirectURI == "" {
		// With exactly one registered URI the intent is unambiguous, so
		// defaulting is safe and saves a class of client bug.
		if len(client.RedirectURIs) == 1 {
			req.RedirectURI = client.RedirectURIs[0]
		} else {
			return req, client, false, "invalid_request", "redirect_uri is required"
		}
	}
	if !client.AllowsRedirect(req.RedirectURI) {
		return req, client, false, "invalid_request", "redirect_uri does not match a registered URI"
	}

	// Past this point the redirect target is trusted, so errors go there.
	if rt := q.Get("response_type"); rt != "code" {
		return req, client, true, "unsupported_response_type", "response_type must be \"code\""
	}
	if method := q.Get("code_challenge_method"); method != "S256" {
		return req, client, true, "invalid_request", "code_challenge_method must be \"S256\""
	}
	if !oauth.ValidCodeChallenge(req.CodeChallenge) {
		return req, client, true, "invalid_request", "code_challenge must be a base64url-encoded SHA-256 digest"
	}
	scope, err := oauth.NormalizeScope(req.Scope)
	if err != nil {
		return req, client, true, "invalid_scope", err.Error()
	}
	req.Scope = scope
	return req, client, true, "", ""
}

// redirectWithError delivers an authorization error to the client's registered
// redirect URI, preserving state so the client can correlate it.
func redirectWithError(w http.ResponseWriter, r *http.Request, redirectURI, state, code, description string) {
	target, err := url.Parse(redirectURI)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "redirect_uri is not a valid URI")
		return
	}
	q := target.Query()
	q.Set("error", code)
	q.Set("error_description", description)
	if state != "" {
		q.Set("state", state)
	}
	target.RawQuery = q.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
}

// authorize starts the authorization code flow by sending the browser to the
// web app's consent screen.
//
// No state is persisted here. The API holds no session, so it cannot know who
// is signed in; the web app does. Parameters travel as query values and are
// fully re-validated at the approval endpoint, which is what makes tampering
// between the two steps harmless.
func authorize(store oauth.Store, cfg OAuthConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		req, client, redirectable, errCode, errDesc := parseAuthorizeRequest(r, store)
		if errCode != "" {
			if redirectable {
				redirectWithError(w, r, req.RedirectURI, req.State, errCode, errDesc)
				return
			}
			writeOAuthError(w, http.StatusBadRequest, errCode, errDesc)
			return
		}
		consent, err := url.Parse(cfg.WebBaseURL + "/oauth/consent")
		if err != nil {
			slog.ErrorContext(r.Context(), "parse consent url", "error", err)
			redirectWithError(w, r, req.RedirectURI, req.State, "server_error", "Consent screen is unavailable")
			return
		}
		q := consent.Query()
		q.Set("client_id", req.ClientID)
		q.Set("client_name", client.ClientName)
		q.Set("redirect_uri", req.RedirectURI)
		q.Set("code_challenge", req.CodeChallenge)
		q.Set("scope", req.Scope)
		if req.State != "" {
			q.Set("state", req.State)
		}
		if req.Resource != "" {
			q.Set("resource", req.Resource)
		}
		consent.RawQuery = q.Encode()
		http.Redirect(w, r, consent.String(), http.StatusFound)
	}
}

// approveAuthorization mints an authorization code after the signed-in user
// approves the grant. It is mounted inside /v1 so bearerAuth and
// resolveAccount have already established who is consenting.
//
// requireOIDC is what makes this safe: a delegated OAuth token must not be
// able to approve further grants for itself, which would let one connector
// silently widen its own access or authorize another.
func approveAuthorization(store oauth.Store) http.HandlerFunc {
	return requireOIDC(func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		principal, _ := auth.PrincipalFromContext(r.Context())
		var input struct {
			ClientID      string `json:"client_id"`
			RedirectURI   string `json:"redirect_uri"`
			CodeChallenge string `json:"code_challenge"`
			State         string `json:"state"`
			Scope         string `json:"scope"`
			Resource      string `json:"resource"`
		}
		if err := decodeJSON(w, r, &input); err != nil {
			return
		}

		// Re-validate everything against the registered client. The browser
		// controlled these values between /oauth/authorize and this call, so
		// nothing carried over may be trusted.
		client, err := store.GetClient(r.Context(), strings.TrimSpace(input.ClientID))
		if errors.Is(err, oauth.ErrClientNotFound) {
			writeError(w, http.StatusUnprocessableEntity, "invalid_client", "Unknown client_id")
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "load oauth client", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to load the client")
			return
		}
		redirectURI := strings.TrimSpace(input.RedirectURI)
		if redirectURI == "" && len(client.RedirectURIs) == 1 {
			redirectURI = client.RedirectURIs[0]
		}
		if !client.AllowsRedirect(redirectURI) {
			writeError(w, http.StatusUnprocessableEntity, "invalid_redirect_uri", "redirect_uri does not match a registered URI")
			return
		}
		if !oauth.ValidCodeChallenge(strings.TrimSpace(input.CodeChallenge)) {
			writeError(w, http.StatusUnprocessableEntity, "invalid_code_challenge", "code_challenge must be a base64url-encoded SHA-256 digest")
			return
		}
		scope, err := oauth.NormalizeScope(input.Scope)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid_scope", err.Error())
			return
		}

		code, err := store.CreateCode(r.Context(), oauth.CodeInput{
			ClientID:      client.ClientID,
			AccountID:     account.ID,
			Issuer:        principal.Issuer,
			Subject:       principal.Subject,
			RedirectURI:   redirectURI,
			CodeChallenge: strings.TrimSpace(input.CodeChallenge),
			Scope:         scope,
			Resource:      strings.TrimSpace(input.Resource),
		})
		if err != nil {
			slog.ErrorContext(r.Context(), "create authorization code", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to authorize the client")
			return
		}
		target, err := url.Parse(redirectURI)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid_redirect_uri", "redirect_uri is not a valid URI")
			return
		}
		q := target.Query()
		q.Set("code", code)
		if input.State != "" {
			q.Set("state", input.State)
		}
		target.RawQuery = q.Encode()
		slog.InfoContext(r.Context(), "oauth grant approved",
			"client_id", client.ClientID, "account_id", account.ID, "scope", scope)
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"redirect_to": target.String()})
	})
}

// describeClient backs the consent screen: it needs a trustworthy client name
// to show, rather than one passed through the query string it is rendering.
func describeClient(store oauth.Store) http.HandlerFunc {
	return requireOIDC(func(w http.ResponseWriter, r *http.Request) {
		client, err := store.GetClient(r.Context(), chi.URLParam(r, "clientID"))
		if errors.Is(err, oauth.ErrClientNotFound) {
			writeError(w, http.StatusNotFound, "client_not_found", "Unknown client_id")
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "load oauth client", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to load the client")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"client_id":     client.ClientID,
			"client_name":   client.ClientName,
			"redirect_uris": client.RedirectURIs,
			"created_at":    client.CreatedAt,
		})
	})
}

// tokenEndpoint exchanges an authorization code, or a refresh token, for an
// access token.
func tokenEndpoint(oauthStore oauth.Store, tokenStore pats.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// RFC 6749 requires form encoding here, not JSON.
		if err := r.ParseForm(); err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", "Request body must be form-encoded")
			return
		}
		switch r.PostForm.Get("grant_type") {
		case "authorization_code":
			exchangeAuthorizationCode(w, r, oauthStore, tokenStore)
		case "refresh_token":
			exchangeRefreshToken(w, r, tokenStore)
		case "":
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", "grant_type is required")
		default:
			writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "Supported grants are authorization_code and refresh_token")
		}
	}
}

func exchangeAuthorizationCode(w http.ResponseWriter, r *http.Request, oauthStore oauth.Store, tokenStore pats.Store) {
	var (
		code        = r.PostForm.Get("code")
		verifier    = r.PostForm.Get("code_verifier")
		clientID    = strings.TrimSpace(r.PostForm.Get("client_id"))
		redirectURI = strings.TrimSpace(r.PostForm.Get("redirect_uri"))
	)
	if code == "" || verifier == "" || clientID == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "code, code_verifier and client_id are required")
		return
	}
	granted, err := oauthStore.ConsumeCode(r.Context(), code)
	if errors.Is(err, oauth.ErrCodeReplayed) {
		// A code being presented twice means it may have been intercepted.
		// OAuth 2.1 says to revoke what was issued from it; without a
		// code-to-token link the safe equivalent is to revoke this client's
		// tokens for this account, forcing a fresh consent.
		slog.WarnContext(r.Context(), "oauth authorization code replayed; revoking grant",
			"client_id", granted.ClientID, "account_id", granted.AccountID)
		revokeGrant(r, tokenStore, granted.AccountID, granted.ClientID)
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "Authorization code has already been redeemed")
		return
	}
	if errors.Is(err, oauth.ErrInvalidCode) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "Authorization code is unknown or expired")
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "consume authorization code", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "Unable to redeem the authorization code")
		return
	}
	if granted.ClientID != clientID {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "Authorization code was issued to a different client")
		return
	}
	// The redirect_uri is echoed back and must match, which stops a code
	// obtained through one registered URI being redeemed as though it came
	// through another.
	if redirectURI != "" && redirectURI != granted.RedirectURI {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri does not match the authorization request")
		return
	}
	if !oauth.VerifyPKCE(verifier, granted.CodeChallenge) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "code_verifier does not match the code_challenge")
		return
	}
	issueTokenPair(w, r, tokenStore, granted.AccountID, granted.Issuer, granted.Subject,
		granted.ClientID, granted.Scope, "")
}

func exchangeRefreshToken(w http.ResponseWriter, r *http.Request, tokenStore pats.Store) {
	refresh := r.PostForm.Get("refresh_token")
	clientID := strings.TrimSpace(r.PostForm.Get("client_id"))
	if refresh == "" || clientID == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "refresh_token and client_id are required")
		return
	}
	if kind, ok := pats.KindFromToken(refresh); !ok || kind != pats.KindOAuthRefresh {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "Not a refresh token")
		return
	}
	identity, err := tokenStore.Authenticate(r.Context(), refresh)
	if errors.Is(err, pats.ErrInvalid) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "Refresh token is invalid, revoked, or expired")
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "authenticate refresh token", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "Unable to refresh the token")
		return
	}
	if identity.ClientID != clientID {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "Refresh token was issued to a different client")
		return
	}
	// Rotate: the presented refresh token is revoked as part of issuing its
	// replacement, so a captured one stops working the moment the legitimate
	// client next refreshes.
	if err := tokenStore.RevokeByID(r.Context(), identity.TokenID); err != nil && !errors.Is(err, pats.ErrNotFound) {
		slog.ErrorContext(r.Context(), "revoke rotated refresh token", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "Unable to refresh the token")
		return
	}
	issueTokenPair(w, r, tokenStore, identity.AccountID, identity.Issuer, identity.Subject,
		identity.ClientID, identity.Scope, identity.TokenID)
}

// issueTokenPair mints an access and refresh token for a granted scope. Both
// are stored through the PAT store, which is what keeps authentication,
// metering and revocation on a single path.
func issueTokenPair(w http.ResponseWriter, r *http.Request, tokenStore pats.Store,
	accountID, issuer, subject, clientID, scope, rotatedFrom string,
) {
	access, err := tokenStore.Create(r.Context(), pats.CreateInput{
		AccountID: accountID,
		Issuer:    issuer,
		Subject:   subject,
		Name:      "OAuth access token",
		TTL:       oauth.AccessTokenTTL,
		Kind:      pats.KindOAuthAccess,
		ClientID:  clientID,
		Scope:     scope,
	})
	if err != nil {
		slog.ErrorContext(r.Context(), "mint oauth access token", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "Unable to issue the access token")
		return
	}
	refresh, err := tokenStore.Create(r.Context(), pats.CreateInput{
		AccountID:   accountID,
		Issuer:      issuer,
		Subject:     subject,
		Name:        "OAuth refresh token",
		TTL:         oauth.RefreshTokenTTL,
		Kind:        pats.KindOAuthRefresh,
		ClientID:    clientID,
		Scope:       scope,
		RotatedFrom: rotatedFrom,
	})
	if err != nil {
		slog.ErrorContext(r.Context(), "mint oauth refresh token", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "Unable to issue the refresh token")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  access.Plaintext,
		"token_type":    "Bearer",
		"expires_in":    int(oauth.AccessTokenTTL / time.Second),
		"refresh_token": refresh.Plaintext,
		"scope":         scope,
	})
}

// revokeGrant revokes every active token a client holds for one account. Used
// when a replayed authorization code suggests interception.
func revokeGrant(r *http.Request, tokenStore pats.Store, accountID, clientID string) {
	if accountID == "" || clientID == "" {
		return
	}
	tokens, err := tokenStore.List(r.Context(), accountID)
	if err != nil {
		slog.ErrorContext(r.Context(), "list tokens for grant revocation", "error", err)
		return
	}
	for _, t := range tokens {
		if t.ClientID != clientID || t.RevokedAt != nil {
			continue
		}
		if err := tokenStore.RevokeByID(r.Context(), t.ID); err != nil && !errors.Is(err, pats.ErrNotFound) {
			slog.ErrorContext(r.Context(), "revoke token in grant", "error", err, "token_id", t.ID)
		}
	}
}

// revokeEndpoint implements RFC 7009. The caller proves possession by
// presenting the token itself, so no other credential is required.
func revokeEndpoint(tokenStore pats.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", "Request body must be form-encoded")
			return
		}
		token := r.PostForm.Get("token")
		if token == "" {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", "token is required")
			return
		}
		// RFC 7009 §2.2: an unknown or already-revoked token is a success.
		// Reporting otherwise would turn this into a token oracle.
		identity, err := tokenStore.Authenticate(r.Context(), token)
		if err == nil {
			if revokeErr := tokenStore.RevokeByID(r.Context(), identity.TokenID); revokeErr != nil && !errors.Is(revokeErr, pats.ErrNotFound) {
				slog.ErrorContext(r.Context(), "revoke token", "error", revokeErr)
				writeOAuthError(w, http.StatusInternalServerError, "server_error", "Unable to revoke the token")
				return
			}
		} else if !errors.Is(err, pats.ErrInvalid) {
			slog.ErrorContext(r.Context(), "authenticate token for revocation", "error", err)
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "Unable to revoke the token")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
	}
}

// requireOAuthScope enforces the granted scope of a delegated OAuth token.
//
// Only OAuth callers are constrained. An interactive sign-in or a user-minted
// PAT represents the user directly rather than a delegated grant, so there is
// no narrower scope to enforce against; Principal.HasScope encodes that.
func requireOAuthScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := auth.PrincipalFromContext(r.Context())
		if !ok || principal.Method != auth.MethodOAuth {
			next.ServeHTTP(w, r)
			return
		}
		if isActionRequest(r) && !isDeliveryBookkeeping(r) && !principal.HasScope(oauth.ScopeAct) {
			// RFC 6750 §3.1: the challenge names the scope that would have
			// been sufficient, so a client can ask the user to re-consent
			// rather than guess why it was refused.
			w.Header().Set("WWW-Authenticate",
				`Bearer error="insufficient_scope", error_description="This action requires the `+
					oauth.ScopeAct+` scope", scope="`+oauth.ScopeRead+" "+oauth.ScopeAct+`"`)
			writeError(w, http.StatusForbidden, "insufficient_scope",
				"This connection was granted read-only access. Reconnect and approve actions to use this tool.")
			return
		}
		next.ServeHTTP(w, r)
	})
}
