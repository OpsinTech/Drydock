package httpapi

import (
	"agentflow/internal/domain"
	"github.com/gin-gonic/gin"
	"net/http"
)

func (h *runsHandlers) projectRunUser(c *gin.Context, project string) (int64, bool) {
	u, ok := h.requestUser(c.Request, true)
	if !ok {
		c.JSON(401, gin.H{"error": "请先登录"})
		return 0, false
	}
	access := assistantHandlers{deps: h.deps}
	if project == "" || !access.workbenchProjectAllowed(c, project, u.ID) {
		c.JSON(403, gin.H{"error": "无权访问任务项目"})
		return 0, false
	}
	return u.ID, true
}

// runReadUser authorizes read/browse access to a run's workspace, including
// project-less personal workspaces owned by the signed-in user.
func (h *runsHandlers) runReadUser(c *gin.Context, run domain.Run) (int64, bool) {
	u, ok := h.requestUser(c.Request, true)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "请先登录"})
		return 0, false
	}
	if run.IsPersonalWorkspace() {
		if u.ID <= 0 || u.ID != run.ExecutionContext.ResponsibleUserID {
			c.JSON(http.StatusForbidden, gin.H{"error": "无权访问个人工作区"})
			return 0, false
		}
		return u.ID, true
	}
	issueProject := ""
	if issue, found := h.repo.Issue(run.ExecutionContext.IssueID); found {
		issueProject = issue.ProjectID
	}
	projectID := domain.RunProjectID(run, issueProject)
	if projectID == "" {
		if !authRequired() || h.isPlatformAdmin(c.Request) {
			return u.ID, true
		}
		if u.ID > 0 && u.ID == run.ExecutionContext.ResponsibleUserID {
			return u.ID, true
		}
		c.JSON(http.StatusForbidden, gin.H{"error": "无权访问任务项目"})
		return 0, false
	}
	access := assistantHandlers{deps: h.deps}
	if !access.workbenchProjectAllowed(c, projectID, u.ID) {
		c.JSON(http.StatusForbidden, gin.H{"error": "无权访问任务项目"})
		return 0, false
	}
	return u.ID, true
}
