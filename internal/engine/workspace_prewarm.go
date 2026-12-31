package engine

import (
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/runtime"
)

const (
	prewarmContainerEnv     = "AGENTFLOW_PREWARM_CONTAINER"
	prewarmBrowserEnv       = "AGENTFLOW_PREWARM_BROWSER"
	workspacePrewarmTimeout = 2 * time.Minute
)

func prewarmContainerEnabled() bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(prewarmContainerEnv)))
	switch raw {
	case "0", "off", "false", "disabled":
		return false
	default:
		return true
	}
}

func prewarmBrowserEnabled() bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(prewarmBrowserEnv)))
	switch raw {
	case "1", "on", "true", "yes":
		return true
	default:
		return false
	}
}

func (e *Engine) triggerWorkspacePrewarm(run domain.Run, env *runEnvironment) {
	if testing.Testing() || !prewarmContainerEnabled() || env == nil || env.sandbox == nil || env.Driver() != domain.SandboxDriverDocker || e.prewarmSem == nil {
		return
	}
	e.mu.Lock()
	draining := e.draining
	e.mu.Unlock()
	if draining {
		return
	}
	select {
	case e.prewarmSem <- struct{}{}:
	default:
		return
	}
	baseCtx, cancelBase := env.beginPrewarm(context.Background())
	if baseCtx == nil {
		<-e.prewarmSem
		return
	}
	go func() {
		defer func() { <-e.prewarmSem }()
		defer cancelBase()
		e.runEnvMu.Lock()
		current := e.runEnvs[run.ID]
		e.runEnvMu.Unlock()
		if current != env || baseCtx.Err() != nil {
			return
		}
		ctx, cancel := context.WithTimeout(baseCtx, workspacePrewarmTimeout)
		defer cancel()
		spec, err := e.workspaceSandboxSpec(run)
		if err != nil {
			return
		}
		if spec != nil && spec.Dockerfile != nil && strings.TrimSpace(spec.Dockerfile.Content) != "" {
			if e.sandboxes == nil || !e.sandboxes.DockerImageCached(ctx, *spec.Dockerfile) {
				return
			}
		}
		if !env.nodeMu.TryLock() {
			return
		}
		defer env.nodeMu.Unlock()
		if err := runtime.PrewarmSandbox(ctx, env.sandbox); err != nil {
			if !errors.Is(err, runtime.ErrSandboxClosed) && ctx.Err() == nil {
				log.Printf("workspace prewarm: start sandbox for run %s: %v", run.ID, err)
			}
			return
		}
		if prewarmBrowserEnabled() && runtime.BrowserEnabled() && ctx.Err() == nil {
			e.runEnvMu.Lock()
			current = e.runEnvs[run.ID]
			e.runEnvMu.Unlock()
			if current != env || ctx.Err() != nil {
				return
			}
			runtime.EnsureSandboxBrowser(ctx, env.sandbox, env.Workspace(), run.ID, nil)
		}
	}()
}
