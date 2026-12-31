package gitwork

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"agentflow/internal/procwatch"
)

type repositoryCacheKey struct{}

// WithRepositoryCache lets clones in ctx start from the bare repository cache
// under root. The host fetches and copies reachable objects before running
// commands in the sandbox.
func WithRepositoryCache(ctx context.Context, root string) context.Context {
	if strings.TrimSpace(root) == "" {
		return ctx
	}
	return context.WithValue(ctx, repositoryCacheKey{}, root)
}

// RepositoryCacheFrom is the cache root WithRepositoryCache put in ctx.
func RepositoryCacheFrom(ctx context.Context) string {
	root, _ := ctx.Value(repositoryCacheKey{}).(string)
	return root
}

var repositoryCacheName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// RepositoryCachePath is the bare cache of one repository record under root.
// Empty when the ID cannot be a directory name.
func RepositoryCachePath(root, repositoryID string) string {
	id := strings.TrimSpace(repositoryID)
	if strings.TrimSpace(root) == "" || !repositoryCacheName.MatchString(id) || strings.Contains(id, "..") {
		return ""
	}
	return filepath.Join(root, id+".git")
}

// CloneFromRepositoryCache authenticates to the remote and makes an
// independent checkout of branch using the refreshed cache as the transport.
// The destination must be empty. The cache is never needed at runtime.
func CloneFromRepositoryCache(ctx context.Context, root, repositoryID, remote, branch, workspace string, options CloneOptions, watch procwatch.Options) error {
	dir := RepositoryCachePath(root, repositoryID)
	if dir == "" {
		return fmt.Errorf("仓库 %q 不能用作缓存目录名", repositoryID)
	}
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return fmt.Errorf("repository cache checkout requires a ref")
	}
	if err := ValidateRemoteURL(remote, true); err != nil {
		return err
	}
	if err := requireEmptyCloneDirectory(workspace); err != nil {
		return err
	}
	return procwatch.WithinTimeout(ctx, watch, func(ctx context.Context) (err error) {
		lock, err := acquireRepositoryCacheLock(ctx, dir, false)
		if err != nil {
			return err
		}
		defer func() {
			if lock != nil {
				lock.unlock()
			}
		}()
		if options.SingleBranch {
			err = refreshLockedCacheBranch(ctx, dir, remote, branch, watch)
		} else {
			err = refreshLockedCache(ctx, dir, remote, watch)
		}
		if err != nil {
			return err
		}
		if err := requireEmptyCloneDirectory(workspace); err != nil {
			return err
		}
		if err := lock.downgradeToShared(); err != nil {
			lock.unlock()
			lock = nil
			shared, shareErr := acquireRepositoryCacheLock(ctx, dir, true)
			if shareErr != nil {
				return shareErr
			}
			lock = shared
		}
		defer func() {
			if err != nil {
				_ = emptyDirectory(workspace)
			}
		}()

		usedTemplate, tmplErr := cloneFromWorkspaceTemplate(ctx, root, dir, repositoryID, remote, branch, workspace, options, watch)
		if tmplErr != nil {
			return tmplErr
		}
		if usedTemplate {
			return nil
		}

		// Use Git's transport so the worktree gets its own objects and only
		// reaches the refs advertised in the authenticated fetch.
		args := options.command(true, "--branch", branch, "--", dir, ".")
		watch.Redact = func(line string) string {
			return redactContextGitSecrets(ctx, Redact(line, TokenFrom(ctx)))
		}
		tail, err := procwatch.Run(ctx, func(ctx context.Context) *exec.Cmd {
			return localGitCommand(ctx, "-C", workspace, args...)
		}, watch)
		if err != nil {
			return fmt.Errorf("git clone from repository cache: %w (%s)", err, tail)
		}
		return localGit(ctx, "-C", workspace, "remote", "set-url", "origin", remote)
	})
}

// SyncRepositoryCache refreshes the bare cache of one repository under root.
// It is used by background cache warm-up so later checkouts find fresh refs.
func SyncRepositoryCache(ctx context.Context, root, repositoryID, remote string, watch procwatch.Options) error {
	dir := RepositoryCachePath(root, repositoryID)
	if dir == "" {
		return fmt.Errorf("仓库 %q 不能用作缓存目录名", repositoryID)
	}
	if err := ValidateRemoteURL(remote, true); err != nil {
		return err
	}
	return procwatch.WithinTimeout(ctx, watch, func(ctx context.Context) error {
		lock, err := acquireRepositoryCacheLock(ctx, dir, false)
		if err != nil {
			return err
		}
		defer lock.unlock()
		if err := refreshLockedCache(ctx, dir, remote, watch); err != nil {
			return err
		}
		writeRepositoryCacheSyncedAt(dir)
		return nil
	})
}

