package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentflow/internal/domain"
)

func TestSharedDependencyCacheEnvParsing(t *testing.T) {
	for _, v := range []string{"", "0", "off", "false", "disabled", "FALSE", " off "} {
		t.Setenv(SharedDependencyCacheEnv, v)
		if sharedDependencyCacheEnabled() {
			t.Fatalf("%q should disable shared dependency cache by default", v)
		}
	}
	for _, v := range []string{"1", "true", "on", "yes", "TRUE", " on "} {
		t.Setenv(SharedDependencyCacheEnv, v)
		if !sharedDependencyCacheEnabled() {
			t.Fatalf("%q should enable shared dependency cache", v)
		}
	}
}

func TestManagerOpenScopesSharedDependencyCacheByProject(t *testing.T) {
	t.Setenv(SharedDependencyCacheEnv, "1")
	manager := NewManager(t.TempDir())
	profile := domain.SandboxProfile{ID: "build", Driver: domain.SandboxDriverDocker, DependencyCache: true}

	open := func(runID, projectScope string) string {
		t.Helper()
		sb, err := manager.open(
			context.Background(),
			safeID(runID),
			safeID(runID),
			profile,
			false,
			false,
			SandboxRequirements{DependencyCacheScope: projectScope},
			RunCredentials{},
			SandboxResources{Dockerfile: domain.DockerfileDefinition{Content: "FROM scratch\n"}},
		)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if managed, ok := sb.(*managedSandbox); ok {
				_ = managed.Detach()
			}
		}()
		inner, ok := sb.(*managedSandbox)
		if !ok {
			t.Fatalf("expected managed sandbox, got %T", sb)
		}
		docker, ok := inner.Unwrap().(*dockerSandbox)
		if !ok {
			t.Fatalf("expected docker sandbox, got %T", inner.Unwrap())
		}
		return docker.requirements.dependencyCacheRoot
	}

	rootA1 := open("run-1", "proj-a")
	rootA2 := open("run-2", "proj-a")
	rootB := open("run-3", "proj-b")
	if rootA1 == "" || rootA1 != rootA2 {
		t.Fatalf("same project should share cache: %q vs %q", rootA1, rootA2)
	}
	if rootB == "" || rootB == rootA1 {
		t.Fatalf("different projects should isolate cache: %q vs %q", rootB, rootA1)
	}
	if filepath.Base(rootA1) != "shared-proj-a" {
		t.Fatalf("shared cache dir = %q, want shared-proj-a", filepath.Base(rootA1))
	}

	// Destroying run-1 workspace must preserve the shared project cache.
	if err := os.MkdirAll(manager.RunWorkspace("run-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareDependencyCache(rootA1, "sha256:one", profile); err != nil {
		t.Fatal(err)
	}
	if err := manager.DestroyRun("run-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(rootA1); err != nil {
		t.Fatalf("shared project cache removed by DestroyRun(run-1): %v", err)
	}

	// Opting out restores per-run cache roots.
	t.Setenv(SharedDependencyCacheEnv, "off")
	perRun1 := open("run-4", "proj-a")
	perRun2 := open("run-5", "proj-a")
	if perRun1 == rootA1 || perRun1 == perRun2 {
		t.Fatalf("opt-out should isolate per-run cache: run4=%q run5=%q shared=%q", perRun1, perRun2, rootA1)
	}
	if filepath.Base(perRun1) != "run-4" {
		t.Fatalf("opt-out cache dir = %q, want run-4", filepath.Base(perRun1))
	}
}

func TestReclaimDependencyCachesPreservesLongSharedCacheKey(t *testing.T) {
	manager := NewManager(t.TempDir())
	now := time.Now()
	old := now.Add(-dependencyCacheMaxAge - time.Hour)

	// Project ID longer than 48 chars: safeID truncates to 48 chars, while
	// SharedDependencyCacheKey returns "shared-" + 48 chars (55 chars total).
	projectID := "project-" + strings.Repeat("a", 45)
	if len(projectID) <= 48 {
		t.Fatalf("test project id length = %d, need > 48", len(projectID))
	}
	sharedKey := SharedDependencyCacheKey(projectID)
	if len(sharedKey) != len("shared-")+48 {
		t.Fatalf("shared key = %q (len=%d), want 55 chars", sharedKey, len(sharedKey))
	}
	if safeID(sharedKey) == sharedKey {
		t.Fatalf("safeID(%q) unexpectedly preserved full key", sharedKey)
	}

	sharedRoot := manager.dependencyCacheRoot(sharedKey)
	staleRoot := manager.dependencyCacheRoot("abandoned-stale")
	for _, root := range []string{sharedRoot, staleRoot} {
		if _, err := prepareDependencyCache(root, "sha256:one", domain.SandboxProfile{}); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(root, old, old); err != nil {
			t.Fatal(err)
		}
	}

	if err := manager.ReclaimDependencyCaches([]string{sharedKey}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sharedRoot); err != nil {
		t.Fatalf("stale shared project cache %q was reclaimed: %v", sharedKey, err)
	}
	if _, err := os.Stat(staleRoot); !os.IsNotExist(err) {
		t.Fatalf("unreferenced stale cache should be reclaimed: %v", err)
	}
}

