package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/engine"

	"github.com/gin-gonic/gin"
)

// browserHandlers serves the task panel view of a run's agent browser. The
// browser lives with the run workspace: this process, a sibling worker, or a
// CLI runner reached over its control socket.
type browserHandlers struct {
	*deps
	runnerControls *runnerControlHub

	touchMu sync.Mutex
	touched map[string]time.Time
}

var browserReadOperations = map[string]bool{"": true, "status": true, "frame": true}

// The panel polls frames for as long as it is open, so only operating the
// browser counts as workspace use; a forgotten tab must not pin the sandbox.
const browserTouchInterval = time.Minute

func (h *browserHandlers) browser(c *gin.Context) {
	run, ok := h.repo.RunState(c.Param("id"))
	if !ok {
		c.JSON(404, gin.H{"error": "运行不存在"})
		return
	}
	user, ok := h.requestUser(c.Request, true)
	if !ok {
		c.JSON(401, gin.H{"error": "请先登录"})
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 256<<10)
	var req domain.BrowserRequest
	if !decode(c, &req) {
		return
	}
	readOnly := browserReadOperations[req.Operation] && !req.Ensure
	if !readOnly && !h.canControl(c.Request, run, user.ID) {
		c.JSON(403, gin.H{"error": "无权操作该任务的浏览器"})
		return
	}
	if readOnly && (run.IsPersonalWorkspace() || authRequired()) && !h.canView(c.Request, run, user.ID) {
		c.JSON(403, gin.H{"error": "无权查看该任务的浏览器"})
		return
	}
	if !readOnly {
		h.touchWorkspace(run.ID)
	}
	payload, opErr := h.dispatch(c.Request.Context(), run, req)
	if opErr != "" {
		c.JSON(409, gin.H{"error": opErr, "state": payload})
		return
	}
	c.Data(200, "application/json; charset=utf-8", payload)
}

func browserRequestTimeout(req domain.BrowserRequest) time.Duration {
	if req.Ensure {
		// The first browser of a host may still need its sidecar image built.
		return 4 * time.Minute
	}
	if req.Operation == "http" || req.Operation == "file" {
		// A dev server compiles a route on its first request.
		return devServerTimeout
	}
	return 15 * time.Second
}

func (h *browserHandlers) runnerTransport() engine.RunnerRequestFunc {
	if h.runnerControls == nil {
		return engine.UnavailableRunnerTransport
	}
	return h.runnerControls.requestWorkspace
}

// dispatch reaches the browser wherever the run's workspace lives and returns
// its state JSON plus the operation error, if any.
func (h *browserHandlers) dispatch(ctx context.Context, run domain.Run, req domain.BrowserRequest) (json.RawMessage, string) {
	ctx, cancel := context.WithTimeout(ctx, browserRequestTimeout(req))
	defer cancel()
	response, err := h.engine.RuntimeForWithTransport(run, h.runnerTransport()).Browser(ctx, run, &req)
	if response.Code == runnerPreviewBusyCode {
		return browserReason(response.Error), response.Error
	}
	if err != nil {
		return browserReason("浏览器所在执行端不可达：" + err.Error()), ""
	}
	if len(response.Payload) == 0 {
		reason := strings.TrimSpace(response.Error)
		if reason == "" || strings.Contains(reason, "unsupported operation") || strings.Contains(reason, "not a directory") {
			reason = "执行端版本过旧，暂不支持 Agent 浏览器"
		}
		return browserReason(reason), ""
	}
	return response.Payload, response.Error
}

func browserReason(reason string) json.RawMessage {
	raw, _ := json.Marshal(domain.BrowserState{Reason: reason})
	return raw
}

func (h *browserHandlers) touchWorkspace(runID string) {
	now := time.Now().UTC()
	h.touchMu.Lock()
	if h.touched == nil {
		h.touched = map[string]time.Time{}
	}
	if now.Sub(h.touched[runID]) < browserTouchInterval {
		h.touchMu.Unlock()
		return
	}
	for id, at := range h.touched {
		if now.Sub(at) >= browserTouchInterval {
			delete(h.touched, id)
		}
	}
	h.touched[runID] = now
	h.touchMu.Unlock()
	_ = h.repo.TouchWorkspaceUse(runID, now)
}

func (h *browserHandlers) canControl(r *http.Request, run domain.Run, userID int64) bool {
	if run.IsPersonalWorkspace() {
		return userID > 0 && userID == run.ExecutionContext.ResponsibleUserID
	}
	if mainBotWorkspaceRun(r.Context()) == run.ID {
		return true
	}
	if h.isPlatformAdmin(r) {
		return true
	}
	return h.workspaceControlAllowed(run, userID)
}

func (h *browserHandlers) canView(r *http.Request, run domain.Run, userID int64) bool {
	if run.IsPersonalWorkspace() {
		return userID > 0 && userID == run.ExecutionContext.ResponsibleUserID
	}
	if mainBotWorkspaceRun(r.Context()) == run.ID {
		return true
	}
	if h.isPlatformAdmin(r) {
		return true
	}
	return h.workspaceViewAllowed(run, userID)
}

// workspaceControlAllowed applies the same project-resolution and owner
// fallback rules as runWriteGuard for a non-personal workspace. It is safe to
// call without a request so long-lived streams can re-verify access.
func (h *browserHandlers) workspaceControlAllowed(run domain.Run, userID int64) bool {
	if run.IsPersonalWorkspace() {
		return userID > 0 && userID == run.ExecutionContext.ResponsibleUserID
	}
	_, projectID := h.runProjectID(run)
	if projectID == "" {
		return userID > 0 && userID == run.ExecutionContext.ResponsibleUserID
	}
	project, ok := h.repo.Project(projectID)
	if !ok {
		return userID > 0 && userID == run.ExecutionContext.ResponsibleUserID
	}
	if project.OwnerID == userID || (project.OwnerID == 0 && len(project.Members) == 0) {
		return true
	}
	for _, member := range project.Members {
		if member.UserID == userID && !strings.EqualFold(member.Role, "viewer") {
			return true
		}
	}
	return false
}

// workspaceViewAllowed reports whether userID may read the run's browser and
// workspace previews: same project-resolution and owner fallback as
// workspaceControlAllowed, except any project member (including viewers) is
// allowed.
func (h *browserHandlers) workspaceViewAllowed(run domain.Run, userID int64) bool {
	if run.IsPersonalWorkspace() {
		return userID > 0 && userID == run.ExecutionContext.ResponsibleUserID
	}
	_, projectID := h.runProjectID(run)
	if projectID == "" {
		return userID > 0 && userID == run.ExecutionContext.ResponsibleUserID
	}
	project, ok := h.repo.Project(projectID)
	if !ok {
		return userID > 0 && userID == run.ExecutionContext.ResponsibleUserID
	}
	if project.OwnerID == userID || (project.OwnerID == 0 && len(project.Members) == 0) {
		return true
	}
	for _, member := range project.Members {
		if member.UserID == userID {
			return true
		}
	}
	return false
}

// runProjectID resolves the project for a run using the execution context, a
// linked issue, or the frozen workflow association. The bool is true when any
// project association exists on the run.
func (h *browserHandlers) runProjectID(run domain.Run) (present bool, projectID string) {
	issueProject := ""
	if issue, ok := h.repo.Issue(run.ExecutionContext.IssueID); ok {
		issueProject = issue.ProjectID
	}
	projectID = domain.RunProjectID(run, issueProject)
	present = projectID != ""
	if projectID == "" && run.ID != "" {
		projectID, _ = h.repo.RunWorkflowProjectID(run.ID)
		present = projectID != ""
	}
	return present, projectID
}
