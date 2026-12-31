package httpapi

import (
	"agentflow/internal/domain"
	"agentflow/internal/engine"
	"agentflow/internal/runtime"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestBrowserControlRequiresProjectMembership(t *testing.T) {
	a, owner, _, out, _ := sharedWorkbenchFixture(t)
	h := &browserHandlers{deps: a.deps}
	h.engine = engine.New(h.repo, runtime.NewManager(t.TempDir()))
	call := func(user domain.User, body string) (int, domain.BrowserState) {
		t.Helper()
		c, w := workbenchContext(user, "POST", "/", bytes.NewBufferString(body))
		c.Params = gin.Params{{Key: "id", Value: "shared-run"}}
		h.browser(c)
		var state domain.BrowserState
		_ = json.Unmarshal(w.Body.Bytes(), &state)
		return w.Code, state
	}
	if code, _ := call(out, `{"operation":"input","events":[{"type":"text","text":"x"}]}`); code != 403 {
		t.Fatalf("outsider input: %d", code)
	}
	if code, _ := call(out, `{"operation":"navigate","url":"example.com"}`); code != 403 {
		t.Fatalf("outsider navigate: %d", code)
	}
	code, state := call(out, `{"operation":"status"}`)
	if code != 200 || state.Available || !strings.Contains(state.Reason, "尚未启动") {
		t.Fatalf("read-only status: %d %+v", code, state)
	}
	if code, _ := call(out, `{"operation":"status","ensure":true}`); code != 403 {
		t.Fatalf("outsider ensure status must be forbidden: %d", code)
	}
	if code, state := call(owner, `{"operation":"navigate","url":"example.com"}`); code != 200 || state.Available {
		t.Fatalf("owner without a browser: %d %+v", code, state)
	}
}

func TestBrowserControlKeepsConversationWorkspaceAlive(t *testing.T) {
	a, owner, _, _, _ := sharedWorkbenchFixture(t)
	h := &browserHandlers{deps: a.deps}
	h.engine = engine.New(h.repo, runtime.NewManager(t.TempDir()))
	call := func(body string) {
		t.Helper()
		c, _ := workbenchContext(owner, "POST", "/", bytes.NewBufferString(body))
		c.Params = gin.Params{{Key: "id", Value: "shared-run"}}
		h.browser(c)
	}
	call(`{"operation":"frame"}`)
	if _, ok := h.repo.WorkspaceCheckpoint("shared-run"); ok {
		t.Fatal("frame polling must not count as workspace use")
	}
	call(`{"operation":"frame","ensure":true}`)
	if cp, ok := h.repo.WorkspaceCheckpoint("shared-run"); !ok || !cp.FollowUp || cp.LastUsedAt.IsZero() {
		t.Fatalf("ensure read must mark workspace use: %+v %v", cp, ok)
	}
	call(`{"operation":"navigate","url":"example.com"}`)
	first, ok := h.repo.WorkspaceCheckpoint("shared-run")
	if !ok || !first.FollowUp || first.LastUsedAt.IsZero() {
		t.Fatalf("control did not mark use: %+v %v", first, ok)
	}
	call(`{"operation":"navigate","url":"example.com"}`)
	if again, _ := h.repo.WorkspaceCheckpoint("shared-run"); !again.LastUsedAt.Equal(first.LastUsedAt) {
		t.Fatal("touches within the interval must be throttled")
	}
}

func TestBrowserOfflineForeignHostReportsOfflineNotTokenError(t *testing.T) {
	a, owner, _, _, _ := sharedWorkbenchFixture(t)
	h := &browserHandlers{deps: a.deps}
	h.engine = engine.New(h.repo, runtime.NewManager(t.TempDir()))
	run := domain.Run{
		ID:               "offline-foreign-run",
		WorkflowID:       "wf",
		WorkflowSnapshot: domain.WorkflowDefinition{ID: "wf", Name: "开发流程", Nodes: []domain.WorkflowNode{{ID: "develop", Type: "agent", AgentID: "dev"}}},
		ExecutionContext: domain.TelemetryContext{ProjectID: "workbench"},
		Status:           "waiting",
		Nodes:            map[string]*domain.NodeRun{},
		WorkspaceHost:    "dead-worker",
		WorkspaceRoot:    "/other/ws",
	}
	if err := h.repo.PutRun(run); err != nil {
		t.Fatal(err)
	}
	c, w := workbenchContext(owner, "POST", "/", bytes.NewBufferString(`{"operation":"status"}`))
	c.Params = gin.Params{{Key: "id", Value: run.ID}}
	h.browser(c)
	if w.Code != 200 {
		t.Fatalf("offline host status code = %d, want 200", w.Code)
	}
	var state domain.BrowserState
	if err := json.Unmarshal(w.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(state.Reason, "已离线") {
		t.Fatalf("reason = %q, want offline message", state.Reason)
	}
	if strings.Contains(state.Reason, "AGENTFLOW_CONTROL_TOKEN") {
		t.Fatalf("reason blamed control token: %q", state.Reason)
	}
}

func TestBrowserReadOnlyRequiresViewAccessAndWorkflowProjectFallback(t *testing.T) {
	t.Setenv("AGENTFLOW_AUTH_REQUIRED", "1")
	a, owner, peer, out, _ := sharedWorkbenchFixture(t)
	a.deps.engine = engine.New(a.repo, runtime.NewManager(t.TempDir()))
	h := &browserHandlers{deps: a.deps}
	call := func(user domain.User, runID, body string) (int, domain.BrowserState) {
		t.Helper()
		c, w := workbenchContext(user, "POST", "/", bytes.NewBufferString(body))
		c.Params = gin.Params{{Key: "id", Value: runID}}
		h.browser(c)
		var state domain.BrowserState
		_ = json.Unmarshal(w.Body.Bytes(), &state)
		return w.Code, state
	}

	if code, _ := call(out, "shared-run", `{"operation":"status"}`); code != http.StatusForbidden {
		t.Fatalf("outsider read-only status with auth required = %d, want 403", code)
	}
	if code, _ := call(peer, "shared-run", `{"operation":"status"}`); code != http.StatusOK {
		t.Fatalf("project member read-only status = %d, want 200", code)
	}

	// Project association exists only on the frozen workflow snapshot.
	if err := a.repo.PutProject(domain.Project{ID: "workflow-only", Name: "Workflow Only", OwnerID: owner.ID, Members: []domain.ProjectMember{{UserID: peer.ID, Role: "member"}}}); err != nil {
		t.Fatal(err)
	}
	run := domain.Run{
		ID:               "workflow-project-run",
		Status:           "waiting",
		WorkflowSnapshot: domain.WorkflowDefinition{ID: "wf", Name: "WF", ProjectID: "workflow-only", Nodes: []domain.WorkflowNode{{ID: "develop", Type: "agent", AgentID: "dev"}}},
		ExecutionContext: domain.TelemetryContext{},
		Nodes:            map[string]*domain.NodeRun{},
	}
	if err := a.repo.PutRun(run); err != nil {
		t.Fatal(err)
	}
	if code, _ := call(out, run.ID, `{"operation":"status"}`); code != http.StatusForbidden {
		t.Fatalf("outsider read-only status on workflow-only project = %d, want 403", code)
	}
	if code, _ := call(peer, run.ID, `{"operation":"status"}`); code != http.StatusOK {
		t.Fatalf("member read-only status on workflow-only project = %d, want 200", code)
	}

	// runWriteGuard must resolve the workflow snapshot project for every /api/runs/:id route.
	d := a.deps
	// Gin's FullPath() only reads from the engine-connected route tree; use a real router.
	router := gin.New()
	router.GET("/api/runs/:id/workspace/diff", d.runWriteGuard(), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, authedRequest(t, httptest.NewRequest(http.MethodGet, "/api/runs/"+run.ID+"/workspace/diff", nil), out))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("outsider GET workspace diff via workflow project = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, authedRequest(t, httptest.NewRequest(http.MethodGet, "/api/runs/"+run.ID+"/workspace/diff", nil), peer))
	if rec.Code != http.StatusOK {
		t.Fatalf("member GET workspace diff via workflow project = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}
