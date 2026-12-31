package gitwork

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"agentflow/internal/procwatch"
)

const (
	workspaceTemplatesDir        = ".templates"
	workspaceTemplateReadyMarker = "loopforge-template-ready"
)

func writeTemplateReady(dir, sha string) error {
	markerPath := filepath.Join(dir, ".git", workspaceTemplateReadyMarker)
	tmpPath := markerPath + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(sha+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmpPath, markerPath)
}

func clearTemplateReady(dir string) {
	_ = os.Remove(filepath.Join(dir, ".git", workspaceTemplateReadyMarker))
}

func workspaceTemplatePath(root, repositoryID, branch string, shallow bool) string {
	root = strings.TrimSpace(root)
	repositoryID = strings.TrimSpace(repositoryID)
	if RepositoryCachePath(root, repositoryID) == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(branch + "\x00" + fmt.Sprint(shallow)))
	key := hex.EncodeToString(sum[:8])
	return filepath.Join(root, workspaceTemplatesDir, repositoryID, key)
}

func touchWorkspaceTemplate(dir string) {
	now := time.Now()
	_ = os.Chtimes(dir, now, now)
}

// ReclaimWorkspaceTemplates removes cached CoW workspace templates that have
// not been used for maxAge. Busy templates held by a reader/writer lock are
// skipped and retried on the next sweep.
func ReclaimWorkspaceTemplates(root string, maxAge time.Duration, now time.Time) (int, error) {
	if root == "" || maxAge <= 0 {
		return 0, nil
	}
	base := filepath.Join(root, workspaceTemplatesDir)
	repos, err := os.ReadDir(base)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var (
		removed  int
		sweepErr error
	)
	for _, repoEntry := range repos {
		if !repoEntry.IsDir() {
			continue
		}
		repoDir := filepath.Join(base, repoEntry.Name())
		keys, err := os.ReadDir(repoDir)
		if err != nil {
			sweepErr = errors.Join(sweepErr, err)
			continue
		}
		for _, keyEntry := range keys {
			if !keyEntry.IsDir() {
				continue
			}
			templateDir := filepath.Join(repoDir, keyEntry.Name())
			info, err := os.Lstat(templateDir)
			if err != nil || !info.IsDir() || now.Sub(info.ModTime()) < maxAge {
				continue
			}
			lockCtx, cancel := context.WithCancel(context.Background())
			cancel()
			lock, err := acquireRepositoryCacheLock(lockCtx, templateDir, false)
			if err != nil {
				continue
			}
			info, err = os.Lstat(templateDir)
			if err == nil && info.IsDir() && now.Sub(info.ModTime()) >= maxAge {
				if rmErr := os.RemoveAll(templateDir); rmErr != nil {
					sweepErr = errors.Join(sweepErr, rmErr)
				} else {
					_ = os.Remove(templateDir + ".lock")
					removed++
				}
			}
			lock.unlock()
		}
		if remaining, err := os.ReadDir(repoDir); err == nil && len(remaining) == 0 {
			_ = os.Remove(repoDir)
		}
	}
	return removed, sweepErr
}

