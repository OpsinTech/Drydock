package httpapi

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/engine"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"

	"github.com/gin-gonic/gin"
)

func gitRun(t *testing.T, dir string, args ...string) error {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Logf("git %v: %s", args, out)
	}
	return err
}

// workspaceEditFixture seeds a run whose sandbox manager workspace is a real
// directory, and returns handlers owning an engine over it.
func workspaceEditFixture(t *testing.T) (*runsHandlers, string, domain.Run, domain.User) {
	t.Helper()
	assistant, owner, _, _, _ := sharedWorkbenchFixture(t)
	managerRoot := t.TempDir()
	h := &runsHandlers{deps: assistant.deps}
	h.engine = engine.New(h.repo, runtime.NewManager(managerRoot))
	run := domain.Run{
		ID: "edit-run", Status: "waiting",
		ExecutionContext: domain.TelemetryContext{ProjectID: "workbench"},
		WorkflowSnapshot: domain.WorkflowDefinition{ID: "wf", SandboxProfileID: repo.TestNativeSandboxID},
		Nodes:            map[string]*domain.NodeRun{},
	}
	if err := h.repo.PutRun(run); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(managerRoot, run.ID)
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	return h, root, run, owner
}

func workspaceEditContext(t *testing.T, user domain.User, method, body, query string, run domain.Run) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	c, w := workbenchContext(user, method, "/", bytes.NewBufferString(body))
	c.Request.URL.RawQuery = query
	c.Params = gin.Params{{Key: "id", Value: run.ID}}
	return c, w
}

func TestWorkspaceFileOperationEndpoints(t *testing.T) {
	h, root, run, user := workspaceEditFixture(t)

	c, w := workspaceEditContext(t, user, "POST", `{"path":"newdir/sub"}`, "", run)
	h.workspaceMkdir(c)
	if w.Code != 200 {
		t.Fatalf("mkdir: %d %s", w.Code, w.Body)
	}
	if info, err := os.Stat(filepath.Join(root, "newdir", "sub")); err != nil || !info.IsDir() {
		t.Fatalf("mkdir result: %v %v", info, err)
	}
	if err := os.WriteFile(filepath.Join(root, "newdir", "sub", "note.txt"), []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}

	c, w = workspaceEditContext(t, user, "POST", `{"from":"newdir/sub/note.txt","to":"newdir/moved.txt"}`, "", run)
	h.workspaceRename(c)
	if w.Code != 200 {
		t.Fatalf("rename: %d %s", w.Code, w.Body)
	}
	if body, err := os.ReadFile(filepath.Join(root, "newdir", "moved.txt")); err != nil || string(body) != "hello" {
		t.Fatalf("rename result: %q %v", body, err)
	}

	c, w = workspaceEditContext(t, user, "DELETE", "", "path=newdir&recursive=1", run)
	h.workspaceDelete(c)
	if w.Code != 200 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(filepath.Join(root, "newdir")); !os.IsNotExist(err) {
		t.Fatalf("recursive delete left path: %v", err)
	}

	c, w = workspaceEditContext(t, user, "POST", `{"path":"../escape"}`, "", run)
	h.workspaceMkdir(c)
	if w.Code == 200 {
		t.Fatal("escaping mkdir was accepted")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "escape")); !os.IsNotExist(err) {
		t.Fatalf("escaping mkdir created a directory: %v", err)
	}
}

