package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
)

func TestRuntimeForPriority(t *testing.T) {
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e := New(s, runtime.NewManager(filepath.Join(t.TempDir(), "workspaces")))

	// Local run
	localRun := domain.Run{
		ID:               "local-run",
		ExecutionContext: domain.TelemetryContext{ProjectID: "p1"},
	}
	rt := e.RuntimeFor(localRun)
	if rt.Kind() != WorkspaceRuntimeLocal {
		t.Fatalf("local run kind = %q, want %q", rt.Kind(), WorkspaceRuntimeLocal)
	}
	if !rt.SupportsDirectHostFS() || rt.Remote() || rt.RunnerID() != "" {
		t.Fatalf("local run accessors failed: %+v", rt)
	}

	// Foreign alive bind
	if err := s.HeartbeatEngineInstance(repo.EngineInstance{
		InstanceID:    "worker-1",
		Role:          "worker",
		WorkspaceHost: "live-host",
	}, 5*60*1e9); err != nil {
		t.Fatal(err)
	}
	foreignAlive := domain.Run{
		ID:            "foreign-alive",
		WorkspaceHost: "live-host",
		WorkspaceRoot: "/other/workspaces/foreign-alive",
		ExecutionContext: domain.TelemetryContext{
			ProjectID: "p1",
		},
	}
	rt = e.RuntimeFor(foreignAlive)
	if rt.Kind() != WorkspaceRuntimeRemoteWorker {
		t.Fatalf("foreign alive kind = %q, want %q", rt.Kind(), WorkspaceRuntimeRemoteWorker)
	}
	if !rt.Remote() || !rt.RemoteAlive() || rt.SupportsDirectHostFS() || rt.Host() != "live-host" {
		t.Fatalf("foreign alive accessors failed: kind=%q host=%q remote=%v alive=%v direct=%v",
			rt.Kind(), rt.Host(), rt.Remote(), rt.RemoteAlive(), rt.SupportsDirectHostFS())
	}

	// Foreign offline bind
	foreignOffline := domain.Run{
		ID:            "foreign-offline",
		WorkspaceHost: "dead-host",
		WorkspaceRoot: "/other/workspaces/foreign-offline",
		ExecutionContext: domain.TelemetryContext{
			ProjectID: "p1",
		},
	}
	rt = e.RuntimeFor(foreignOffline)
	if rt.Kind() != WorkspaceRuntimeRemoteWorker {
		t.Fatalf("foreign offline kind = %q, want %q", rt.Kind(), WorkspaceRuntimeRemoteWorker)
	}
	if rt.RemoteAlive() || !rt.Remote() || rt.Host() != "dead-host" {
		t.Fatalf("foreign offline accessors failed: host=%q remote=%v alive=%v",
			rt.Host(), rt.Remote(), rt.RemoteAlive())
	}

	// Runner takes precedence over foreign bind
	runnerRun := domain.Run{
		ID:            "runner-run",
		WorkspaceHost: "live-host",
		WorkspaceRoot: "/other/workspaces/runner-run",
		ExecutionContext: domain.TelemetryContext{
			ProjectID:         "p1",
			ExecutionMode:     domain.ExecutionModeRunner,
			ExecutionRunnerID: "runner-a",
		},
	}
	rt = e.RuntimeFor(runnerRun)
	if rt.Kind() != WorkspaceRuntimeRunner {
		t.Fatalf("runner precedence kind = %q, want %q", rt.Kind(), WorkspaceRuntimeRunner)
	}
	if rt.RunnerID() != "runner-a" || !rt.Remote() || rt.SupportsDirectHostFS() {
		t.Fatalf("runner accessors failed: id=%q remote=%v direct=%v", rt.RunnerID(), rt.Remote(), rt.SupportsDirectHostFS())
	}
}

