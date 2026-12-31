import React, { useEffect, useRef, useState } from "react";
import HarnessIcon from "./HarnessIcon";
import { api, messageOffset } from "./api";
import { ArtifactPreview, RichContent } from "./RichContent";
import { DraftCard } from "./SidePanel";
import SopRunPanel, { runStatus } from "./SopRunPanel";
import ChangesPanel from "./ChangesPanel";
import AgentBrowser from "./AgentBrowser";
import WorkspaceIDE from "./WorkspaceIDE";
import { SubagentSession, subagentName, subagentStatus } from "./SubagentSession";
import { collectSubagents, resumeMissed } from "./activity";
import { IconButton } from "./ui";
import { definitionTarget, actionName, isWorkflowDocument } from "./platform.js";
import { displayCopy, uiText } from "./display-copy.js";
import { useArtifactPanelLayout } from "./useArtifactPanelLayout";
import "./artifact-panel.css";
import "./artifact-preview.css";

const FileText = (props) => <HarnessIcon name="doc" {...props} />;
const FileImage = (props) => <HarnessIcon name="image" {...props} />;
const FileCode = (props) => <HarnessIcon name="stage-ide" {...props} />;
const Presentation = (props) => <HarnessIcon name="monitor" {...props} />;
const Globe = (props) => <HarnessIcon name="globe" {...props} />;
const GitBranch = (props) => <HarnessIcon name="workflow" {...props} />;
const MergeRequest = (props) => <HarnessIcon name="branch" {...props} />;
const UserRound = (props) => <HarnessIcon name="user" {...props} />;
const ChevronLeft = (props) => <HarnessIcon name="chevron-left" {...props} />;
const ChevronRight = (props) => <HarnessIcon name="chevron-right" {...props} />;
const X = (props) => <HarnessIcon name="close" {...props} />;
const ExternalLink = (props) => (
  <HarnessIcon name="preview-expand" {...props} />
);

export function artifactIcon(a) {
  if (a.mimeType?.startsWith("image/")) return FileImage;
  return (
    {
      html: Globe,
      slides: Presentation,
      ppt: Presentation,
      sop: GitBranch,
      "merge-request": MergeRequest,
      role: UserRound,
      code: FileCode,
    }[a.kind] || FileText
  );
}
function DefinitionPreview({ artifact }) {
  const [data, setData] = useState(null),
    [error, setError] = useState("");
  useEffect(() => {
    let current = true;
    setData(null);
    setError("");
    const result =
      artifact.draft?.savedResult?.data || artifact.draft?.savedResult;
    if (
      result?.id ||
      artifact.draft?.body?.nodes ||
      artifact.draft?.body?.prompt
    ) {
      setData(result || artifact.draft.body);
      return;
    }
    const id =
      artifact.asset?.id ||
      (artifact.draft?.tool === "workflows_clone"
        ? artifact.draft.path?.id
        : null);
    if (!id) {
      setData(artifact.draft?.body || {});
      return;
    }
    api(
      `/api/${artifact.kind === "role" ? "agents" : "workflows"}/${encodeURIComponent(id)}`,
    )
      .then((d) => {
        if (current) setData(d);
      })
      .catch((e) => {
        if (current) setError(e.message);
      });
    return () => {
      current = false;
    };
  }, [artifact.id, artifact.asset?.id, artifact.draft?.saved]);
  if (error)
    return (
      <p role="alert" className="error">
        {error}
      </p>
    );
  if (!data) return <p className="muted">正在读取…</p>;
  const target = definitionTarget(artifact);
  if (target)
    return (
      <section className="definition-preview">
        <h2 data-i18n-skip="">{data.name || artifact.name}</h2>
        <p className="muted" data-i18n-skip="">{data.description}</p>
        <a
          className="definition-open-link"
          href={target.href}
          target="_blank"
          rel="noopener noreferrer"
        >
          {target.label}
          <ExternalLink size={15} />
        </a>
      </section>
    );
  return (
    <section className="definition-preview">
      <div className="definition-summary">
        <span className="artifact-type-label">
          {artifact.kind === "sop" ? "LOOP" : "角色"}
        </span>
        <h2 data-i18n-skip="">{data.name || artifact.name}</h2>
        <p data-i18n-skip="">{data.description}</p>
        <small>
          {artifact.draft && !artifact.draft.saved
            ? "待确认"
            : data.status === "published"
              ? "已发布"
              : "已保存"}
        </small>
      </div>
      {artifact.kind === "sop" ? (
        <ol className="definition-node-list">
          {(data.nodes || []).map((node, index) => (
            <li key={node.id}>
              <span className="definition-step-number">{index + 1}</span>
              <div>
                <strong data-i18n-skip="">{node.name || node.id}</strong>
                <small>
                  {node.type === "approval"
                    ? "人工确认"
                    : node.type === "script"
                      ? "脚本"
                      : "角色执行"}
                </small>
                {node.type === "approval" && node.taskPrompt ? (
                  <details>
                    <summary>确认要求</summary>
                    <RichContent message={node.taskPrompt} />
                  </details>
                ) : null}
              </div>
            </li>
          ))}
        </ol>
      ) : (
        <>
          <h3>工作说明</h3>
          <RichContent
            message={data.prompt || data.description || "暂无说明"}
          />
          {data.model ? (
            <small className="muted">模型 · {data.model}</small>
          ) : null}
        </>
      )}
    </section>
  );
}
function OperationPreview({ artifact, runs }) {
  const draft = artifact.draft;
  const run = runs.find((r) => r.id === draft?.path?.id);
  const node = run?.workflowSnapshot?.nodes?.find(
    (n) => n.id === draft?.body?.nodeId,
  );
  return (
    <section className="operation-preview">
      {run ? (
        <p>
          <span data-i18n-skip={run.workflowSnapshot?.name ? "" : undefined}>{run.workflowSnapshot?.name || "LOOP 运行"}</span>
          {node ? <> · <span data-i18n-skip="">{node.name || node.id}</span></> : null}
        </p>
      ) : null}
    </section>
  );
}

