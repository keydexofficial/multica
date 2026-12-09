package handler

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const fanoutTestSecret = "vcs-system-webhook-secret"

func withFanoutSecret(t *testing.T) {
	t.Helper()
	t.Setenv("MULTICA_VCS_SYSTEM_WEBHOOK_SECRET", fanoutTestSecret)
}

func fanoutSig(raw []byte) string {
	mac := hmac.New(sha256.New, []byte(fanoutTestSecret))
	mac.Write(raw)
	return hex.EncodeToString(mac.Sum(nil))
}

func fanoutReq(provider string, headers map[string]string, raw []byte) *http.Request {
	req := httptest.NewRequest("POST", "/api/webhooks/vcs/system/"+provider, bytes.NewReader(raw))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("provider", provider)
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

func giteaPRPayload(owner, name string, number int32, title, body string, updatedAt time.Time) []byte {
	ts := updatedAt.UTC().Format(time.RFC3339)
	raw, _ := json.Marshal(map[string]any{
		"action": "opened",
		"pull_request": map[string]any{
			"number": number, "title": title, "body": body,
			"state": "open", "merged": false,
			"html_url":   fmt.Sprintf("https://gitea.test/%s/%s/pulls/%d", owner, name, number),
			"created_at": ts, "updated_at": ts,
			"head": map[string]any{"ref": "feature/fanout", "sha": "abc123"},
			"user": map[string]any{"username": "octo"},
		},
		"repository": map[string]any{
			"name": name, "full_name": owner + "/" + name,
			"owner": map[string]any{"username": owner},
		},
	})
	return raw
}

func giteaStatusPayload(owner, name, sha, state string, includeRepo bool) []byte {
	payload := map[string]any{
		"sha": sha, "context": "ci/test", "state": state,
		"target_url": "https://ci.test/1", "description": "done",
		"created_at": nowRFC3339(), "updated_at": nowRFC3339(),
	}
	if includeRepo {
		payload["repository"] = map[string]any{
			"name": name, "full_name": owner + "/" + name,
			"owner": map[string]any{"username": owner},
		}
	}
	raw, _ := json.Marshal(payload)
	return raw
}

func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339) }

// newGiteaRepoServer stands in for the provider's REST API so the fan-out
// readability check has something to call. requested records every path.
func newGiteaRepoServer(t *testing.T, allow bool, requested *[]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requested != nil {
			*requested = append(*requested, r.URL.Path)
		}
		if !allow || r.URL.Path != "/api/v1/repos/acme/widget" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "token tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"full_name":"acme/widget"}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func fanoutPRCount(t *testing.T, workspaceID, owner, name string) int {
	t.Helper()
	return dbfx.Count(t,
		`SELECT count(*) FROM vcs_pull_request WHERE workspace_id = $1 AND repo_owner = $2 AND repo_name = $3`,
		workspaceID, owner, name)
}

func fanoutStatusCount(t *testing.T, workspaceID string) int {
	t.Helper()
	return dbfx.Count(t,
		`SELECT count(*) FROM vcs_commit_status cs
		 JOIN vcs_connection c ON c.id = cs.connection_id
		 WHERE c.workspace_id = $1`, workspaceID)
}

