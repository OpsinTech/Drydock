package httpapi

import (
	"agentflow/internal/domain"
	"agentflow/internal/engine"
	"agentflow/internal/gitwork"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
	"context"
	"errors"
	"fmt"
	"github.com/gin-gonic/gin"
	"net/http"
	"os"
	"strings"
	"time"
)

func (h *runsHandlers) workspaceEditActor(c *gin.Context) (domain.Run, int64, bool) {
	run, ok := h.repo.RunState(c.Param("id"))
	if !ok {
		c.JSON(404, gin.H{"error": "运行不存在"})
		return run, 0, false
	}
	userID, status, message := h.workspaceEditAccess(c.Request, run)
	if status != 0 {
		c.JSON(status, gin.H{"error": message})
		return run, 0, false
	}
	return run, userID, true
}

// workspaceOwnerAccess is the permission to operate on the owning run's
// workspace, including restoring its snapshot. Editing also needs the
// coordination checks in workspaceEditAccess.
func (h *runsHandlers) workspaceOwnerAccess(r *http.Request, run domain.Run) (int64, int, string) {
	user, ok := h.requestUser(r, true)
	if !ok {
		return 0, http.StatusUnauthorized, "请先登录"
	}
	// Conversation tools inherit project access from their authenticated entry
	// point; the separate task-panel editor policy does not apply to them.
	if run.ID == "" || (mainBotWorkspaceRun(r.Context()) != run.ID && !h.workspaceEditAllowed(r, run, user.ID)) {
		return 0, http.StatusForbidden, "无权编辑该任务工作区"
	}
	if engine.WorkspaceRunID(run) != run.ID {
		return 0, http.StatusConflict, "子 LOOP 的共享工作区仅支持浏览"
	}
	return user.ID, 0, ""
}

func (h *runsHandlers) workspaceEditAccess(r *http.Request, run domain.Run) (int64, int, string) {
	userID, status, message := h.workspaceOwnerAccess(r, run)
	if status != 0 {
		return userID, status, message
	}
	// Parent/child workspace writes need a coordinated lease.
	for _, node := range run.Nodes {
		if node != nil && node.ChildRunID != "" {
			return 0, http.StatusConflict, "父子 LOOP 的共享工作区仅支持浏览"
		}
	}
	return userID, 0, ""
}

const unsupportedRunnerEditMessage = "当前执行端暂不支持该文件操作，请在终端中操作"

