package api

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gobackto-work/pestilence/internal/auth"
	"github.com/gobackto-work/pestilence/internal/eventlog"
	"github.com/gobackto-work/pestilence/internal/store"
	"github.com/gobackto-work/pestilence/internal/tenant"
	"github.com/gobackto-work/pestilence/internal/testutil"
	"github.com/gobackto-work/pestilence/internal/workspace"
	"github.com/golang-jwt/jwt/v5"
)

const (
	townOwner    = "11111111-1111-4111-8111-111111111111"
	otherOwner   = "22222222-2222-4222-8222-222222222222"
	townTenant   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	otherTenant  = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	operationID  = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	revokeMember = `{"id":"` + operationID + `","scope":"membership","tenantId":"` + townTenant + `","ownerId":"` + townOwner + `"}`
)

type revocationStoreStub struct {
	store.Store
	err   error
	calls int
}

func (s *revocationStoreStub) Revoke(context.Context, store.Revocation) error {
	s.calls++
	return s.err
}

func revocationConfig(t *testing.T, events EventRecord) (Config, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	user := testVerifier(t)
	revoker, err := auth.NewRevocationVerifier(pub, user)
	if err != nil {
		t.Fatal(err)
	}
	return Config{Verifier: user, RevocationVerifier: revoker, Events: events, TokenKeys: keyring{}}, priv
}

func townJWT(t *testing.T, key ed25519.PrivateKey, subject, audience, tenantID string) string {
	t.Helper()
	now := time.Now()
	claims := jwt.MapClaims{
		"iss": auth.Issuer, "aud": audience, "sub": subject,
		"iat": now.Unix(), "exp": now.Add(time.Minute).Unix(),
	}
	if tenantID != "" {
		claims["tenant_id"] = tenantID
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims).SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func townRequest(t *testing.T, srv *Server, token, method, path, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s: status=%d want=%d body=%s", method, path, w.Code, status, w.Body.String())
	}
	return w
}

func TestRevocationRequiresDedicatedTownSigner(t *testing.T) {
	cfg, serviceKey := revocationConfig(t, &eventlog.Log{})
	s := &revocationStoreStub{err: errors.New("commit failed")}
	srv := New(s, cfg, nil)
	for name, token := range map[string]string{
		"missing":            "",
		"legacy user":        assertion(t, testOwner),
		"Town user":          townJWT(t, testKey, townOwner, auth.Audience, townTenant),
		"user signs service": townJWT(t, testKey, auth.RevocationSubject, auth.RevocationAudience, ""),
		"wrong subject":      townJWT(t, serviceKey, townOwner, auth.RevocationAudience, ""),
		"wrong audience":     townJWT(t, serviceKey, auth.RevocationSubject, auth.Audience, ""),
	} {
		t.Run(name, func(t *testing.T) {
			w := townRequest(t, srv, token, "POST", "/api/revocations", revokeMember, http.StatusUnauthorized)
			if w.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Fatal("missing bearer challenge")
			}
			townRequest(t, srv, token, "GET", "/api/revocations/"+operationID, "", http.StatusUnauthorized)
		})
	}
	service := townJWT(t, serviceKey, auth.RevocationSubject, auth.RevocationAudience, "")
	townRequest(t, srv, service, "GET", "/api/workspaces", "", http.StatusUnauthorized)
	for _, body := range []string{
		"", `{"id": "` + operationID + `", "scope":"tenant"}`, revokeMember + `{}`,
		strings.Replace(revokeMember, "membership", "tenant", 1),
		strings.Replace(revokeMember, townOwner, "github#123", 1),
		strings.Replace(revokeMember, "ownerId", "namespace", 1),
	} {
		townRequest(t, srv, service, "POST", "/api/revocations", body, http.StatusBadRequest)
	}
	if s.calls != 0 {
		t.Fatalf("unauthorised or malformed requests reached the store: %d", s.calls)
	}
	w := townRequest(t, srv, service, "POST", "/api/revocations", revokeMember, http.StatusServiceUnavailable)
	if s.calls != 1 || w.Header().Get("Location") != "" {
		t.Fatalf("a failed commit yielded a receipt: %s", w.Body.String())
	}
	cfg.RevocationVerifier = nil
	townRequest(t, New(s, cfg, nil), service, "POST", "/api/revocations", revokeMember, http.StatusNotFound)
}