func TestVCSSystemWebhookRouteDispatch(t *testing.T) {
	r := chi.NewRouter()
	var fanoutProvider, connectionID string
	r.Post("/api/webhooks/vcs/{connectionId}", func(w http.ResponseWriter, req *http.Request) {
		connectionID = chi.URLParam(req, "connectionId")
		w.WriteHeader(http.StatusAccepted)
	})
	r.Post("/api/webhooks/vcs/system/{provider}", func(w http.ResponseWriter, req *http.Request) {
		fanoutProvider = chi.URLParam(req, "provider")
		w.WriteHeader(http.StatusAccepted)
	})

	for _, tc := range []struct {
		path       string
		wantFanout string
		wantConnID string
	}{
		{"/api/webhooks/vcs/system/gitea", "gitea", ""},
		{"/api/webhooks/vcs/550e8400-e29b-41d4-a716-446655440000", "", "550e8400-e29b-41d4-a716-446655440000"},
	} {
		fanoutProvider, connectionID = "", ""
		req := httptest.NewRequest("POST", tc.path, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusAccepted {
			t.Fatalf("%s: status %d", tc.path, w.Code)
		}
		if fanoutProvider != tc.wantFanout || connectionID != tc.wantConnID {
			t.Errorf("%s: fanout provider %q, connection id %q", tc.path, fanoutProvider, connectionID)
		}
	}
}

func TestVCSSystemWebhookMirrorsAndLinks(t *testing.T) {
	ctx := context.Background()
	box := withVCSBox(t)
	withFanoutSecret(t)
	srv := newGiteaRepoServer(t, true, nil)
	seedVCSConnection(t, ctx, box, "gitea", srv.URL)
	issue := newVCSIssue(t, "Fan-out PR")
	t.Cleanup(func() { cleanupVCS(ctx, issue.ID) })
	setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": srv.URL + "/acme/widget"}})

	raw := giteaPRPayload("acme", "widget", 11, "Fix "+issue.Identifier, "", time.Now())
	w := httptest.NewRecorder()
	testHandler.HandleVCSSystemWebhook(w, fanoutReq("gitea", map[string]string{
		"X-Gitea-Event": "pull_request", "X-Gitea-Signature": fanoutSig(raw),
	}, raw))
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d (%s)", w.Code, w.Body.String())
	}
	if got := fanoutPRCount(t, testWorkspaceID, "acme", "widget"); got != 1 {
		t.Fatalf("mirrored pull requests = %d, want 1", got)
	}
	rows, err := testHandler.Queries.ListVCSPullRequestsByIssue(ctx, parseUUID(issue.ID))
	if err != nil {
		t.Fatalf("ListVCSPullRequestsByIssue: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("linked pull requests = %d, want 1", len(rows))
	}
}

func TestVCSSystemWebhookRejectsBadSignature(t *testing.T) {
	ctx := context.Background()
	box := withVCSBox(t)
	withFanoutSecret(t)
	srv := newGiteaRepoServer(t, true, nil)
	seedVCSConnection(t, ctx, box, "gitea", srv.URL)
	t.Cleanup(func() { cleanupVCS(ctx, "") })
	setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": srv.URL + "/acme/widget"}})

	raw := giteaPRPayload("acme", "widget", 12, "Fan-out PR", "", time.Now())
	w := httptest.NewRecorder()
	testHandler.HandleVCSSystemWebhook(w, fanoutReq("gitea", map[string]string{
		"X-Gitea-Event": "pull_request", "X-Gitea-Signature": "deadbeef",
	}, raw))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}
	if got := fanoutPRCount(t, testWorkspaceID, "acme", "widget"); got != 0 {
		t.Fatalf("mirrored pull requests = %d, want 0", got)
	}
}

func TestVCSSystemWebhookNotFoundWithoutSecret(t *testing.T) {
	ctx := context.Background()
	withVCSBox(t)
	t.Setenv("MULTICA_VCS_SYSTEM_WEBHOOK_SECRET", "")
	t.Cleanup(func() { cleanupVCS(ctx, "") })

	raw := giteaPRPayload("acme", "widget", 13, "Fan-out PR", "", time.Now())
	w := httptest.NewRecorder()
	testHandler.HandleVCSSystemWebhook(w, fanoutReq("gitea", map[string]string{
		"X-Gitea-Event": "pull_request", "X-Gitea-Signature": fanoutSig(raw),
	}, raw))
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

func TestVCSSystemWebhookSkipsUnregisteredRepository(t *testing.T) {
	ctx := context.Background()
	box := withVCSBox(t)
	withFanoutSecret(t)
	srv := newGiteaRepoServer(t, true, nil)
	seedVCSConnection(t, ctx, box, "gitea", srv.URL)
	t.Cleanup(func() { cleanupVCS(ctx, "") })
	setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": srv.URL + "/acme/other"}})

	raw := giteaPRPayload("acme", "widget", 14, "Fan-out PR", "", time.Now())
	w := httptest.NewRecorder()
	testHandler.HandleVCSSystemWebhook(w, fanoutReq("gitea", map[string]string{
		"X-Gitea-Event": "pull_request", "X-Gitea-Signature": fanoutSig(raw),
	}, raw))
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", w.Code)
	}
	if got := fanoutPRCount(t, testWorkspaceID, "acme", "widget"); got != 0 {
		t.Fatalf("mirrored pull requests = %d, want 0", got)
	}
}

