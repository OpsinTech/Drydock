package engine

import (
	"context"
	"errors"
	"log"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/gitwork"
	"agentflow/internal/procwatch"
	"agentflow/internal/runtime"
)

const repositoryCacheSyncIntervalEnv = "AGENTFLOW_REPO_CACHE_SYNC_INTERVAL"

const (
	defaultRepositoryCacheSyncInterval = 5 * time.Minute
	repositoryCacheSyncInitialDelay    = 30 * time.Second
	repositoryCacheSyncTimeout         = 2 * time.Minute
	repositoryCacheAuthSkipBackoff     = time.Hour
)

var repositoryCacheSyncAuthFailure = regexp.MustCompile(`(?i)permission denied \(publickey|host key verification failed|could not read from remote repository|repository not found`)

func isRepositoryCacheSyncAuthFailure(err error) bool {
	return err != nil && (gitAuthFailure.MatchString(err.Error()) || repositoryCacheSyncAuthFailure.MatchString(err.Error()))
}

func isSSHRemoteURL(remote string) bool {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return false
	}
	if strings.HasPrefix(strings.ToLower(remote), "ssh://") {
		return true
	}
	return !strings.Contains(remote, "://") && !strings.HasPrefix(remote, "/") && strings.Contains(remote, ":")
}

func (e *Engine) repositoryCacheSyncSkipped(repositoryID string, now time.Time) bool {
	e.repoSyncMu.Lock()
	defer e.repoSyncMu.Unlock()
	until, ok := e.repoSyncAuthSkip[repositoryID]
	return ok && now.Before(until)
}

func (e *Engine) markRepositoryCacheAuthFailure(repositoryID string, now time.Time) {
	e.repoSyncMu.Lock()
	defer e.repoSyncMu.Unlock()
	if e.repoSyncAuthSkip == nil {
		e.repoSyncAuthSkip = map[string]time.Time{}
	}
	e.repoSyncAuthSkip[repositoryID] = now.Add(repositoryCacheAuthSkipBackoff)
}

func (e *Engine) clearRepositoryCacheAuthFailure(repositoryID string) {
	e.repoSyncMu.Lock()
	defer e.repoSyncMu.Unlock()
	delete(e.repoSyncAuthSkip, repositoryID)
}

func repositoryCacheSyncInterval() time.Duration {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(repositoryCacheSyncIntervalEnv)))
	switch raw {
	case "":
		return defaultRepositoryCacheSyncInterval
	case "0", "off", "false", "disabled":
		return 0
	}
	interval, err := time.ParseDuration(raw)
	if err != nil || interval <= 0 {
		log.Printf("%s=%q: invalid repository cache sync interval, using %s", repositoryCacheSyncIntervalEnv, raw, defaultRepositoryCacheSyncInterval)
		return defaultRepositoryCacheSyncInterval
	}
	return interval
}

func (e *Engine) startRepositoryCacheSync(ctx context.Context) {
	if testing.Testing() {
		return
	}
	interval := repositoryCacheSyncInterval()
	if interval <= 0 {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(repositoryCacheSyncInitialDelay):
	}
	e.syncRepositoryCachesOnce(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.syncRepositoryCachesOnce(ctx)
		}
	}
}

func (e *Engine) repositoryCacheSyncContext(ctx context.Context, repository domain.Repository, remote string) context.Context {
	repoCtx := e.withSSHKnownHosts(ctx)
	endpoint, ok := gitwork.GitHTTPRemoteEndpoint(remote)
	if !ok || e.repo == nil {
		return repoCtx
	}
	repoCtx = gitwork.WithHTTPRemote(repoCtx, remote)
	project, ok := e.repo.Project(repository.ProjectID)
	if !ok || project.OwnerID <= 0 {
		return repoCtx
	}
	if endpoint.Scheme == "http" {
		if allowed, err := e.repo.PlatformGitHTTPHostAuthorized(repoCtx, endpoint.Authority); err != nil || !allowed {
			return repoCtx
		}
	}
	if credential, ok := e.repo.GitHTTPCredentialForHost(repoCtx, project.OwnerID, endpoint.Scope()); ok {
		repoCtx = gitwork.WithHTTPCredentials(repoCtx, map[string]gitwork.HTTPCredential{
			endpoint.Scope(): {Username: credential.GitUsername(), Token: credential.Token},
		})
	}
	return repoCtx
}

func (e *Engine) syncRepositoryCachesOnce(ctx context.Context) {
	root := runtime.RepositoryCacheRoot()
	if root == "" || e.repo == nil {
		return
	}
	repositories := e.repo.Repositories()
	sem := make(chan struct{}, 2)
	var wg sync.WaitGroup
	now := time.Now()
	for _, repository := range repositories {
		if ctx.Err() != nil {
			break
		}
		if e.repositoryCacheSyncSkipped(repository.ID, now) {
			continue
		}
		remote := strings.TrimSpace(repository.CloneURL)
		if remote == "" || isSSHRemoteURL(remote) {
			continue
		}
		dir := gitwork.RepositoryCachePath(root, repository.ID)
		if dir == "" {
			continue
		}
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		baseCtx := e.repositoryCacheSyncContext(ctx, repository, remote)
		wg.Add(1)
		go func(repositoryID, name, remote string) {
			defer wg.Done()
			defer func() { <-sem }()
			repoCtx, cancel := context.WithTimeout(baseCtx, repositoryCacheSyncTimeout)
			defer cancel()
			synced, err := gitwork.TrySyncRepositoryCache(repoCtx, root, repositoryID, remote, procwatch.Options{
				Stage:   "cache-sync",
				Label:   "后台同步仓库缓存 " + name,
				Timeout: repositoryCacheSyncTimeout,
			})
			if err == nil {
				if synced {
					e.clearRepositoryCacheAuthFailure(repositoryID)
				}
				return
			}
			if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
				return
			}
			if isRepositoryCacheSyncAuthFailure(err) {
				e.markRepositoryCacheAuthFailure(repositoryID, time.Now())
				return
			}
			log.Printf("repository cache background sync %s: %v", repositoryID, err)
		}(repository.ID, repository.Name, remote)
	}
	wg.Wait()
}