func cloneFromWorkspaceTemplate(
	ctx context.Context,
	root, bareDir, repositoryID, remote, branch, workspace string,
	options CloneOptions,
	watch procwatch.Options,
) (used bool, err error) {
	mode := workspaceCoWMode()
	if !options.SingleBranch || mode == cowModeOff {
		return false, nil
	}
	requireReflink := mode == cowModeAlways
	templateDir := workspaceTemplatePath(root, repositoryID, branch, options.Shallow)
	if templateDir == "" {
		return false, nil
	}
	templatesRoot := filepath.Join(root, workspaceTemplatesDir)
	if err := os.MkdirAll(templatesRoot, 0o700); err != nil {
		if requireReflink {
			return false, err
		}
		return false, nil
	}
	if !supportsReflink(templatesRoot, workspace) {
		if requireReflink {
			return false, fmt.Errorf("copy-on-write reflink is not supported between %q and %q", templatesRoot, workspace)
		}
		return false, nil
	}
	targetSHA, err := localGitOutput(ctx, "--git-dir", bareDir, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, nil
	}

	lock, err := acquireRepositoryCacheLock(ctx, templateDir, false)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if requireReflink {
			return false, err
		}
		return false, nil
	}
	defer func() {
		if lock != nil {
			lock.unlock()
		}
		if err != nil {
			_ = emptyDirectory(workspace)
		}
	}()

	buildFresh := func() error {
		parent := filepath.Dir(templateDir)
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return err
		}
		staging, err := os.MkdirTemp(parent, filepath.Base(templateDir)+".tmp-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(staging)
		args := options.command(true, "--branch", branch, "--", bareDir, ".")
		watchCopy := watch
		watchCopy.Redact = func(line string) string {
			return redactContextGitSecrets(ctx, Redact(line, TokenFrom(ctx)))
		}
		if _, err := procwatch.Run(ctx, func(ctx context.Context) *exec.Cmd {
			return localGitCommand(ctx, "-C", staging, args...)
		}, watchCopy); err != nil {
			return fmt.Errorf("git clone workspace template: %w", err)
		}
		if err := localGit(ctx, "-C", staging, "remote", "set-url", "origin", remote); err != nil {
			return err
		}
		if err := localGit(ctx, "-C", staging, "config", "gc.auto", "0"); err != nil {
			return err
		}
		if err := localGit(ctx, "-C", staging, "config", "maintenance.auto", "false"); err != nil {
			return err
		}
		headSHA, err := localGitOutput(ctx, "-C", staging, "rev-parse", "--verify", "--quiet", "HEAD")
		if err != nil {
			return fmt.Errorf("resolve workspace template HEAD: %w", err)
		}
		if headSHA == "" {
			return fmt.Errorf("resolve workspace template HEAD: empty commit SHA")
		}
		if err := writeTemplateReady(staging, headSHA); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.RemoveAll(templateDir); err != nil {
			return err
		}
		return os.Rename(staging, templateDir)
	}

	templateValid := func() (string, bool) {
		if _, err := os.Stat(filepath.Join(templateDir, ".git")); err != nil {
			return "", false
		}
		headSHA, err := localGitOutput(ctx, "-C", templateDir, "rev-parse", "--verify", "--quiet", "HEAD")
		if err != nil || headSHA == "" {
			return "", false
		}
		markerRaw, err := os.ReadFile(filepath.Join(templateDir, ".git", workspaceTemplateReadyMarker))
		if err != nil || string(bytes.TrimSpace(markerRaw)) != headSHA {
			return "", false
		}
		curBranch, err := localGitOutput(ctx, "-C", templateDir, "symbolic-ref", "--short", "HEAD")
		if err != nil || curBranch != branch {
			return "", false
		}
		curRemote, err := localGitOutput(ctx, "-C", templateDir, "config", "--local", "--get", "remote.origin.url")
		if err != nil || curRemote != remote {
			return "", false
		}
		refSHA, err := localGitOutput(ctx, "-C", templateDir, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branch)
		if err != nil || refSHA != headSHA {
			return "", false
		}
		return headSHA, true
	}

	updateInPlace := func() error {
		clearTemplateReady(templateDir)
		fetchArgs := []string{"fetch", "--force"}
		if options.Shallow {
			fetchArgs = append(fetchArgs, "--no-tags", "--depth=1")
		}
		fetchArgs = append(fetchArgs, "--", bareDir, "refs/heads/"+branch)
		watchCopy := watch
		watchCopy.Redact = func(line string) string {
			return redactContextGitSecrets(ctx, Redact(line, TokenFrom(ctx)))
		}
		if _, err := procwatch.Run(ctx, func(ctx context.Context) *exec.Cmd {
			return localGitCommand(ctx, "-C", templateDir, fetchArgs...)
		}, watchCopy); err != nil {
			return fmt.Errorf("git fetch workspace template: %w", err)
		}
		if err := localGit(ctx, "-C", templateDir, "reset", "--hard", "FETCH_HEAD"); err != nil {
			return err
		}
		if err := localGit(ctx, "-C", templateDir, "clean", "-ffdx"); err != nil {
			return err
		}
		if err := localGit(ctx, "-C", templateDir, "update-ref", "refs/remotes/origin/"+branch, "FETCH_HEAD"); err != nil {
			return err
		}
		headSHA, err := localGitOutput(ctx, "-C", templateDir, "rev-parse", "HEAD")
		if err != nil || headSHA != targetSHA {
			return fmt.Errorf("workspace template HEAD %q does not match %q", headSHA, targetSHA)
		}
		_ = os.Remove(filepath.Join(templateDir, ".git", "FETCH_HEAD"))
		return writeTemplateReady(templateDir, headSHA)
	}

	if headSHA, ok := templateValid(); ok {
		if headSHA != targetSHA {
			if err := updateInPlace(); err != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				if err := buildFresh(); err != nil {
					if ctx.Err() != nil {
						return false, ctx.Err()
					}
					if requireReflink {
						return false, err
					}
					return false, nil
				}
			}
		}
	} else {
		if err := buildFresh(); err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if requireReflink {
				return false, err
			}
			return false, nil
		}
	}

	if err := requireEmptyCloneDirectory(workspace); err != nil {
		return false, err
	}
	if err := lock.downgradeToShared(); err != nil {
		lock.unlock()
		lock = nil
		shared, shareErr := acquireRepositoryCacheLock(ctx, templateDir, true)
		if shareErr != nil {
			return false, shareErr
		}
		lock = shared
		if headSHA, ok := templateValid(); !ok || headSHA != targetSHA {
			if requireReflink {
				return false, fmt.Errorf("workspace template changed during lock downgrade")
			}
			return false, nil
		}
	}
	if err := copyDirContentsCoW(ctx, templateDir, workspace, requireReflink); err != nil {
		_ = emptyDirectory(workspace)
		if requireReflink || ctx.Err() != nil {
			return false, err
		}
		return false, nil
	}
	touchWorkspaceTemplate(templateDir)
	return true, nil
}