func TestReclaimDependencyCachesSkipsActiveSharedSandboxAndCleansLock(t *testing.T) {
	t.Setenv(SharedDependencyCacheEnv, "1")
	manager := NewManager(t.TempDir())
	profile := domain.SandboxProfile{ID: "build", Driver: domain.SandboxDriverDocker, DependencyCache: true}
	sb, err := manager.open(
		context.Background(),
		safeID("run-lock"),
		safeID("run-lock"),
		profile,
		false,
		false,
		SandboxRequirements{DependencyCacheScope: "proj-lock"},
		RunCredentials{},
		SandboxResources{Dockerfile: domain.DockerfileDefinition{Content: "FROM scratch\n"}},
	)
	if err != nil {
		t.Fatal(err)
	}

	sharedKey := SharedDependencyCacheKey("proj-lock")
	sharedRoot := manager.dependencyCacheRoot(sharedKey)
	if _, err := prepareDependencyCache(sharedRoot, "sha256:one", profile); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-dependencyCacheMaxAge - time.Hour)
	if err := os.Chtimes(sharedRoot, old, old); err != nil {
		t.Fatal(err)
	}

	if err := manager.ReclaimDependencyCaches(nil, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sharedRoot); err != nil {
		t.Fatalf("active shared dependency cache was reclaimed: %v", err)
	}

	if err := sb.(*managedSandbox).Detach(); err != nil {
		t.Fatal(err)
	}
	if err := manager.ReclaimDependencyCaches(nil, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sharedRoot); !os.IsNotExist(err) {
		t.Fatalf("detached shared dependency cache should be reclaimed: %v", err)
	}
	if _, err := os.Stat(manager.depCacheLockPath(sharedKey)); !os.IsNotExist(err) {
		t.Fatalf("reclaimed shared dependency cache lock should be removed: %v", err)
	}
}

func TestDepCacheLockPathDoesNotCollideOnLongPrefix(t *testing.T) {
	manager := NewManager(t.TempDir())
	prefix := strings.Repeat("a", 48)
	key1 := prefix + "-one"
	key2 := prefix + "-two"
	if manager.depCacheLockPath(key1) == manager.depCacheLockPath(key2) {
		t.Fatalf("distinct cache keys share lock path: %q", manager.depCacheLockPath(key1))
	}
	lock1, err := manager.acquireDepCacheLock(context.Background(), key1, false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlockFile(lock1)
}

func TestManagerOpenCacheKeyEqualsIDBlocksDiscardWithoutDeadlock(t *testing.T) {
	t.Setenv(SharedDependencyCacheEnv, "off")
	manager := NewManager(t.TempDir())
	profile := domain.SandboxProfile{ID: "build", Driver: domain.SandboxDriverDocker, DependencyCache: true}
	sb, err := manager.open(
		context.Background(),
		safeID("run-same"),
		safeID("run-same"),
		profile,
		false,
		false,
		SandboxRequirements{},
		RunCredentials{},
		SandboxResources{Dockerfile: domain.DockerfileDefinition{Content: "FROM scratch\n"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	cacheRoot := manager.dependencyCacheRoot("run-same")
	if _, err := prepareDependencyCache(cacheRoot, "sha256:one", profile); err != nil {
		t.Fatal(err)
	}
	if err := manager.DiscardRunDependencyCache("run-same"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cacheRoot); err != nil {
		t.Fatalf("open sandbox should hold shared dep cache lock, got: %v", err)
	}
	if err := sb.(*managedSandbox).Detach(); err != nil {
		t.Fatal(err)
	}
	if err := manager.DiscardRunDependencyCache("run-same"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cacheRoot); !os.IsNotExist(err) {
		t.Fatalf("detached sandbox should allow dep cache discard: %v", err)
	}
}