// TrySyncRepositoryCache refreshes the bare cache of one repository without
// waiting when another caller holds the cache lock. It returns (false, nil)
// when the lock is currently contended.
func TrySyncRepositoryCache(ctx context.Context, root, repositoryID, remote string, watch procwatch.Options) (bool, error) {
	dir := RepositoryCachePath(root, repositoryID)
	if dir == "" {
		return false, fmt.Errorf("仓库 %q 不能用作缓存目录名", repositoryID)
	}
	if err := ValidateRemoteURL(remote, true); err != nil {
		return false, err
	}
	synced := false
	err := procwatch.WithinTimeout(ctx, watch, func(ctx context.Context) error {
		tryCtx, cancel := context.WithCancel(context.Background())
		cancel()
		lock, err := acquireRepositoryCacheLock(tryCtx, dir, false)
		if errors.Is(err, context.Canceled) {
			return nil
		}
		if err != nil {
			return err
		}
		defer lock.unlock()
		if err := refreshLockedCache(ctx, dir, remote, watch); err != nil {
			return err
		}
		writeRepositoryCacheSyncedAt(dir)
		synced = true
		return nil
	})
	return synced, err
}

func refreshLockedCacheBranch(ctx context.Context, dir, remote, branch string, watch procwatch.Options) error {
	if err := validateCacheBranch(ctx, branch); err != nil {
		return err
	}
	configured, err := localGitOutput(ctx, "--git-dir", dir, "config", "--local", "--get", "remote.origin.url")
	if err := ctx.Err(); err != nil {
		return err
	}
	if err != nil || configured != remote {
		return replaceLockedCache(ctx, dir, remote, watch)
	}
	watch.Label = strings.Replace(watch.Label, "克隆", "更新", 1)
	refSpec := "+refs/heads/" + branch + ":refs/heads/" + branch
	if _, err := Watch(ctx, dir, watch, "-C", dir, "fetch", "--progress", "--no-tags", "--force", "--", remote, refSpec); err != nil {
		if ctx.Err() != nil || procwatch.Stopped(err) {
			return fmt.Errorf("git fetch: %w", err)
		}
		return refreshLockedCache(ctx, dir, remote, watch)
	}
	if err := localGit(ctx, "--git-dir", dir, "show-ref", "--verify", "--quiet", "refs/heads/"+branch); err != nil {
		return refreshLockedCache(ctx, dir, remote, watch)
	}
	// Keep HEAD valid when the previous cache pointed to a branch that does
	// not exist (for example a shallow single-branch cache).
	if _, err := localGitOutput(ctx, "--git-dir", dir, "rev-parse", "--verify", "--quiet", "HEAD"); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_ = localGit(ctx, "--git-dir", dir, "symbolic-ref", "HEAD", "refs/heads/"+branch)
	}
	writeRepositoryCacheSyncedAt(dir)
	return nil
}

func validateCacheBranch(ctx context.Context, branch string) error {
	if strings.TrimSpace(branch) == "" || strings.HasPrefix(branch, "-") || strings.ContainsAny(branch, " \t\r\n:") {
		return fmt.Errorf("invalid repository cache branch %q", branch)
	}
	cmd := exec.CommandContext(ctx, "git", "check-ref-format", "--branch", branch)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("invalid repository cache branch %q: %w", branch, err)
	}
	return nil
}