func TestVCSSystemWebhookSkipsUnreadableRepository(t *testing.T) {
	ctx := context.Background()
	box := withVCSBox(t)
	withFanoutSecret(t)
	var requested []string
	srv := newGiteaRepoServer(t, false, &requested)
	seedVCSConnection(t, ctx, box, "gitea", srv.URL)
	t.Cleanup(func() { cleanupVCS(ctx, "") })
	setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": srv.URL + "/acme/widget"}})

	raw := giteaPRPayload("acme", "widget", 15, "Fan-out PR", "", time.Now())
	w := httptest.NewRecorder()
	testHandler.HandleVCSSystemWebhook(w, fanoutReq("gitea", map[string]string{
		"X-Gitea-Event": "pull_request", "X-Gitea-Signature": fanoutSig(raw),
	}, raw))
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", w.Code)
	}
	if len(requested) != 1 || requested[0] != "/api/v1/repos/acme/widget" {
		t.Fatalf("readability lookups = %v, want one for acme/widget", requested)
	}
	if got := fanoutPRCount(t, testWorkspaceID, "acme", "widget"); got != 0 {
		t.Fatalf("mirrored pull requests = %d, want 0", got)
	}
}

// Forgejo and Gitea are wire-identical and the connect form cannot tell them
// apart, so either URL segment must serve connections registered as either
// label. This test seeds the forgejo label and delivers via /system/gitea;
// the reverse direction follows from the same vcsFanoutProviderKinds set.
func TestVCSSystemWebhookMatchesWireIdenticalProviderLabel(t *testing.T) {
	ctx := context.Background()
	box := withVCSBox(t)
	withFanoutSecret(t)
	srv := newGiteaRepoServer(t, true, nil)
	seedVCSConnection(t, ctx, box, "forgejo", srv.URL)
	t.Cleanup(func() { cleanupVCS(ctx, "") })
	setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": srv.URL + "/acme/widget"}})

	raw := giteaPRPayload("acme", "widget", 17, "Fan-out PR", "", time.Now())
	w := httptest.NewRecorder()
	testHandler.HandleVCSSystemWebhook(w, fanoutReq("gitea", map[string]string{
		"X-Gitea-Event": "pull_request", "X-Gitea-Signature": fanoutSig(raw),
	}, raw))
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", w.Code)
	}
	if got := fanoutPRCount(t, testWorkspaceID, "acme", "widget"); got != 1 {
		t.Fatalf("mirrored pull requests = %d, want 1", got)
	}
}

func TestVCSSystemWebhookRoutesCIStatusByRepository(t *testing.T) {
	ctx := context.Background()
	box := withVCSBox(t)
	withFanoutSecret(t)
	srv := newGiteaRepoServer(t, true, nil)
	seedVCSConnection(t, ctx, box, "gitea", srv.URL)
	t.Cleanup(func() { cleanupVCS(ctx, "") })
	setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": srv.URL + "/acme/widget"}})

	withoutRepo := giteaStatusPayload("acme", "widget", "sha-norepo", "success", false)
	w := httptest.NewRecorder()
	testHandler.HandleVCSSystemWebhook(w, fanoutReq("gitea", map[string]string{
		"X-Gitea-Event": "status", "X-Gitea-Signature": fanoutSig(withoutRepo),
	}, withoutRepo))
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", w.Code)
	}
	if got := fanoutStatusCount(t, testWorkspaceID); got != 0 {
		t.Fatalf("statuses without repository = %d, want 0", got)
	}

	withRepo := giteaStatusPayload("acme", "widget", "sha-repo", "success", true)
	w = httptest.NewRecorder()
	testHandler.HandleVCSSystemWebhook(w, fanoutReq("gitea", map[string]string{
		"X-Gitea-Event": "status", "X-Gitea-Signature": fanoutSig(withRepo),
	}, withRepo))
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", w.Code)
	}
	if got := fanoutStatusCount(t, testWorkspaceID); got != 1 {
		t.Fatalf("mirrored statuses = %d, want 1", got)
	}
}

