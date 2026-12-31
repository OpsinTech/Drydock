package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/engine"
	"agentflow/internal/gitwork"
	"agentflow/internal/runtime"

	"github.com/gin-gonic/gin"
)

// runnerWorkspaceRunID names the runner directory holding run's checkout: a
// child LOOP on the shared layout works in the checkout of its parent chain.
func runnerWorkspaceRunID(run domain.Run) string {
	if run.ExecutionContext.RunnerWorkspaceLayout == domain.RunnerWorkspaceLayoutShared {
		return engine.WorkspaceRunID(run)
	}
	return run.ID
}

// workspaceOwner resolves the checkout lifecycle separately from the run whose
// history is being viewed. A legacy per-node Runner checkout belongs to its own run.
func (h *runsHandlers) workspaceOwner(run domain.Run) (domain.Run, bool) {
	id := engine.WorkspaceRunID(run)
	if id == run.ID || (runnerWorkspaceRunID(run) == run.ID && h.engine.RunExecutionRunner(run) != "") {
		return run, true
	}
	owner, err := h.repo.RunHeader(id)
	if err != nil || owner.ID == "" || owner.IsPersonalWorkspace() ||
		owner.ExecutionContext.ProjectID != run.ExecutionContext.ProjectID || engine.WorkspaceRunID(owner) != owner.ID {
		return domain.Run{}, false
	}
	return owner, true
}

const (
	workspaceTreeLimit = 50000
	workspaceFileLimit = 1024 * 1024
)

type workspaceChange struct {
	Path       string `json:"path"`
	Repository string `json:"repository,omitempty"`
	Index      string `json:"index"`
	Worktree   string `json:"worktree"`
}

// workspaceRepositoryDetail describes a run repository for the 「改动」view.
// The workspace itself only reports repository names, so the branch pair the
// panel compares against (and links to on 工蜂) comes from the run record.
type workspaceRepositoryDetail struct {
	Name       string `json:"name"`
	CloneURL   string `json:"cloneUrl,omitempty"`
	BaseBranch string `json:"baseBranch,omitempty"`
	WorkBranch string `json:"workBranch,omitempty"`
}

type workspaceLocation struct {
	MachineName string `json:"machineName"`
	Kind        string `json:"kind"`
	HostPath    string `json:"hostPath,omitempty"`

	showHostPath bool
}

func (h *runsHandlers) nativeWorkspaceLocation(r *http.Request, run domain.Run, runnerID string) *workspaceLocation {
	if !h.engine.RunUsesNativeSandbox(run) {
		return nil
	}
	if runnerID == "" {
		return &workspaceLocation{MachineName: domain.PlatformRunnerName, Kind: "platform", showHostPath: h.isPlatformAdmin(r)}
	}
	runner, ok := h.repo.Runner(runnerID)
	if !ok {
		return &workspaceLocation{MachineName: runnerID, Kind: "runner"}
	}
	name := runner.Name
	if strings.TrimSpace(name) == "" {
		name = runner.ID
	}
	user, signedIn := h.requestUser(r, true)
	showHostPath := signedIn && runner.OwnerUserID > 0 && user.ID == runner.OwnerUserID
	if runner.OwnerUserID == 0 {
		showHostPath = h.isPlatformAdmin(r)
	}
	return &workspaceLocation{MachineName: name, Kind: "runner", showHostPath: showHostPath}
}

func workspaceRepositoryDetails(run domain.Run) []workspaceRepositoryDetail {
	repositories := run.RepositoryContexts()
	details := make([]workspaceRepositoryDetail, 0, len(repositories))
	for _, rc := range repositories {
		details = append(details, workspaceRepositoryDetail{
			Name:       rc.Name,
			CloneURL:   cloneURLWithoutCredentials(rc.CloneURL),
			BaseBranch: repositoryBaseBranchName(rc),
			WorkBranch: rc.WorkBranch,
		})
	}
	return details
}

// workspaceUnavailablePayload builds the shared 「工作区不可用」 view: the panel
// renders a read-only notice with the reason instead of a change list, so the
// fields stay in one place instead of being copied per call site.
func workspaceUnavailablePayload(run domain.Run, reason string) gin.H {
	return gin.H{
		"available": false, "readOnly": true, "reason": reason,
		"runStatus": run.Status, "repositoryDetails": workspaceRepositoryDetails(run),
	}
}

// cloneURLWithoutCredentials keeps only what the panel needs to build a 工蜂
// link: a remote configured as https://user:token@host/... must not hand the
// token to the browser.
func cloneURLWithoutCredentials(raw string) string {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if u.User != nil {
		if u.Scheme == "ssh" {
			// ssh://git@host/... names the account, never a secret.
			u.User = url.User(u.User.Username())
		} else {
			u.User = nil
		}
	}
	return u.String()
}

type workspaceEntry struct {
	Path     string    `json:"path"`
	Name     string    `json:"name"`
	Type     string    `json:"type"`
	Size     int64     `json:"size,omitempty"`
	Modified time.Time `json:"modifiedAt,omitempty"`
}

type workspaceSearchResult struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Preview string `json:"preview"`
}

type workspaceCommit struct {
	ID        string   `json:"id"`
	ParentIDs []string `json:"parentIds"`
	Message   string   `json:"message"`
	Author    string   `json:"author"`
	Timestamp int64    `json:"timestamp"`
}

type workspaceCommitFile struct {
	Path   string `json:"path"`
	Status string `json:"status"`
}

const workspaceLogLimit = 80

func (h *runsHandlers) acquireWorkspaceFileSlot(c *gin.Context, ownerID string) func() {
	release, err := h.workspaceFiles.Acquire(c.Request.Context(), ownerID)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		c.JSON(http.StatusRequestTimeout, gin.H{"error": err.Error()})
	case err != nil:
		respondWorkspaceError(c, err)
	}
	return release
}

