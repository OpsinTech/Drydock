package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
)

type remoteWorkerWorkspaceRuntime struct {
	engine *Engine
	host   string
	alive  bool
}

func (r *remoteWorkerWorkspaceRuntime) Kind() WorkspaceRuntimeKind {
	return WorkspaceRuntimeRemoteWorker
}
func (r *remoteWorkerWorkspaceRuntime) RunnerID() string           { return "" }
func (r *remoteWorkerWorkspaceRuntime) Host() string               { return r.host }
func (r *remoteWorkerWorkspaceRuntime) Remote() bool               { return true }
func (r *remoteWorkerWorkspaceRuntime) RemoteAlive() bool          { return r.alive }
func (r *remoteWorkerWorkspaceRuntime) SupportsDirectHostFS() bool { return false }

func (r *remoteWorkerWorkspaceRuntime) Browser(ctx context.Context, run domain.Run, req *domain.BrowserRequest) (domain.RunnerWorkspaceResponse, error) {
	if req == nil {
		return domain.RunnerWorkspaceResponse{Status: 400, Error: "invalid browser request"}, nil
	}
	if r.alive || r.engine.NodeControlTransport != nil {
		resp, err := r.engine.ForwardBrowserRequest(ctx, run, req)
		if !errors.Is(err, ErrWorkspaceHostOffline) || r.engine.ownsWorkspaceHost(r.host) {
			return resp, err
		}
	}
	if !req.Ensure || !r.engine.executes() {
		host := r.host
		if host == "" {
			host = "未知节点"
		}
		return encodeBrowserReasonResponse(fmt.Sprintf("工作区原执行节点 %s 已离线，可尝试重新启动或重新运行", host)), nil
	}
	canLocalRebind := run.IsWorkspace() || !hasCodeWorkspace(run) || r.engine.hasSavedWorkspaceCheckpoint(run.ID)
	if !canLocalRebind {
		host := r.host
		if host == "" {
			host = "未知节点"
		}
		return encodeBrowserReasonResponse(fmt.Sprintf("工作区原执行节点 %s 已离线，代码改动未保存，无法在本节点重新拉起浏览器", host)), nil
	}
	return r.engine.HandleBrowserRequest(ctx, run, req), nil
}

func (r *remoteWorkerWorkspaceRuntime) PreviewService(ctx context.Context, run domain.Run, req domain.WorkspacePreviewServiceRequest) (domain.WorkspacePreviewServiceState, error) {
	return r.engine.forwardWorkspacePreviewService(ctx, run, req)
}

func (r *remoteWorkerWorkspaceRuntime) Terminal(ctx context.Context, call WorkspaceTerminalCall) (WorkspaceTerminalReply, error) {
	remoteCtx := call.RemoteCtx
	if remoteCtx == nil {
		remoteCtx = ctx
	}
	callCtx, cancel := context.WithTimeout(remoteCtx, 10*time.Second)
	defer cancel()
	response, err := r.engine.ForwardPreparedWorkspaceRequest(callCtx, call.LockedRun, call.TrustedRequest)
	if err != nil {
		return WorkspaceTerminalReply{}, err
	}
	if response.Error != "" {
		if response.Code == domain.WorkspaceErrorBusy {
			return WorkspaceTerminalReply{}, fmt.Errorf("%w（%s）", repo.ErrWorkspaceInUse, response.Error)
		}
		return WorkspaceTerminalReply{}, fmt.Errorf("%s", response.Error)
	}
	return WorkspaceTerminalReply{Raw: json.RawMessage(response.Payload)}, nil
}

func (r *remoteWorkerWorkspaceRuntime) CloseTerminals(ctx context.Context, run domain.Run, _ string, userID int64, localPool *runtime.TerminalPool) error {
	if localPool != nil {
		localPool.CloseScope(fmt.Sprintf("%s:%d", run.ID, userID))
	}
	if userID <= 0 || (!r.alive && r.engine.NodeControlTransport == nil) {
		return nil
	}
	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
	defer cancel()
	req := domain.WorkspaceTerminalRequest{Operation: "close-all"}
	if _, err := r.engine.requestWorkspaceCheckpoint(callCtx, run, domain.RunnerWorkspaceRequest{
		RunID:         run.ID,
		RunStatus:     run.Status,
		Operation:     domain.RunnerWorkspaceOperationTerminal,
		Terminal:      &req,
		TerminalOwner: userID,
	}); err != nil {
		log.Printf("close remote worker terminals for %s: %v", run.ID, err)
	}
	return nil
}

func (r *remoteWorkerWorkspaceRuntime) WriteFile(_ context.Context, call WorkspaceWriteCall) (string, error) {
	host := r.host
	if host == "" {
		host = call.LockedRun.EffectiveRuntimeNodeID()
	}
	return "", fmt.Errorf("工作区绑定在远程实例 %q，当前节点不支持直接写入本地文件", host)
}

func (r *remoteWorkerWorkspaceRuntime) Reclaim(ctx context.Context, run domain.Run, opts WorkspaceReclaimOptions) error {
	if !opts.CheckpointClaimed {
		return fmt.Errorf("workspace belongs to %s:%s", run.EffectiveRuntimeNodeID(), run.WorkspaceRoot)
	}
	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	callCtx, stop := context.WithTimeout(baseCtx, 30*time.Second)
	defer stop()
	response, err := r.engine.requestWorkspaceCheckpoint(callCtx, run, domain.RunnerWorkspaceRequest{
		RunID:           run.ID,
		Operation:       domain.RunnerWorkspaceOperationReclaim,
		CheckpointLease: opts.LeaseToken,
	})
	if err == nil {
		err = workspaceCheckpointResponseError(response)
	}
	// The Worker may have removed the checkout before the reply failed.
	if err != nil && !r.engine.workerWorkspaceMissing(context.Background(), run, opts.LeaseToken) {
		return err
	}
	return nil
}
