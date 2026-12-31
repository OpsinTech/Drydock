package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/gitwork"
	"agentflow/internal/procwatch"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
)

func TestRepositoryCacheSyncInterval(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want time.Duration
	}{
		{name: "default empty", raw: "", want: 5 * time.Minute},
		{name: "disabled zero", raw: "0", want: 0},
		{name: "disabled off", raw: "off", want: 0},
		{name: "disabled false", raw: "false", want: 0},
		{name: "disabled word", raw: "Disabled", want: 0},
		{name: "custom duration", raw: "2m", want: 2 * time.Minute},
		{name: "invalid fallback", raw: "not-a-duration", want: 5 * time.Minute},
		{name: "negative fallback", raw: "-5s", want: 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(repositoryCacheSyncIntervalEnv, tc.raw)
			if got := repositoryCacheSyncInterval(); got != tc.want {
				t.Fatalf("interval(%q) = %s, want %s", tc.raw, got, tc.want)
			}
		})
	}
}

func TestSyncRepositoryCachesOnce(t *testing.T) {
	store, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)

	root := filepath.Join(t.TempDir(), "repo-cache")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	origin := t.TempDir()
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit(origin, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(origin, "a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(origin, "add", "a.txt")
	runGit(origin, "commit", "-q", "-m", "a")
	first := runGit(origin, "rev-parse", "HEAD")

	remote := "file://" + origin
	if err := gitwork.SyncRepositoryCache(context.Background(), root, "cached", remote, procwatch.Options{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origin, "b.txt"), []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(origin, "add", "b.txt")
	runGit(origin, "commit", "-q", "-m", "b")
	next := runGit(origin, "rev-parse", "HEAD")
	if next == first {
		t.Fatal("second commit should differ from first")
	}

	project := domain.Project{ID: "proj-sync", Name: "sync"}
	if err := store.PutProject(project); err != nil {
		t.Fatal(err)
	}
	for _, item := range []domain.Repository{
		{ID: "cached", ProjectID: project.ID, Name: "cached", CloneURL: remote, DefaultBranch: "main"},
		{ID: "uncached", ProjectID: project.ID, Name: "uncached", CloneURL: "file:///nonexistent/uncached", DefaultBranch: "main"},
	} {
		if err := store.PutRepository(item); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("AGENTFLOW_REPO_CACHE_DIR", root)
	if err := runtime.SetRepositoryCacheRoot(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	e := New(store, runtime.NewManager(t.TempDir()))
	e.syncRepositoryCachesOnce(context.Background())

	cacheDir := gitwork.RepositoryCachePath(root, "cached")
	if got := runGit(cacheDir, "--git-dir=.", "rev-parse", "refs/heads/main"); got != next {
		t.Fatalf("synced cache main = %s, want %s", got, next)
	}
	if _, err := os.Stat(gitwork.RepositoryCachePath(root, "uncached")); !os.IsNotExist(err) {
		t.Fatalf("uncached repository should be skipped, stat err = %v", err)
	}
}

func TestRepositoryCacheSyncAuthBackoff(t *testing.T) {
	e := New(nil, nil)
	now := time.Now()
	if e.repositoryCacheSyncSkipped("repo-1", now) {
		t.Fatal("fresh repo should not be skipped")
	}
	e.markRepositoryCacheAuthFailure("repo-1", now)
	if !e.repositoryCacheSyncSkipped("repo-1", now.Add(30*time.Minute)) {
		t.Fatal("auth-failed repo should be skipped during backoff")
	}
	if e.repositoryCacheSyncSkipped("repo-1", now.Add(repositoryCacheAuthSkipBackoff+time.Second)) {
		t.Fatal("auth-failed repo should be retried after backoff")
	}
	e.clearRepositoryCacheAuthFailure("repo-1")
	if e.repositoryCacheSyncSkipped("repo-1", now.Add(time.Second)) {
		t.Fatal("cleared repo should not be skipped")
	}
	for _, err := range []error{
		errors.New("fatal: Authentication failed for 'https://example.com/repo.git/'"),
		errors.New("remote: HTTP Basic: Access denied (401)"),
		errors.New("The requested URL returned error: 403"),
		errors.New("git@github.com: Permission denied (publickey)."),
		errors.New("Host key verification failed."),
		errors.New("fatal: Could not read from remote repository."),
		errors.New("ERROR: Repository not found."),
	} {
		if !isRepositoryCacheSyncAuthFailure(err) {
			t.Fatalf("expected auth failure for %q", err.Error())
		}
	}
	for _, err := range []error{nil, errors.New("dial tcp: i/o timeout")} {
		if isRepositoryCacheSyncAuthFailure(err) {
			t.Fatalf("unexpected auth failure match for %v", err)
		}
	}
}

func TestSyncRepositoryCachesSkipsSSHAndContendedCache(t *testing.T) {
	for _, remote := range []string{"git@github.com:org/repo.git", "ssh://git@github.com/org/repo.git"} {
		if !isSSHRemoteURL(remote) {
			t.Fatalf("isSSHRemoteURL(%q) = false, want true", remote)
		}
	}
	for _, remote := range []string{"https://github.com/org/repo.git", "file:///tmp/repo", "/tmp/repo"} {
		if isSSHRemoteURL(remote) {
			t.Fatalf("isSSHRemoteURL(%q) = true, want false", remote)
		}
	}

	store, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)

	root := filepath.Join(t.TempDir(), "repo-cache")
	t.Setenv("AGENTFLOW_REPO_CACHE_DIR", root)
	if err := runtime.SetRepositoryCacheRoot(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	e := New(store, runtime.NewManager(t.TempDir()))

	project := domain.Project{ID: "proj-sync-skip", Name: "sync-skip"}
	if err := store.PutProject(project); err != nil {
		t.Fatal(err)
	}
	sshRepo := domain.Repository{ID: "ssh-repo", ProjectID: project.ID, Name: "ssh-repo", CloneURL: "git@github.com:org/repo.git", DefaultBranch: "main"}
	if err := store.PutRepository(sshRepo); err != nil {
		t.Fatal(err)
	}
	sshCacheDir := gitwork.RepositoryCachePath(root, sshRepo.ID)
	if sshCacheDir == "" {
		t.Fatal("ssh cache dir is empty")
	}
	if err := os.MkdirAll(sshCacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	e.syncRepositoryCachesOnce(context.Background())
	if e.repositoryCacheSyncSkipped(sshRepo.ID, time.Now()) {
		t.Fatal("SSH repository must be skipped without recording auth backoff")
	}

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	origin := t.TempDir()
	runGit(origin, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(origin, "a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(origin, "add", "a.txt")
	runGit(origin, "commit", "-q", "-m", "a")

	remote := "file://" + origin
	if err := gitwork.SyncRepositoryCache(context.Background(), root, "contended", remote, procwatch.Options{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origin, "b.txt"), []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(origin, "add", "b.txt")
	runGit(origin, "commit", "-q", "-m", "b")
	next := runGit(origin, "rev-parse", "HEAD")

	cacheDir := gitwork.RepositoryCachePath(root, "contended")
	lockFile, err := os.OpenFile(cacheDir+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lockFile.Close()
		t.Fatal(err)
	}
	start := time.Now()
	synced, err := gitwork.TrySyncRepositoryCache(context.Background(), root, "contended", remote, procwatch.Options{})
	if err != nil {
		_ = lockFile.Close()
		t.Fatal(err)
	}
	if synced {
		_ = lockFile.Close()
		t.Fatal("TrySyncRepositoryCache synced while lock was held")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("contended TrySyncRepositoryCache took %s, want quick return", elapsed)
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN); err != nil {
		_ = lockFile.Close()
		t.Fatal(err)
	}
	if err := lockFile.Close(); err != nil {
		t.Fatal(err)
	}

	synced, err = gitwork.TrySyncRepositoryCache(context.Background(), root, "contended", remote, procwatch.Options{})
	if err != nil || !synced {
		t.Fatalf("TrySyncRepositoryCache after unlock = (%v, %v), want (true, nil)", synced, err)
	}
	if got := runGit(cacheDir, "--git-dir=.", "rev-parse", "refs/heads/main"); got != next {
		t.Fatalf("synced cache main = %s, want %s", got, next)
	}
}

func TestRepositoryCacheSyncContextAttachesHTTPSCredential(t *testing.T) {
	store, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)

	user := domain.User{LoginName: "sync-owner"}
	if err := store.PutUser(user); err != nil {
		t.Fatal(err)
	}
	if user.ID == 0 {
		users := store.Users()
		for _, candidate := range users {
			if candidate.LoginName == "sync-owner" {
				user = candidate
				break
			}
		}
	}
	if user.ID == 0 {
		t.Fatal("created user has no ID")
	}
	if err := store.SaveGitHTTPCredential(user.ID, "", domain.GitHTTPCredentialSecret{
		GitHTTPCredential: domain.GitHTTPCredential{Host: "git.example.com", Name: "Git", Platform: domain.GitPlatformGitLab},
		Token:             "secret-token-sync",
	}); err != nil {
		t.Fatal(err)
	}
	project := domain.Project{ID: "proj-sync-https", Name: "sync-https", OwnerID: user.ID}
	if err := store.PutProject(project); err != nil {
		t.Fatal(err)
	}
	e := New(store, runtime.NewManager(t.TempDir()))
	ctx := e.repositoryCacheSyncContext(context.Background(), domain.Repository{
		ID:        "repo-sync-https",
		ProjectID: project.ID,
		CloneURL:  "https://git.example.com/org/repo.git",
	}, "https://git.example.com/org/repo.git")
	cred, ok := gitwork.HTTPCredentialForRemote(ctx, "https://git.example.com/org/repo.git")
	if !ok || cred.Token != "secret-token-sync" {
		t.Fatalf("attached credential = (%+v, %v), want token secret-token-sync", cred, ok)
	}
}
