package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/repo"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func TestWorkspaceTerminalStreamChecksBeforeUpgrade(t *testing.T) {
	h, _, run, user := workspaceEditFixture(t)

	// A runner-owned workspace must answer 501 as JSON, never upgrade.
	runnerRun := run
	runnerRun.ExecutionContext.ExecutionMode = domain.ExecutionModeRunner
	runnerRun.ExecutionContext.ExecutionRunnerID = "runner-1"
	if err := h.repo.PutRun(runnerRun); err != nil {
		t.Fatal(err)
	}
	c, w := workbenchContext(user, "GET", "/?id=abc", bytes.NewBuffer(nil))
	c.Params = gin.Params{{Key: "id", Value: run.ID}}
	h.workspaceTerminalStream(c)
	if w.Code != 501 {
		t.Fatalf("runner stream: %d %s", w.Code, w.Body)
	}
	if err := h.repo.PutRun(run); err != nil {
		t.Fatal(err)
	}

	c, w = workbenchContext(user, "GET", "/", bytes.NewBuffer(nil))
	c.Params = gin.Params{{Key: "id", Value: run.ID}}
	h.workspaceTerminalStream(c)
	if w.Code != 400 {
		t.Fatalf("missing terminal id: %d %s", w.Code, w.Body)
	}

	c, w = workbenchContext(user, "GET", "/?id=unknown", bytes.NewBuffer(nil))
	c.Params = gin.Params{{Key: "id", Value: run.ID}}
	h.workspaceTerminalStream(c)
	if w.Code != 409 {
		t.Fatalf("unknown terminal: %d %s", w.Code, w.Body)
	}
}

// terminalStreamFixture serves the terminal websocket over a real HTTP server so
// the handshake (including the same-origin check) runs for real.
func terminalStreamFixture(t *testing.T, h *runsHandlers, run domain.Run, user domain.User) *httptest.Server {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), requestUserContextKey{}, domainUserToAuth(user)))
		c.Next()
	})
	router.GET("/api/runs/:id/workspace/terminal/stream", h.workspaceTerminalStream)
	ts := httptest.NewServer(router)
	t.Cleanup(ts.Close)
	return ts
}

func terminalStreamDial(t *testing.T, ts *httptest.Server, runID, id string) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(ts.URL, "http") +
		"/api/runs/" + runID + "/workspace/terminal/stream?id=" + id
	ws, resp, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": {ts.URL}})
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial %s: %v (status %d)", url, err, status)
	}
	t.Cleanup(func() { _ = ws.Close() })
	return ws
}

func terminalStreamSend(t *testing.T, ws *websocket.Conn, message map[string]any) {
	t.Helper()
	raw, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteMessage(websocket.TextMessage, raw); err != nil {
		t.Fatalf("write %v: %v", message, err)
	}
}

// terminalStreamDrain reads frames until "exit" (or a 15s deadline) and returns
// the decoded terminal output plus whether "exit" arrived.
func terminalStreamDrain(t *testing.T, ws *websocket.Conn) (string, bool) {
	t.Helper()
	if err := ws.SetReadDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	for {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("read frame: %v (output so far %q)", err, output.String())
		}
		var frame struct {
			Type string `json:"type"`
			Data string `json:"data"`
		}
		if json.Unmarshal(raw, &frame) != nil {
			continue
		}
		switch frame.Type {
		case "data":
			decoded, err := base64.StdEncoding.DecodeString(frame.Data)
			if err != nil {
				t.Fatalf("decode data frame: %v", err)
			}
			output.Write(decoded)
		case "exit":
			return output.String(), true
		case "error":
			t.Fatalf("stream error frame: %s", raw)
		}
	}
}

