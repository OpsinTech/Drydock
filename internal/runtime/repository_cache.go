package runtime

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"

	"agentflow/internal/domain"
	"agentflow/internal/gitwork"
)

var repositoryCacheRoot atomic.Value

// SetRepositoryCacheRoot chooses a persistent private host cache directory.
// AGENTFLOW_REPO_CACHE_DIR overrides the location; otherwise a sibling
// .loopforge-repo-cache directory next to workspaceRoot is used so cached repos
// survive restarts, with a private /tmp fallback when the sibling parent is not
// writable. Namespacing by workspace root keeps repository IDs from different
// deployments separate.
func SetRepositoryCacheRoot(workspaceRoot string) error {
	repositoryCacheRoot.Store("")
	if custom := strings.TrimSpace(os.Getenv("AGENTFLOW_REPO_CACHE_DIR")); custom != "" {
		abs, err := filepath.Abs(custom)
		if err != nil {
			return err
		}
		if strings.TrimSpace(workspaceRoot) != "" && repositoryCachePathsOverlap(abs, workspaceRoot) {
			return fmt.Errorf("AGENTFLOW_REPO_CACHE_DIR (%s) must not overlap workspace root (%s)", abs, workspaceRoot)
		}
		if err := ensurePrivateRepositoryCacheDir(abs); err != nil {
			return err
		}
		repositoryCacheRoot.Store(abs)
		return nil
	}
	if strings.TrimSpace(workspaceRoot) == "" {
		return nil
	}
	workspace, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return err
	}
	parent := filepath.Join(filepath.Dir(workspace), ".loopforge-repo-cache")
	if err := ensurePrivateRepositoryCacheDir(parent); err != nil {
		parent = fmt.Sprintf("/tmp/.loopforge-repository-cache-%d", os.Geteuid())
		if err := ensurePrivateRepositoryCacheDir(parent); err != nil {
			return err
		}
	}
	scope := sha256.Sum256([]byte(workspace))
	repositoryCacheRoot.Store(filepath.Join(parent, fmt.Sprintf("%x", scope[:16])))
	return nil
}

func repositoryCachePathsOverlap(cacheDir, workspaceDir string) bool {
	a, err := filepath.Abs(cacheDir)
	if err != nil {
		return false
	}
	b, err := filepath.Abs(workspaceDir)
	if err != nil {
		return false
	}
	a = filepath.Clean(seatbeltResolvePath(a))
	b = filepath.Clean(seatbeltResolvePath(b))
	if a == b {
		return true
	}
	within := func(child, parent string) bool {
		rel, err := filepath.Rel(parent, child)
		if err != nil {
			return false
		}
		return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
	}
	return within(a, b) || within(b, a)
}

func ensurePrivateRepositoryCacheDir(dir string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("repository cache directory must be private and owned by the running user")
	}
	return nil
}

// RepositoryCacheRoot is the host path selected by SetRepositoryCacheRoot.
func RepositoryCacheRoot() string {
	root, _ := repositoryCacheRoot.Load().(string)
	return root
}

// NativeSandboxDriver reports whether driver is the OS process sandbox, whose
// workspaces see the host filesystem read-only.
func NativeSandboxDriver(driver string) bool {
	switch strings.TrimSpace(driver) {
	case domain.SandboxDriverNative, domain.SandboxDriverSeatbelt, domain.SandboxDriverBwrap:
		return true
	}
	return false
}

// WithRepositoryCacheFor lets host-side checkout preparation reuse a private
// cache. A checkout explicitly executed inside a workspace keeps that
// workspace's Git transport and network policy.
func WithRepositoryCacheFor(ctx context.Context, driver string) context.Context {
	if gitwork.HasWorkspaceExecutor(ctx) || (!NativeSandboxDriver(driver) && strings.TrimSpace(driver) != domain.SandboxDriverDocker) {
		return ctx
	}
	return gitwork.WithRepositoryCache(ctx, RepositoryCacheRoot())
}

// WithRepositoryCacheIn is WithRepositoryCacheFor the driver of sb.
func WithRepositoryCacheIn(ctx context.Context, sb Sandbox) context.Context {
	if sb == nil {
		return ctx
	}
	return WithRepositoryCacheFor(ctx, sandboxDriver(sb))
}
