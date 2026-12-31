package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
)

type runnerWorkspaceRuntime struct {
	engine    *Engine
	runnerID  string
	transport RunnerRequestFunc
}

func (r *runnerWorkspaceRuntime) Kind() WorkspaceRuntimeKind { return WorkspaceRuntimeRunner }
func (r *runnerWorkspaceRuntime) RunnerID() string           { return r.runnerID }
func (r *runnerWorkspaceRuntime) Host() string               { return "" }
func (r *runnerWorkspaceRuntime) Remote() bool               { return true }
func (r *runnerWorkspaceRuntime) RemoteAlive() bool          { return false }
func (r *runnerWorkspaceRuntime) SupportsDirectHostFS() bool { return false }

func (r *runnerWorkspaceRuntime) send(ctx context.Context, run domain.Run, req domain.RunnerWorkspaceRequest) (domain.RunnerWorkspaceResponse, error) {
	if r.transport != nil {
		return r.transport(ctx, r.runnerID, req)
	}
	if r.engine.WorkspaceCheckpointTransport != nil {
		return r.engine.WorkspaceCheckpointTransport(ctx, run, req)
	}
	return domain.RunnerWorkspaceResponse{}, ErrRunnerTransportUnavailable
}

func (r *runnerWorkspaceRuntime) Browser(ctx context.Context, run domain.Run, req *domain.BrowserRequest) (domain.RunnerWorkspaceResponse, error) {
	if req == nil {
		return domain.RunnerWorkspaceResponse{Status: 400, Error: "invalid browser request"}, nil
	}
	if r.transport == nil && r.engine.WorkspaceCheckpointTransport == nil {
		return encodeBrowserReasonResponse(ErrRunnerTransportUnavailable.Error()), nil
	}
	request, err := r.engine.BrowserWorkspaceRequest(run, req)
	if err != nil {
		return encodeBrowserReasonResponse(err.Error()), nil
	}
	response, err := r.send(ctx, run, request)
	if errors.Is(err, ErrRunnerTransportUnavailable) {
		return encodeBrowserReasonResponse(ErrRunnerTransportUnavailable.Error()), nil
	}
	return response, err
}

func (r *runnerWorkspaceRuntime) PreviewService(ctx context.Context, run domain.Run, req domain.WorkspacePreviewServiceRequest) (domain.WorkspacePreviewServiceState, error) {
	return r.engine.forwardWorkspacePreviewService(ctx, run, req)
}

func (r *runnerWorkspaceRuntime) Terminal(ctx context.Context, call WorkspaceTerminalCall) (WorkspaceTerminalReply, error) {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	response, err := r.send(callCtx, call.LockedRun, call.TrustedRequest)
	if err != nil {
		return WorkspaceTerminalReply{}, err
	}
	if response.Error != "" {
		// The runner refuses a busy open before creating a PTY, so a
		// caller may retry it like any other workspace_busy answer.
		if call.Request.Operation == "open" && response.Code == domain.WorkspaceErrorBusy {
			return WorkspaceTerminalReply{}, fmt.Errorf("%w（%s）", repo.ErrWorkspaceInUse, response.Error)
		}
		return WorkspaceTerminalReply{}, fmt.Errorf("%s", response.Error)
	}
	return WorkspaceTerminalReply{Raw: json.RawMessage(response.Payload)}, nil
}

func (r *runnerWorkspaceRuntime) CloseTerminals(ctx context.Context, run domain.Run, runnerRunID string, userID int64, localPool *runtime.TerminalPool) error {
	if localPool != nil {
		localPool.CloseScope(fmt.Sprintf("%s:%d", run.ID, userID))
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req := domain.WorkspaceTerminalRequest{Operation: "close-all"}
	response, err := r.send(callCtx, run, domain.RunnerWorkspaceRequest{
		RunID:           runnerRunID,
		RunStatus:       run.Status,
		WorkspaceLayout: run.ExecutionContext.RunnerWorkspaceLayout,
		Operation:       domain.RunnerWorkspaceOperationTerminal,
		Terminal:        &req,
		TerminalOwner:   userID,
	})
	if errors.Is(err, ErrRunnerTransportUnavailable) {
		return fmt.Errorf("%w，暂不能结束编辑", ErrRunnerTransportUnavailable)
	}
	if err != nil {
		return err
	}
	if response.Error != "" {
		return fmt.Errorf("%s", response.Error)
	}
	return nil
}

func (r *runnerWorkspaceRuntime) WriteFile(ctx context.Context, call WorkspaceWriteCall) (string, error) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	response, err := r.send(callCtx, call.LockedRun, domain.RunnerWorkspaceRequest{
		RunID:           call.RunnerRunID,
		RunStatus:       call.LockedRun.Status,
		WorkspaceLayout: call.WorkspaceLayout,
		RunKind:         call.RunKind,
		ConcurrentEdit:  call.ConcurrentEdit,
		Operation:       domain.RunnerWorkspaceOperationWrite,
		Path:            call.Path,
		Content:         call.Content,
		ExpectedSHA256:  call.ExpectedSHA,
		TerminalOwner:   call.UserID,
	})
	if errors.Is(err, ErrRunnerTransportUnavailable) {
		return "", ErrRunnerTransportUnavailable
	}
	if err != nil {
		return "", fmt.Errorf("执行端写入失败：%w", err)
	}
	if response.Error != "" {
		return "", fmt.Errorf("%s", response.Error)
	}
	var result struct {
		SHA string `json:"sha256"`
	}
	if err = json.Unmarshal(response.Payload, &result); err != nil {
		return "", err
	}
	return result.SHA, nil
}

func (r *runnerWorkspaceRuntime) Reclaim(_ context.Context, run domain.Run, opts WorkspaceReclaimOptions) error {
	if err := r.engine.reclaimLocalRunWorkspace(run.ID, opts.RetainCache); err != nil {
		return err
	}
	return r.engine.queueRunnerRunCleanup(run)
}
