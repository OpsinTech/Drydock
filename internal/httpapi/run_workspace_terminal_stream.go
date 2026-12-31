package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/engine"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// terminalStreamUpgrader uses the browser stream's same-origin policy: the
// websocket bypasses gin's normal CORS middleware, so the handshake must
// reject an Origin from another host itself.
var terminalStreamUpgrader = websocket.Upgrader{
	HandshakeTimeout: 10 * time.Second,
	ReadBufferSize:   4 << 10,
	WriteBufferSize:  64 << 10,
	CheckOrigin:      browserStreamUpgrader.CheckOrigin,
}

const (
	terminalStreamWriteWait  = 10 * time.Second
	terminalStreamPongWait   = 60 * time.Second
	terminalStreamPing       = 20 * time.Second
	terminalStreamTouchEvery = time.Minute
	terminalStreamInputLimit = 32 << 10
	// A base64 paste expands each 3 input bytes to 4 wire bytes before the JSON
	// envelope, so the websocket read limit must cover the encoded form.
	terminalStreamReadLimit = terminalStreamInputLimit*4/3 + 4096
)

var (
	terminalStreamAccountCheck = 30 * time.Second
	terminalStreamIdleTimeout  = 30 * time.Minute
)

type terminalStreamMessage struct {
	Type     string `json:"type"`
	Code     string `json:"code,omitempty"`
	Data     string `json:"data,omitempty"`
	Cols     int    `json:"cols,omitempty"`
	Rows     int    `json:"rows,omitempty"`
	Error    string `json:"error,omitempty"`
	Encoding string `json:"encoding,omitempty"`
}

type workspaceTerminalStreamState struct {
	h       *runsHandlers
	ws      *websocket.Conn
	writeMu sync.Mutex

	runID     string
	user      int64
	userLogin string
	id        string
	scope     string
	mainBot   bool

	activityMu   sync.Mutex
	lastActivity time.Time

	touchMu   sync.Mutex
	lastTouch time.Time

	accountCheck time.Duration
	idleTimeout  time.Duration

	// changedOnce keeps a burst of keystrokes from writing one run event per
	// character: the first input of the stream marks the workspace dirty once.
	changedOnce sync.Once
	// replacedOnce ensures a replaced stream sends the replaced error frame
	// once even when input and output race on shutdown.
	replacedOnce sync.Once
}

// workspaceTerminalStream serves GET /api/runs/:id/workspace/terminal/stream.
// Authorization and the runner check must happen before the upgrade: GET is
// not in runWriteGuard, and a 501 after a websocket upgrade cannot be shown.
func (h *runsHandlers) workspaceTerminalStream(c *gin.Context) {
	run, user, ok := h.workspaceEditActor(c)
	if !ok {
		return
	}
	if !h.engine.RuntimeFor(run).SupportsDirectHostFS() {
		msg := "当前工作区位于远程实例，暂不支持实时终端流"
		if rt := h.engine.RuntimeFor(run); rt.Kind() == engine.WorkspaceRuntimeRunner {
			msg = "Runner 执行端暂不支持实时终端流，请使用轮询终端"
		}
		c.JSON(http.StatusNotImplemented, gin.H{"error": msg})
		return
	}
	if !h.workspaceWritable(c, run) {
		c.JSON(http.StatusConflict, gin.H{"error": "当前运行状态不允许操作工作区终端"})
		return
	}
	id := c.Query("id")
	if id == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "terminal id is required"})
		return
	}
	scope := terminalScope(run.ID, user)
	userLogin := ""
	if u, ok := h.requestUser(c.Request, true); ok && u != nil {
		userLogin = u.LoginName
	}
	// Attach first so the PTY's 15s poll timer is stopped before its next tick.
	// Detach on every failure path: an attached stream that never pumps input
	// would otherwise keep the shell alive without an owner.
	notify, done, replaced, detach, ok := h.terminals.AttachStream(scope, id)
	if !ok {
		c.JSON(http.StatusConflict, gin.H{"error": "终端已关闭或无权访问"})
		return
	}
	ws, err := terminalStreamUpgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		detach()
		return
	}
	defer ws.Close()
	now := time.Now()
	s := &workspaceTerminalStreamState{
		h: h, ws: ws, runID: run.ID, user: user, userLogin: userLogin, id: id, scope: scope,
		mainBot:      mainBotWorkspaceRun(c.Request.Context()) == run.ID,
		lastActivity: now,
		lastTouch:    now.Add(-terminalStreamTouchEvery),
		accountCheck: terminalStreamAccountCheck,
		idleTimeout:  terminalStreamIdleTimeout,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.input(ctx, cancel, replaced)
	go s.ping(ctx, cancel)
	go s.watchAccess(ctx, cancel)
	s.output(ctx, cancel, notify, done, replaced, detach)
}