func TestWorkspaceTerminalStreamInputDrainAndClose(t *testing.T) {
	h, root, run, user := workspaceEditFixture(t)
	// The value pool starts empty, which is all this test needs.
	scope := terminalScope(run.ID, user.ID)
	t.Cleanup(func() { h.terminals.CloseScope(scope) })

	first, err := h.terminals.Handle(root, scope, domain.WorkspaceTerminalRequest{Operation: "open"}, nil)
	if err != nil {
		t.Fatalf("open terminal: %v", err)
	}
	ts := terminalStreamFixture(t, h, run, user)

	id := first.ID
	ws := terminalStreamDial(t, ts, run.ID, id)

	// Several keystrokes in one burst must mark the workspace dirty only once.
	for range 3 {
		terminalStreamSend(t, ws, map[string]any{"type": "input", "data": " "})
	}
	terminalStreamSend(t, ws, map[string]any{"type": "input", "data": "echo DONE_TOKEN && exit\n"})

	output, exited := terminalStreamDrain(t, ws)
	if !exited {
		t.Fatalf("stream never reported exit; output %q", output)
	}
	if !strings.Contains(output, "DONE_TOKEN") {
		t.Fatalf("final output was not drained before exit: %q", output)
	}
	_ = ws.Close()

	synced, ok := h.repo.RunState(run.ID)
	if !ok {
		t.Fatal("run disappeared")
	}
	changed := 0
	for _, event := range synced.Events {
		if event.Type == "workspace.changed" {
			changed++
		}
	}
	if changed != 1 {
		t.Fatalf("workspace.changed events = %d, want 1", changed)
	}

	// An explicit close frame destroys the PTY instead of parking it in the
	// detach grace window.
	// The shell already exited, so the pool may have dropped it; the explicit
	// close only matters for the live case below.
	_, _ = h.terminals.HandleSandbox(context.Background(), nil, scope, domain.WorkspaceTerminalRequest{Operation: "close", ID: id}, nil)
	second, err := h.terminals.Handle(root, scope, domain.WorkspaceTerminalRequest{Operation: "open"}, nil)
	if err != nil {
		t.Fatalf("open second terminal: %v", err)
	}
	ws2 := terminalStreamDial(t, ts, run.ID, second.ID)
	terminalStreamSend(t, ws2, map[string]any{"type": "close"})

	deadline := time.Now().Add(5 * time.Second)
	for h.terminals.HasScope(scope) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if h.terminals.HasScope(scope) {
		t.Fatal("explicit close left the PTY alive")
	}
	if _, err := h.terminals.HandleSandbox(context.Background(), nil, scope, domain.WorkspaceTerminalRequest{Operation: "read", ID: second.ID}, nil); err == nil {
		t.Fatal("closed terminal still accepted a read")
	}
}

func TestWorkspaceTerminalStreamWriteFenceAndMessages(t *testing.T) {
	h, root, run, user := workspaceEditFixture(t)
	if err := h.repo.HeartbeatEngineInstance(repo.EngineInstance{
		InstanceID:    "worker-live",
		Role:          "worker",
		WorkspaceHost: "other-worker",
	}, 5*time.Minute); err != nil {
		t.Fatal(err)
	}

	remoteRun := domain.Run{
		ID:               "edit-run-remote-stream",
		Status:           "waiting",
		WorkspaceHost:    "other-worker",
		RuntimeNodeID:    "other-worker",
		WorkspaceRoot:    "/other/ws",
		ExecutionContext: domain.TelemetryContext{ProjectID: "workbench"},
		WorkflowSnapshot: domain.WorkflowDefinition{ID: "wf", SandboxProfileID: repo.TestNativeSandboxID},
		Nodes:            map[string]*domain.NodeRun{},
	}
	if err := h.repo.PutRun(remoteRun); err != nil {
		t.Fatal(err)
	}
	c, w := workbenchContext(user, "GET", "/?id=abc", bytes.NewBuffer(nil))
	c.Params = gin.Params{{Key: "id", Value: remoteRun.ID}}
	h.workspaceTerminalStream(c)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("remote worker stream: %d %s", w.Code, w.Body)
	}
	if body := w.Body.String(); !strings.Contains(body, "远程实例") || strings.Contains(body, unsupportedRunnerEditMessage) {
		t.Fatalf("remote worker stream body = %q", body)
	}

	runnerRun := domain.Run{
		ID:     "edit-run-runner-stream",
		Status: "waiting",
		ExecutionContext: domain.TelemetryContext{
			ProjectID:         "workbench",
			ExecutionMode:     domain.ExecutionModeRunner,
			ExecutionRunnerID: "runner-1",
		},
		WorkflowSnapshot: domain.WorkflowDefinition{ID: "wf", SandboxProfileID: repo.TestNativeSandboxID},
		Nodes:            map[string]*domain.NodeRun{},
	}
	if err := h.repo.PutRun(runnerRun); err != nil {
		t.Fatal(err)
	}
	c, w = workbenchContext(user, "GET", "/?id=abc", bytes.NewBuffer(nil))
	c.Params = gin.Params{{Key: "id", Value: runnerRun.ID}}
	h.workspaceTerminalStream(c)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("runner stream: %d %s", w.Code, w.Body)
	}
	if body := w.Body.String(); !strings.Contains(body, "Runner") || strings.Contains(body, unsupportedRunnerEditMessage) {
		t.Fatalf("runner stream body = %q", body)
	}

	if _, err := h.repo.RequestRunCancel(run.ID); err != nil {
		t.Fatal(err)
	}
	c, w = workbenchContext(user, "GET", "/?id=abc", bytes.NewBuffer(nil))
	c.Params = gin.Params{{Key: "id", Value: run.ID}}
	h.workspaceTerminalStream(c)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "不允许操作工作区终端") {
		t.Fatalf("canceled local run stream: %d %s", w.Code, w.Body)
	}

	if err := h.repo.ClearRunControl(run.ID); err != nil {
		t.Fatal(err)
	}
	scope := terminalScope(run.ID, user.ID)
	t.Cleanup(func() { h.terminals.CloseScope(scope) })
	first, err := h.terminals.Handle(root, scope, domain.WorkspaceTerminalRequest{Operation: "open"}, nil)
	if err != nil {
		t.Fatalf("open terminal: %v", err)
	}
	ts := terminalStreamFixture(t, h, run, user)
	ws := terminalStreamDial(t, ts, run.ID, first.ID)

	if _, err := h.repo.RequestRunCancel(run.ID); err != nil {
		t.Fatal(err)
	}
	terminalStreamSend(t, ws, map[string]any{"type": "input", "data": "echo blocked\n"})

	if err := ws.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	gotFenceError := false
	for {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("read fence error: %v", err)
		}
		var frame struct {
			Type  string `json:"type"`
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &frame) != nil {
			continue
		}
		if frame.Type == "data" {
			continue
		}
		if frame.Type == "error" && strings.Contains(frame.Error, "不允许终端输入") {
			gotFenceError = true
			break
		}
		t.Fatalf("unexpected frame while waiting for fence error: %s", raw)
	}
	if !gotFenceError {
		t.Fatal("missing terminal write fence error")
	}
	_ = ws.Close()
}

