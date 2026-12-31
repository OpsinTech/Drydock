package gitwork

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"agentflow/internal/procwatch"
)

func TestWorkspaceCoWModeParsing(t *testing.T) {
	cases := []struct {
		env  string
		want cowMode
	}{
		{"", cowModeAuto},
		{"auto", cowModeAuto},
		{"AUTO", cowModeAuto},
		{"always", cowModeAlways},
		{"1", cowModeAlways},
		{"true", cowModeAlways},
		{"on", cowModeAlways},
		{"0", cowModeOff},
		{"off", cowModeOff},
		{"false", cowModeOff},
		{"disabled", cowModeOff},
		{"unknown", cowModeAuto},
	}
	for _, tc := range cases {
		t.Setenv(WorkspaceCoWEnv, tc.env)
		if got := workspaceCoWMode(); got != tc.want {
			t.Fatalf("mode(%q) = %v, want %v", tc.env, got, tc.want)
		}
	}
}

func TestCloneFromRepositoryCacheUsesWorkspaceTemplate(t *testing.T) {
	t.Setenv(WorkspaceCoWEnv, "always")
	config := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(config, []byte("[safe]\n\tbareRepository = explicit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", config)

	origin := t.TempDir()
	cacheTestGit(t, origin, "init", "-q", "-b", "main")
	first := cacheTestCommit(t, origin, "a.txt")
	remote := "file://" + origin
	root := filepath.Join(t.TempDir(), "cache")
	ctx := context.Background()

	workspace := t.TempDir()
	infoBefore, err := os.Stat(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := CloneFromRepositoryCache(ctx, root, "service", remote, "main", workspace, CloneOptions{SingleBranch: true}, procwatch.Options{}); err != nil {
		t.Fatal(err)
	}
	infoAfter, err := os.Stat(workspace)
	if err != nil {
		t.Fatal(err)
	}
	statBefore, ok1 := infoBefore.Sys().(*syscall.Stat_t)
	statAfter, ok2 := infoAfter.Sys().(*syscall.Stat_t)
	if ok1 && ok2 && statBefore.Ino != statAfter.Ino {
		t.Fatalf("workspace directory inode changed: %d -> %d", statBefore.Ino, statAfter.Ino)
	}

	templateDir := workspaceTemplatePath(root, "service", "main", false)
	if templateDir == "" {
		t.Fatal("empty template path")
	}
	if _, err := os.Stat(filepath.Join(templateDir, ".git")); err != nil {
		t.Fatalf("template .git missing: %v", err)
	}
	if head := cacheTestGit(t, workspace, "rev-parse", "HEAD"); head != first {
		t.Fatalf("workspace HEAD = %s, want %s", head, first)
	}
	if url := cacheTestGit(t, workspace, "remote", "get-url", "origin"); url != remote {
		t.Fatalf("workspace origin = %q, want %q", url, remote)
	}
	if _, err := os.Stat(filepath.Join(workspace, ".git", "objects", "info", "alternates")); !os.IsNotExist(err) {
		t.Fatalf("workspace should have independent git objects: %v", err)
	}

	// Mutating one workspace must not affect the template or another workspace.
	if err := os.WriteFile(filepath.Join(workspace, "a.txt"), []byte("mutated"), 0o600); err != nil {
		t.Fatal(err)
	}
	workspace2 := t.TempDir()
	unchanged := false
	for i := 0; i < 5; i++ {
		if err := CloneFromRepositoryCache(ctx, root, "service", remote, "main", workspace2, CloneOptions{SingleBranch: true}, procwatch.Options{}); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(workspace2, "a.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(data)) == "a.txt" {
			unchanged = true
			break
		}
		_ = emptyDirectory(workspace2)
	}
	if !unchanged {
		t.Fatal("workspace mutation leaked into template")
	}

	// A new upstream commit updates the template in place and new clones see it.
	second := cacheTestCommit(t, origin, "b.txt")
	workspace3 := t.TempDir()
	if err := CloneFromRepositoryCache(ctx, root, "service", remote, "main", workspace3, CloneOptions{SingleBranch: true}, procwatch.Options{}); err != nil {
		t.Fatal(err)
	}
	if head := cacheTestGit(t, workspace3, "rev-parse", "HEAD"); head != second {
		t.Fatalf("updated workspace HEAD = %s, want %s", head, second)
	}
	if _, err := os.Stat(filepath.Join(workspace3, "b.txt")); err != nil {
		t.Fatalf("updated workspace missing b.txt: %v", err)
	}

	// Checkout remains valid after bare cache and templates are removed.
	if err := os.RemoveAll(filepath.Join(root, "service.git")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, ".templates")); err != nil {
		t.Fatal(err)
	}
	cacheTestGit(t, workspace, "fsck", "--full")
	cacheTestGit(t, workspace3, "fsck", "--full")
}

func TestCloneFromRepositoryCacheRebuildsDirtyOrInterruptedTemplate(t *testing.T) {
	t.Setenv(WorkspaceCoWEnv, "always")
	config := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(config, []byte("[safe]\n\tbareRepository = explicit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", config)

	origin := t.TempDir()
	cacheTestGit(t, origin, "init", "-q", "-b", "main")
	first := cacheTestCommit(t, origin, "a.txt")
	remote := "file://" + origin
	root := filepath.Join(t.TempDir(), "cache")
	ctx := context.Background()

	workspace1 := t.TempDir()
	if err := CloneFromRepositoryCache(ctx, root, "service", remote, "main", workspace1, CloneOptions{SingleBranch: true}, procwatch.Options{}); err != nil {
		t.Fatal(err)
	}
	templateDir := workspaceTemplatePath(root, "service", "main", false)
	if templateDir == "" {
		t.Fatal("empty template path")
	}
	if _, err := os.Stat(filepath.Join(templateDir, ".git", workspaceTemplateReadyMarker)); err != nil {
		t.Fatalf("template ready marker missing after initial build: %v", err)
	}

	// Simulate a crash after `git reset --hard` left dirty files with HEAD == first
	// and the ready marker was not yet restored.
	if err := os.Remove(filepath.Join(templateDir, ".git", workspaceTemplateReadyMarker)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(templateDir, "dirty.txt"), []byte("leftover"), 0o600); err != nil {
		t.Fatal(err)
	}

	workspace2 := t.TempDir()
	if err := CloneFromRepositoryCache(ctx, root, "service", remote, "main", workspace2, CloneOptions{SingleBranch: true}, procwatch.Options{}); err != nil {
		t.Fatal(err)
	}
	if head := cacheTestGit(t, workspace2, "rev-parse", "HEAD"); head != first {
		t.Fatalf("rebuilt workspace HEAD = %s, want %s", head, first)
	}
	if _, err := os.Stat(filepath.Join(workspace2, "dirty.txt")); !os.IsNotExist(err) {
		t.Fatalf("dirty file leaked from interrupted template: %v", err)
	}
	markerRaw, err := os.ReadFile(filepath.Join(templateDir, ".git", workspaceTemplateReadyMarker))
	if err != nil || strings.TrimSpace(string(markerRaw)) != first {
		t.Fatalf("template ready marker not restored: raw=%q err=%v", string(markerRaw), err)
	}
}

func TestCloneFromRepositoryCacheCoWOffSkipsTemplates(t *testing.T) {
	t.Setenv(WorkspaceCoWEnv, "off")
	config := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(config, []byte("[safe]\n\tbareRepository = explicit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", config)

	origin := t.TempDir()
	cacheTestGit(t, origin, "init", "-q", "-b", "main")
	cacheTestCommit(t, origin, "a.txt")
	root := filepath.Join(t.TempDir(), "cache")
	workspace := t.TempDir()
	if err := CloneFromRepositoryCache(context.Background(), root, "service", "file://"+origin, "main", workspace, CloneOptions{SingleBranch: true}, procwatch.Options{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".templates")); !os.IsNotExist(err) {
		t.Fatalf("templates directory should not exist when CoW is off: %v", err)
	}
}

func TestReclaimWorkspaceTemplates(t *testing.T) {
	root := t.TempDir()
	staleDir := workspaceTemplatePath(root, "repo-stale", "main", false)
	freshDir := workspaceTemplatePath(root, "repo-fresh", "main", false)
	for _, dir := range []string{staleDir, freshDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	oldTime := now.Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(staleDir, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	removed, err := ReclaimWorkspaceTemplates(root, 7*24*time.Hour, now)
	if err != nil {
		t.Fatalf("ReclaimWorkspaceTemplates: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if _, err := os.Stat(filepath.Dir(staleDir)); !os.IsNotExist(err) {
		t.Fatalf("empty stale repo template parent should be removed: %v", err)
	}
	if _, err := os.Stat(freshDir); err != nil {
		t.Fatalf("fresh template should be kept: %v", err)
	}
}

func TestAcquireRepositoryCacheLockUnlinkedRetry(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo", "tpl")
	holder, err := acquireRepositoryCacheLock(context.Background(), dir, false)
	if err != nil {
		t.Fatalf("acquire holder lock: %v", err)
	}

	type result struct {
		lock *cacheLock
		err  error
	}
	waiterDone := make(chan result, 1)
	go func() {
		lock, err := acquireRepositoryCacheLock(context.Background(), dir, false)
		waiterDone <- result{lock: lock, err: err}
	}()

	// Let waiter block on the first lock file inode, then unlink it before unlocking
	// (simulating ReclaimWorkspaceTemplates removing the lockfile while holding it).
	time.Sleep(150 * time.Millisecond)
	if err := os.Remove(dir + ".lock"); err != nil {
		t.Fatalf("remove lock file: %v", err)
	}
	holder.unlock()

	var got result
	select {
	case got = <-waiterDone:
	case <-time.After(5 * time.Second):
		t.Fatal("waiter did not acquire lock after lockfile unlink")
	}
	if got.err != nil {
		t.Fatalf("waiter acquire error: %v", got.err)
	}
	if _, err := os.Stat(dir + ".lock"); err != nil {
		t.Fatalf("expected live lockfile to be recreated on live path: %v", err)
	}

	// While waiter holds the new live path lock, a non-blocking cancelled acquire must fail.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if third, err := acquireRepositoryCacheLock(cancelledCtx, dir, false); !errors.Is(err, context.Canceled) {
		if third != nil {
			third.unlock()
		}
		t.Fatalf("third acquire while waiter held lock = (%v, %v), want context.Canceled", third, err)
	}

	got.lock.unlock()

	// After release, acquire succeeds immediately.
	after, err := acquireRepositoryCacheLock(context.Background(), dir, false)
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	after.unlock()
}

func TestProbeReflinkSmoke(t *testing.T) {
	dir := t.TempDir()
	got := probeReflink(dir, dir)
	void := supportsReflink(dir, dir)
	if got != void {
		t.Fatalf("probeReflink=%v supportsReflink=%v", got, void)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("probe left temporary files behind: %v", entries)
	}
}

func TestCloneFromWorkspaceTemplateMissingBranchReturnsFalse(t *testing.T) {
	t.Setenv(WorkspaceCoWEnv, "always")
	config := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(config, []byte("[safe]\n\tbareRepository = explicit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", config)

	origin := t.TempDir()
	cacheTestGit(t, origin, "init", "-q", "-b", "main")
	cacheTestCommit(t, origin, "a.txt")
	remote := "file://" + origin
	root := filepath.Join(t.TempDir(), "cache")
	workspace := t.TempDir()
	if err := CloneFromRepositoryCache(context.Background(), root, "service", remote, "main", workspace, CloneOptions{SingleBranch: true}, procwatch.Options{}); err != nil {
		t.Fatal(err)
	}
	bareDir := filepath.Join(root, "service.git")
	used, err := cloneFromWorkspaceTemplate(
		context.Background(), root, bareDir, "service", remote, "does-not-exist", t.TempDir(),
		CloneOptions{SingleBranch: true}, procwatch.Options{},
	)
	if err != nil || used {
		t.Fatalf("missing branch cloneFromWorkspaceTemplate = (%v, %v), want (false, nil)", used, err)
	}
}
