package engine

import (
	"context"
	"encoding/json"
	"errors"

	"agentflow/internal/domain"
	"agentflow/internal/runtime"
)

type WorkspaceRuntimeKind string

const (
	WorkspaceRuntimeLocal        WorkspaceRuntimeKind = "local"
	WorkspaceRuntimeRemoteWorker WorkspaceRuntimeKind = "remote_worker"
	WorkspaceRuntimeRunner       WorkspaceRuntimeKind = "runner"
)

type RunnerRequestFunc func(ctx context.Context, runnerID string, req domain.RunnerWorkspaceRequest) (domain.RunnerWorkspaceResponse, error)

var ErrRunnerTransportUnavailable = errors.New("执行端未连接")

func UnavailableRunnerTransport(context.Context, string, domain.RunnerWorkspaceRequest) (domain.RunnerWorkspaceResponse, error) {
	return domain.RunnerWorkspaceResponse{}, ErrRunnerTransportUnavailable
}

type WorkspaceTerminalCall struct {
	Run            domain.Run
	LockedRun      domain.Run
	UserID         int64
	Pool           *runtime.TerminalPool
	Scope          string
	Request        domain.WorkspaceTerminalRequest
	TrustedRequest domain.RunnerWorkspaceRequest
	Credentials    runtime.TerminalGitCredentials
	RemoteCtx      context.Context
}

type WorkspaceTerminalReply struct {
	Local *runtime.TerminalResult
	Raw   json.RawMessage
}

type WorkspaceWriteCall struct {
	LockedRun       domain.Run
	RunnerRunID     string
	WorkspaceLayout string
	RunKind         string
	ConcurrentEdit  bool
	UserID          int64
	Path            string
	Content         string
	ExpectedSHA     string
}

type WorkspaceReclaimOptions struct {
	CheckpointClaimed bool
	LeaseToken        string
	RetainCache       bool
}

type WorkspaceRuntime interface {
	Kind() WorkspaceRuntimeKind
	RunnerID() string
	Host() string
	Remote() bool
	RemoteAlive() bool
	SupportsDirectHostFS() bool
	Browser(ctx context.Context, run domain.Run, req *domain.BrowserRequest) (domain.RunnerWorkspaceResponse, error)
	PreviewService(ctx context.Context, run domain.Run, req domain.WorkspacePreviewServiceRequest) (domain.WorkspacePreviewServiceState, error)
	Terminal(ctx context.Context, call WorkspaceTerminalCall) (WorkspaceTerminalReply, error)
	CloseTerminals(ctx context.Context, run domain.Run, runnerRunID string, userID int64, localPool *runtime.TerminalPool) error
	WriteFile(ctx context.Context, call WorkspaceWriteCall) (string, error)
	Reclaim(ctx context.Context, run domain.Run, opts WorkspaceReclaimOptions) error
}

func (e *Engine) RuntimeFor(run domain.Run) WorkspaceRuntime {
	return e.RuntimeForWithTransport(run, nil)
}

func (e *Engine) RuntimeForWithTransport(run domain.Run, runnerTransport RunnerRequestFunc) WorkspaceRuntime {
	if runnerID := e.defaultExecutionRunner(run); runnerID != "" {
		return &runnerWorkspaceRuntime{engine: e, runnerID: runnerID, transport: runnerTransport}
	}
	if e.foreignWorkspaceBind(run) {
		return &remoteWorkerWorkspaceRuntime{engine: e, host: e.WorkspaceBindHost(run), alive: e.workspaceBlocked(run)}
	}
	return &localWorkspaceRuntime{engine: e, host: e.workspaceHost}
}

func encodeBrowserReasonResponse(reason string) domain.RunnerWorkspaceResponse {
	payload, _ := json.Marshal(domain.BrowserState{Reason: reason})
	return domain.RunnerWorkspaceResponse{Payload: payload}
}