func TestWorkspaceTerminalStreamResizeFence(t *testing.T) {
	h, root, run, user := workspaceEditFixture(t)
	scope := terminalScope(run.ID, user.ID)
	t.Cleanup(func() { h.terminals.CloseScope(scope) })
	first, err := h.terminals.Handle(root, scope, domain.WorkspaceTerminalRequest{Operation: "open"}, nil)
	if err != nil {
		t.Fatalf("open terminal: %v", err)
	}
	ts := terminalStreamFixture(t, h, run, user)
	ws := terminalStreamDial(t, ts, run.ID, first.ID)

	if _, err := h.repo.RequestRunCancel(run.ID); err != nil {
		t.Fatal(err)
	}
	terminalStreamSend(t, ws, map[string]any{"type": "resize", "cols": 120, "rows": 40})
	if err := ws.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("read resize fence error: %v", err)
		}
		var frame struct {
			Type  string `json:"type"`
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &frame) != nil || frame.Type == "data" {
			continue
		}
		if frame.Type == "error" && strings.Contains(frame.Error, "不允许终端操作") {
			break
		}
		t.Fatalf("unexpected frame while waiting for resize fence: %s", raw)
	}
	_ = ws.Close()
}

func TestWorkspaceTerminalStreamDisconnectsWhenAccountDisabled(t *testing.T) {
	old := terminalStreamAccountCheck
	terminalStreamAccountCheck = 20 * time.Millisecond
	t.Cleanup(func() { terminalStreamAccountCheck = old })

	h, root, run, user := workspaceEditFixture(t)
	scope := terminalScope(run.ID, user.ID)
	t.Cleanup(func() { h.terminals.CloseScope(scope) })
	first, err := h.terminals.Handle(root, scope, domain.WorkspaceTerminalRequest{Operation: "open"}, nil)
	if err != nil {
		t.Fatalf("open terminal: %v", err)
	}
	ts := terminalStreamFixture(t, h, run, user)
	ws := terminalStreamDial(t, ts, run.ID, first.ID)

	if _, err := h.repo.SetUserDisabled(user.ID, true, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := ws.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	sawReason := false
	for {
		kind, raw, err := ws.ReadMessage()
		if err != nil {
			break
		}
		var msg terminalStreamMessage
		if kind == websocket.TextMessage && json.Unmarshal(raw, &msg) == nil && msg.Type == "error" && msg.Error == accountDisabledMessage {
			sawReason = true
		}
	}
	if !sawReason {
		t.Fatal("disabled account stream must say why it closed")
	}
}

func TestWorkspaceTerminalStreamDisconnectsWhenDemotedToViewer(t *testing.T) {
	old := terminalStreamAccountCheck
	terminalStreamAccountCheck = 20 * time.Millisecond
	t.Cleanup(func() { terminalStreamAccountCheck = old })

	h, root, run, user := workspaceEditFixture(t)
	scope := terminalScope(run.ID, user.ID)
	t.Cleanup(func() { h.terminals.CloseScope(scope) })
	first, err := h.terminals.Handle(root, scope, domain.WorkspaceTerminalRequest{Operation: "open"}, nil)
	if err != nil {
		t.Fatalf("open terminal: %v", err)
	}
	ts := terminalStreamFixture(t, h, run, user)
	ws := terminalStreamDial(t, ts, run.ID, first.ID)

	project, ok := h.repo.Project(run.ExecutionContext.ProjectID)
	if !ok {
		t.Fatal("project missing")
	}
	project.OwnerID = 999999
	project.Members = []domain.ProjectMember{{UserID: user.ID, Role: "viewer"}}
	if err := h.repo.PutProject(project); err != nil {
		t.Fatal(err)
	}
	if err := ws.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	sawDemoted := false
	for {
		kind, raw, err := ws.ReadMessage()
		if err != nil {
			break
		}
		var msg terminalStreamMessage
		if kind == websocket.TextMessage && json.Unmarshal(raw, &msg) == nil && msg.Type == "error" && strings.Contains(msg.Error, "无权编辑") {
			sawDemoted = true
		}
	}
	if !sawDemoted {
		t.Fatal("demoted viewer stream must close with permission error")
	}
}

func TestWorkspaceTerminalStreamIdleTimeout(t *testing.T) {
	oldCheck := terminalStreamAccountCheck
	oldIdle := terminalStreamIdleTimeout
	terminalStreamAccountCheck = 20 * time.Millisecond
	terminalStreamIdleTimeout = 30 * time.Millisecond
	t.Cleanup(func() {
		terminalStreamAccountCheck = oldCheck
		terminalStreamIdleTimeout = oldIdle
	})

	h, root, run, user := workspaceEditFixture(t)
	scope := terminalScope(run.ID, user.ID)
	t.Cleanup(func() { h.terminals.CloseScope(scope) })
	first, err := h.terminals.Handle(root, scope, domain.WorkspaceTerminalRequest{Operation: "open"}, nil)
	if err != nil {
		t.Fatalf("open terminal: %v", err)
	}
	ts := terminalStreamFixture(t, h, run, user)
	ws := terminalStreamDial(t, ts, run.ID, first.ID)

	if err := ws.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	sawIdle := false
	for {
		kind, raw, err := ws.ReadMessage()
		if err != nil {
			break
		}
		var msg terminalStreamMessage
		if kind == websocket.TextMessage && json.Unmarshal(raw, &msg) == nil && msg.Type == "error" && strings.Contains(msg.Error, "无操作") {
			sawIdle = true
		}
	}
	if !sawIdle {
		t.Fatal("idle terminal stream must close with idle timeout error")
	}
}

func TestWorkspaceTerminalStreamReplacementAndWatchAccessClose(t *testing.T) {
	old := terminalStreamAccountCheck
	terminalStreamAccountCheck = 20 * time.Millisecond
	t.Cleanup(func() { terminalStreamAccountCheck = old })

	h, root, run, user := workspaceEditFixture(t)
	scope := terminalScope(run.ID, user.ID)
	t.Cleanup(func() { h.terminals.CloseScope(scope) })
	first, err := h.terminals.Handle(root, scope, domain.WorkspaceTerminalRequest{Operation: "open"}, nil)
	if err != nil {
		t.Fatalf("open terminal: %v", err)
	}
	ts := terminalStreamFixture(t, h, run, user)
	ws1 := terminalStreamDial(t, ts, run.ID, first.ID)
	terminalStreamSend(t, ws1, map[string]any{"type": "input", "data": "echo READY_TOKEN\n"})

	_ = ws1.SetReadDeadline(time.Now().Add(5 * time.Second))
	var readyOutput strings.Builder
	for !strings.Contains(readyOutput.String(), "READY_TOKEN") {
		_, raw, err := ws1.ReadMessage()
		if err != nil {
			t.Fatalf("read READY_TOKEN: %v (output so far %q)", err, readyOutput.String())
		}
		var frame terminalStreamMessage
		if json.Unmarshal(raw, &frame) != nil || frame.Type != "data" {
			continue
		}
		decoded, err := base64.StdEncoding.DecodeString(frame.Data)
		if err != nil {
			t.Fatalf("decode data frame: %v", err)
		}
		readyOutput.Write(decoded)
	}

	ws2 := terminalStreamDial(t, ts, run.ID, first.ID)
	_ = ws1.SetReadDeadline(time.Now().Add(5 * time.Second))
	sawReplaced := false
	for !sawReplaced {
		_, raw, err := ws1.ReadMessage()
		if err != nil {
			t.Fatalf("read replaced frame: %v", err)
		}
		var frame terminalStreamMessage
		if json.Unmarshal(raw, &frame) == nil && frame.Type == "error" && frame.Code == "replaced" {
			sawReplaced = true
		}
	}

	updated, ok := h.repo.RunState(run.ID)
	if !ok {
		t.Fatal("run missing before cleanup update")
	}
	updated.WorkspaceCleanedAt = time.Now().UTC()
	if err := h.repo.PutRun(updated); err != nil {
		t.Fatal(err)
	}
	_ = ws2.SetReadDeadline(time.Now().Add(5 * time.Second))
	sawNotAllowed := false
	for {
		kind, raw, err := ws2.ReadMessage()
		if err != nil {
			break
		}
		if kind != websocket.TextMessage {
			continue
		}
		var frame terminalStreamMessage
		if json.Unmarshal(raw, &frame) == nil && frame.Type == "error" && strings.Contains(frame.Error, "不允许终端操作") {
			sawNotAllowed = true
		}
	}
	if !sawNotAllowed {
		t.Fatal("watchAccess must report error before closing after workspace cleanup")
	}
}

func TestWorkspaceTerminalStreamSignalsReplacedOnCancelAndInputRace(t *testing.T) {
	h, root, run, user := workspaceEditFixture(t)
	scope := terminalScope(run.ID, user.ID)
	t.Cleanup(func() { h.terminals.CloseScope(scope) })
	first, err := h.terminals.Handle(root, scope, domain.WorkspaceTerminalRequest{Operation: "open"}, nil)
	if err != nil {
		t.Fatalf("open terminal: %v", err)
	}
	upgrader := websocket.Upgrader{}
	readReplaced := func(t *testing.T, ws *websocket.Conn) terminalStreamMessage {
		t.Helper()
		_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			var msg terminalStreamMessage
			if err := ws.ReadJSON(&msg); err != nil {
				t.Fatalf("read replaced frame: %v", err)
			}
			if msg.Type == "data" {
				continue
			}
			return msg
		}
	}

	t.Run("output sends replaced when ctx is already canceled", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer ws.Close()
			replaced := make(chan struct{})
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			close(replaced)
			s := &workspaceTerminalStreamState{h: h, ws: ws, runID: run.ID, user: user.ID, id: first.ID, scope: scope}
			s.output(ctx, cancel, make(chan struct{}), make(chan struct{}), replaced, func() {})
		}))
		defer server.Close()
		ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ws.Close()
		msg := readReplaced(t, ws)
		if msg.Type != "error" || msg.Code != "replaced" || msg.Error != "终端已在其他窗口连接" {
			t.Fatalf("frame = %+v, want replaced error", msg)
		}
	})

	t.Run("input sends replaced before exiting", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer ws.Close()
			replaced := make(chan struct{})
			close(replaced)
			ctx, cancel := context.WithCancel(context.Background())
			s := &workspaceTerminalStreamState{h: h, ws: ws, runID: run.ID, user: user.ID, id: first.ID, scope: scope}
			s.input(ctx, cancel, replaced)
		}))
		defer server.Close()
		ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ws.Close()
		terminalStreamSend(t, ws, map[string]any{"type": "input", "data": "x"})
		msg := readReplaced(t, ws)
		if msg.Type != "error" || msg.Code != "replaced" || msg.Error != "终端已在其他窗口连接" {
			t.Fatalf("frame = %+v, want replaced error", msg)
		}
	})
}