func TestRemoteWorkerRuntimeOfflineBrowserReason(t *testing.T) {
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e := New(s, runtime.NewManager(filepath.Join(t.TempDir(), "workspaces")))
	run := domain.Run{
		ID:            "offline-browser-run",
		WorkspaceHost: "dead-worker",
		WorkspaceRoot: "/other/ws",
		ExecutionContext: domain.TelemetryContext{
			ProjectID: "p1",
		},
	}
	rt := e.RuntimeFor(run)
	if rt.Kind() != WorkspaceRuntimeRemoteWorker || rt.RemoteAlive() {
		t.Fatalf("expected offline remote worker runtime, got kind=%q alive=%v", rt.Kind(), rt.RemoteAlive())
	}
	resp, err := rt.Browser(context.Background(), run, &domain.BrowserRequest{Operation: "status"})
	if err != nil {
		t.Fatalf("Browser returned error: %v", err)
	}
	var state domain.BrowserState
	if err := json.Unmarshal(resp.Payload, &state); err != nil {
		t.Fatalf("unmarshal browser state: %v (payload=%s)", err, string(resp.Payload))
	}
	if !strings.Contains(state.Reason, "已离线") {
		t.Fatalf("reason = %q, want offline message", state.Reason)
	}
	if strings.Contains(state.Reason, "AGENTFLOW_CONTROL_TOKEN") {
		t.Fatalf("reason blamed control token: %q", state.Reason)
	}
	t.Run("api non-executing node does not rebind offline worker", func(t *testing.T) {
		e.ConfigureExecution("inst-api", "api-node", 30*time.Second, false)
		if e.executes() {
			t.Fatal("api node should not execute runs")
		}
		resp, err := rt.Browser(context.Background(), run, &domain.BrowserRequest{Operation: "status", Ensure: true})
		if err != nil {
			t.Fatalf("Browser Ensure returned error: %v", err)
		}
		var ensureState domain.BrowserState
		if err := json.Unmarshal(resp.Payload, &ensureState); err != nil {
			t.Fatalf("unmarshal browser state: %v (payload=%s)", err, string(resp.Payload))
		}
		if !strings.Contains(ensureState.Reason, "已离线") {
			t.Fatalf("ensure reason = %q, want offline message", ensureState.Reason)
		}
	})
	t.Run("alive heartbeat but transport returns offline falls back to offline reason", func(t *testing.T) {
		e2 := New(s, runtime.NewManager(filepath.Join(t.TempDir(), "workspaces")))
		if err := s.HeartbeatEngineInstance(repo.EngineInstance{
			InstanceID:    "worker-flaky",
			Role:          "worker",
			WorkspaceHost: "flaky-worker",
		}, 5*time.Minute); err != nil {
			t.Fatal(err)
		}
		e2.NodeControlTransport = func(context.Context, string, domain.Run, domain.RunnerWorkspaceRequest) (domain.RunnerWorkspaceResponse, error) {
			return domain.RunnerWorkspaceResponse{}, ErrWorkspaceHostOffline
		}
		flakyRun := domain.Run{
			ID:            "flaky-browser-run",
			WorkspaceHost: "flaky-worker",
			WorkspaceRoot: "/other/ws",
			ExecutionContext: domain.TelemetryContext{
				ProjectID: "p1",
			},
		}
		flakyRT := e2.RuntimeFor(flakyRun)
		if flakyRT.Kind() != WorkspaceRuntimeRemoteWorker || !flakyRT.RemoteAlive() {
			t.Fatalf("expected alive remote worker runtime, got kind=%q alive=%v", flakyRT.Kind(), flakyRT.RemoteAlive())
		}
		resp, err := flakyRT.Browser(context.Background(), flakyRun, &domain.BrowserRequest{Operation: "status"})
		if err != nil {
			t.Fatalf("Browser returned error: %v", err)
		}
		var flakyState domain.BrowserState
		if err := json.Unmarshal(resp.Payload, &flakyState); err != nil {
			t.Fatalf("unmarshal browser state: %v (payload=%s)", err, string(resp.Payload))
		}
		if !strings.Contains(flakyState.Reason, "已离线") {
			t.Fatalf("reason = %q, want offline message", flakyState.Reason)
		}
	})
}

