package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentflow/internal/domain"
)

// A file a commit deleted only exists in the base revision, so the branch view
// must serve it as deleted (200 with an empty "modified") while a path that
// never existed anywhere still 404s.
func TestWorkspaceBranchDiffDeletedFile(t *testing.T) {
	f := cvBNewHTTPFixture(t)
	run := domain.Run{
		ID: "cvb-branch-deleted", Status: "succeeded",
		ExecutionContext: domain.TelemetryContext{ProjectID: "platform"},
		Nodes:            map[string]*domain.NodeRun{},
		Repositories:     []domain.RepositoryContext{{Name: "repo", WorkspaceDir: "", BaseBranch: "main"}},
	}
	if err := f.s.PutRun(run); err != nil {
		t.Fatal(err)
	}
	root := f.e.RunWorkspace(run.ID)
	cvBWrite(t, filepath.Join(root, "removed.txt"), []byte("base\n"))
	cvBGit(t, root, "init", "-b", "main")
	cvBGit(t, root, "config", "user.email", "qa@example.test")
	cvBGit(t, root, "config", "user.name", "qa")
	cvBGit(t, root, "add", "removed.txt")
	cvBGit(t, root, "commit", "-m", "base")
	cvBGit(t, root, "checkout", "-b", "work")
	if err := os.Remove(filepath.Join(root, "removed.txt")); err != nil {
		t.Fatal(err)
	}

	rec := cvBRequest(t, f, http.MethodGet,
		"/api/runs/"+run.ID+"/workspace/diff?scope=branch&path=removed.txt", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("deleted branch diff = %d: %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Diff     string `json:"diff"`
		Original string `json:"original"`
		Modified string `json:"modified"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Original != "base\n" {
		t.Fatalf("original = %q, want %q", payload.Original, "base\n")
	}
	if payload.Modified != "" {
		t.Fatalf("modified = %q, want empty", payload.Modified)
	}
	if !strings.Contains(payload.Diff, "-base") {
		t.Fatalf("diff missing deletion: %q", payload.Diff)
	}

	rec = cvBRequest(t, f, http.MethodGet,
		"/api/runs/"+run.ID+"/workspace/diff?scope=branch&path=never-existed.txt", nil, true)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown branch path = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestWorkspaceLeadingColonAndDirectoryAndSensitiveDiff(t *testing.T) {
	f := cvBNewHTTPFixture(t)
	run := domain.Run{
		ID: "cvb-ws-guard", Status: "succeeded",
		ExecutionContext: domain.TelemetryContext{ProjectID: "platform"},
		Nodes:            map[string]*domain.NodeRun{},
		Repositories:     []domain.RepositoryContext{{Name: "repo", BaseBranch: "main"}},
	}
	if err := f.s.PutRun(run); err != nil {
		t.Fatal(err)
	}
	root := f.e.RunWorkspace(run.ID)
	cvBWrite(t, filepath.Join(root, "subdir", "file.txt"), []byte("base content\n"))
	cvBGit(t, root, "init", "-b", "main")
	cvBGit(t, root, "config", "user.email", "qa@example.test")
	cvBGit(t, root, "config", "user.name", "qa")
	cvBGit(t, root, "add", "subdir/file.txt")
	cvBGit(t, root, "commit", "-m", "base")
	cvBGit(t, root, "checkout", "-b", "work")
	if err := os.RemoveAll(filepath.Join(root, "subdir")); err != nil {
		t.Fatal(err)
	}

	for _, target := range []string{
		"/api/runs/" + run.ID + "/workspace/file?path=:foo",
		"/api/runs/" + run.ID + "/workspace/diff?path=:foo&scope=branch",
	} {
		rec := cvBRequest(t, f, http.MethodGet, target, nil, true)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d, want 400: %s", target, rec.Code, rec.Body.String())
		}
	}

	base, truncated, err := readWorkspaceFileAtBase(context.Background(), root, run, "subdir", true)
	if err != nil || truncated || base != "" {
		t.Fatalf("directory base read = (%q, %v, %v), want empty", base, truncated, err)
	}
	rec := cvBRequest(t, f, http.MethodGet,
		"/api/runs/"+run.ID+"/workspace/diff?scope=branch&path=subdir", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("directory branch diff = %d: %s", rec.Code, rec.Body.String())
	}

	rawDiff := []byte("diff --git a/.env b/.env\n" +
		"--- a/.env\n+++ b/.env\n@@ -1 +1 @@\n-SECRET=1\n+SECRET=2\n" +
		"diff --git a/.agentflow/state.json b/.agentflow/state.json\n" +
		"--- a/.agentflow/state.json\n+++ b/.agentflow/state.json\n@@ -1 +1 @@\n-{}\n+{\"x\":1}\n" +
		"diff --git a/.env.example b/.env.example\n" +
		"--- a/.env.example\n+++ b/.env.example\n@@ -1 +1 @@\n-A=1\n+A=2\n" +
		"diff --git a/src/app.js b/src/app.js\n" +
		"--- a/src/app.js\n+++ b/src/app.js\n@@ -1 +1 @@\n-const a=1\n+const a=2\n")
	filtered := string(filterSensitiveUnifiedDiff(rawDiff, ""))
	if strings.Contains(filtered, ".env b/.env") || strings.Contains(filtered, ".agentflow/state.json") {
		t.Fatalf("sensitive diff not filtered: %s", filtered)
	}
	if !strings.Contains(filtered, ".env.example") || !strings.Contains(filtered, "src/app.js") {
		t.Fatalf("allowed diff section dropped: %s", filtered)
	}

	if rec := cvBRequest(t, f, http.MethodPost, "/api/runs/"+run.ID+"/workspace/takeover", nil, true); rec.Code != http.StatusOK {
		t.Fatalf("takeover = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := cvBRequest(t, f, http.MethodDelete, "/api/runs/"+run.ID+"/workspace/file?path=does-not-exist.txt", nil, true); rec.Code != http.StatusNotFound {
		t.Fatalf("delete missing file = %d, want 404: %s", rec.Code, rec.Body.String())
	}
	if rec := cvBRequest(t, f, http.MethodPut, "/api/runs/"+run.ID+"/workspace/file",
		map[string]any{"path": "does-not-exist.txt", "content": "new", "expectedSha256": "wrong"}, true); rec.Code != http.StatusConflict {
		t.Fatalf("write missing file wrong sha = %d, want 409: %s", rec.Code, rec.Body.String())
	}
}

func TestFilterSensitiveUnifiedDiffIgnoresHunkBodyHeaders(t *testing.T) {
	rawDiff := "diff --git a/docs/readme.md b/docs/readme.md\n" +
		"--- a/docs/readme.md\n" +
		"+++ b/docs/readme.md\n" +
		"@@ -1,2 +1,4 @@\n" +
		" existing\n" +
		"+diff --git a/.env b/.env\n" +
		"+++ b/.env\n" +
		"+normal doc line\n" +
		"diff --git a/.env b/.env\n" +
		"--- a/.env\n" +
		"+++ b/.env\n" +
		"@@ -1 +1 @@\n" +
		"-SECRET=old\n" +
		"+SECRET=leak\n" +
		"diff --git a/src/ok.js b/src/ok.js\n" +
		"--- a/src/ok.js\n" +
		"+++ b/src/ok.js\n" +
		"@@ -1 +1 @@\n" +
		"-export const ok = 0;\n" +
		"+export const ok = 1;\n"
	filtered := string(filterSensitiveUnifiedDiff([]byte(rawDiff), ""))
	for _, want := range []string{
		"docs/readme.md",
		"+diff --git a/.env b/.env",
		"+++ b/.env",
		"+normal doc line",
		"src/ok.js",
		"+export const ok = 1;",
	} {
		if !strings.Contains(filtered, want) {
			t.Fatalf("filtered diff missing %q:\n%s", want, filtered)
		}
	}
	if strings.Contains(filtered, "+SECRET=leak") {
		t.Fatalf("real .env section was not stripped:\n%s", filtered)
	}
}