func TestVCSSystemWebhookFansOutToMultipleWorkspaces(t *testing.T) {
	ctx := context.Background()
	box := withVCSBox(t)
	withFanoutSecret(t)
	srv := newGiteaRepoServer(t, true, nil)
	seedVCSConnection(t, ctx, box, "gitea", srv.URL)
	t.Cleanup(func() { cleanupVCS(ctx, "") })
	setHandlerTestWorkspaceRepos(t, []map[string]string{{"url": srv.URL + "/acme/widget"}})

	secondWorkspace := dbfx.Workspace(t, "Fan-out second", fmt.Sprintf("fanout-two-%d", time.Now().UnixNano()))
	t.Cleanup(func() {
		_, _ = testPool.Exec(ctx, `DELETE FROM issue_vcs_pull_request WHERE pull_request_id IN
			(SELECT id FROM vcs_pull_request WHERE workspace_id = $1)`, secondWorkspace)
		_, _ = testPool.Exec(ctx, `DELETE FROM vcs_commit_status cs USING vcs_connection c
			WHERE cs.connection_id = c.id AND c.workspace_id = $1`, secondWorkspace)
		_, _ = testPool.Exec(ctx, `DELETE FROM vcs_pull_request WHERE workspace_id = $1`, secondWorkspace)
		_, _ = testPool.Exec(ctx, `DELETE FROM vcs_connection WHERE workspace_id = $1`, secondWorkspace)
	})
	tokenSealed, err := box.Seal([]byte("tok"))
	if err != nil {
		t.Fatalf("seal token: %v", err)
	}
	secretSealed, err := box.Seal([]byte("second-conn-secret"))
	if err != nil {
		t.Fatalf("seal secret: %v", err)
	}
	if _, err := testHandler.Queries.UpsertVCSConnection(ctx, db.UpsertVCSConnectionParams{
		WorkspaceID:            parseUUID(secondWorkspace),
		Provider:               "gitea",
		InstanceUrl:            srv.URL,
		AccountLogin:           "acme",
		AccessTokenEncrypted:   base64.StdEncoding.EncodeToString(tokenSealed),
		WebhookSecretEncrypted: base64.StdEncoding.EncodeToString(secretSealed),
		ConnectedByID:          pgtype.UUID{},
	}); err != nil {
		t.Fatalf("UpsertVCSConnection: %v", err)
	}
	if _, err := testPool.Exec(ctx, `UPDATE workspace SET repos = $1 WHERE id = $2`,
		[]byte(fmt.Sprintf(`[{"url":%q}]`, srv.URL+"/acme/widget")), secondWorkspace); err != nil {
		t.Fatalf("set second workspace repos: %v", err)
	}

	raw := giteaPRPayload("acme", "widget", 16, "Fan-out PR", "", time.Now())
	w := httptest.NewRecorder()
	testHandler.HandleVCSSystemWebhook(w, fanoutReq("gitea", map[string]string{
		"X-Gitea-Event": "pull_request", "X-Gitea-Signature": fanoutSig(raw),
	}, raw))
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", w.Code)
	}
	if got := fanoutPRCount(t, testWorkspaceID, "acme", "widget"); got != 1 {
		t.Fatalf("first workspace pull requests = %d, want 1", got)
	}
	if got := fanoutPRCount(t, secondWorkspace, "acme", "widget"); got != 1 {
		t.Fatalf("second workspace pull requests = %d, want 1", got)
	}
}