func TestRunnerRuntimeBrowserTerminalAndWrite(t *testing.T) {
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e := New(s, runtime.NewManager(filepath.Join(t.TempDir(), "workspaces")))
	run := domain.Run{
		ID: "runner-ops-run",
		ExecutionContext: domain.TelemetryContext{
			ProjectID:         "p1",
			ExecutionMode:     domain.ExecutionModeRunner,
			ExecutionRunnerID: "runner-ops",
		},
	}

	// Unavailable transport path
	rt := e.RuntimeForWithTransport(run, UnavailableRunnerTransport)
	if rt.Kind() != WorkspaceRuntimeRunner {
		t.Fatalf("kind = %q, want %q", rt.Kind(), WorkspaceRuntimeRunner)
	}
	resp, err := rt.Browser(context.Background(), run, &domain.BrowserRequest{Operation: "status"})
	if err != nil {
		t.Fatalf("Browser error = %v, want nil", err)
	}
	var state domain.BrowserState
	if err := json.Unmarshal(resp.Payload, &state); err != nil {
		t.Fatalf("unmarshal browser state: %v", err)
	}
	if state.Reason != "执行端未连接" {
		t.Fatalf("Browser reason = %q, want %q", state.Reason, "执行端未连接")
	}
	if _, err := rt.Terminal(context.Background(), WorkspaceTerminalCall{
		Run:            run,
		LockedRun:      run,
		UserID:         1,
		Request:        domain.WorkspaceTerminalRequest{Operation: "open"},
		TrustedRequest: domain.RunnerWorkspaceRequest{RunID: run.ID, Operation: domain.RunnerWorkspaceOperationTerminal},
	}); !errors.Is(err, ErrRunnerTransportUnavailable) {
		t.Fatalf("Terminal err = %v, want ErrRunnerTransportUnavailable", err)
	}
	if _, err := rt.WriteFile(context.Background(), WorkspaceWriteCall{
		LockedRun:   run,
		RunnerRunID: run.ID,
		UserID:      1,
		Path:        "a.txt",
		Content:     "x",
	}); !errors.Is(err, ErrRunnerTransportUnavailable) {
		t.Fatalf("WriteFile err = %v, want ErrRunnerTransportUnavailable", err)
	}
	if err := rt.CloseTerminals(context.Background(), run, run.ID, 1, nil); err == nil || !strings.Contains(err.Error(), "执行端未连接，暂不能结束编辑") {
		t.Fatalf("CloseTerminals err = %v, want 执行端未连接，暂不能结束编辑", err)
	}

	// Custom transport path
	var sawTerminal, sawWrite, sawClose bool
	transport := func(_ context.Context, runnerID string, req domain.RunnerWorkspaceRequest) (domain.RunnerWorkspaceResponse, error) {
		if runnerID != "runner-ops" {
			t.Fatalf("runnerID = %q, want runner-ops", runnerID)
		}
		switch req.Operation {
		case domain.RunnerWorkspaceOperationBrowser:
			payload, _ := json.Marshal(domain.BrowserState{Available: true, Reason: "ok"})
			return domain.RunnerWorkspaceResponse{Payload: payload}, nil
		case domain.RunnerWorkspaceOperationTerminal:
			sawTerminal = true
			if req.Terminal != nil && req.Terminal.Operation == "open" && req.Terminal.Cols == 0 {
				return domain.RunnerWorkspaceResponse{
					Code:  domain.WorkspaceErrorBusy,
					Error: "workspace busy",
				}, nil
			}
			if req.Terminal != nil && req.Terminal.Operation == "close-all" {
				sawClose = true
				return domain.RunnerWorkspaceResponse{Payload: json.RawMessage(`{"ok":true}`)}, nil
			}
			return domain.RunnerWorkspaceResponse{Payload: json.RawMessage(`{"sessionId":"s1"}`)}, nil
		case domain.RunnerWorkspaceOperationWrite:
			sawWrite = true
			return domain.RunnerWorkspaceResponse{Payload: json.RawMessage(`{"sha256":"abc123"}`)}, nil
		default:
			t.Fatalf("unexpected operation %q", req.Operation)
			return domain.RunnerWorkspaceResponse{}, nil
		}
	}

	rt = e.RuntimeForWithTransport(run, transport)

	// Browser
	resp, err = rt.Browser(context.Background(), run, &domain.BrowserRequest{Operation: "status"})
	if err != nil {
		t.Fatalf("custom Browser err = %v", err)
	}
	if err := json.Unmarshal(resp.Payload, &state); err != nil {
		t.Fatalf("unmarshal custom browser state: %v", err)
	}
	if !state.Available || state.Reason != "ok" {
		t.Fatalf("custom browser state = %+v", state)
	}

	// Terminal busy on open
	if _, err := rt.Terminal(context.Background(), WorkspaceTerminalCall{
		Run:       run,
		LockedRun: run,
		UserID:    1,
		Request:   domain.WorkspaceTerminalRequest{Operation: "open"},
		TrustedRequest: domain.RunnerWorkspaceRequest{
			RunID:     run.ID,
			Operation: domain.RunnerWorkspaceOperationTerminal,
			Terminal:  &domain.WorkspaceTerminalRequest{Operation: "open"},
		},
	}); !errors.Is(err, repo.ErrWorkspaceInUse) {
		t.Fatalf("busy Terminal err = %v, want ErrWorkspaceInUse", err)
	}
	if !sawTerminal {
		t.Fatal("expected terminal transport call")
	}

	// Terminal normal
	reply, err := rt.Terminal(context.Background(), WorkspaceTerminalCall{
		Run:       run,
		LockedRun: run,
		UserID:    1,
		Request:   domain.WorkspaceTerminalRequest{Operation: "open", Cols: 80, Rows: 24},
		TrustedRequest: domain.RunnerWorkspaceRequest{
			RunID:     run.ID,
			Operation: domain.RunnerWorkspaceOperationTerminal,
			Terminal:  &domain.WorkspaceTerminalRequest{Operation: "open", Cols: 80, Rows: 24},
		},
	})
	if err != nil {
		t.Fatalf("normal Terminal err = %v", err)
	}
	if string(reply.Raw) != `{"sessionId":"s1"}` {
		t.Fatalf("normal Terminal raw = %s", string(reply.Raw))
	}

	// WriteFile
	sha, err := rt.WriteFile(context.Background(), WorkspaceWriteCall{
		LockedRun:   run,
		RunnerRunID: run.ID,
		UserID:      1,
		Path:        "file.txt",
		Content:     "hello",
	})
	if err != nil {
		t.Fatalf("WriteFile err = %v", err)
	}
	if sha != "abc123" || !sawWrite {
		t.Fatalf("WriteFile sha = %q, sawWrite = %v", sha, sawWrite)
	}

	// CloseTerminals
	if err := rt.CloseTerminals(context.Background(), run, run.ID, 1, nil); err != nil {
		t.Fatalf("CloseTerminals err = %v", err)
	}
	if !sawClose {
		t.Fatal("expected close-all transport call")
	}
}