func writeRepositoryCacheSyncedAt(dir string) {
	_ = os.WriteFile(filepath.Join(dir, ".loopforge-synced-at"), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
}

func refreshLockedCache(ctx context.Context, dir, remote string, watch procwatch.Options) error {
	configured, err := localGitOutput(ctx, "--git-dir", dir, "config", "--local", "--get", "remote.origin.url")
	if err := ctx.Err(); err != nil {
		return err
	}
	if err != nil || configured != remote {
		return replaceLockedCache(ctx, dir, remote, watch)
	}
	watch.Label = strings.Replace(watch.Label, "克隆", "更新", 1)
	if _, err := Watch(ctx, dir, watch, "-C", dir, "fetch", "--progress", "--prune", "--force", "--", remote, "+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*"); err != nil {
		return fmt.Errorf("git fetch: %w", err)
	}
	// Fetch updates refs but leaves the bare repository's symbolic HEAD intact.
	// The subsequent clone uses it to construct origin/HEAD.
	advertised, err := Watch(ctx, dir, watch, "-C", dir, "ls-remote", "--symref", "--", remote, "HEAD")
	if err != nil {
		return fmt.Errorf("git ls-remote HEAD: %w", err)
	}
	for _, line := range strings.Split(advertised, "\n") {
		head, ok := strings.CutSuffix(line, "\tHEAD")
		if !ok || !strings.HasPrefix(head, "ref: refs/heads/") {
			continue
		}
		ref := strings.TrimPrefix(head, "ref: ")
		if err := localGit(ctx, "--git-dir", dir, "show-ref", "--verify", "--quiet", ref); err != nil {
			return err
		}
		return localGit(ctx, "--git-dir", dir, "symbolic-ref", "HEAD", ref)
	}
	return fmt.Errorf("remote does not advertise a symbolic HEAD")
}

func replaceLockedCache(ctx context.Context, dir, remote string, watch procwatch.Options) error {
	staging, err := os.MkdirTemp(filepath.Dir(dir), filepath.Base(dir)+".tmp-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if _, err := Watch(ctx, filepath.Dir(dir), watch, "clone", "--bare", "--no-local", "--progress", "--", remote, staging); err != nil {
		return fmt.Errorf("git clone --bare: %w", err)
	}
	// Use an explicit Git directory for hosts with safe.bareRepository=explicit.
	if err := localGit(ctx, "--git-dir", staging, "config", "gc.auto", "0"); err != nil {
		return err
	}
	if err := localGit(ctx, "--git-dir", staging, "config", "maintenance.auto", "false"); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.Rename(staging, dir)
}

func requireEmptyCloneDirectory(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("repository checkout directory is not empty")
	}
	return nil
}

// emptyDirectory removes the contents of dir but keeps dir itself, whose
// inode a sandbox may have bound.
func emptyDirectory(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func localGit(ctx context.Context, dirOption, dir string, args ...string) error {
	_, err := localGitOutput(ctx, dirOption, dir, args...)
	return err
}

func localGitCommand(ctx context.Context, dirOption, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{dirOption, dir}, args...)...)
	cmd.Env = WithEnvValue(Env(""), "GIT_CONFIG_NOSYSTEM", "1")
	cmd.Env = WithEnvValue(cmd.Env, "GIT_CONFIG_GLOBAL", os.DevNull)
	cmd.Env = WithEnvValue(cmd.Env, "GIT_CONFIG_PARAMETERS", "")
	return cmd
}

func localGitOutput(ctx context.Context, dirOption, dir string, args ...string) (string, error) {
	out, err := localGitCommand(ctx, dirOption, dir, args...).CombinedOutput()
	text := redactContextGitSecrets(ctx, Redact(strings.TrimSpace(string(out)), TokenFrom(ctx)))
	if err != nil {
		return "", fmt.Errorf("git %s: %w (%s)", args[0], err, text)
	}
	return text, nil
}

type cacheLock struct {
	file *os.File
}

func (l *cacheLock) unlock() {
	if l == nil || l.file == nil {
		return
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	_ = l.file.Close()
	l.file = nil
}

// downgradeToShared converts an exclusive lock into a shared one so other
// readers can clone from the cache while this process reads it. On some
// filesystems flock(LOCK_SH) on an exclusively held descriptor can fail;
// callers fall back to unlock+re-acquire shared.
func (l *cacheLock) downgradeToShared() error {
	if l == nil || l.file == nil {
		return fmt.Errorf("repository cache lock is not held")
	}
	if err := syscall.Flock(int(l.file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		return err
	}
	return nil
}

func acquireRepositoryCacheLock(ctx context.Context, dir string, shared bool) (*cacheLock, error) {
	lockPath := dir + ".lock"
	op := syscall.LOCK_EX | syscall.LOCK_NB
	if shared {
		op = syscall.LOCK_SH | syscall.LOCK_NB
	}
	var f *os.File
	closeFile := func() {
		if f != nil {
			_ = f.Close()
			f = nil
		}
	}
	defer closeFile()
	for {
		if f == nil {
			if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
				return nil, err
			}
			var err error
			f, err = os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				if os.IsNotExist(err) {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					continue
				}
				return nil, err
			}
		}
		err := syscall.Flock(int(f.Fd()), op)
		if err == nil {
			openedInfo, statErr := f.Stat()
			pathInfo, pathErr := os.Stat(lockPath)
			if statErr == nil && pathErr == nil && os.SameFile(openedInfo, pathInfo) {
				held := f
				f = nil
				return &cacheLock{file: held}, nil
			}
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			closeFile()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func lockRepositoryCache(ctx context.Context, dir string) (func(), error) {
	lock, err := acquireRepositoryCacheLock(ctx, dir, false)
	if err != nil {
		return nil, err
	}
	return lock.unlock, nil
}

func lockRepositoryCacheShared(ctx context.Context, dir string) (func(), error) {
	lock, err := acquireRepositoryCacheLock(ctx, dir, true)
	if err != nil {
		return nil, err
	}
	return lock.unlock, nil
}