func TestWorkspaceEditOperationsRebindOfflineWorkspace(t *testing.T) {
	h, root, run, user := workspaceEditFixture(t)
	managerRoot := filepath.Dir(root)

	// Case A: offline worker binding with matching root and existing checkout rebinds.
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	run.WorkspaceHost = "dead-worker"
	run.RuntimeNodeID = "dead-worker"
	run.WorkspaceRoot = managerRoot
	if err := h.repo.PutRun(run); err != nil {
		t.Fatal(err)
	}
	c, w := workspaceEditContext(t, user, "POST", `{"path":"rebound/dir"}`, "", run)
	h.workspaceMkdir(c)
	if w.Code != 200 {
		t.Fatalf("offline rebind mkdir: %d %s", w.Code, w.Body)
	}
	if info, err := os.Stat(filepath.Join(root, "rebound", "dir")); err != nil || !info.IsDir() {
		t.Fatalf("offline rebind mkdir result: %v %v", info, err)
	}
	updated, ok := h.repo.RunState(run.ID)
	if !ok || updated.WorkspaceHost == "dead-worker" || updated.RuntimeNodeID == "dead-worker" {
		t.Fatalf("offline workspace binding was not rebound: ok=%v run=%+v", ok, updated)
	}

	// Case B: live remote worker binding reports foreign workspace binding, not runner unsupported.
	if err := h.repo.HeartbeatEngineInstance(repo.EngineInstance{
		InstanceID:    "worker-live",
		Role:          "worker",
		WorkspaceHost: "live-worker",
	}, 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	liveRun := domain.Run{
		ID:               "edit-run-live",
		Status:           "waiting",
		WorkspaceHost:    "live-worker",
		RuntimeNodeID:    "live-worker",
		WorkspaceRoot:    "/other/ws",
		ExecutionContext: domain.TelemetryContext{ProjectID: "workbench"},
		WorkflowSnapshot: domain.WorkflowDefinition{ID: "wf", SandboxProfileID: repo.TestNativeSandboxID},
		Nodes:            map[string]*domain.NodeRun{},
	}
	if err := h.repo.PutRun(liveRun); err != nil {
		t.Fatal(err)
	}
	c, w = workspaceEditContext(t, user, "POST", `{"path":"blocked/dir"}`, "", liveRun)
	h.workspaceMkdir(c)
	if w.Code != http.StatusConflict {
		t.Fatalf("live remote worker mkdir: %d %s", w.Code, w.Body)
	}
	if body := w.Body.String(); !strings.Contains(body, "工作区绑定在其他 LoopForge 实例") || strings.Contains(body, unsupportedRunnerEditMessage) {
		t.Fatalf("live remote worker mkdir body = %q", body)
	}

	// Case C: runner-backed run is rejected as unsupported runner edit.
	runnerRun := domain.Run{
		ID:     "edit-run-runner",
		Status: "waiting",
		ExecutionContext: domain.TelemetryContext{
			ProjectID:         "workbench",
			ExecutionMode:     domain.ExecutionModeRunner,
			ExecutionRunnerID: "runner-1",
		},
		WorkflowSnapshot: domain.WorkflowDefinition{ID: "wf", SandboxProfileID: repo.TestNativeSandboxID},
		Nodes:            map[string]*domain.NodeRun{},
	}
	if err := h.repo.PutRun(runnerRun); err != nil {
		t.Fatal(err)
	}
	c, w = workspaceEditContext(t, user, "POST", `{"path":"runner/dir"}`, "", runnerRun)
	h.workspaceMkdir(c)
	if w.Code != http.StatusConflict {
		t.Fatalf("runner mkdir: %d %s", w.Code, w.Body)
	}
	if body := w.Body.String(); !strings.Contains(body, unsupportedRunnerEditMessage) {
		t.Fatalf("runner mkdir body = %q, want unsupported runner edit", body)
	}
}

func TestWorkspaceBranchDiffScopeAndHeadFallback(t *testing.T) {
	root := t.TempDir()
	for _, args := range [][]string{
		{"init", "-b", "main"}, {"config", "user.email", "test@example.com"}, {"config", "user.name", "Test"},
	} {
		if err := gitRun(t, root, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("base\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-m", "base"}, {"checkout", "-b", "work"}, {"commit", "--allow-empty", "-m", "work"}} {
		if err := gitRun(t, root, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("work\n"), 0644); err != nil {
		t.Fatal(err)
	}

	run := domain.Run{Repositories: []domain.RepositoryContext{{Name: "repo", WorkspaceDir: "", BaseBranch: "main"}}}
	diff, truncated, err := readWorkspaceBranchDiff(t.Context(), root, run, "")
	if err != nil || truncated {
		t.Fatalf("branch diff: %v %v", diff, err)
	}
	if !bytes.Contains([]byte(diff), []byte("-base")) || !bytes.Contains([]byte(diff), []byte("+work")) {
		t.Fatalf("branch diff missing work changes: %s", diff)
	}
	if base := workspaceBranchBase(t.Context(), root, "main"); base == "HEAD" {
		t.Fatal("merge-base with a local base branch was not used")
	}
	if base := workspaceBranchBase(t.Context(), root, "absent-branch"); base != "HEAD" {
		t.Fatalf("missing branch should fall back to HEAD, got %q", base)
	}
	head, _, err := readWorkspaceDiff(t.Context(), root, run, "")
	if err != nil || !bytes.Contains([]byte(head), []byte("+work")) {
		t.Fatalf("head diff changed behavior: %v %s", err, head)
	}
}