func (h *runsHandlers) runWorkspace(c *gin.Context) {
	run, ok := h.repo.RunState(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, map[string]string{"error": "run not found"})
		return
	}
	owner, ok := h.workspaceOwner(run)
	if !ok {
		h.respondWorkspaceUnavailable(c, run, owner, http.StatusGone, "共享工作区所属运行已不可用", false)
		return
	}
	runnerID := h.engine.RunExecutionRunner(owner)
	if !owner.WorkspaceCleanedAt.IsZero() {
		if runnerID != "" && c.FullPath() == "/api/runs/:id/workspace" {
			if status, reason := h.probeRunnerWorkspace(c.Request.Context(), owner, runnerID); status != 0 {
				h.respondWorkspaceUnavailable(c, run, owner, status, reason, false)
				return
			}
		}
		h.respondWorkspaceUnavailable(c, run, owner, http.StatusGone, "工作区已回收。有保存的快照时可按需恢复，达到空闲时限后会再次回收", true)
		return
	}
	if runnerID != "" {
		h.proxyRunnerWorkspace(c, run, owner, runnerID)
		return
	}
	// In a child-first LOOP, the child may have bound the checkout before the
	// owner has run a step of its own. Use that binding until the owner has one.
	workspace := owner
	if strings.TrimSpace(workspace.WorkspaceRoot) == "" {
		workspace.WorkspaceHost, workspace.RuntimeNodeID, workspace.WorkspaceRoot = run.WorkspaceHost, run.RuntimeNodeID, run.WorkspaceRoot
	}
	root, reason := h.engine.LocalRunWorkspace(workspace)
	if reason == "" {
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			reason = "工作区尚未创建或已被清理"
		}
	}
	if reason != "" {
		h.respondWorkspaceUnavailable(c, run, owner, http.StatusConflict, reason, true)
		return
	}

	browseCtx := c.Request.Context()
	read := domain.RunnerWorkspaceRequest{Operation: workspaceBrowseOperation(c.FullPath(), c.Query("base")), Ref: c.Query("ref")}
	if read.IsFileOperation() {
		release := h.acquireWorkspaceFileSlot(c, owner.ID)
		if release == nil {
			return
		}
		defer release()
	}
	var isolatedGit, gitUnavailable bool
	if run.IsWorkspace() && len(run.RepositoryContexts()) == 0 && read.ReadsGit() {
		if discovered := gitwork.UnboundWorkspaceRepositories(root); len(discovered) > 0 {
			run.Repositories = discovered
			isolatedGit = true
			var err error
			browseCtx, err = h.engine.ConversationGitReadContext(browseCtx, workspace)
			if err == nil && read.Operation != domain.RunnerWorkspaceOperationInfo {
				// Docker can fail on first exec even after acquire succeeded.
				// File history helpers otherwise treat missing objects as empty.
				probe, cancel := context.WithTimeout(browseCtx, 5*time.Second)
				_, err = gitwork.ReadWorkspaceGit(probe, root, "--version")
				cancel()
			}
			gitUnavailable = err != nil
			if gitUnavailable && read.Operation != domain.RunnerWorkspaceOperationInfo {
				respondWorkspaceGitUnavailable(c, read.Operation, run)
				return
			}
		}
	}

	if c.FullPath() != "/api/runs/:id/workspace" {
		h.touchWorkspaceBrowse(c, owner)
	}
	switch c.FullPath() {
	case "/api/runs/:id/workspace":
		changes, warning := []workspaceChange{}, ""
		if !gitUnavailable {
			changes, warning = collectWorkspaceChanges(browseCtx, root, run)
			gitUnavailable = isolatedGit && warning != ""
		}
		payload := gin.H{
			"available": true, "readOnly": !h.workspaceWritable(c, run), "runStatus": run.Status, "pauseRequested": run.PauseRequested,
			"changes": changes, "repositories": collectWorkspaceGitRepositories(root, run), "warning": warning,
			"repositoryDetails": workspaceRepositoryDetails(run),
		}
		if gitUnavailable {
			payload["gitUnavailable"] = true
			payload["warning"] = workspaceGitUnavailableWarning
		}
		if location := h.nativeWorkspaceLocation(c.Request, run, ""); location != nil {
			if location.showHostPath {
				location.HostPath, _ = filepath.Abs(root)
			}
			payload["location"] = location
		}
		h.workspaceLifecycleInfo(c, owner, payload, true)
		c.JSON(http.StatusOK, payload)
	case "/api/runs/:id/workspace/tree":
		entries, truncated, err := readWorkspaceTree(root, c.Query("path"))
		if err != nil {
			respondWorkspaceError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"entries": entries, "truncated": truncated})
	case "/api/runs/:id/workspace/file":
		path := strings.TrimSpace(c.Query("path"))
		if path == "" {
			c.JSON(http.StatusBadRequest, map[string]string{"error": "path is required"})
			return
		}
		if ref := strings.TrimSpace(c.Query("ref")); ref != "" {
			content, size, err := readWorkspaceGitBlob(browseCtx, root, run, path, ref)
			if err != nil {
				respondWorkspaceError(c, err)
				return
			}
			c.JSON(http.StatusOK, gin.H{"path": filepath.ToSlash(path), "content": content, "size": size, "ref": ref})
			return
		}
		content, size, err := readWorkspaceFile(root, path)
		if err != nil {
			respondWorkspaceError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"path": filepath.ToSlash(path), "content": content, "size": size, "sha256": runtime.WorkspaceContentSHA(content)})
	case "/api/runs/:id/workspace/log":
		log, err := collectWorkspaceLog(browseCtx, root, run, c.Query("repository"))
		if err != nil {
			respondWorkspaceError(c, err)
			return
		}
		c.JSON(http.StatusOK, log)
	case "/api/runs/:id/workspace/commit":
		files, err := collectWorkspaceCommitFiles(browseCtx, root, run, c.Query("repository"), c.Query("id"))
		if err != nil {
			respondWorkspaceError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"id": strings.TrimSpace(c.Query("id")), "files": files})
	case "/api/runs/:id/workspace/diff":
		if c.Query("base") == "recorded" {
			c.JSON(http.StatusOK, gitwork.WorkspaceReviewDiff(browseCtx, root, run.RepositoryContexts()))
			return
		}
		path := strings.TrimSpace(c.Query("path"))
		if c.Query("scope") == "branch" && c.Query("base") == "" {
			// 分支视图只算一次 merge-base diff，避免先跑一遍无用的
			// `git diff HEAD` 再丢弃。
			hasBase := false
			for _, repository := range workspaceRepositoryRoots(root, run) {
				if repository.baseBranch != "" {
					hasBase = true
					break
				}
			}
			diff, truncated, err := readWorkspaceBranchDiff(browseCtx, root, run, path)
			if err != nil {
				respondWorkspaceError(c, err)
				return
			}
			payload := gin.H{"diff": diff, "truncated": truncated, "scope": "branch", "hasBranchDiff": hasBase}
			if path != "" {
				original, originalTruncated, err := readWorkspaceBranchBaseFile(browseCtx, root, run, path)
				if err != nil {
					respondWorkspaceError(c, err)
					return
				}
				// 分支视图里被删除的文件在工作区中已不存在，把 modified 当成空串，
				// 让前端能渲染成“已删除”而不是整个请求 404。真正不存在的文件（基线里
				// 也没有、diff 也空）仍然报 404。
				modified, _, err := readWorkspaceFile(root, path)
				if err != nil && !(os.IsNotExist(err) && (diff != "" || original != "")) {
					respondWorkspaceError(c, err)
					return
				}
				payload["original"] = original
				payload["modified"] = modified
				payload["truncated"] = truncated || originalTruncated
			}
			c.JSON(http.StatusOK, payload)
			return
		}
		diff, truncated, err := readWorkspaceDiff(browseCtx, root, run, path)
		if err != nil {
			respondWorkspaceError(c, err)
			return
		}
		if path == "" {
			c.JSON(http.StatusOK, gin.H{"diff": diff, "truncated": truncated})
			return
		}
		// HEAD 视图里被删除的文件在工作区中已不存在，把 modified 当成空串，
		// 让前端能渲染成“已删除”而不是整个请求 404。真正不存在的文件（基线里
		// 也没有、diff 也空）仍然报 404。
		workspaceRel, err := resolveWorkspacePathShape(path)
		if err != nil {
			respondWorkspaceError(c, err)
			return
		}
		original, originalTruncated, err := readWorkspaceFileAtBase(browseCtx, root, run, workspaceRel, false)
		if err != nil {
			respondWorkspaceError(c, err)
			return
		}
		modified, _, err := readWorkspaceFile(root, path)
		if err != nil && !(os.IsNotExist(err) && (diff != "" || original != "")) {
			respondWorkspaceError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"diff": diff, "original": original, "modified": modified, "truncated": truncated || originalTruncated})
	case "/api/runs/:id/workspace/search":
		query := strings.TrimSpace(c.Query("q"))
		if len([]rune(query)) < 2 {
			c.JSON(http.StatusBadRequest, map[string]string{"error": "q must contain at least 2 characters"})
			return
		}
		results, truncated, err := searchWorkspace(c.Request.Context(), root, query)
		if err != nil {
			respondWorkspaceError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"results": results, "truncated": truncated})
	default:
		c.JSON(http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

const workspaceGitUnavailableWarning = "当前无法读取 Git 变更和历史，工作区文件仍可浏览。"

func respondWorkspaceGitUnavailable(c *gin.Context, operation string, run domain.Run) {
	payload := gin.H{"gitUnavailable": true, "warning": workspaceGitUnavailableWarning}
	switch operation {
	case domain.RunnerWorkspaceOperationLog:
		payload["repository"], payload["branch"], payload["head"], payload["commits"] = c.Query("repository"), "", "", []workspaceCommit{}
	case domain.RunnerWorkspaceOperationCommit:
		payload["id"], payload["files"] = c.Query("id"), []workspaceCommitFile{}
	case domain.RunnerWorkspaceOperationDiff:
		payload["diff"], payload["truncated"] = "", false
	case domain.RunnerWorkspaceOperationReviewDiff:
		sections := make([]gitwork.ReviewDiff, 0, len(run.Repositories))
		for _, repo := range run.Repositories {
			sections = append(sections, gitwork.ReviewDiff{Repository: repo.WorkspaceDir, Problem: "diff_unavailable"})
		}
		c.JSON(http.StatusOK, sections)
		return
	default: // A Git blob has no valid substitute in the working tree.
		payload["error"] = workspaceGitUnavailableWarning
		c.JSON(http.StatusServiceUnavailable, payload)
		return
	}
	c.JSON(http.StatusOK, payload)
}

func (h *runsHandlers) respondWorkspaceUnavailable(c *gin.Context, run, owner domain.Run, status int, reason string, allowRestore bool) {
	if c.FullPath() != "/api/runs/:id/workspace" {
		c.JSON(status, gin.H{"error": reason})
		return
	}
	payload := workspaceUnavailablePayload(run, reason)
	payload["unavailableStatus"] = status
	if owner.ID != "" {
		if runnerID := h.engine.RunExecutionRunner(owner); runnerID != "" || owner.EffectiveRuntimeNodeID() != "" {
			if location := h.nativeWorkspaceLocation(c.Request, run, runnerID); location != nil {
				payload["location"] = location
			}
		}
		h.workspaceLifecycleInfo(c, owner, payload, allowRestore)
	}
	c.JSON(http.StatusOK, payload)
}

func (h *runsHandlers) requestRunnerWorkspace(ctx context.Context, runnerID string, request domain.RunnerWorkspaceRequest) (domain.RunnerWorkspaceResponse, int, string) {
	if _, exists := h.repo.Runner(runnerID); !exists {
		return domain.RunnerWorkspaceResponse{}, http.StatusGone, "执行机器 Daemon 已卸载，工作区已随之删除；重新连接执行机器也无法恢复此工作区"
	}
	if h.runnerControls == nil {
		return domain.RunnerWorkspaceResponse{}, http.StatusServiceUnavailable, "远程工作区通道未配置"
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	response, err := h.runnerControls.requestWorkspace(ctx, runnerID, request)
	if err != nil {
		reason := "远程执行机器当前离线或工作区通道不可用"
		if errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, errRunnerWorkspaceUnavailable) {
			reason = "远程工作区读取超时"
		}
		return response, http.StatusConflict, reason
	}
	return response, 0, ""
}

func runnerWorkspaceErrorStatus(status int) int {
	if status < 400 || status > 599 {
		return http.StatusBadRequest
	}
	return status
}

func (h *runsHandlers) probeRunnerWorkspace(ctx context.Context, owner domain.Run, runnerID string) (int, string) {
	response, status, reason := h.requestRunnerWorkspace(ctx, runnerID, domain.RunnerWorkspaceRequest{
		RunID: owner.ID, RunStatus: owner.Status, WorkspaceLayout: owner.ExecutionContext.RunnerWorkspaceLayout,
		Operation: domain.RunnerWorkspaceOperationInfo,
	})
	if status != 0 {
		return status, reason
	}
	// A missing checkout is expected after reclamation and confirms the Runner
	// can receive a restore request.
	if response.Status == http.StatusNotFound && !owner.WorkspaceCleanedAt.IsZero() {
		return 0, ""
	}
	if response.Error != "" {
		return runnerWorkspaceErrorStatus(response.Status), response.Error
	}
	if len(response.Payload) == 0 {
		return http.StatusBadGateway, "远程执行机器返回了空响应"
	}
	return 0, ""
}

func workspaceBrowseOperation(route, base string) string {
	switch route {
	case "/api/runs/:id/workspace":
		return domain.RunnerWorkspaceOperationInfo
	case "/api/runs/:id/workspace/tree":
		return domain.RunnerWorkspaceOperationTree
	case "/api/runs/:id/workspace/file":
		return domain.RunnerWorkspaceOperationFile
	case "/api/runs/:id/workspace/log":
		return domain.RunnerWorkspaceOperationLog
	case "/api/runs/:id/workspace/commit":
		return domain.RunnerWorkspaceOperationCommit
	case "/api/runs/:id/workspace/diff":
		if base == "recorded" {
			return domain.RunnerWorkspaceOperationReviewDiff
		}
		return domain.RunnerWorkspaceOperationDiff
	case "/api/runs/:id/workspace/search":
		return domain.RunnerWorkspaceOperationSearch
	}
	return ""
}

func (h *runsHandlers) proxyRunnerWorkspace(c *gin.Context, run, owner domain.Run, runnerID string) {
	operation := workspaceBrowseOperation(c.FullPath(), c.Query("base"))
	if operation == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	path := c.Query("path")
	if repo := strings.TrimSpace(c.Query("repository")); repo != "" && (operation == domain.RunnerWorkspaceOperationLog || operation == domain.RunnerWorkspaceOperationCommit) {
		path = repo
	}
	ref := strings.TrimSpace(c.Query("ref"))
	if ref == "" {
		ref = strings.TrimSpace(c.Query("id"))
	}
	request := domain.RunnerWorkspaceRequest{
		RunID: runnerWorkspaceRunID(run), RunStatus: run.Status, WorkspaceLayout: run.ExecutionContext.RunnerWorkspaceLayout, Operation: operation,
		Path: path, Query: c.Query("q"), Ref: ref, Scope: strings.TrimSpace(c.Query("scope")), Repositories: run.RepositoryContexts(),
	}
	if run.IsWorkspace() && len(request.Repositories) == 0 && request.WorkspaceLayout == domain.RunnerWorkspaceLayoutShared && request.ReadsGit() {
		if err := h.engine.BindConversationGitRead(run, &request); err != nil {
			respondWorkspaceError(c, err)
			return
		}
	}
	var location *workspaceLocation
	if operation == domain.RunnerWorkspaceOperationInfo {
		location = h.nativeWorkspaceLocation(c.Request, run, runnerID)
		request.IncludeHostPath = location != nil && location.showHostPath
	}
	response, status, reason := h.requestRunnerWorkspace(c.Request.Context(), runnerID, request)
	if status == http.StatusServiceUnavailable {
		c.JSON(status, gin.H{"error": reason})
		return
	}
	if status != 0 {
		h.respondWorkspaceUnavailable(c, run, owner, status, reason, false)
		return
	}
	if response.Error != "" {
		status := runnerWorkspaceErrorStatus(response.Status)
		if operation == domain.RunnerWorkspaceOperationInfo && status == http.StatusNotFound {
			h.respondWorkspaceUnavailable(c, run, owner, status, response.Error, false)
			return
		}
		c.JSON(status, map[string]string{"error": response.Error})
		return
	}
	if len(response.Payload) == 0 {
		c.JSON(http.StatusBadGateway, map[string]string{"error": "远程执行机器返回了空响应"})
		return
	}
	if operation != domain.RunnerWorkspaceOperationInfo {
		h.touchWorkspaceBrowse(c, owner)
	}
	if operation == domain.RunnerWorkspaceOperationInfo {
		var payload map[string]any
		if json.Unmarshal(response.Payload, &payload) == nil && payload != nil {
			payload["readOnly"] = !h.workspaceWritable(c, run)
			payload["pauseRequested"] = run.PauseRequested
			payload["repositoryDetails"] = workspaceRepositoryDetails(run)
			delete(payload, "location")
			if location != nil {
				if payload["available"] == true && location.showHostPath && filepath.IsAbs(response.HostPath) {
					location.HostPath = response.HostPath
				}
				payload["location"] = location
			}
			h.workspaceLifecycleInfo(c, owner, payload, true)
			c.JSON(http.StatusOK, payload)
			return
		}
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", response.Payload)
}

func searchWorkspace(ctx context.Context, root, query string) ([]workspaceSearchResult, bool, error) {
	entries, treeTruncated, err := readWorkspaceTree(root, "")
	if err != nil {
		return nil, false, err
	}
	needle := strings.ToLower(query)
	results := make([]workspaceSearchResult, 0, 32)
	var scanned int64
	truncated := treeTruncated
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if entry.Type != "file" || entry.Size > 256*1024 {
			continue
		}
		if scanned+entry.Size > 20*1024*1024 {
			truncated = true
			break
		}
		scanned += entry.Size
		content, _, readErr := readWorkspaceFile(root, entry.Path)
		if readErr != nil {
			continue
		}
		for lineIndex, line := range strings.Split(content, "\n") {
			if !strings.Contains(strings.ToLower(line), needle) {
				continue
			}
			preview := strings.TrimSpace(line)
			previewRunes := []rune(preview)
			if len(previewRunes) > 240 {
				preview = string(previewRunes[:240]) + "…"
			}
			results = append(results, workspaceSearchResult{Path: entry.Path, Line: lineIndex + 1, Preview: preview})
			if len(results) >= 100 {
				return results, true, nil
			}
		}
	}
	return results, truncated, nil
}

func respondWorkspaceError(c *gin.Context, err error) {
	status := http.StatusBadRequest
	if errors.Is(err, os.ErrNotExist) {
		status = http.StatusNotFound
	}
	c.JSON(status, map[string]string{"error": err.Error()})
}

func resolveWorkspacePath(root, raw string, wantDir bool) (string, string, error) {
	rel, err := resolveWorkspacePathShape(raw)
	if err != nil {
		return "", "", err
	}
	target := filepath.Join(root, filepath.FromSlash(rel))
	info, err := os.Lstat(target)
	if err != nil {
		return "", "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", "", fmt.Errorf("symbolic links are not accessible")
	}
	if wantDir && !info.IsDir() {
		return "", "", fmt.Errorf("workspace path is not a directory")
	}
	if !wantDir && !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("workspace path is not a regular file")
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", "", err
	}
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", "", err
	}
	contained, err := filepath.Rel(resolvedRoot, resolvedTarget)
	if err != nil || contained == ".." || strings.HasPrefix(contained, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("workspace path escapes its root")
	}
	return target, rel, nil
}