func TestTownWorkspaceRevocationContract(t *testing.T) {
	if os.Getenv("PESTILENCE_TEST_POSTGRES_URL") == "" {
		t.Skip("requires a local test database")
	}
	ctx := context.Background()
	s, err := store.OpenPostgres(testutil.PostgresSchema(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	cfg, serviceKey := revocationConfig(t, newEventLog(t))
	srv := New(s, cfg, nil)
	member := townJWT(t, testKey, townOwner, auth.Audience, townTenant)
	otherMembership := townJWT(t, testKey, townOwner, auth.Audience, otherTenant)
	peer := townJWT(t, testKey, otherOwner, auth.Audience, townTenant)
	service := townJWT(t, serviceKey, auth.RevocationSubject, auth.RevocationAudience, "")
	townRequest(t, srv, assertion(t, testOwner), "POST", "/api/workspaces", "", http.StatusUnauthorized)
	townRequest(t, srv, assertion(t, townOwner), "POST", "/api/workspaces", "", http.StatusUnauthorized)
	townRequest(t, srv, member, "POST", "/api/workspaces", `{"tenantId":"`+otherTenant+`"}`, http.StatusBadRequest)

	owned := decodeDTO(t, townRequest(t, srv, member, "POST", "/api/workspaces", "", http.StatusCreated))
	unaffected := decodeDTO(t, townRequest(t, srv, otherMembership, "POST", "/api/workspaces", "", http.StatusCreated))
	if owned.OwnerID != townOwner || owned.TenantID != townTenant || owned.Namespace != tenant.Namespace(owned.Slug) || owned.StopRequested {
		t.Fatalf("wrong workspace attribution: %+v", owned)
	}
	if err := s.UpdateState(ctx, owned.ID, workspace.StateProvisioning, workspace.StateRunning); err != nil {
		t.Fatal(err)
	}
	host := `{"hostname":"` + owned.Hostname + `"}`
	townRequest(t, srv, member, "POST", "/api/authorize", host, http.StatusOK)
	townRequest(t, srv, peer, "POST", "/api/authorize", host, http.StatusNotFound)
	townRequest(t, srv, otherMembership, "POST", "/api/authorize", host, http.StatusNotFound)
	townRequest(t, srv, peer, "GET", "/api/workspaces/"+owned.ID, "", http.StatusNotFound)
	townRequest(t, srv, otherMembership, "DELETE", "/api/workspaces/"+owned.ID, "", http.StatusNotFound)
	w := townRequest(t, srv, member, "GET", "/api/workspaces", "", http.StatusOK)
	var listed struct{ Workspaces []workspaceDTO }
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil || len(listed.Workspaces) != 1 || listed.Workspaces[0].ID != owned.ID {
		t.Fatalf("wrong workspaces for asserted membership: %s, %v", w.Body.String(), err)
	}

	location := "/api/revocations/" + operationID
	townRequest(t, srv, service, "GET", location, "", http.StatusNotFound)
	first := townRequest(t, srv, service, "POST", "/api/revocations", revokeMember, http.StatusAccepted)
	replay := townRequest(t, srv, service, "POST", "/api/revocations", revokeMember, http.StatusAccepted)
	if first.Header().Get("Location") != location || first.Body.String() != replay.Body.String() {
		t.Fatalf("non-idempotent receipt: first=%v replay=%v", first, replay)
	}
	townRequest(t, srv, service, "POST", "/api/revocations", strings.Replace(revokeMember, townOwner, otherOwner, 1), http.StatusConflict)
	status := townRequest(t, srv, service, "GET", location, "", http.StatusOK)
	var receipt struct {
		revocationReceipt
		Execution  string
		Workspaces []store.WorkspaceRef
	}
	if err := json.Unmarshal(status.Body.Bytes(), &receipt); err != nil || receipt.Status != "accepted" || receipt.Execution != "unconfirmed" ||
		len(receipt.Workspaces) != 1 || receipt.Workspaces[0].ID != owned.ID {
		t.Fatalf("wrong operation status: %s, %v", status.Body.String(), err)
	}
	got, err := s.Get(ctx, owned.ID)
	if err != nil || !got.StopRequested || got.State != workspace.StateRunning {
		t.Fatalf("stop did not retain the running record: %+v, %v", got, err)
	}
	other, err := s.Get(ctx, unaffected.ID)
	if err != nil || other.StopRequested {
		t.Fatalf("stop escaped membership scope: %+v, %v", other, err)
	}
	townRequest(t, srv, member, "POST", "/api/authorize", host, http.StatusNotFound)
	townRequest(t, srv, member, "POST", "/api/workspaces/"+owned.ID+"/retry", "", http.StatusConflict)
	refused := townRequest(t, srv, member, "POST", "/api/workspaces", "", http.StatusConflict)
	if !strings.Contains(refused.Body.String(), `"scope_revoked"`) {
		t.Fatalf("wrong creation error: %s", refused.Body.String())
	}
	townRequest(t, srv, otherMembership, "POST", "/api/workspaces", "", http.StatusCreated)
	townRequest(t, srv, peer, "POST", "/api/workspaces", "", http.StatusCreated)
}

func TestTownRunReadsIsolateTheSameOwnerAcrossTenants(t *testing.T) {
	if os.Getenv("PESTILENCE_TEST_POSTGRES_URL") == "" {
		t.Skip("requires a local test database")
	}
	record := newEventLog(t)
	cfg, _ := revocationConfig(t, record)
	srv := New(&revocationStoreStub{}, cfg, nil)
	for i, ws := range []workspace.Workspace{
		{ID: "01JH5HTS73GG9SYAHGRQ16D64W", TenantID: townTenant, OwnerID: townOwner},
		{ID: "01JH5HTS73GG9SYAHGRQ16D64X", TenantID: otherTenant, OwnerID: townOwner},
	} {
		runID := "run-a"
		if i == 1 {
			runID = "run-b"
		}
		body := `{"eventId":"event-` + runID + `","runId":"` + runID + `","state":"running","mode":"interactive","occurredAt":"` + time.Now().UTC().Format(time.RFC3339Nano) + `"}`
		r := httptest.NewRequest("POST", "/api/events", strings.NewReader(body))
		r = r.WithContext(context.WithValue(r.Context(), workspaceKey{}, ws))
		w := httptest.NewRecorder()
		srv.handleAppendEvent(w, r)
		if w.Code != http.StatusAccepted {
			t.Fatalf("append for tenant %s: %d %s", ws.TenantID, w.Code, w.Body.String())
		}
	}
	member := townJWT(t, testKey, townOwner, auth.Audience, townTenant)
	for _, path := range []string{"/api/runs", "/api/events"} {
		got := townRequest(t, srv, member, "GET", path, "", http.StatusOK).Body.String()
		if !strings.Contains(got, `"run-a"`) || strings.Contains(got, `"run-b"`) {
			t.Fatalf("wrong result for %s and the asserted tenant: %s", path, got)
		}
	}
}
