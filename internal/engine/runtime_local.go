package engine

import (
	"context"
	"errors"
	"fmt"

	"agentflow/internal/domain"
	"agentflow/internal/runtime"
)

const apiNodeLocalExecutionUnavailable = "当前 API 节点仅负责控制面，未配置本地执行环境"

type localWorkspaceRuntime struct {
	engine *Engine
	host   string
}

func (r *localWorkspaceRuntime) Kind() WorkspaceRuntimeKind { return WorkspaceRuntimeLocal }
func (r *localWorkspaceRuntime) RunnerID() string           { return "" }
func (r *localWorkspaceRuntime) Host() string               { return r.host }
func (r *localWorkspaceRuntime) Remote() bool               { return false }
func (r *localWorkspaceRuntime) RemoteAlive() bool          { return false }
func (r *localWorkspaceRuntime) SupportsDirectHostFS() bool { return true }

func (r *localWorkspaceRuntime) Browser(ctx context.Context, run domain.Run, req *domain.BrowserRequest) (domain.RunnerWorkspaceResponse, error) {
	if !r.engine.executes() {
		return encodeBrowserReasonResponse(apiNodeLocalExecutionUnavailable), nil
	}
	return r.engine.HandleBrowserRequest(ctx, run, req), nil
}

func (r *localWorkspaceRuntime) PreviewService(ctx context.Context, run domain.Run, req domain.WorkspacePreviewServiceRequest) (domain.WorkspacePreviewServiceState, error) {
	if !r.engine.executes() {
		return domain.WorkspacePreviewServiceState{}, errors.New(apiNodeLocalExecutionUnavailable)
	}
	return r.engine.localWorkspacePreviewService(ctx, run, req)
}

func (r *localWorkspaceRuntime) Terminal(ctx context.Context, call WorkspaceTerminalCall) (WorkspaceTerminalReply, error) {
	if !r.engine.executes() {
		return WorkspaceTerminalReply{}, errors.New(apiNodeLocalExecutionUnavailable)
	}
	res, err := r.engine.HandlePreparedWorkspaceTerminal(ctx, call.Run, call.Pool, call.Scope, call.Request, call.Credentials)
	if err != nil {
		return WorkspaceTerminalReply{}, err
	}
	return WorkspaceTerminalReply{Local: &res}, nil
}

func (r *localWorkspaceRuntime) CloseTerminals(_ context.Context, run domain.Run, _ string, userID int64, localPool *runtime.TerminalPool) error {
	if localPool != nil {
		localPool.CloseScope(fmt.Sprintf("%s:%d", run.ID, userID))
	}
	return nil
}

func (r *localWorkspaceRuntime) WriteFile(_ context.Context, call WorkspaceWriteCall) (string, error) {
	if !r.engine.executes() {
		return "", errors.New(apiNodeLocalExecutionUnavailable)
	}
	root, reason := r.engine.LocalRunWorkspace(call.LockedRun)
	if reason != "" {
		return "", errors.New(reason)
	}
	return runtime.WriteWorkspaceFile(root, call.Path, call.Content, call.ExpectedSHA)
}

func (r *localWorkspaceRuntime) Reclaim(_ context.Context, run domain.Run, opts WorkspaceReclaimOptions) error {
	if !r.engine.executes() {
		host, _ := r.engine.workspaceBind(run)
		if !r.engine.ownsWorkspaceHost(host) {
			return nil
		}
	}
	return r.engine.reclaimLocalRunWorkspace(run.ID, opts.RetainCache)
}