// resolveWorkspacePathShape validates a workspace-relative path without
// requiring it to exist in the worktree. The branch view needs it for files a
// commit deleted: their content only lives in the base revision, so the
// existing-file check in resolveWorkspacePath would reject them.
func resolveWorkspacePathShape(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if strings.ContainsRune(raw, 0) || filepath.IsAbs(raw) || strings.HasPrefix(raw, ":") {
		return "", fmt.Errorf("invalid workspace path")
	}
	rel := filepath.Clean(filepath.FromSlash(raw))
	if rel == "." {
		rel = ""
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.HasPrefix(rel, ":") || workspacePathSensitive(filepath.ToSlash(rel)) {
		return "", fmt.Errorf("workspace path is not accessible")
	}
	return filepath.ToSlash(rel), nil
}

func workspacePathSensitive(rel string) bool {
	parts := strings.Split(strings.ToLower(filepath.ToSlash(rel)), "/")
	for i, part := range parts {
		switch part {
		case ".git", ".agentflow", ".ssh", ".gnupg", ".netrc", ".npmrc", "id_rsa", "id_ed25519":
			return true
		case "private-home", "runtime":
			if i > 0 && parts[i-1] == ".agentflow" {
				return true
			}
		}
		if part == ".env" || strings.HasPrefix(part, ".env.") && !strings.HasSuffix(part, ".example") {
			return true
		}
	}
	return false
}

func workspaceTreeSkipped(rel string, d fs.DirEntry) bool {
	if workspacePathSensitive(rel) {
		return true
	}
	if !d.IsDir() {
		return false
	}
	switch strings.ToLower(d.Name()) {
	case ".agentflow", "node_modules", ".cache", "vendor":
		return true
	}
	return false
}

func readWorkspaceTree(root, raw string) ([]workspaceEntry, bool, error) {
	start, _, err := resolveWorkspacePath(root, raw, true)
	if err != nil {
		return nil, false, err
	}
	entries := make([]workspaceEntry, 0, 256)
	truncated := false
	err = filepath.WalkDir(start, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if path == start {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if workspaceTreeSkipped(rel, d) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if len(entries) >= workspaceTreeLimit {
			truncated = true
			return fs.SkipAll
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		kind := "file"
		if d.IsDir() {
			kind = "directory"
		}
		entries = append(entries, workspaceEntry{Path: rel, Name: d.Name(), Type: kind, Size: info.Size(), Modified: info.ModTime()})
		return nil
	})
	entries = pruneEmptyWorkspaceDirs(entries)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return entries, truncated, err
}

// pruneEmptyWorkspaceDirs drops directory entries that have no visible file
// beneath them, filtering entries in place and keeping the original order.
func pruneEmptyWorkspaceDirs(entries []workspaceEntry) []workspaceEntry {
	visibleParents := map[string]bool{}
	for _, entry := range entries {
		if entry.Type != "file" {
			continue
		}
		for parent := filepath.ToSlash(filepath.Dir(entry.Path)); parent != "." && parent != ""; parent = filepath.ToSlash(filepath.Dir(parent)) {
			visibleParents[parent] = true
		}
	}
	visible := entries[:0]
	for _, entry := range entries {
		if entry.Type == "directory" && !visibleParents[entry.Path] {
			continue
		}
		visible = append(visible, entry)
	}
	return visible
}

func readWorkspaceFile(root, raw string) (string, int64, error) {
	_, rel, err := resolveWorkspacePath(root, raw, false)
	if err != nil {
		return "", 0, err
	}
	rootHandle, err := os.OpenRoot(root)
	if err != nil {
		return "", 0, err
	}
	defer rootHandle.Close()
	file, err := rootHandle.Open(filepath.FromSlash(rel))
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, fmt.Errorf("workspace path is not a regular file")
	}
	if info.Size() > workspaceFileLimit {
		return "", info.Size(), fmt.Errorf("file exceeds the 1 MiB preview limit")
	}
	body, err := io.ReadAll(io.LimitReader(file, workspaceFileLimit+1))
	if err != nil {
		return "", 0, err
	}
	if len(body) > workspaceFileLimit {
		return "", info.Size(), fmt.Errorf("file exceeds the 1 MiB preview limit")
	}
	if bytes.IndexByte(body, 0) >= 0 {
		return "", info.Size(), fmt.Errorf("binary files cannot be previewed")
	}
	return string(body), info.Size(), nil
}

func workspaceGitRepositoryName(label string) string {
	label = strings.TrimSpace(label)
	if label == "" || label == "." {
		return "workspace"
	}
	return label
}

func workspaceGitRepositoryQuery(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == "workspace" {
		return ""
	}
	return name
}

func collectWorkspaceGitRepositories(root string, run domain.Run) []string {
	names := make([]string, 0, 4)
	seen := map[string]bool{}
	for _, repository := range workspaceRepositoryRoots(root, run) {
		if _, err := os.Stat(filepath.Join(repository.path, ".git")); err != nil {
			continue
		}
		name := workspaceGitRepositoryName(repository.label)
		if seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}

// workspaceRepositoryRoot 是一个工作区仓库根目录。baseBranch 与 path/label
// 一起携带，读取基线时必须用它而不是按下标回查 run.RepositoryContexts()：
// 上面的循环会跳过逃逸目录，下标与上下文列表不再一一对应。
type workspaceRepositoryRoot struct {
	path       string
	label      string
	baseBranch string
}

func workspaceRepositoryRoots(root string, run domain.Run) []workspaceRepositoryRoot {
	repositories := run.RepositoryContexts()
	if len(repositories) == 0 {
		return []workspaceRepositoryRoot{{path: root}}
	}
	result := make([]workspaceRepositoryRoot, 0, len(repositories))
	for _, repository := range repositories {
		dir := filepath.Clean(filepath.FromSlash(repository.WorkspaceDir))
		if dir == "." {
			dir = ""
		}
		if dir == ".." || strings.HasPrefix(dir, ".."+string(filepath.Separator)) {
			continue
		}
		result = append(result, workspaceRepositoryRoot{
			path:       filepath.Join(root, dir),
			label:      filepath.ToSlash(dir),
			baseBranch: repositoryBaseBranchName(repository),
		})
	}
	return result
}

func collectWorkspaceChanges(ctx context.Context, root string, run domain.Run) ([]workspaceChange, string) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	changes := []workspaceChange{}
	for _, repository := range workspaceRepositoryRoots(root, run) {
		if _, err := os.Stat(filepath.Join(repository.path, ".git")); err != nil {
			continue
		}
		out, err := gitwork.ReadWorkspaceGit(ctx, repository.path, "status", "--porcelain=v1", "-z", "--untracked-files=all")
		if err != nil {
			return changes, "Git 状态读取失败"
		}
		items := bytes.Split(out, []byte{0})
		for i := 0; i < len(items); i++ {
			item := items[i]
			if len(item) < 4 {
				continue
			}
			path := string(item[3:])
			if workspacePathSensitive(filepath.ToSlash(filepath.Join(repository.label, path))) {
				continue
			}
			changes = append(changes, workspaceChange{Path: filepath.ToSlash(filepath.Join(repository.label, path)), Repository: workspaceGitRepositoryName(repository.label), Index: string(item[0]), Worktree: string(item[1])})
			if item[0] == 'R' || item[0] == 'C' || item[1] == 'R' || item[1] == 'C' {
				i++ // porcelain -z follows a rename/copy with the original path
			}
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	return changes, ""
}

func readWorkspaceDiff(ctx context.Context, root string, run domain.Run, raw string) (string, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw != "" {
		workspaceRel, err := resolveWorkspacePathShape(raw)
		if err != nil {
			return "", false, err
		}
		raw = workspaceRel
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var combined bytes.Buffer
	for _, repository := range workspaceRepositoryRoots(root, run) {
		if _, err := os.Stat(filepath.Join(repository.path, ".git")); err != nil {
			continue
		}
		rel := raw
		if repository.label != "" {
			prefix := strings.TrimSuffix(repository.label, "/") + "/"
			if raw != "" && !strings.HasPrefix(raw, prefix) {
				continue
			}
			rel = strings.TrimPrefix(raw, prefix)
		}
		// Browsing must never take .git/index.lock: a concurrent preparation
		// or commit would otherwise fail with "index.lock: File exists".
		label := strings.Trim(repository.label, "/")
		args := []string{"diff", "--no-ext-diff", "--no-textconv", "--no-color"}
		if label != "" {
			args = append(args, "--src-prefix=a/"+label+"/", "--dst-prefix=b/"+label+"/")
		}
		args = append(args, "HEAD", "--")
		if rel != "" {
			args = append(args, filepath.FromSlash(rel))
		}
		out, err := gitwork.ReadWorkspaceGit(ctx, repository.path, args...)
		if err != nil {
			return "", false, fmt.Errorf("read git diff: %w", err)
		}
		combined.Write(filterSensitiveUnifiedDiff(out, repository.label))
		if combined.Len() > workspaceFileLimit {
			return combined.String()[:workspaceFileLimit], true, nil
		}
	}
	return combined.String(), false, nil
}

func readWorkspaceBranchDiff(ctx context.Context, root string, run domain.Run, raw string) (string, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw != "" {
		// 用 shape 校验：分支视图里被删除的文件已不在工作树中，但仍需要 diff。
		workspaceRel, err := resolveWorkspacePathShape(raw)
		if err != nil {
			return "", false, err
		}
		raw = workspaceRel
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var combined bytes.Buffer
	repositories := workspaceRepositoryRoots(root, run)
	for _, repository := range repositories {
		if _, err := os.Stat(filepath.Join(repository.path, ".git")); err != nil {
			continue
		}
		rel := raw
		if repository.label != "" {
			prefix := strings.TrimSuffix(repository.label, "/") + "/"
			if raw != "" && !strings.HasPrefix(raw, prefix) {
				continue
			}
			rel = strings.TrimPrefix(raw, prefix)
		}
		base := workspaceBranchBase(ctx, repository.path, repository.baseBranch)
		label := strings.Trim(repository.label, "/")
		args := []string{"diff", "--no-ext-diff", "--no-textconv", "--no-color"}
		if label != "" {
			args = append(args, "--src-prefix=a/"+label+"/", "--dst-prefix=b/"+label+"/")
		}
		args = append(args, base, "--")
		if rel != "" {
			args = append(args, filepath.FromSlash(rel))
		}
		out, err := gitwork.ReadWorkspaceGit(ctx, repository.path, args...)
		if err != nil {
			return "", false, fmt.Errorf("read branch diff: %w", err)
		}
		combined.Write(filterSensitiveUnifiedDiff(out, repository.label))
		if combined.Len() > workspaceFileLimit {
			return combined.String()[:workspaceFileLimit], true, nil
		}
	}
	return combined.String(), false, nil
}

// workspaceBranchBase picks the merge base of the recorded branch when it is
// available locally. A missing branch or shallow history falls back to HEAD,
// preserving the default diff while still showing edits since the work began.
func workspaceBranchBase(ctx context.Context, dir, branch string) string {
	branch = strings.TrimSpace(branch)
	if branch == "" || strings.HasPrefix(branch, "-") || strings.Contains(branch, "..") || strings.ContainsAny(branch, " \t\r\n~^:?*[\\") {
		return "HEAD"
	}
	for _, candidate := range []string{"origin/" + branch, branch, "refs/remotes/origin/" + branch} {
		out, err := gitwork.ReadWorkspaceGit(ctx, dir, "merge-base", "HEAD", candidate)
		if err != nil {
			continue
		}
		sha := strings.TrimSpace(string(out))
		if sha != "" {
			return sha
		}
	}
	return "HEAD"
}

func readWorkspaceBranchBaseFile(ctx context.Context, root string, run domain.Run, raw string) (string, bool, error) {
	// 用 shape 校验：分支视图里被删除的文件已不在工作树中，但基线版本还在。
	workspaceRel, err := resolveWorkspacePathShape(raw)
	if err != nil {
		return "", false, err
	}
	return readWorkspaceFileAtBase(ctx, root, run, workspaceRel, true)
}

func readWorkspaceBaseFile(ctx context.Context, root string, run domain.Run, raw string) (string, bool, error) {
	// HEAD 视图保持既有契约：文件必须存在于工作树中，不存在的路径报
	// os.IsNotExist，和 /workspace/diff 的 HEAD 分支一致。
	_, workspaceRel, err := resolveWorkspacePath(root, raw, false)
	if err != nil {
		return "", false, err
	}
	return readWorkspaceFileAtBase(ctx, root, run, workspaceRel, false)
}

// readWorkspaceFileAtBase reads the version of one workspace file on a git
// revision. useBranchBase=false pins the revision to HEAD (uncommitted view);
// true resolves the recorded repository base branch's merge base so the file
// can be compared against the branch baseline the panel also diffs against.
// workspaceRel is already validated and slash-separated.
func readWorkspaceFileAtBase(ctx context.Context, root string, run domain.Run, workspaceRel string, useBranchBase bool) (string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, repository := range workspaceRepositoryRoots(root, run) {
		rel := workspaceRel
		if repository.label != "" {
			prefix := strings.TrimSuffix(repository.label, "/") + "/"
			if !strings.HasPrefix(filepath.ToSlash(workspaceRel), prefix) {
				continue
			}
			rel = strings.TrimPrefix(filepath.ToSlash(workspaceRel), prefix)
		}
		if _, err := os.Stat(filepath.Join(repository.path, ".git")); err != nil {
			continue
		}
		base := "HEAD"
		if useBranchBase {
			base = workspaceBranchBase(ctx, repository.path, repository.baseBranch)
		}
		path := filepath.ToSlash(rel)
		// A path the base revision never had (untracked, or registered with
		// `git add -N` by a node) has an empty base. Directories are not
		// blobs and must not be previewed as base files.
		kindOut, err := gitwork.ReadWorkspaceGit(ctx, repository.path, "cat-file", "-t", base+":"+path)
		if err != nil || strings.TrimSpace(string(kindOut)) != "blob" {
			return "", false, nil
		}
		out, err := gitwork.ReadWorkspaceGit(ctx, repository.path, "show", base+":"+path)
		if err != nil {
			return "", false, fmt.Errorf("read base file: %w", err)
		}
		if len(out) > workspaceFileLimit {
			return string(out[:workspaceFileLimit]), true, nil
		}
		if bytes.IndexByte(out, 0) >= 0 {
			return "", false, fmt.Errorf("binary files cannot be previewed")
		}
		return string(out), false, nil
	}
	return "", false, nil
}

func safeGitObjectID(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if len(raw) < 7 || len(raw) > 64 {
		return "", false
	}
	for _, r := range raw {
		if r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F' {
			continue
		}
		return "", false
	}
	return raw, true
}

func workspaceLogicalPath(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if strings.ContainsRune(raw, '\x00') || filepath.IsAbs(raw) || strings.HasPrefix(raw, ":") {
		return "", fmt.Errorf("invalid workspace path")
	}
	rel := filepath.Clean(filepath.FromSlash(raw))
	if rel == "." {
		rel = ""
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.HasPrefix(rel, ":") || workspacePathSensitive(filepath.ToSlash(rel)) {
		return "", fmt.Errorf("workspace path is not accessible")
	}
	return filepath.ToSlash(rel), nil
}

func parseUnifiedDiffGitPath(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	if strings.HasPrefix(raw, "\"") {
		unquoted, err := strconv.Unquote(raw)
		if err != nil {
			return "", false
		}
		raw = unquoted
	}
	if raw == "/dev/null" {
		return "", true
	}
	for _, prefix := range []string{"a/", "b/"} {
		if strings.HasPrefix(raw, prefix) {
			raw = strings.TrimPrefix(raw, prefix)
			break
		}
	}
	return raw, true
}

func unifiedDiffHeaderPaths(line string) (paths []string, ambiguous bool) {
	trimmed := strings.TrimRight(line, "\r\n")
	switch {
	case strings.HasPrefix(trimmed, "diff --git "):
		rest := strings.TrimPrefix(trimmed, "diff --git ")
		var toks []string
		for len(rest) > 0 {
			rest = strings.TrimLeft(rest, " \t")
			if rest == "" {
				break
			}
			if rest[0] == '"' {
				i := 1
				for i < len(rest) {
					if rest[i] == '\\' && i+1 < len(rest) {
						i += 2
						continue
					}
					if rest[i] == '"' {
						i++
						break
					}
					i++
				}
				toks = append(toks, rest[:i])
				rest = rest[i:]
			} else if idx := strings.Index(rest, " \""); idx >= 0 {
				toks = append(toks, rest[:idx])
				rest = rest[idx+1:]
			} else if idx := strings.LastIndex(rest, " b/"); idx > 0 {
				toks = append(toks, rest[:idx], rest[idx+1:])
				rest = ""
			} else {
				toks = append(toks, rest)
				rest = ""
			}
		}
		for _, tok := range toks {
			p, ok := parseUnifiedDiffGitPath(tok)
			if !ok {
				return nil, true
			}
			if p != "" {
				paths = append(paths, p)
			}
			for _, frag := range strings.Fields(tok) {
				if fp, ok := parseUnifiedDiffGitPath(frag); ok && fp != "" {
					paths = append(paths, fp)
				}
			}
		}
		return paths, len(toks) < 2
	case strings.HasPrefix(trimmed, "--- "), strings.HasPrefix(trimmed, "+++ "):
		rest := strings.TrimPrefix(strings.TrimPrefix(trimmed, "--- "), "+++ ")
		if tabIdx := strings.IndexByte(rest, '\t'); tabIdx >= 0 && !strings.HasPrefix(rest, "\"") {
			rest = rest[:tabIdx]
		}
		if p, ok := parseUnifiedDiffGitPath(rest); ok && p != "" {
			paths = append(paths, p)
		} else if !ok {
			return nil, true
		}
		return paths, false
	case strings.HasPrefix(trimmed, "rename from "), strings.HasPrefix(trimmed, "rename to "):
		rest := strings.TrimPrefix(strings.TrimPrefix(trimmed, "rename from "), "rename to ")
		if p, ok := parseUnifiedDiffGitPath(rest); ok && p != "" {
			paths = append(paths, p)
		} else if !ok {
			return nil, true
		}
		return paths, false
	}
	return nil, false
}

func filterSensitiveUnifiedDiff(raw []byte, repoLabel string) []byte {
	if len(raw) == 0 {
		return raw
	}
	label := strings.Trim(filepath.ToSlash(strings.TrimSpace(repoLabel)), "/")
	if label == "." {
		label = ""
	}
	lines := bytes.SplitAfter(raw, []byte("\n"))
	var out bytes.Buffer
	var section [][]byte
	flush := func() {
		if len(section) == 0 {
			return
		}
		isDiff := false
		drop := false
		checkPath := func(p string) {
			p = strings.TrimPrefix(filepath.ToSlash(p), "./")
			if p == "" || p == "." || p == "/dev/null" {
				return
			}
			if workspacePathSensitive(p) {
				drop = true
				return
			}
			if label != "" && p != label && !strings.HasPrefix(p, label+"/") {
				if workspacePathSensitive(filepath.ToSlash(filepath.Join(label, p))) {
					drop = true
				}
			}
		}
		inHunk := false
		for _, line := range section {
			text := string(line)
			if strings.HasPrefix(text, "diff --git ") {
				isDiff = true
				inHunk = false
			}
			if inHunk {
				continue
			}
			trimmed := strings.TrimRight(text, "\r\n")
			if strings.HasPrefix(trimmed, "@@ ") || strings.HasPrefix(trimmed, "Binary files ") {
				inHunk = true
				continue
			}
			paths, ambiguous := unifiedDiffHeaderPaths(text)
			if ambiguous {
				drop = true
			}
			for _, p := range paths {
				checkPath(p)
			}
		}
		if isDiff && drop {
			section = section[:0]
			return
		}
		for _, line := range section {
			out.Write(line)
		}
		section = section[:0]
	}
	for _, line := range lines {
		if len(line) == 0 {
			continue
		}
		if bytes.HasPrefix(line, []byte("diff --git ")) {
			flush()
		}
		section = append(section, line)
	}
	flush()
	return out.Bytes()
}

func findWorkspaceRepository(root string, run domain.Run, name string) (path, label string, ok bool) {
	name = workspaceGitRepositoryQuery(name)
	roots := workspaceRepositoryRoots(root, run)
	if name == "" {
		for _, repository := range roots {
			if repository.label == "" {
				return repository.path, repository.label, true
			}
		}
		if len(roots) == 1 {
			return roots[0].path, roots[0].label, true
		}
		return "", "", false
	}
	for _, repository := range roots {
		if repository.label == name {
			return repository.path, repository.label, true
		}
	}
	return "", "", false
}

func collectWorkspaceLog(ctx context.Context, root string, run domain.Run, name string) (gin.H, error) {
	path, label, ok := findWorkspaceRepository(root, run, name)
	if !ok {
		return nil, fmt.Errorf("repository not found")
	}
	if _, err := os.Stat(filepath.Join(path, ".git")); err != nil {
		return gin.H{"repository": label, "branch": "", "head": "", "commits": []workspaceCommit{}}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	branchOut, _ := gitwork.ReadWorkspaceGit(ctx, path, "rev-parse", "--abbrev-ref", "HEAD")
	headOut, _ := gitwork.ReadWorkspaceGit(ctx, path, "rev-parse", "HEAD")
	out, err := gitwork.ReadWorkspaceGit(ctx, path, "log", "-n", strconv.Itoa(workspaceLogLimit), "--format=%H%x1f%P%x1f%s%x1f%an%x1f%at")
	if err != nil {
		return gin.H{"repository": label, "branch": strings.TrimSpace(string(branchOut)), "head": strings.TrimSpace(string(headOut)), "commits": []workspaceCommit{}}, nil
	}
	commits := []workspaceCommit{}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Split(line, "\x1f")
		if len(parts) < 5 {
			continue
		}
		parents := []string{}
		for _, parent := range strings.Fields(parts[1]) {
			if parent != "" {
				parents = append(parents, parent)
			}
		}
		unix, _ := strconv.ParseInt(strings.TrimSpace(parts[4]), 10, 64)
		commits = append(commits, workspaceCommit{
			ID:        strings.TrimSpace(parts[0]),
			ParentIDs: parents,
			Message:   parts[2],
			Author:    parts[3],
			Timestamp: unix * 1000,
		})
	}
	return gin.H{"repository": label, "branch": strings.TrimSpace(string(branchOut)), "head": strings.TrimSpace(string(headOut)), "commits": commits}, nil
}

func collectWorkspaceCommitFiles(ctx context.Context, root string, run domain.Run, name, id string) ([]workspaceCommitFile, error) {
	commit, ok := safeGitObjectID(id)
	if !ok {
		return nil, fmt.Errorf("invalid commit id")
	}
	path, label, found := findWorkspaceRepository(root, run, name)
	if !found {
		return nil, fmt.Errorf("repository not found")
	}
	if _, err := os.Stat(filepath.Join(path, ".git")); err != nil {
		return []workspaceCommitFile{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := gitwork.ReadWorkspaceGit(ctx, path, "diff-tree", "--no-commit-id", "--name-status", "-r", "--root", "--no-renames", "-z", commit)
	if err != nil {
		return nil, fmt.Errorf("read commit files: %w", err)
	}
	items := bytes.Split(out, []byte{0})
	files := []workspaceCommitFile{}
	for i := 0; i+1 < len(items); i += 2 {
		status := strings.TrimSpace(string(items[i]))
		rel := strings.TrimSpace(string(items[i+1]))
		if status == "" || rel == "" {
			continue
		}
		full := filepath.ToSlash(filepath.Join(label, rel))
		if workspacePathSensitive(full) {
			continue
		}
		files = append(files, workspaceCommitFile{Path: full, Status: string(status[0])})
	}
	return files, nil
}

func readWorkspaceGitBlob(ctx context.Context, root string, run domain.Run, raw, ref string) (string, int64, error) {
	object, ok := safeGitObjectID(ref)
	if !ok {
		return "", 0, fmt.Errorf("invalid git ref")
	}
	rel, err := workspaceLogicalPath(raw)
	if err != nil {
		return "", 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, repository := range workspaceRepositoryRoots(root, run) {
		fileRel := rel
		if repository.label != "" {
			prefix := strings.TrimSuffix(repository.label, "/") + "/"
			if !strings.HasPrefix(rel, prefix) && rel != repository.label {
				continue
			}
			fileRel = strings.TrimPrefix(rel, prefix)
		}
		if _, err := os.Stat(filepath.Join(repository.path, ".git")); err != nil {
			continue
		}
		spec := object + ":" + fileRel
		kindOut, err := gitwork.ReadWorkspaceGit(ctx, repository.path, "cat-file", "-t", spec)
		if err != nil || strings.TrimSpace(string(kindOut)) != "blob" {
			return "", 0, nil
		}
		out, err := gitwork.ReadWorkspaceGit(ctx, repository.path, "show", spec)
		if err != nil {
			return "", 0, nil
		}
		if len(out) > workspaceFileLimit {
			return string(out[:workspaceFileLimit]), int64(workspaceFileLimit), nil
		}
		if bytes.IndexByte(out, 0) >= 0 {
			return "", 0, fmt.Errorf("binary files cannot be previewed")
		}
		return string(out), int64(len(out)), nil
	}
	return "", 0, nil
}
