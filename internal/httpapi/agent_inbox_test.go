package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/agentinbox"
	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/oauth"
	"github.com/SkyvisorInsights/skyvisor-api/internal/pats"
	"github.com/SkyvisorInsights/skyvisor-api/internal/usage"
	"github.com/SkyvisorInsights/skyvisor-api/internal/watches"
)

func inboxRouter(inbox agentinbox.Store, usageStore usage.Store) http.Handler {
	return New(Dependencies{
		Auth:       fakeVerifier{},
		Accounts:   accounts.NewMemoryStore(),
		Watches:    watches.NewMemoryStore(),
		Usage:      usageStore,
		AgentInbox: inbox,
		Flights: aviation.StaticSource{
			Flights: map[string]domain.Flight{
				"TP1363": {Number: "TP1363", Status: "delayed"},
			},
		},
		Ready: func(context.Context) error { return nil },
	})
}

// accountIDFor bootstraps the account and returns its internal ID, which is
// what the inbox store keys on.
func accountIDFor(t *testing.T, router http.Handler, token string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, authenticatedRequest(http.MethodGet, "/v1/me", "", token))
	if rec.Code != http.StatusOK {
		t.Fatalf("me = %d body=%s", rec.Code, rec.Body.String())
	}
	var me struct {
		Account struct {
			ID string `json:"id"`
		} `json:"account"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatalf("decode me: %v", err)
	}
	if me.Account.ID == "" {
		t.Fatalf("no account id in %s", rec.Body.String())
	}
	return me.Account.ID
}

func TestAgentInboxDrainAndAcknowledge(t *testing.T) {
	t.Parallel()
	inbox := agentinbox.NewMemoryStore()
	router := inboxRouter(inbox, nil)
	accountID := accountIDFor(t, router, "alice-token")

	base := time.Now().UTC().Add(-time.Minute)
	for i := range 3 {
		if err := inbox.Append(context.Background(), agentinbox.AppendInput{
			AccountID: accountID,
			EventType: "flight.delayed",
			Message:   "delayed",
			At:        base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	list := httptest.NewRecorder()
	router.ServeHTTP(list, authenticatedRequest(http.MethodGet, "/v1/agent/inbox?limit=2", "", "alice-token"))
	if list.Code != http.StatusOK {
		t.Fatalf("list = %d body=%s", list.Code, list.Body.String())
	}
	var page domain.AgentInboxPage
	if err := json.Unmarshal(list.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if len(page.Events) != 2 || page.Pending != 3 || !page.Truncated {
		t.Fatalf("unexpected page: events=%d pending=%d truncated=%v", len(page.Events), page.Pending, page.Truncated)
	}

	body, err := json.Marshal(domain.AckAgentInbox{EventIDs: []string{page.Events[0].ID, page.Events[1].ID}})
	if err != nil {
		t.Fatalf("marshal ack: %v", err)
	}
	ack := httptest.NewRecorder()
	router.ServeHTTP(ack, authenticatedRequest(http.MethodPost, "/v1/agent/inbox/ack", string(body), "alice-token"))
	if ack.Code != http.StatusOK {
		t.Fatalf("ack = %d body=%s", ack.Code, ack.Body.String())
	}
	var result domain.AgentInboxAck
	if err := json.Unmarshal(ack.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode ack: %v", err)
	}
	if result.Acknowledged != 2 || result.Pending != 1 {
		t.Fatalf("ack result = %+v, want 2 acknowledged and 1 pending", result)
	}

	// The drained events must not come back.
	again := httptest.NewRecorder()
	router.ServeHTTP(again, authenticatedRequest(http.MethodGet, "/v1/agent/inbox", "", "alice-token"))
	var second domain.AgentInboxPage
	if err := json.Unmarshal(again.Body.Bytes(), &second); err != nil {
		t.Fatalf("decode second page: %v", err)
	}
	if len(second.Events) != 1 || second.Truncated {
		t.Fatalf("second drain returned %d events, truncated=%v", len(second.Events), second.Truncated)
	}
}

func TestAgentInboxIsAccountScoped(t *testing.T) {
	t.Parallel()
	inbox := agentinbox.NewMemoryStore()
	router := inboxRouter(inbox, nil)
	aliceID := accountIDFor(t, router, "alice-token")
	accountIDFor(t, router, "bob-token")

	if err := inbox.Append(context.Background(), agentinbox.AppendInput{
		AccountID: aliceID, EventType: "flight.delayed", At: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("append: %v", err)
	}

	// Bob must not see Alice's events.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, authenticatedRequest(http.MethodGet, "/v1/agent/inbox", "", "bob-token"))
	var page domain.AgentInboxPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(page.Events) != 0 || page.Pending != 0 {
		t.Fatalf("bob saw alice's inbox: %+v", page)
	}

	// Nor acknowledge them by ID.
	alice := httptest.NewRecorder()
	router.ServeHTTP(alice, authenticatedRequest(http.MethodGet, "/v1/agent/inbox", "", "alice-token"))
	var alicePage domain.AgentInboxPage
	if err := json.Unmarshal(alice.Body.Bytes(), &alicePage); err != nil {
		t.Fatalf("decode alice: %v", err)
	}
	body, err := json.Marshal(domain.AckAgentInbox{EventIDs: []string{alicePage.Events[0].ID}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	steal := httptest.NewRecorder()
	router.ServeHTTP(steal, authenticatedRequest(http.MethodPost, "/v1/agent/inbox/ack", string(body), "bob-token"))
	if steal.Code != http.StatusOK {
		t.Fatalf("cross-account ack = %d", steal.Code)
	}
	var result domain.AgentInboxAck
	if err := json.Unmarshal(steal.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode steal: %v", err)
	}
	if result.Acknowledged != 0 {
		t.Fatalf("bob acknowledged %d of alice's events", result.Acknowledged)
	}
}

func TestAgentInboxRejectsBadInput(t *testing.T) {
	t.Parallel()
	router := inboxRouter(agentinbox.NewMemoryStore(), nil)
	accountIDFor(t, router, "alice-token")

	for name, tc := range map[string]struct {
		method, target, body string
		want                 int
	}{
		"negative limit":  {http.MethodGet, "/v1/agent/inbox?limit=-1", "", http.StatusUnprocessableEntity},
		"non-numeric":     {http.MethodGet, "/v1/agent/inbox?limit=abc", "", http.StatusUnprocessableEntity},
		"empty ack":       {http.MethodPost, "/v1/agent/inbox/ack", `{"event_ids":[]}`, http.StatusUnprocessableEntity},
		"non-uuid ack":    {http.MethodPost, "/v1/agent/inbox/ack", `{"event_ids":["nope"]}`, http.StatusUnprocessableEntity},
		"limit at ceilng": {http.MethodGet, "/v1/agent/inbox?limit=100000", "", http.StatusOK},
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, authenticatedRequest(tc.method, tc.target, tc.body, "alice-token"))
		if rec.Code != tc.want {
			t.Fatalf("%s: status = %d, want %d (body %s)", name, rec.Code, tc.want, rec.Body.String())
		}
	}
}

// TestAgentInboxAckDoesNotConsumeActionQuota is the reason acknowledgement is
// exempt: charging it would spend Free's small action budget on draining
// notifications rather than on the writes the budget exists for.
func TestAgentInboxAckDoesNotConsumeActionQuota(t *testing.T) {
	t.Parallel()
	inbox := agentinbox.NewMemoryStore()
	usageStore := usage.NewMemoryStore()
	router := inboxRouter(inbox, usageStore)
	accountID := accountIDFor(t, router, "alice-token")

	for range domain.FreeMCPDailyActionLimit + 2 {
		if err := inbox.Append(context.Background(), agentinbox.AppendInput{
			AccountID: accountID, EventType: "flight.delayed", At: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	page := httptest.NewRecorder()
	req := authenticatedRequest(http.MethodGet, "/v1/agent/inbox", "", "alice-token")
	req.Header.Set(domain.ClientHeaderName, domain.ClientHeaderMCP)
	router.ServeHTTP(page, req)
	var drained domain.AgentInboxPage
	if err := json.Unmarshal(page.Body.Bytes(), &drained); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Acknowledge one at a time, more times than the action budget allows.
	for i, event := range drained.Events {
		body, err := json.Marshal(domain.AckAgentInbox{EventIDs: []string{event.ID}})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		ack := httptest.NewRecorder()
		ackReq := authenticatedRequest(http.MethodPost, "/v1/agent/inbox/ack", string(body), "alice-token")
		ackReq.Header.Set(domain.ClientHeaderName, domain.ClientHeaderMCP)
		router.ServeHTTP(ack, ackReq)
		if ack.Code != http.StatusOK {
			t.Fatalf("ack %d = %d body=%s", i, ack.Code, ack.Body.String())
		}
	}

	// A real action must still be available afterwards, proving the acks were
	// not counted against it.
	usageResp := httptest.NewRecorder()
	router.ServeHTTP(usageResp, authenticatedRequest(http.MethodGet, "/v1/usage", "", "alice-token"))
	if !stringsContains(usageResp.Body.String(), `"mcp_actions":0`) {
		t.Fatalf("acks consumed action quota: %s", usageResp.Body.String())
	}
}

// TestAgentInboxAckWorksOnReadOnlyGrant is the other half of the exemption: a
// read-only agent must be able to clear its own backlog.
func TestAgentInboxAckWorksOnReadOnlyGrant(t *testing.T) {
	t.Parallel()
	inbox := agentinbox.NewMemoryStore()
	oauthStore := oauth.NewMemoryStore()
	patStore := pats.NewMemoryStore()
	h := &oauthHarness{
		oauthStore:  oauthStore,
		patStore:    patStore,
		redirectURI: testRedirectURI,
		router: New(Dependencies{
			Auth:       fakeVerifier{},
			Accounts:   accounts.NewMemoryStore(),
			Watches:    watches.NewMemoryStore(),
			PATs:       patStore,
			OAuth:      oauthStore,
			AgentInbox: inbox,
			Flights:    aviation.StaticSource{Flights: map[string]domain.Flight{}},
			OAuthConfig: OAuthConfig{
				PublicBaseURL: "https://api.skyvisor.test",
				WebBaseURL:    "https://app.skyvisor.test",
			},
			Ready: func(context.Context) error { return nil },
		}),
	}
	accountID := accountIDFor(t, h.router, "alice-token")
	if err := inbox.Append(context.Background(), agentinbox.AppendInput{
		AccountID: accountID, EventType: "flight.delayed", At: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("append: %v", err)
	}

	clientID := h.registerClient(t)
	readOnly, rec := h.redeem(t, clientID, h.approve(t, clientID, oauth.ScopeRead, "alice-token"), testCodeVerifier)
	if rec.Code != http.StatusOK {
		t.Fatalf("token = %d body=%s", rec.Code, rec.Body.String())
	}

	list := h.do(t, authenticatedRequest(http.MethodGet, "/v1/agent/inbox", "", readOnly.AccessToken))
	if list.Code != http.StatusOK {
		t.Fatalf("read-only drain = %d body=%s", list.Code, list.Body.String())
	}
	var page domain.AgentInboxPage
	if err := json.Unmarshal(list.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode: %v", err)
	}
	body, err := json.Marshal(domain.AckAgentInbox{EventIDs: []string{page.Events[0].ID}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	ack := h.do(t, authenticatedRequest(http.MethodPost, "/v1/agent/inbox/ack", string(body), readOnly.AccessToken))
	if ack.Code != http.StatusOK {
		t.Fatalf("read-only ack = %d body=%s", ack.Code, ack.Body.String())
	}

	// The exemption must be narrow: a genuine write is still refused.
	write := h.do(t, authenticatedRequest(http.MethodPost, "/v1/watches", `{"flight_number":"TP1363"}`, readOnly.AccessToken))
	if write.Code != http.StatusForbidden {
		t.Fatalf("read-only write = %d, want 403 (exemption is too broad)", write.Code)
	}
}

// TestAgentInboxRoutesAbsentWithoutStore keeps the feature off rather than
// serving an endpoint that would always look empty.
func TestAgentInboxRoutesAbsentWithoutStore(t *testing.T) {
	t.Parallel()
	router := inboxRouter(nil, nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, authenticatedRequest(http.MethodGet, "/v1/agent/inbox", "", "alice-token"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}