export default function ArtifactPanel({
  artifacts,
  runs,
  selected,
  setSelected,
  chat,
  operationContext,
  onClose,
  open = true,
  view = "artifacts",
  onViewChange = () => {},
  workspaceChanges = null,
  workspaceRunId = "",
  browserRequest = null,
  onBrowserRequestHandled = () => {},
  onAddElement = null,
  onPrepareWorkflowDraft = null,
  ideFileRequest = null,
  onIdeFileRequestHandled = () => {},
  onOpenInIDE = null,
  onCiteFile = null,
}) {
  const root = useRef(null);
  const searchInput = useRef(null);
  const [nodeId, setNodeId] = useState(selected?.nodeId || null);
  const [search, setSearch] = useState("");
  const [category, setCategory] = useState("all");
  const [codeExpanded, setCodeExpanded] = useState(false);
  // Keep one live container per workspace run per tab. Only the tab actually
  // visited is mounted: a run with no browser use must not spin up the vscode
  // iframe (three eager iframes per run) just because the panel is open.
  const [keptRuns, setKeptRuns] = useState(() => ({
    changes: workspaceRunId && view === "changes" ? workspaceRunId : "",
    ide: workspaceRunId && view === "ide" ? workspaceRunId : "",
    browser: workspaceRunId && view === "browser" ? workspaceRunId : "",
  }));
  const browsing = view === "browser";
  const coding = view === "ide";
  const listView = view !== "changes" && !browsing && !coding;
  const live = !!chat?.busy;
  const subagents = collectSubagents(
    chat?.session?.messages || [],
    live ? chat?.live?.activity || [] : [],
    chat?.model || "",
    messageOffset(chat?.session),
  );
  // A new subagent is keyed by its dispatch until its agent ID arrives, so
  // an opened one is found by either.
  const selectedAgent =
    selected?.kind === "subagent"
      ? subagents.find(
          (agent) =>
            agent.key === selected.agentKey ||
            agent.dispatches.some((step) => step.id === selected.dispatchId),
        )
      : null;
  // A dispatch shown on the open subagent can finish under another agent when
  // its resume did not take. Follow it there instead of staying on the old
  // page, where it would just disappear. Dispatches stay remembered while the
  // finished reply is still loading and the dispatch is briefly nowhere.
  const watched = useRef({ key: null, ids: [] });
  useEffect(() => {
    if (!selectedAgent) return;
    const seen = watched.current;
    if (seen.key !== selectedAgent.key) {
      seen.key = selectedAgent.key;
      seen.ids = [];
    }
    for (const step of selectedAgent.dispatches)
      if (!seen.ids.includes(step.id)) seen.ids.push(step.id);
    for (const agent of subagents) {
      if (agent.key === selectedAgent.key) continue;
      const moved = agent.dispatches.find((step) => seen.ids.includes(step.id) && resumeMissed(step));
      if (!moved) continue;
      setSelected({
        kind: "subagent",
        id: `subagent-${agent.key}`,
        agentKey: agent.key,
        dispatchId: moved.id,
        name: subagentName(agent),
      });
      return;
    }
  });
  // The browser shows a desktop-width page, so it widens the pane like an
  // opened LOOP node and restores the width afterwards.
  const layout = useArtifactPanelLayout(
    root,
    onClose,
    nodeId ||
      (selectedAgent ? `subagent-${selectedAgent.key}` : null) ||
      (browsing && workspaceRunId ? "agent-browser" : null) ||
      (coding && workspaceRunId ? "workspace-ide" : null),
    open,
  );
  const prepareWorkflowDraft = onPrepareWorkflowDraft ? (source) => {
    onPrepareWorkflowDraft(source);
    if (layout.compact) onClose();
  } : null;
  useEffect(
    () => setNodeId(selected?.nodeId || null),
    [selected?.id, selected?.nodeId],
  );
  useEffect(() => setSearch(""), [chat.session?.id]);
  useEffect(() => setCategory("all"), [chat.session?.id]);
  // Keep one live container per workspace run per tab. An empty run id drops
  // every container so closing or switching conversations stops the browser and
  // releases its iframe; switching tabs only hides the kept container. A tab is
  // mounted the first time it is visited and then stays alive.
  useEffect(() => {
    const tab = view === "changes" ? "changes" : view === "ide" ? "ide" : view === "browser" ? "browser" : "";
    setKeptRuns((old) => {
      if (!workspaceRunId) return { changes: "", ide: "", browser: "" };
      const next = { ...old };
      // A container belongs to one run: a stale run id is dropped, not reused.
      for (const slot of ["changes", "ide", "browser"])
        if (next[slot] && next[slot] !== workspaceRunId) next[slot] = "";
      if (tab) next[tab] = workspaceRunId;
      return next;
    });
  }, [workspaceRunId, view]);
  // The effect above lands after the first paint of a newly selected tab, so
  // also derive what to mount synchronously; otherwise the first frame of the
  // IDE/browser tab is an empty state that immediately remounts.
  const liveTab =
    view === "changes" || view === "ide" || view === "browser" ? view : "";
  const keptFor = (slot) => {
    const value = liveTab === slot ? workspaceRunId : keptRuns[slot];
    return value && value === workspaceRunId ? value : "";
  };
  const mountChangeRun = keptFor("changes");
  const mountIDERun = keptFor("ide");
  const mountBrowserRun = keptFor("browser");
  // Which tab each kept container belongs to. Visibility is decided by the
  // selected view alone, so a tab still explains itself before a workspace
  // exists; the kept run id only decides whether the live container is mounted.
  const runChange = view === "changes";
  const runIDE = coding;
  const runBrowser = browsing;
  const selectedRun =
    selected?.kind === "run"
      ? runs.find((run) => run.id === selected.runId)
      : null;
  const projectId = chat.session?.projectId || chat.projectId;
  const nodeDefinition = selectedRun?.workflowSnapshot?.nodes?.find(
    (node) => node.id === nodeId,
  );
  const node = selectedRun?.nodes?.[nodeId];
  useEffect(() => {
    const content = root.current?.querySelector(".artifact-panel-content");
    if (content) content.scrollTop = 0;
  }, [selected?.id, nodeId]);
  // External deliverables are listed under 合并请求 with their own section.
  const items = artifacts.filter(
    (artifact) => !artifact.draft && !artifact.asset && !artifact.external,
  );
  // Only text formats the workspace file endpoint can serve are previewable: it
  // rejects binary bodies, so an image here would only ever render an error.
  const previewable = /\.(md|mdx|html|htm|svg|json|ya?ml|txt)$/i;
  const workspaceFiles = (workspaceChanges?.files || [])
    .filter((file) => file.status !== "D" && previewable.test(file.path))
    .map((file) => ({
      id: `workspace-file:${workspaceRunId}:${file.path}`,
      kind: /\.html?$/i.test(file.path)
        ? "html"
        : /\.svg$/i.test(file.path)
          ? "svg"
          : "attachment",
      name: file.path.split("/").pop() || file.path,
      source: "工作区产出",
      // No url: the file endpoint answers a JSON envelope, so href-downloading
      // it would save that envelope and an iframe could not render it. Content
      // comes from workspaceFile and downloads go through a Blob.
      workspaceFile: { runId: workspaceRunId, path: file.path },
    }));
  const codeSnippets = items.filter((artifact) => artifact.kind === "code");
  const deliverables = items.filter((artifact) => artifact.kind !== "code");
  const definitions = artifacts.filter((artifact) =>
    definitionTarget(artifact, projectId),
  );
  const operations = artifacts.filter(
    (artifact) =>
      artifact.draft &&
      !definitionTarget(artifact, projectId) &&
      !artifact.draft.saved &&
      !artifact.draft.resolved &&
      !artifact.draft.inherited,
  );
  const mergeRequests = artifacts.filter(
    (artifact) => artifact.kind === "merge-request" && artifact.url,
  );
  // Links are standalone extra artifacts (e.g. a draft-free external URL that
  // is not already listed as a deliverable). All previewable, selectable items
  // share one list so preview navigation counts and cycles every one of them.
  const links = artifacts.filter(
    (artifact) =>
      (artifact.external || artifact.url || artifact.kind === "html") &&
      !artifact.draft &&
      !artifact.asset &&
      !items.includes(artifact) &&
      !definitions.includes(artifact) &&
      !operations.includes(artifact) &&
      !mergeRequests.includes(artifact) &&
      !artifact.workspaceFile,
  );
  const previewItems = [
    ...codeSnippets,
    ...deliverables,
    ...links,
    ...workspaceFiles,
    ...definitions,
    ...operations,
    ...mergeRequests,
  ];
  const previewIndex = selected
    ? previewItems.findIndex((item) => item.id === selected.id)
    : -1;
  const previewNav = (step) => {
    if (!previewItems.length || previewIndex < 0) return;
    const next =
      (previewIndex + step + previewItems.length) % previewItems.length;
    setSelected(previewItems[next]);
  };
  // One predicate drives both the pill counts and the rendered rows, so a row
  // can never be counted under a category that then filters it out.
  const matchesCategory = (artifact, value) => {
    if (value === "all") return true;
    // Workspace files have their own pill; letting them into "files" would
    // double-count them.
    if (value === "files")
      return (
        !artifact.workspaceFile &&
        (["html", "svg", "mermaid", "attachment", "slides", "ppt"].includes(
          artifact.kind,
        ) ||
          (Boolean(artifact.external || artifact.url) &&
            artifact.kind !== "merge-request" &&
            !artifact.draft &&
            !artifact.asset))
      );
    if (value === "workspace") return !!artifact.workspaceFile;
    if (value === "merge-requests") return artifact.kind === "merge-request";
    if (value === "loops")
      return ["sop", "role"].includes(artifact.kind) || !!artifact.draft;
    return artifact.kind === "code";
  };
  const categoryMatches = (artifact) => matchesCategory(artifact, category);
  const allArtifacts = [
    ...codeSnippets,
    ...deliverables,
    ...links,
    ...workspaceFiles,
    ...definitions,
    ...operations,
    ...mergeRequests,
  ];
  const hasNonCode = allArtifacts.some((artifact) => artifact.kind !== "code");
  const count =
    codeSnippets.length +
    deliverables.length +
    links.length +
    workspaceFiles.length +
    definitions.length +
    operations.length +
    mergeRequests.length +
    runs.length +
    subagents.length;
  const query = search.trim().toLocaleLowerCase();
  const matches = (...values) =>
    !query ||
    values.filter(Boolean).join(" ").toLocaleLowerCase().includes(query);
  const displayTerms = (...labels) => labels.flatMap((label) => [label, displayCopy(label)]);
  const matchesArtifact = (artifact, group) =>
    matches(
      artifact.name,
      artifact.source,
      artifact.kind,
      artifact.mimeType,
      artifact.asset?.name,
      artifact.asset?.description,
      artifact.asset?.status,
      ...displayTerms(group, artifact.draft?.tool && actionName(artifact.draft.tool)),
    );
  const visibleItems = deliverables.filter((artifact) =>
    matchesArtifact(artifact, "文件") && categoryMatches(artifact),
  );
  const visibleLinks = links.filter((artifact) =>
    matchesArtifact(artifact, "文件与网页") && categoryMatches(artifact),
  );
  const visibleWorkspaceFiles = workspaceFiles.filter((artifact) =>
    matchesArtifact(artifact, "工作区产出") && categoryMatches(artifact),
  );
  const visibleCodeSnippets = codeSnippets.filter((artifact) =>
    matchesArtifact(artifact, "代码片段") && categoryMatches(artifact),
  );
  const snippetExpanded =
    codeExpanded || category === "code" || Boolean(query) || !hasNonCode;
  // Only categories this conversation actually has are worth a pill: an empty
  // pill row under an empty list is just noise. Counts come from the same
  // predicate the list uses, so a pill's number always matches its rows.
  const countIn = (value, group) =>
    group.filter((artifact) => matchesCategory(artifact, value)).length;
  const activeCategories = [
    ["files", "文件与网页", countIn("files", deliverables) + countIn("files", links)],
    ["workspace", "工作区产出", countIn("workspace", workspaceFiles)],
    ["merge-requests", "合并请求", countIn("merge-requests", mergeRequests)],
    [
      "loops",
      "LOOP 与记录",
      countIn("loops", definitions) +
        countIn("loops", operations) +
        countIn("loops", runs.map(() => ({ kind: "sop", draft: {} }))) +
        countIn("loops", subagents.map(() => ({ kind: "sop", draft: {} }))),
    ],
    ["code", "代码片段", countIn("code", codeSnippets)],
  ]
    .filter(([, , count]) => count > 0)
    .map(([value, label]) => [value, label]);
  const visibleDefinitions = definitions.filter((artifact) =>
    matchesArtifact(artifact, "LOOP 与角色") && categoryMatches(artifact),
  );
  const visibleOperations = operations.filter((artifact) =>
    matchesArtifact(artifact, "待确认操作") && categoryMatches(artifact),
  );
  const visibleMergeRequests = mergeRequests.filter((artifact) =>
    matches(artifact.name, artifact.source, artifact.url, ...displayTerms("合并请求")) && categoryMatches(artifact),
  );
  const visibleRuns = runs.filter((run) =>
    categoryMatches({ kind: "sop", draft: {} }) &&
    matches(
      run.id,
      run.workflowSnapshot?.name,
      ...displayTerms(runStatus[run.status] || run.status, "LOOP 运行"),
      ...(run.workflowSnapshot?.nodes || []).flatMap((item) => [
        item.id,
        item.name,
      ]),
    ),
  );
  const visibleSubagents = subagents.filter((agent) =>
    categoryMatches({ kind: "sop", draft: {} }) &&
    matches(
      subagentName(agent),
      agent.subagent,
      agent.agentId,
      // Every dispatch's model: a resumed agent may have run on several.
      ...Object.values(agent.models || {}),
      agent.model,
      subagentStatus(agent, live).label,
      "子 Agent",
      uiText("子 Agent", "Subagents"),
      ...agent.dispatches.map((step) => step.detail),
    ),
  );
  const matchCount =
    visibleItems.length +
    visibleLinks.length +
    visibleWorkspaceFiles.length +
    visibleCodeSnippets.length +
    visibleDefinitions.length +
    visibleOperations.length +
    visibleMergeRequests.length +
    visibleRuns.length +
    visibleSubagents.length;
  const row = (artifact) => {
    const Icon = artifactIcon(artifact);
    const target = definitionTarget(artifact, projectId);
    // External deliverables (a submitted pull request) live on the code host,
    // so the row opens them in a new tab instead of opening a local preview.
    const href = target?.href || (artifact.external ? artifact.url : "");
    const Row = href ? "a" : "button";
    const title = target
      ? `${artifact.name} · ${displayCopy(target.label)}`
      : artifact.external
        ? `${artifact.name} · ${displayCopy("在代码仓库打开")}`
        : artifact.name;
    return (
      <Row
        className={`artifact-row artifact-file-row ${selected?.id === artifact.id ? "is-selected" : ""}`}
        key={artifact.id}
        data-i18n-skip-attrs="title"
        title={title}
        aria-current={selected?.id === artifact.id ? "true" : undefined}
        {...(href
          ? { href, target: "_blank", rel: "noopener noreferrer" }
          : { type: "button", onClick: () => setSelected(artifact) })}
      >
        <span className="artifact-file-icon">
          <Icon size={16} />
        </span>
        <span className="artifact-file-copy">
          <strong data-i18n-skip="">{artifact.name}</strong>
          <small>
            {target
              ? `${artifact.kind === "sop" ? "LOOP" : "角色"} · ${artifact.asset?.status === "published" ? "已发布" : "已保存"}`
              : artifact.source}
            {artifact.size
              ? ` · ${artifact.size < 1024 ? `${artifact.size} B` : `${Math.ceil(artifact.size / 1024)} KB`}`
              : ""}
          </small>
        </span>
        {href ? (
          <ExternalLink className="artifact-row-action" size={13} />
        ) : (
          <ChevronRight className="artifact-row-action" size={13} />
        )}
      </Row>
    );
  };
  return (
    <>
      {!layout.compact ? (
        <div
          role="separator"
          aria-orientation="vertical"
          aria-valuemin={0}
          aria-valuemax={layout.maxWidth}
          aria-valuenow={layout.width}
          aria-label="调整产物侧栏宽度"
          tabIndex={open ? 0 : -1}
          aria-hidden={!open || undefined}
          inert={!open}
          className="artifact-panel-sash"
          onPointerDown={layout.startResize}
          onPointerMove={layout.resize}
          onPointerUp={layout.finishResize}
          onPointerCancel={layout.finishResize}
          onKeyDown={layout.resizeByKey}
          onDoubleClick={layout.resetWidth}
        />
      ) : null}
      <aside
        ref={root}
        className="side-panel artifact-panel"
        id="conversation-artifacts"
        role={layout.compact ? "dialog" : "complementary"}
        aria-modal={layout.compact && open ? "true" : undefined}
        aria-label={view === "changes" ? "会话改动" : browsing ? "Agent 浏览器" : coding ? "工作区 IDE" : "会话产物"}
        aria-hidden={!open || undefined}
        inert={!open}
        data-compact={layout.compact || undefined}
        data-covered={layout.covered || undefined}
        data-resizing={layout.dragging || undefined}
      >
        <header className="artifact-panel-header">
          <div className="artifact-panel-tabs" role="tablist" aria-label="侧栏内容">
            <button
              type="button"
              role="tab"
              aria-selected={listView}
              className={listView ? "is-active" : ""}
              onClick={() => onViewChange("artifacts")}
            >
              <HarnessIcon name="artifact" size={14} />
              <span>产物</span>
              <small>{count}</small>
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={view === "changes"}
              className={view === "changes" ? "is-active" : ""}
              onClick={() => onViewChange("changes")}
              disabled={!workspaceRunId}
              title={
                workspaceRunId
                  ? uiText("查看本次会话写入工作区的改动", "View changes written to the workspace in this conversation")
                  : uiText("本次会话还没有工作区", "This conversation does not have a workspace yet")
              }
            >
              <HarnessIcon name="edit" size={14} />
              <span>改动</span>
              <small>{workspaceChanges?.files?.length || 0}</small>
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={browsing}
              className={browsing ? "is-active" : ""}
              onClick={() => onViewChange("browser")}
              disabled={!workspaceRunId}
              title={
                workspaceRunId
                  ? uiText("实时查看并操作 Agent 正在用的浏览器", "Watch and interact with the agent’s live browser")
                  : uiText("本次会话还没有工作区", "This conversation does not have a workspace yet")
              }
            >
              <HarnessIcon name="stage-browser" size={14} />
              <span>{uiText("浏览器", "Browser")}</span>
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={coding}
              className={coding ? "is-active" : ""}
              onClick={() => onViewChange("ide")}
              disabled={!workspaceRunId}
              title={
                workspaceRunId
                  ? uiText("在 VS Code 里浏览、编辑本次会话的工作区", "Browse and edit this conversation’s workspace in VS Code")
                  : uiText("本次会话还没有工作区", "This conversation does not have a workspace yet")
              }
            >
              <HarnessIcon name="stage-ide" size={14} />
              <span>IDE</span>
            </button>
          </div>
          <div className="artifact-panel-actions">
            {layout.compact ? (
              <button
                type="button"
                className="artifact-panel-back-to-chat"
                aria-label="返回聊天"
                onClick={onClose}
              >
                <HarnessIcon name="arrow-left" size={16} />
                <span>返回聊天</span>
              </button>
            ) : (
              <>
                <IconButton
                  label={layout.covered ? "还原产物侧栏" : "全屏产物侧栏"}
                  onClick={layout.toggleCovered}
                >
                  <HarnessIcon
                    name={layout.covered ? "expand" : "preview-expand"}
                    size={16}
                  />
                </IconButton>
                <IconButton label="关闭产物侧栏" onClick={onClose}>
                  <X size={16} />
                </IconButton>
              </>
            )}
          </div>
        </header>
        {!listView ? null : selected ? (
          <div className="artifact-preview-toolbar">
            <button
              type="button"
              className="artifact-preview-back"
              onClick={() => (nodeId ? setNodeId(null) : setSelected(null))}
            >
              <ChevronLeft size={14} />
              <span>{nodeId ? "返回流程节点" : "返回产物列表"}</span>
            </button>
            {!nodeId && !selectedAgent && previewIndex >= 0 && previewItems.length > 1 ? (
              <div className="artifact-preview-nav" role="group" aria-label="切换产物预览">
                <button
                  type="button"
                  aria-label="上一个预览"
                  onClick={() => previewNav(-1)}
                >
                  <ChevronLeft size={14} />
                </button>
                <span>
                  {previewIndex + 1}/{previewItems.length}
                </span>
                <button
                  type="button"
                  aria-label="下一个预览"
                  onClick={() => previewNav(1)}
                >
                  <ChevronRight size={14} />
                </button>
              </div>
            ) : null}
            {prepareWorkflowDraft && selected?.kind === "attachment" && isWorkflowDocument(selected.name) ? (
              <button type="button" className="artifact-preview-back"
                onClick={() => prepareWorkflowDraft({ attachment: selected })}>
                <HarnessIcon name="workflow" size={13} />
                <span>存为流程草稿</span>
              </button>
            ) : null}
            {nodeId ? <span className="artifact-node-title" data-i18n-skip="">{nodeDefinition?.name || nodeId}</span> : null}
            {selectedAgent ? (
              <>
                <span className="artifact-node-title" data-i18n-skip="">{subagentName(selectedAgent)}</span>
                <small className="node-header-meta" data-i18n-skip="" title={[selectedAgent.subagent, selectedAgent.agentId, selectedAgent.model].filter(Boolean).join(" · ")}>
                  {[subagentStatus(selectedAgent, live).label, selectedAgent.model].filter(Boolean).join(" · ")}
                </small>
              </>
            ) : null}
            {nodeId ? (
              <small
                className="node-header-meta"
                title={[node?.model, runStatus[node?.status] || node?.status]
                  .filter(Boolean)
                  .join(" · ")}
              >
                {node?.model || runStatus[node?.status]}
              </small>
            ) : null}
          </div>
        ) : count ? (
          <div className="artifact-directory-tools">
            <label className="artifact-search">
              <HarnessIcon name="search" size={14} />
              <input
                ref={searchInput}
                type="search"
                aria-label="搜索产物"
                placeholder="搜索产物"
                value={search}
                onChange={(event) => setSearch(event.target.value)}
                onKeyDown={(event) => {
                  if (event.key === "Escape" && search) {
                    event.preventDefault();
                    event.stopPropagation();
                    setSearch("");
                  }
                }}
              />
              {search ? (
                <IconButton
                  label="清空产物搜索"
                  onClick={() => {
                    setSearch("");
                    searchInput.current?.focus();
                  }}
                >
                  <X size={13} />
                </IconButton>
              ) : null}
            </label>
            {query ? (
              <span className="artifact-search-count" role="status">
                {uiText(`${matchCount} 项`, `${matchCount} ${matchCount === 1 ? "result" : "results"}`)}
              </span>
            ) : null}
          </div>
        ) : null}
        {!listView || selected || !count || activeCategories.length < 2 ? null : (
          <div className="artifact-category-pills" role="group" aria-label="产物分类">
            {[["all", "全部"]].concat(activeCategories).map(([value, label]) => (
              <button
                key={value}
                type="button"
                className={category === value ? "is-active" : ""}
                aria-pressed={category === value}
                onClick={() => setCategory(value)}
              >
                {label}
              </button>
            ))}
          </div>
        )}
        <div
          className="artifact-panel-content artifact-panel-keep-alive"
          hidden={!runChange}
          inert={!runChange}
          aria-hidden={!runChange || undefined}
        >
          {mountChangeRun || runChange ? (
            <ChangesPanel
              key={`changes-${mountChangeRun || "empty"}`}
              changes={workspaceChanges}
              onPrepareWorkflowDraft={prepareWorkflowDraft}
              onOpenInIDE={onOpenInIDE}
              onCiteFile={onCiteFile}
            />
          ) : null}
        </div>
        <div
          className="artifact-panel-content workspace-ide-content artifact-panel-keep-alive"
          hidden={!runIDE}
          inert={!runIDE}
          aria-hidden={!runIDE || undefined}
        >
          {mountIDERun ? (
            <WorkspaceIDE
              key={`ide-${mountIDERun}`}
              runId={mountIDERun}
              active={runIDE && open}
              openFileRequest={runIDE ? ideFileRequest : null}
              onOpenFileHandled={onIdeFileRequestHandled}
              onMaximize={layout.compact ? undefined : layout.toggleCovered}
            />
          ) : runIDE ? (
            <div className="agent-browser-empty" role="status">
              <HarnessIcon name="stage-ide" size={28} />
              <p>本次会话还没有工作区。让助手打开工作区后，可以在这里用 VS Code 浏览和编辑它的代码。</p>
            </div>
          ) : null}
        </div>
        <div
          className="artifact-panel-content agent-browser-content artifact-panel-keep-alive"
          hidden={!runBrowser}
          inert={!runBrowser}
          aria-hidden={!runBrowser || undefined}
        >
          {mountBrowserRun ? (
            <AgentBrowser
              key={`browser-${mountBrowserRun}`}
              runId={mountBrowserRun}
              active={runBrowser && open}
              request={runBrowser ? browserRequest : null}
              onRequestHandled={onBrowserRequestHandled}
              onAddElement={
                onAddElement &&
                ((ref) => {
                  onAddElement(ref);
                  // A compact panel covers the composer: go back so the
                  // new chip is in view.
                  if (layout.compact) onClose();
                })
              }
            />
          ) : runBrowser ? (
            <div className="agent-browser-empty" role="status">
              <HarnessIcon name="stage-browser" size={28} />
              <p>本次会话还没有工作区。让助手打开工作区或网页后，可以在这里实时查看和操作它用的浏览器。</p>
            </div>
          ) : null}
        </div>
        {!listView ? null : (
        <div className="artifact-panel-content">
          {selectedRun ? (
            <SopRunPanel
              key={selectedRun.id}
              runs={[selectedRun]}
              embedded
              selectedNodeId={nodeId}
              onSelectNode={setNodeId}
              onClose={() => setSelected(null)}
            />
          ) : selectedAgent ? (
            <SubagentSession
              agent={selectedAgent}
              live={live}
              artifacts={artifacts}
              onOpenArtifact={setSelected}
              sessionId={chat.session?.id}
              loadActivity={chat.loadActivity}
            />
          ) : selected?.kind === "subagent" ? (
            <div className="artifact-panel-empty" role="status">
              <HarnessIcon name="user" size={28} />
              <p>这个子 Agent 的记录已不在当前对话里。</p>
            </div>
          ) : selected ? (
            <div className="artifact-panel-preview">
              {["sop", "role"].includes(selected.kind) ? (
                <DefinitionPreview artifact={selected} />
              ) : selected.kind === "operation" ? (
                <OperationPreview artifact={selected} runs={runs} />
              ) : (
                <ArtifactPreview
                  artifact={selected}
                  knowledgeReads={
                    selected.knowledgeReads ||
                    (selected.nodeId
                      ? // Never borrow another run's reads for the same node.
                        (selected.runId
                          ? runs?.find((r) => r.id === selected.runId)
                          : runs?.find(
                              (r) => r.nodes?.[selected.nodeId]?.knowledgeReads?.length,
                            )
                        )?.nodes?.[selected.nodeId]?.knowledgeReads || []
                      : [])
                  }
                  attempt={selected.attempt}
                />
              )}
              {selected.draft ? (
                <DraftCard
                  artifact={selected}
                  context={
                    operationContext || {
                      projects: chat.projects,
                      projectId,
                      runs,
                      references:
                        chat.session?.messages?.flatMap(
                          (message) => message.references || [],
                        ) || [],
                    }
                  }
                  onApply={chat.readOnly ? null : chat.applyDraft}
                  onPreview={() => {}}
                />
              ) : null}
            </div>
          ) : (
            <>
              {visibleMergeRequests.length ? (
                <section className="artifact-section">
                  <h3>合并请求</h3>
                  {visibleMergeRequests.map(row)}
                </section>
              ) : null}
              {visibleItems.length || visibleLinks.length ? (
                <section className="artifact-section">
                  <h3>文件与网页</h3>
                  {[...visibleItems, ...visibleLinks].map(row)}
                </section>
              ) : null}
              {visibleWorkspaceFiles.length ? (
                <section className="artifact-section">
                  <h3>工作区产出</h3>
                  {visibleWorkspaceFiles.map(row)}
                </section>
              ) : null}
              {visibleCodeSnippets.length ? (
                <section className="artifact-section artifact-code-section">
                  <button
                    type="button"
                    className="artifact-section-toggle"
                    aria-expanded={snippetExpanded}
                    onClick={() => setCodeExpanded((value) => !value)}
                  >
                    <HarnessIcon
                      name={snippetExpanded ? "chevron-down" : "chevron-right"}
                      size={13}
                    />
                    <h3>代码片段</h3>
                    <small>{visibleCodeSnippets.length}</small>
                  </button>
                  {snippetExpanded ? visibleCodeSnippets.map(row) : null}
                </section>
              ) : null}
              {visibleDefinitions.length ? (
                <section className="artifact-section">
                  <h3>LOOP 与角色</h3>
                  {visibleDefinitions.map(row)}
                </section>
              ) : null}
              {visibleRuns.length ? (
                <section className="artifact-section">
                  <h3>LOOP 运行</h3>
                  {visibleRuns.map((run) => (
                    <button
                      type="button"
                      className="artifact-row artifact-run-row"
                      key={run.id}
                      onClick={() =>
                        setSelected({
                          kind: "run",
                          id: run.id,
                          runId: run.id,
                          name: run.workflowSnapshot?.name || "LOOP 运行",
                        })
                      }
                    >
                      <span className="artifact-file-icon">
                        <GitBranch size={16} />
                      </span>
                      <span className="artifact-file-copy">
                        <strong data-i18n-skip={run.workflowSnapshot?.name ? "" : undefined}>
                          {run.workflowSnapshot?.name || "LOOP 运行"}
                        </strong>
                        <small>
                          <i
                            className={`artifact-run-dot status-${run.status}`}
                          />
                          {runStatus[run.status] || run.status} ·{" "}
                          {
                            Object.values(run.nodes || {}).filter(
                              (item) => item.status === "succeeded",
                            ).length
                          }
                          /{run.workflowSnapshot?.nodes?.length || 0} 节点
                        </small>
                      </span>
                      <ChevronRight className="artifact-row-action" size={13} />
                    </button>
                  ))}
                </section>
              ) : null}
              {visibleSubagents.length ? (
                <section className="artifact-section">
                  <h3>{uiText("子 Agent", "Subagents")}</h3>
                  {visibleSubagents.map((agent) => {
                    const status = subagentStatus(agent, live);
                    const count = agent.dispatches.length;
                    return (
                      <button
                        type="button"
                        className="artifact-row artifact-run-row"
                        key={agent.key}
                        onClick={() =>
                          setSelected({
                            kind: "subagent",
                            id: `subagent-${agent.key}`,
                            agentKey: agent.key,
                            dispatchId: agent.dispatches[0]?.id,
                            name: subagentName(agent),
                          })
                        }
                      >
                        <span className="artifact-file-icon">
                          <HarnessIcon
                            name={status.tone === "running" ? "spinner" : "user"}
                            motion={status.tone === "running" ? "busy" : "idle"}
                            size={16}
                          />
                        </span>
                        <span className="artifact-file-copy">
                          <strong data-i18n-skip="">{subagentName(agent)}</strong>
                          <small>
                            <i className={`artifact-run-dot status-${{ done: "succeeded", running: "running", failed: "failed" }[status.tone] || "canceled"}`} />
                            {status.label}
                            {agent.model ? <span data-i18n-skip="">{uiText(` · 模型 ${agent.model}`, ` · Model ${agent.model}`)}</span> : null}
                            {count > 1 ? uiText(` · 派发 ${count} 次`, ` · ${count} dispatches`) : ""}
                            {agent.dispatches.at(-1)?.detail
                              ? ` · ${agent.dispatches.at(-1).detail}`
                              : ""}
                          </small>
                        </span>
                        <ChevronRight className="artifact-row-action" size={13} />
                      </button>
                    );
                  })}
                </section>
              ) : null}
              {visibleOperations.length ? (
                <section className="artifact-section">
                  <h3>待确认操作</h3>
                  {visibleOperations.map(row)}
                </section>
              ) : null}
              {!matchCount ? (
                <div className="artifact-panel-empty" role="status">
                  <HarnessIcon name="artifact" size={28} />
                  <p>{query ? uiText("没有匹配的产物。", "No matching artifacts.") : uiText("此会话还没有产物。", "No artifacts yet.")}</p>
                  {!query ? <p>{uiText("会话生成的文档、图片、代码文件和 LOOP 节点交付物会出现在这里。", "Documents, images, code files, and LOOP deliverables from this conversation will appear here.")}</p> : null}
                </div>
              ) : null}
            </>
          )}
        </div>
        )}
      </aside>
    </>
  );
}