func TestRuntimeNodeIDFallbackAndDualWrite(t *testing.T) {
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	root := filepath.Join(t.TempDir(), "workspaces")
	e := New(s, runtime.NewManager(root))
	e.ConfigureExecution("inst-1", "node-a", 30*time.Second, true)

	// Legacy run with only WorkspaceHost should fall back in EffectiveRuntimeNodeID.
	legacy := domain.Run{ID: "legacy-node", WorkspaceHost: "host-legacy"}
	if got := legacy.EffectiveRuntimeNodeID(); got != "host-legacy" {
		t.Fatalf("legacy EffectiveRuntimeNodeID = %q, want host-legacy", got)
	}
	// RuntimeNodeID takes priority when both are present.
	both := domain.Run{ID: "both-node", WorkspaceHost: "host-old", RuntimeNodeID: "node-new"}
	if got := both.EffectiveRuntimeNodeID(); got != "node-new" {
		t.Fatalf("both EffectiveRuntimeNodeID = %q, want node-new", got)
	}

	// PutRun dual-writes runtime_node_id from WorkspaceHost.
	run := domain.Run{
		ID:            "dual-write-run",
		Status:        "running",
		WorkspaceHost: "node-initial",
		WorkspaceRoot: "/tmp/ws1",
	}
	if err := s.PutRun(run); err != nil {
		t.Fatal(err)
	}
	stored, ok := s.RunState(run.ID)
	if !ok || stored.RuntimeNodeID != "node-initial" || stored.WorkspaceHost != "node-initial" {
		t.Fatalf("PutRun dual write failed: ok=%v run=%+v", ok, stored)
	}

	// Acquire matching lease then verify BindRunWorkspace and RebindRunWorkspace dual write both columns.
	if err := s.PutRun(domain.Run{ID: "bind-dual-run", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := s.TryAcquireRunLease("bind-dual-run", e.instanceID, 1, 30*time.Second); err != nil {
		t.Fatalf("TryAcquireRunLease: %v", err)
	}
	if bound, err := s.BindRunWorkspace("bind-dual-run", e.instanceID, 1, "node-b", "/tmp/ws-b"); err != nil || !bound {
		t.Fatalf("BindRunWorkspace = %v, %v", bound, err)
	}
	stored, _ = s.RunHeader("bind-dual-run")
	if stored.WorkspaceHost != "node-b" || stored.RuntimeNodeID != "node-b" || stored.EffectiveRuntimeNodeID() != "node-b" {
		t.Fatalf("BindRunWorkspace dual write failed: %+v", stored)
	}
	if err := s.RebindRunWorkspace("bind-dual-run", e.instanceID, 1, "node-c", "/tmp/ws-c"); err != nil {
		t.Fatalf("RebindRunWorkspace: %v", err)
	}
	stored, _ = s.RunHeader("bind-dual-run")
	if stored.WorkspaceHost != "node-c" || stored.RuntimeNodeID != "node-c" || stored.WorkspaceRoot != "/tmp/ws-c" {
		t.Fatalf("RebindRunWorkspace dual write failed: %+v", stored)
	}

	// RuntimeFor must route using RuntimeNodeID even when WorkspaceHost is empty.
	if err := s.HeartbeatEngineInstance(repo.EngineInstance{
		InstanceID:    "worker-rt",
		Role:          "worker",
		WorkspaceHost: "node-rt-live",
	}, 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	runtimeOnly := domain.Run{
		ID:            "runtime-node-only",
		RuntimeNodeID: "node-rt-live",
		WorkspaceRoot: "/other/ws/runtime-node-only",
		ExecutionContext: domain.TelemetryContext{
			ProjectID: "p1",
		},
	}
	rt := e.RuntimeFor(runtimeOnly)
	if rt.Kind() != WorkspaceRuntimeRemoteWorker || !rt.RemoteAlive() || rt.Host() != "node-rt-live" {
		t.Fatalf("RuntimeFor(RuntimeNodeID-only) kind=%q alive=%v host=%q", rt.Kind(), rt.RemoteAlive(), rt.Host())
	}
}

func TestNodeControlTransportHookAndFallback(t *testing.T) {
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	root := filepath.Join(t.TempDir(), "workspaces")
	e := New(s, runtime.NewManager(root))
	e.ConfigureExecution("inst-api", "api-node", 30*time.Second, false)

	run := domain.Run{
		ID:            "foreign-transport-run",
		RuntimeNodeID: "worker-long-conn",
		WorkspaceRoot: "/other/workspaces/foreign-transport-run",
		ExecutionContext: domain.TelemetryContext{
			ProjectID: "p1",
		},
	}

	// 1. NodeControlTransport intercepts request without requiring DB heartbeat or HTTP.
	var gotNodeID string
	var gotReq domain.RunnerWorkspaceRequest
	e.NodeControlTransport = func(_ context.Context, nodeID string, _ domain.Run, req domain.RunnerWorkspaceRequest) (domain.RunnerWorkspaceResponse, error) {
		gotNodeID = nodeID
		gotReq = req
		return domain.RunnerWorkspaceResponse{Payload: json.RawMessage(`{"available":true,"reason":"stream-ok"}`)}, nil
	}
	ctx := WithConversationWorkspaceToken(context.Background(), "lease-token-123", run.ID)
	resp, err := e.requestWorkspaceCheckpoint(ctx, run, domain.RunnerWorkspaceRequest{
		RunID:     run.ID,
		Operation: domain.RunnerWorkspaceOperationBrowser,
		Browser:   &domain.BrowserRequest{Operation: "status"},
	})
	if err != nil {
		t.Fatalf("NodeControlTransport intercepted request failed: %v", err)
	}
	if gotNodeID != "worker-long-conn" || gotReq.CheckpointLease != "lease-token-123" {
		t.Fatalf("nodeID=%q lease=%q", gotNodeID, gotReq.CheckpointLease)
	}
	if !strings.Contains(string(resp.Payload), "stream-ok") {
		t.Fatalf("unexpected payload: %s", string(resp.Payload))
	}

	// 2. Returning ErrNodeControlNotConnected falls back to existing offline/alive checks.
	e.NodeControlTransport = func(context.Context, string, domain.Run, domain.RunnerWorkspaceRequest) (domain.RunnerWorkspaceResponse, error) {
		return domain.RunnerWorkspaceResponse{}, ErrNodeControlNotConnected
	}
	_, err = e.requestWorkspaceCheckpoint(context.Background(), run, domain.RunnerWorkspaceRequest{
		RunID:     run.ID,
		Operation: domain.RunnerWorkspaceOperationBrowser,
	})
	if !errors.Is(err, ErrWorkspaceHostOffline) {
		t.Fatalf("fallback err = %v, want ErrWorkspaceHostOffline", err)
	}

	// 3. remoteWorkerWorkspaceRuntime.Browser does not short-circuit when NodeControlTransport is wired.
	e.NodeControlTransport = func(_ context.Context, nodeID string, _ domain.Run, req domain.RunnerWorkspaceRequest) (domain.RunnerWorkspaceResponse, error) {
		if req.Operation == domain.RunnerWorkspaceOperationTerminal && req.Terminal != nil && req.Terminal.Operation == "close-all" {
			gotNodeID = nodeID
			gotReq = req
			return domain.RunnerWorkspaceResponse{Payload: json.RawMessage(`{"ok":true}`)}, nil
		}
		return domain.RunnerWorkspaceResponse{Payload: json.RawMessage(`{"available":true,"reason":"live-via-stream"}`)}, nil
	}
	rt := e.RuntimeFor(run)
	browserResp, err := rt.Browser(context.Background(), run, &domain.BrowserRequest{Operation: "status"})
	if err != nil {
		t.Fatalf("remote worker Browser via NodeControlTransport failed: %v", err)
	}
	if !strings.Contains(string(browserResp.Payload), "live-via-stream") {
		t.Fatalf("unexpected browser payload: %s", string(browserResp.Payload))
	}
	browserResp, err = rt.Browser(context.Background(), run, &domain.BrowserRequest{Operation: "status", Ensure: true})
	if err != nil {
		t.Fatalf("remote worker Browser(Ensure) via NodeControlTransport failed: %v", err)
	}
	if !strings.Contains(string(browserResp.Payload), "live-via-stream") {
		t.Fatalf("unexpected ensure browser payload: %s", string(browserResp.Payload))
	}
	gotNodeID = ""
	gotReq = domain.RunnerWorkspaceRequest{}
	if err := rt.CloseTerminals(context.Background(), run, run.ID, 0, nil); err != nil {
		t.Fatalf("CloseTerminals(0): %v", err)
	}
	if gotNodeID != "" || gotReq.Operation != "" {
		t.Fatalf("CloseTerminals with userID=0 should not invoke transport, got nodeID=%q req=%+v", gotNodeID, gotReq)
	}
	if err := rt.CloseTerminals(context.Background(), run, run.ID, 7, nil); err != nil {
		t.Fatalf("CloseTerminals: %v", err)
	}
	if gotNodeID != "worker-long-conn" || gotReq.Operation != domain.RunnerWorkspaceOperationTerminal || gotReq.Terminal == nil || gotReq.Terminal.Operation != "close-all" {
		t.Fatalf("expected close-all forwarded to worker-long-conn, got nodeID=%q req=%+v", gotNodeID, gotReq)
	}
}

func TestLocalRuntimeRejectsOperationsOnAPIOnlyNode(t *testing.T) {
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	root := filepath.Join(t.TempDir(), "workspaces")
	e := New(s, runtime.NewManager(root))
	e.ConfigureExecution("inst-api", "api-node", 30*time.Second, false)

	localRun := domain.Run{
		ID:               "api-local-run",
		ExecutionContext: domain.TelemetryContext{ProjectID: "p1"},
	}
	wsDir := e.sandboxes.RunWorkspace(localRun.ID)
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(wsDir, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	rt := e.RuntimeFor(localRun)
	if rt.Kind() != WorkspaceRuntimeLocal {
		t.Fatalf("kind = %q, want %q", rt.Kind(), WorkspaceRuntimeLocal)
	}

	resp, err := rt.Browser(context.Background(), localRun, &domain.BrowserRequest{Operation: "status"})
	if err != nil {
		t.Fatalf("Browser returned error: %v", err)
	}
	var state domain.BrowserState
	if err := json.Unmarshal(resp.Payload, &state); err != nil {
		t.Fatalf("unmarshal browser state: %v (payload=%s)", err, string(resp.Payload))
	}
	if !strings.Contains(state.Reason, apiNodeLocalExecutionUnavailable) {
		t.Fatalf("browser reason = %q, want %q", state.Reason, apiNodeLocalExecutionUnavailable)
	}

	if _, err := rt.PreviewService(context.Background(), localRun, domain.WorkspacePreviewServiceRequest{Operation: "status"}); err == nil || !strings.Contains(err.Error(), apiNodeLocalExecutionUnavailable) {
		t.Fatalf("PreviewService err = %v, want %q", err, apiNodeLocalExecutionUnavailable)
	}
	if _, err := rt.Terminal(context.Background(), WorkspaceTerminalCall{
		Run:       localRun,
		LockedRun: localRun,
		Request:   domain.WorkspaceTerminalRequest{Operation: "open"},
	}); err == nil || !strings.Contains(err.Error(), apiNodeLocalExecutionUnavailable) {
		t.Fatalf("Terminal err = %v, want %q", err, apiNodeLocalExecutionUnavailable)
	}
	if _, err := rt.WriteFile(context.Background(), WorkspaceWriteCall{
		LockedRun:   localRun,
		RunnerRunID: localRun.ID,
		UserID:      1,
		Path:        "a.txt",
		Content:     "x",
	}); err == nil || !strings.Contains(err.Error(), apiNodeLocalExecutionUnavailable) {
		t.Fatalf("WriteFile err = %v, want %q", err, apiNodeLocalExecutionUnavailable)
	}
	if err := rt.Reclaim(context.Background(), localRun, WorkspaceReclaimOptions{}); err != nil {
		t.Fatalf("Reclaim err = %v, want nil", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("sentinel file was removed by Reclaim: %v", err)
	}
}