func (s *workspaceTerminalStreamState) input(ctx context.Context, cancel context.CancelFunc, replaced <-chan struct{}) {
	defer cancel()
	s.ws.SetReadLimit(terminalStreamReadLimit)
	_ = s.ws.SetReadDeadline(time.Now().Add(terminalStreamPongWait))
	s.ws.SetPongHandler(func(string) error {
		return s.ws.SetReadDeadline(time.Now().Add(terminalStreamPongWait))
	})
	for {
		kind, raw, err := s.ws.ReadMessage()
		if err != nil {
			return
		}
		_ = s.ws.SetReadDeadline(time.Now().Add(terminalStreamPongWait))
		if kind != websocket.TextMessage {
			continue
		}
		var message terminalStreamMessage
		if json.Unmarshal(raw, &message) != nil {
			continue
		}
		data := []byte(message.Data)
		if message.Encoding == "base64" {
			decoded, decodeErr := base64.StdEncoding.DecodeString(message.Data)
			if decodeErr != nil {
				continue
			}
			data = decoded
		}
		switch message.Type {
		case "input":
			if len(data) > terminalStreamInputLimit {
				continue
			}
			if !s.writable() {
				_ = s.send(terminalStreamMessage{Type: "error", Error: "当前运行状态已不允许终端输入"})
				return
			}
			if channelClosed(replaced) {
				s.notifyReplaced()
				return
			}
			if _, err := s.h.terminals.HandleSandbox(ctx, nil, s.scope, domain.WorkspaceTerminalRequest{Operation: "input", ID: s.id, Data: string(data)}, nil); err != nil {
				_ = s.send(terminalStreamMessage{Type: "error", Error: err.Error()})
				return
			}
			s.recordActivity()
			s.touch()
			if s.h.engine != nil {
				s.changedOnce.Do(func() {
					s.h.engine.AppendRunEvent(s.runID, "workspace.changed", "工作区终端收到输入，之前的检查仅供历史参考")
				})
			}
		case "resize":
			if !s.writable() {
				_ = s.send(terminalStreamMessage{Type: "error", Error: "当前运行状态已不允许终端操作"})
				return
			}
			if channelClosed(replaced) {
				s.notifyReplaced()
				return
			}
			if _, err := s.h.terminals.HandleSandbox(ctx, nil, s.scope, domain.WorkspaceTerminalRequest{Operation: "resize", ID: s.id, Cols: message.Cols, Rows: message.Rows}, nil); err != nil {
				_ = s.send(terminalStreamMessage{Type: "error", Error: err.Error()})
				return
			}
		case "close":
			// An explicit close destroys the PTY instead of leaving it in the
			// detach grace window. A replaced stream must never close the PTY
			// that now belongs to the newer connection.
			if channelClosed(replaced) {
				s.notifyReplaced()
				return
			}
			_, _ = s.h.terminals.HandleSandbox(ctx, nil, s.scope, domain.WorkspaceTerminalRequest{Operation: "close", ID: s.id}, nil)
			return
		}
	}
}

func (s *workspaceTerminalStreamState) output(ctx context.Context, cancel context.CancelFunc, notify <-chan struct{}, done <-chan struct{}, replaced <-chan struct{}, detach func()) {
	defer cancel()
	defer detach()
	for {
		if channelClosed(replaced) {
			s.notifyReplaced()
			return
		}
		result, err := s.h.terminals.HandleSandbox(ctx, nil, s.scope, domain.WorkspaceTerminalRequest{Operation: "read", ID: s.id}, nil)
		if err != nil {
			_ = s.send(terminalStreamMessage{Type: "error", Error: err.Error()})
			return
		}
		if len(result.Data) > 0 {
			if writeErr := s.send(terminalStreamMessage{Type: "data", Data: base64.StdEncoding.EncodeToString(result.Data)}); writeErr != nil {
				return
			}
			s.recordActivity()
			s.touch()
		}
		if result.Exited {
			_ = s.send(terminalStreamMessage{Type: "exit"})
			return
		}
		select {
		case <-ctx.Done():
			if channelClosed(replaced) {
				s.notifyReplaced()
			}
			return
		case <-replaced:
			s.notifyReplaced()
			cancel()
			return
		case <-done:
			// The process ended: its last output burst can still be buffered, so
			// drain once more before telling the client the shell is gone.
			if channelClosed(replaced) {
				s.notifyReplaced()
				return
			}
			if final, readErr := s.h.terminals.HandleSandbox(ctx, nil, s.scope, domain.WorkspaceTerminalRequest{Operation: "read", ID: s.id}, nil); readErr == nil && len(final.Data) > 0 {
				if writeErr := s.send(terminalStreamMessage{Type: "data", Data: base64.StdEncoding.EncodeToString(final.Data)}); writeErr != nil {
					return
				}
			}
			_ = s.send(terminalStreamMessage{Type: "exit"})
			return
		case <-notify:
		}
	}
}

