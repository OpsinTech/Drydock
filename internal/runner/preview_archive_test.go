package runner

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentflow/internal/domain"
)

func TestExecutePreviewArchiveValidationAndUploadToken(t *testing.T) {
	var gotToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/runners/previews/") && strings.HasSuffix(r.URL.Path, "/content") {
			gotToken = r.Header.Get("X-Preview-Upload-Token")
			if gotToken != "valid-token" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	root := t.TempDir()
	runID := "run-preview-1"
	distDir := filepath.Join(root, "runs", runID, "workspace", "dist")
	if err := os.MkdirAll(distDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(distDir, "index.html"), []byte("<html>ok</html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	d := &Daemon{
		cfg:    Config{DefaultWorkspaceRoot: root},
		client: NewClient(srv.URL),
	}

	baseTask := func(spec *domain.RunnerPreviewArchiveSpec) domain.RunnerTask {
		return domain.RunnerTask{
			ID:             "task-preview-1",
			RunID:          runID,
			Action:         domain.RunnerTaskActionArchivePreview,
			Workspace:      filepath.ToSlash(filepath.Join("runs", runID, "workspace")),
			PreviewArchive: spec,
		}
	}

	t.Run("unsafe workspace owner rejected", func(t *testing.T) {
		gotToken = ""
		task := baseTask(&domain.RunnerPreviewArchiveSpec{
			PreviewID:      "prev-1",
			WorkspaceRunID: "../escape",
			SourcePath:     "dist",
			IndexFile:      "index.html",
			UploadToken:    "valid-token",
		})
		res := d.executePreviewArchive(context.Background(), task)
		if res.status != domain.RunnerTaskFailed {
			t.Fatalf("status = %q, want failed", res.status)
		}
		if !strings.Contains(res.errMsg, "refusing unsafe preview workspace owner") {
			t.Fatalf("errMsg = %q", res.errMsg)
		}
		if gotToken != "" {
			t.Fatalf("upload should not be called, got token %q", gotToken)
		}
	})

	t.Run("mismatched upload token fails upload", func(t *testing.T) {
		gotToken = ""
		task := baseTask(&domain.RunnerPreviewArchiveSpec{
			PreviewID:   "prev-1",
			SourcePath:  "dist",
			IndexFile:   "index.html",
			UploadToken: "bad-token",
		})
		res := d.executePreviewArchive(context.Background(), task)
		if gotToken != "bad-token" {
			t.Fatalf("upload token header = %q, want bad-token", gotToken)
		}
		if res.status != domain.RunnerTaskFailed {
			t.Fatalf("status = %q, want failed (errMsg=%q)", res.status, res.errMsg)
		}
	})

	t.Run("valid upload token succeeds", func(t *testing.T) {
		gotToken = ""
		task := baseTask(&domain.RunnerPreviewArchiveSpec{
			PreviewID:   "prev-1",
			SourcePath:  "dist",
			IndexFile:   "index.html",
			UploadToken: "valid-token",
		})
		res := d.executePreviewArchive(context.Background(), task)
		if gotToken != "valid-token" {
			t.Fatalf("upload token header = %q, want valid-token", gotToken)
		}
		if res.status != domain.RunnerTaskSuccess {
			t.Fatalf("status = %q, want success (errMsg=%q)", res.status, res.errMsg)
		}
	})
}
