package runtime

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentflow/internal/domain"
	"agentflow/internal/gitwork"
)

func TestWithRepositoryCacheForHostSideCheckout(t *testing.T) {
	previous := RepositoryCacheRoot()
	t.Cleanup(func() { repositoryCacheRoot.Store(previous) })
	t.Setenv("AGENTFLOW_REPO_CACHE_DIR", "")
	workspace := t.TempDir()
	if err := SetRepositoryCacheRoot(workspace); err != nil {
		t.Fatal(err)
	}
	root := RepositoryCacheRoot()
	parent := filepath.Join(filepath.Dir(workspace), ".loopforge-repo-cache")
	if !strings.HasPrefix(root, parent+string(filepath.Separator)) {
		t.Fatalf("cache root = %q, want sibling under %q", root, parent)
	}
	for driver, want := range map[string]string{
		domain.SandboxDriverNative: root, domain.SandboxDriverSeatbelt: root, domain.SandboxDriverBwrap: root,
		domain.SandboxDriverDocker: root, domain.SandboxDriverLocal: "", "": "",
	} {
		if got := gitwork.RepositoryCacheFrom(WithRepositoryCacheFor(context.Background(), driver)); got != want {
			t.Fatalf("%q workspace cache = %q, want %q", driver, got, want)
		}
	}
	inside := gitwork.WithWorkspaceExecutor(context.Background(), func(context.Context, string, gitwork.WorkspaceCommand) (string, error) {
		t.Fatal("cache selection should not execute commands")
		return "", nil
	})
	if got := gitwork.RepositoryCacheFrom(WithRepositoryCacheFor(inside, domain.SandboxDriverDocker)); got != "" {
		t.Fatalf("sandbox-managed checkout was given the host cache %q", got)
	}
}

func TestSetRepositoryCacheRootCustomDirOverride(t *testing.T) {
	previous := RepositoryCacheRoot()
	t.Cleanup(func() { repositoryCacheRoot.Store(previous) })
	custom := filepath.Join(t.TempDir(), "repo-cache")
	t.Setenv("AGENTFLOW_REPO_CACHE_DIR", custom)
	if err := SetRepositoryCacheRoot(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if got := RepositoryCacheRoot(); got != custom {
		t.Fatalf("cache root = %q, want %q", got, custom)
	}
	info, err := os.Lstat(custom)
	if err != nil {
		t.Fatalf("custom cache dir not created: %v", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("custom cache dir permissions = %o, want private", info.Mode().Perm())
	}
}

// Seatbelt allows ordinary host temporary files, but Git caches are host-only.
func TestSeatbeltHidesRepositoryCache(t *testing.T) {
	binary, err := exec.LookPath("sandbox-exec")
	if err != nil {
		t.Skip("seatbelt unavailable")
	}
	previous := RepositoryCacheRoot()
	t.Cleanup(func() { repositoryCacheRoot.Store(previous) })
	t.Setenv("AGENTFLOW_REPO_CACHE_DIR", "")
	workspace := t.TempDir()
	if err := SetRepositoryCacheRoot(workspace); err != nil {
		t.Fatal(err)
	}
	root := RepositoryCacheRoot()
	if err := os.Mkdir(root, 0o700); err != nil && !os.IsExist(err) {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(root)) })
	fixture := filepath.Join(root, "fixture")
	if err := os.WriteFile(fixture, []byte("repository cache fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	profile, err := seatbeltProfileCommand(workspace, SandboxRequirements{})
	if err != nil {
		t.Fatal(err)
	}
	if result, err := exec.Command(binary, "-p", profile, "/bin/cat", "/dev/null").CombinedOutput(); err != nil {
		t.Fatalf("seatbelt profile does not start: %v (%s)", err, result)
	}
	if err := exec.Command(binary, "-p", profile, "/bin/cat", fixture).Run(); err == nil {
		t.Fatal("sandbox could read host repository cache")
	}

	// An explicit AGENTFLOW_REPO_CACHE_DIR outside the default sibling is also hidden.
	custom := filepath.Join(t.TempDir(), "custom-cache")
	t.Setenv("AGENTFLOW_REPO_CACHE_DIR", custom)
	if err := SetRepositoryCacheRoot(workspace); err != nil {
		t.Fatal(err)
	}
	customFixture := filepath.Join(RepositoryCacheRoot(), "fixture")
	if err := os.MkdirAll(RepositoryCacheRoot(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(customFixture, []byte("custom cache fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	customProfile, err := seatbeltProfileCommand(workspace, SandboxRequirements{})
	if err != nil {
		t.Fatal(err)
	}
	if err := exec.Command(binary, "-p", customProfile, "/bin/cat", customFixture).Run(); err == nil {
		t.Fatal("sandbox could read custom AGENTFLOW_REPO_CACHE_DIR")
	}
}

func TestSetRepositoryCacheRootRejectsWorkspaceOverlap(t *testing.T) {
	previous := RepositoryCacheRoot()
	t.Cleanup(func() { repositoryCacheRoot.Store(previous) })
	workspace := t.TempDir()
	for _, custom := range []string{
		workspace,
		filepath.Join(workspace, "cache"),
		filepath.Dir(workspace),
	} {
		t.Setenv("AGENTFLOW_REPO_CACHE_DIR", custom)
		if err := SetRepositoryCacheRoot(workspace); err == nil {
			t.Fatalf("expected error for overlapping cache dir %q with workspace %q", custom, workspace)
		}
		if got := RepositoryCacheRoot(); got != "" {
			t.Fatalf("RepositoryCacheRoot() = %q after rejected overlap %q, want empty", got, custom)
		}
	}
}