func (s *workspaceTerminalStreamState) ping(ctx context.Context, cancel context.CancelFunc) {
	ticker := time.NewTicker(terminalStreamPing)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.writeMu.Lock()
			err := s.ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(terminalStreamWriteWait))
			s.writeMu.Unlock()
			if err != nil {
				cancel()
				return
			}
		}
	}
}

func (s *workspaceTerminalStreamState) watchAccess(ctx context.Context, cancel context.CancelFunc) {
	interval := s.accountCheck
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if s.userLogin != "" && s.h.loginDisabled(s.userLogin) {
			_ = s.send(terminalStreamMessage{Type: "error", Error: accountDisabledMessage})
			cancel()
			return
		}
		current, ok := s.h.repo.RunState(s.runID)
		if !ok {
			_ = s.send(terminalStreamMessage{Type: "error", Error: "运行不存在"})
			cancel()
			return
		}
		if !s.mainBot && !s.h.workspaceEditAllowedForUser(current, s.user, s.userLogin) {
			_ = s.send(terminalStreamMessage{Type: "error", Error: "无权编辑该任务工作区"})
			cancel()
			return
		}
		if !s.runWritable(current) {
			_ = s.send(terminalStreamMessage{Type: "error", Error: "当前运行状态已不允许终端操作"})
			cancel()
			return
		}
		if s.idleTimeout > 0 && time.Since(s.lastActive()) >= s.idleTimeout {
			_ = s.send(terminalStreamMessage{Type: "error", Error: "终端长时间无操作，连接已断开"})
			cancel()
			return
		}
	}
}

func (s *workspaceTerminalStreamState) recordActivity() {
	s.activityMu.Lock()
	s.lastActivity = time.Now()
	s.activityMu.Unlock()
}

func (s *workspaceTerminalStreamState) lastActive() time.Time {
	s.activityMu.Lock()
	defer s.activityMu.Unlock()
	return s.lastActivity
}

// writable checks both the live run state and the user's current account/project access.
func (s *workspaceTerminalStreamState) writable() bool {
	if s.userLogin != "" && s.h.loginDisabled(s.userLogin) {
		return false
	}
	current, ok := s.h.repo.RunState(s.runID)
	if !ok {
		return false
	}
	if !s.mainBot && !s.h.workspaceEditAllowedForUser(current, s.user, s.userLogin) {
		return false
	}
	return s.runWritable(current)
}

func (s *workspaceTerminalStreamState) runWritable(current domain.Run) bool {
	if s.mainBot {
		return current.LiveWorkspace() || (current.Status == "waiting" && current.PauseRequested && !current.CancelRequested) || domain.TerminalRunStatus(current.Status)
	}
	return current.HumanEditable()
}

func (s *workspaceTerminalStreamState) touch() {
	s.touchMu.Lock()
	defer s.touchMu.Unlock()
	if time.Since(s.lastTouch) < terminalStreamTouchEvery {
		return
	}
	s.lastTouch = time.Now()
	_ = s.h.repo.TouchWorkspaceUse(s.runID, time.Now().UTC())
}

func (s *workspaceTerminalStreamState) send(message terminalStreamMessage) error {
	raw, err := json.Marshal(message)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = s.ws.SetWriteDeadline(time.Now().Add(terminalStreamWriteWait))
	return s.ws.WriteMessage(websocket.TextMessage, raw)
}

func (s *workspaceTerminalStreamState) notifyReplaced() {
	s.replacedOnce.Do(func() {
		_ = s.send(terminalStreamMessage{Type: "error", Code: "replaced", Error: "终端已在其他窗口连接"})
	})
}

func terminalScope(runID string, user int64) string {
	return runID + ":" + strconv.FormatInt(user, 10)
}

// channelClosed reports whether ch is already closed without blocking.
func channelClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