func (h *runsHandlers) workspaceMkdir(c *gin.Context) {
	run, user, ok := h.workspaceEditActor(c)
	if !ok {
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if !decode(c, &req) {
		return
	}
	h.workspaceEditOperation(c, run, user, func(root string) error {
		return runtime.CreateWorkspaceDir(root, req.Path)
	})
}

func (h *runsHandlers) workspaceDelete(c *gin.Context) {
	run, user, ok := h.workspaceEditActor(c)
	if !ok {
		return
	}
	var req struct {
		Path      string `json:"path"`
		Recursive bool   `json:"recursive"`
	}
	if raw := strings.TrimSpace(c.Query("path")); raw != "" {
		req.Path = raw
		req.Recursive = c.Query("recursive") == "1" || strings.EqualFold(c.Query("recursive"), "true")
	} else if !decodeOptional(c, &req) {
		return
	}
	h.workspaceEditOperation(c, run, user, func(root string) error {
		return runtime.DeleteWorkspacePath(root, req.Path, req.Recursive)
	})
}

func (h *runsHandlers) workspaceRename(c *gin.Context) {
	run, user, ok := h.workspaceEditActor(c)
	if !ok {
		return
	}
	var req struct {
		From      string `json:"from"`
		To        string `json:"to"`
		OldPath   string `json:"oldPath"`
		NewPath   string `json:"newPath"`
		Overwrite bool   `json:"overwrite"`
	}
	if !decode(c, &req) {
		return
	}
	oldPath, newPath := req.From, req.To
	if oldPath == "" {
		oldPath = req.OldPath
	}
	if newPath == "" {
		newPath = req.NewPath
	}
	h.workspaceEditOperation(c, run, user, func(root string) error {
		return runtime.RenameWorkspacePath(root, oldPath, newPath, req.Overwrite)
	})
}

func (h *runsHandlers) runnerTransport() engine.RunnerRequestFunc {
	if h.runnerControls == nil {
		return engine.UnavailableRunnerTransport
	}
	return h.runnerControls.requestWorkspace
}

func (h *runsHandlers) workspaceEditOperation(c *gin.Context, run domain.Run, user int64, edit func(string) error) {
	if h.engine.RuntimeFor(run).Kind() == engine.WorkspaceRuntimeRunner {
		c.JSON(http.StatusConflict, gin.H{"error": unsupportedRunnerEditMessage})
		return
	}
	release := h.acquireWorkspaceFileSlot(c, run.ID)
	if release == nil {
		return
	}
	defer release()
	err := h.withPreparedWorkspaceWriter(c, run.ID, user, func(prepared domain.Run) error {
		rt := h.engine.RuntimeFor(prepared)
		if rt.Kind() == engine.WorkspaceRuntimeRunner {
			return errors.New(unsupportedRunnerEditMessage)
		}
		if !rt.SupportsDirectHostFS() {
			if _, reason := h.engine.LocalRunWorkspace(prepared); reason != "" {
				return errors.New(reason)
			}
			return errors.New(unsupportedRunnerEditMessage)
		}
		return nil
	}, func(locked domain.Run) error {
		root, reason := h.engine.LocalRunWorkspace(locked)
		if reason != "" {
			return fmt.Errorf("%s", reason)
		}
		return edit(root)
	})
	if err != nil {
		status := http.StatusConflict
		if errors.Is(err, os.ErrNotExist) {
			status = http.StatusNotFound
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	if h.engine != nil {
		h.engine.AppendRunEvent(run.ID, "workspace.changed", "工作区文件已修改，之前的检查仅供历史参考")
	}
	c.JSON(200, gin.H{"ok": true})
}

func (h *runsHandlers) workspaceTakeover(c *gin.Context) {
	run, user, ok := h.workspaceEditActor(c)
	if !ok {
		return
	}
	// Kept for older clients. People edit at any time, so this pauses nothing.
	if err := h.repo.AcquireWorkspaceEditor(run.ID, user); err != nil {
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"editorId": user, "expiresAt": time.Now().UTC().Add(15 * time.Minute)})
}
func (h *runsHandlers) workspaceRelease(c *gin.Context) {
	run, user, ok := h.workspaceEditActor(c)
	if !ok {
		return
	}
	if err := h.repo.ReleaseWorkspaceEditor(run.ID, user, func(locked domain.Run) error { return h.closeWorkspaceTerminals(c.Request.Context(), locked, user) }); err != nil {
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"ok": true})
}
func (h *runsHandlers) workspaceWrite(c *gin.Context) {
	run, user, ok := h.workspaceEditActor(c)
	if !ok {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 2<<20)
	var req struct {
		Path        string `json:"path"`
		Content     string `json:"content"`
		ExpectedSHA string `json:"expectedSha256"`
	}
	if !decode(c, &req) {
		return
	}
	var sha string
	rt := h.engine.RuntimeForWithTransport(run, h.runnerTransport())
	if rt.Kind() != engine.WorkspaceRuntimeRunner {
		release := h.acquireWorkspaceFileSlot(c, run.ID)
		if release == nil {
			return
		}
		defer release()
	}
	err := h.withPreparedWorkspaceWriter(c, run.ID, user, func(prepared domain.Run) error {
		rt = h.engine.RuntimeForWithTransport(prepared, h.runnerTransport())
		return nil
	}, func(locked domain.Run) error {
		var err error
		sha, err = rt.WriteFile(c.Request.Context(), engine.WorkspaceWriteCall{
			LockedRun:       locked,
			RunnerRunID:     runnerWorkspaceRunID(locked),
			WorkspaceLayout: locked.ExecutionContext.RunnerWorkspaceLayout,
			RunKind:         mainBotWorkspaceMode(c, locked),
			ConcurrentEdit:  humanWorkspaceEdit(c, locked),
			UserID:          user,
			Path:            req.Path,
			Content:         req.Content,
			ExpectedSHA:     req.ExpectedSHA,
		})
		return err
	})
	if err != nil {
		status := http.StatusConflict
		if errors.Is(err, os.ErrNotExist) {
			status = http.StatusNotFound
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	if h.engine != nil {
		h.engine.AppendRunEvent(run.ID, "workspace.changed", "工作区文件已修改，之前的检查仅供历史参考")
	}
	c.JSON(200, gin.H{"sha256": sha})
}

// workspaceEditAllowed reports whether userID may edit run's task workspace
// from the task panel: platform admins, the project owner, anyone on an
// unowned project without members, and non-viewer project members.
func (h *runsHandlers) workspaceEditAllowed(r *http.Request, run domain.Run, userID int64) bool {
	login := ""
	if user, ok := h.requestUser(r, true); ok && user != nil {
		login = user.LoginName
	}
	return h.workspaceEditAllowedForUser(run, userID, login)
}

func (h *runsHandlers) workspaceEditAllowedForUser(run domain.Run, userID int64, login string) bool {
	if run.IsPersonalWorkspace() {
		return userID > 0 && userID == run.ExecutionContext.ResponsibleUserID
	}
	if h.isPlatformAdminLogin(login) {
		return true
	}
	projectID := ""
	if issue, ok := h.repo.Issue(run.ExecutionContext.IssueID); ok {
		projectID = issue.ProjectID
	}
	projectID = domain.RunProjectID(run, projectID)
	if projectID == "" && run.ID != "" {
		projectID, _ = h.repo.RunWorkflowProjectID(run.ID)
	}
	if projectID == "" {
		return userID > 0 && userID == run.ExecutionContext.ResponsibleUserID
	}
	project, ok := h.repo.Project(projectID)
	if !ok {
		return false
	}
	if project.OwnerID == userID || project.OwnerID == 0 && len(project.Members) == 0 {
		return true
	}
	for _, member := range project.Members {
		if member.UserID == userID && !strings.EqualFold(member.Role, "viewer") {
			return true
		}
	}
	return false
}

func (h *runsHandlers) workspaceWritable(c *gin.Context, run domain.Run) bool {
	// Read-only probe: never write HTTP errors here (browse handlers still return the payload).
	if _, status, _ := h.workspaceEditAccess(c.Request, run); status != 0 {
		return false
	}
	if mainBotWorkspaceRun(c.Request.Context()) == run.ID {
		return run.LiveWorkspace() || (run.Status == "waiting" && run.PauseRequested && !run.CancelRequested) || domain.TerminalRunStatus(run.Status)
	}
	return run.HumanEditable()
}

func (h *runsHandlers) workspaceTerminal(c *gin.Context) {
	run, user, ok := h.workspaceEditActor(c)
	if !ok {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	var req domain.WorkspaceTerminalRequest
	if !decode(c, &req) {
		return
	}
	var result any
	launch := func() error {
		var rt engine.WorkspaceRuntime
		var trustedRequest domain.RunnerWorkspaceRequest
		var credentials runtime.TerminalGitCredentials
		var preparedRun domain.Run
		callCtx := c.Request.Context()
		beforeLock := func(prepared domain.Run) error {
			preparedRun = prepared
			rt = h.engine.RuntimeForWithTransport(prepared, h.runnerTransport())
			if rt.Remote() {
				var err error
				trustedRequest, err = h.engine.TrustedWorkspaceRequest(prepared.ID, domain.RunnerWorkspaceRequest{RunID: prepared.ID, Operation: domain.RunnerWorkspaceOperationTerminal, Terminal: &req, TerminalOwner: user})
				if err != nil {
					return err
				}
			}
			if req.Operation == "open" {
				if !rt.Remote() {
					credentials = h.engine.WorkspaceTerminalGitCredentials(callCtx, prepared, user)
				}
				var preparationKeys map[string]string
				if trustedRequest.PreparationInvocation != nil {
					preparationKeys = trustedRequest.PreparationInvocation.GitSSHKeys
				}
				callCtx = gitwork.WithSSHKnownHostsLookup(callCtx, h.repo.PlatformSSHKnownHosts)
				callCtx = gitwork.SnapshotSSHKnownHostsLookup(callCtx, credentials.SSHKeys, trustedRequest.TerminalGitSSHKeys, preparationKeys)
			}
			return nil
		}
		return h.withPreparedWorkspaceWriter(c, run.ID, user, beforeLock, func(locked domain.Run) error {
			req.ExpiresAt = locked.WorkspaceEditUntil
			trustedRequest.RunID = runnerWorkspaceRunID(locked)
			trustedRequest.RunStatus = locked.Status
			trustedRequest.WorkspaceLayout = locked.ExecutionContext.RunnerWorkspaceLayout
			trustedRequest.RunKind = mainBotWorkspaceMode(c, locked)
			trustedRequest.ConcurrentEdit = humanWorkspaceEdit(c, locked)
			reply, err := rt.Terminal(callCtx, engine.WorkspaceTerminalCall{
				Run:            preparedRun,
				LockedRun:      locked,
				UserID:         user,
				Pool:           &h.terminals,
				Scope:          fmt.Sprintf("%s:%d", run.ID, user),
				Request:        req,
				TrustedRequest: trustedRequest,
				Credentials:    credentials,
				RemoteCtx:      c.Request.Context(),
			})
			if err != nil {
				return err
			}
			if reply.Local != nil {
				result = *reply.Local
			} else {
				result = reply.Raw
			}
			return nil
		})
	}
	var err error
	if req.Operation == "open" {
		err = h.withPreparedWorkspace(c, run.ID, func(runtime.WorkspacePreparationStatus) error { return launch() })
	} else {
		err = launch()
	}
	if err != nil {
		body := gin.H{"error": err.Error()}
		if errors.Is(err, repo.ErrWorkspaceInUse) {
			// The lease was refused before touching the PTY. Retrying this
			// specific response cannot duplicate input or create a second shell.
			body["code"] = "workspace_busy"
		}
		c.JSON(409, body)
		return
	}
	if h.engine != nil && req.Operation == "input" && req.Data != "" {
		h.engine.AppendRunEvent(run.ID, "workspace.changed", "工作区终端收到输入，之前的检查仅供历史参考")
	}
	c.JSON(200, result)
}
func (h *runsHandlers) closeWorkspaceTerminals(ctx context.Context, run domain.Run, user int64) error {
	return h.engine.RuntimeForWithTransport(run, h.runnerTransport()).CloseTerminals(ctx, run, runnerWorkspaceRunID(run), user, &h.terminals)
}

func (h *runsHandlers) withWorkspaceWriter(c *gin.Context, runID string, user int64, fn func(domain.Run) error) error {
	return h.withPreparedWorkspaceWriter(c, runID, user, nil, fn)
}

func (h *runsHandlers) withPreparedWorkspaceWriter(c *gin.Context, runID string, user int64, beforeLock func(domain.Run) error, fn func(domain.Run) error) error {
	ctx := c.Request.Context()
	token := engine.ConversationWorkspaceToken(ctx, runID)
	if h.engine != nil && token == "" {
		var err error
		token, err = h.engine.BeginConversationWorkspaceUse(runID)
		if err != nil {
			return err
		}
		defer func() {
			saveCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer stop()
			_ = h.engine.EndConversationWorkspaceUse(saveCtx, runID, token)
		}()
	}
	if h.engine != nil {
		if _, err := h.engine.PrepareConversationWorkspace(ctx, runID, token); err != nil {
			return err
		}
	}
	prepared, ok := h.repo.RunState(runID)
	if !ok {
		return fmt.Errorf("运行不存在")
	}
	if beforeLock != nil {
		if err := beforeLock(prepared); err != nil {
			return err
		}
	}
	if h.engine != nil && !h.engine.RuntimeForWithTransport(prepared, h.runnerTransport()).SupportsDirectHostFS() {
		checked, err := h.repo.CheckWorkspaceWriter(runID, user, mainBotWorkspaceRun(ctx) == runID)
		if err != nil {
			return err
		}
		return fn(checked)
	}
	if mainBotWorkspaceRun(ctx) == runID {
		return h.repo.WithMainBotWorkspace(runID, user, fn)
	}
	return h.repo.WithWorkspaceEditor(runID, user, fn)
}

// humanWorkspaceEdit marks IDE requests on runs that may still have agents
// running, which the runner serves beside those tasks (sharing their gate)
// instead of waiting for their fence. Finished runs keep the exclusive fence.
func humanWorkspaceEdit(c *gin.Context, run domain.Run) bool {
	return mainBotWorkspaceRun(c.Request.Context()) != run.ID && run.HumanEditable() && !domain.TerminalRunStatus(run.Status)
}

// mainBotWorkspaceMode tells the runner to apply the live-workspace rule to
// Main Bot (no LOOP fence on its conversation workspace).
func mainBotWorkspaceMode(c *gin.Context, run domain.Run) string {
	if mainBotWorkspaceRun(c.Request.Context()) == run.ID {
		return run.Kind
	}
	return ""
}
