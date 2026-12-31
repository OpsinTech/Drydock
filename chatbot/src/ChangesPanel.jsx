import { useEffect, useMemo, useRef, useState } from "react";
import HarnessIcon from "./HarnessIcon";
import { IconButton } from "./ui";
import { branchCompareUrl, buildSideBySideRows, diffTotals } from "./changes";
import { highlightCodeLine, languageForPath } from "./code-block.js";
import { isWorkflowDocument } from "./platform.js";
import { uiText } from "./display-copy.js";
import "./changes-panel.css";

// Rendering a huge generated file line by line is slower than it is useful.
const MAX_LINES = 2000;
const MAX_ROWS = 400;
const NO_FILES = [];
const NO_EXPANSIONS = {};

function diffRows(patch) {
  const rows = [];
  for (const hunk of patch?.hunks || []) {
    rows.push({ kind: "hunk", header: hunk.header, section: hunk.section });
    for (const line of hunk.lines || []) rows.push(line);
  }
  return rows;
}

// Jumping from a file row to the editor should land on the first line the
// change actually touches, not always line 1: a big generated file makes line 1
// useless. Additions win; failing that the first line after a deletion, then the
// hunk's own start line.
function firstChangedLine(patch) {
  for (const hunk of patch?.hunks || []) {
    for (const line of hunk.lines || []) {
      if (line.kind === "add" && line.newNo > 0) return line.newNo;
    }
    let sawDel = false;
    let lastNew = 0;
    for (const line of hunk.lines || []) {
      if (line.kind === "del") sawDel = true;
      else if (line.newNo > 0) {
        if (sawDel) return line.newNo;
        lastNew = line.newNo;
      }
    }
    if (sawDel && lastNew > 0) return lastNew;
    const match = /\+(\d+)/.exec(hunk.header || "");
    if (match && Number(match[1]) > 0) return Number(match[1]);
  }
  return 1;
}

function HighlightedText({ text, language }) {
  const nodes = highlightCodeLine(text, language);
  return nodes ? <>{nodes}</> : (text || " ");
}

function DiffLine({ line, language }) {
  return (
    <div className={`diff-line is-${line.kind}`}>
      <span className="diff-no" aria-hidden="true">
        {line.kind === "add" ? "" : line.oldNo || ""}
      </span>
      <span className="diff-no" aria-hidden="true">
        {line.kind === "del" ? "" : line.newNo || ""}
      </span>
      <span className="diff-mark" aria-hidden="true">
        {line.kind === "add" ? "+" : line.kind === "del" ? "-" : ""}
      </span>
      <span className="diff-text">
        <HighlightedText text={line.text} language={language} />
      </span>
    </div>
  );
}

function SideBySideCell({ line, language, side }) {
  return (
    <div className={`diff-cell${line ? ` is-${line.kind}` : " is-empty"}`}>
      {line ? (
        <>
          <span className="diff-no" aria-hidden="true">
            {side === "left" ? line.oldNo : line.newNo}
          </span>
          <span className="diff-mark" aria-hidden="true">
            {line.kind === "del" ? "-" : line.kind === "add" ? "+" : ""}
          </span>
          <span className="diff-text">
            <HighlightedText text={line.text} language={language} />
          </span>
        </>
      ) : null}
    </div>
  );
}

function FileRow({ file, selected, onSelect }) {
  return (
    <button
      type="button"
      className={`change-row ${selected ? "is-selected" : ""}`}
      onClick={onSelect}
      data-i18n-skip-attrs="title"
      title={file.path}
      aria-current={selected ? "true" : undefined}
    >
      <span className={`change-status is-${file.status}`} aria-label={file.label}>
        {file.status}
      </span>
      <span className="change-copy">
        <strong data-i18n-skip="">{file.name}</strong>
        <small data-i18n-skip={file.dir || file.repository ? "" : undefined}>{file.dir || file.repository || "工作区根目录"}</small>
      </span>
      <span className="change-stat">
        {file.additions ? <i className="is-add">+{file.additions}</i> : null}
        {file.deletions ? <i className="is-del">−{file.deletions}</i> : null}
        {file.untracked ? <i className="is-new">未跟踪</i> : null}
      </span>
      <HarnessIcon name="chevron-right" size={13} className="change-row-arrow" />
    </button>
  );
}

// What the empty state has to explain: this view only reads the working tree,
// so a session that committed or pushed still shows nothing here. Naming the
// branches and linking to the code host keeps that case from looking like a broken panel.
function BranchEntry({ repository }) {
  const compareUrl = branchCompareUrl(repository);
  if (!repository?.workBranch) return null;
  return (
    <>
      <small className="changes-branch">
        {uiText("工作分支 ", "Work branch ")}<code data-i18n-skip="">{repository.workBranch}</code>
        {repository.baseBranch && repository.baseBranch !== repository.workBranch ? (
          <>
            {uiText("，基线 ", ", base ")}<code data-i18n-skip="">{repository.baseBranch}</code>
          </>
        ) : null}
      </small>
      {compareUrl ? (
        <a
          className="changes-branch-link"
          href={compareUrl}
          target="_blank"
          rel="noopener noreferrer"
        >
          <HarnessIcon name="preview-expand" size={13} />
          在代码仓库查看这个分支的改动
        </a>
      ) : null}
    </>
  );
}

function EmptyChanges({ repository, scope }) {
  const branch = scope === "branch";
  return (
    <div className="changes-empty">
      <HarnessIcon name="git" size={24} />
      <p>{branch ? "这个分支相对基线没有改动。" : "工作区没有未提交改动。"}</p>
      {branch ? null : repository?.workBranch ? null : (
        <small>助手写入或命令修改的文件会出现在这里，相对 HEAD 实时统计。</small>
      )}
      {branch ? null : <small>已提交或已推送的改动不计入这里。</small>}
      <BranchEntry repository={repository} />
    </div>
  );
}

// The "改动" view of the conversation side panel: every file the agent touched
// in the workspace, with a line-by-line diff. The workspace git state is the
// source of truth, so files changed by shell commands show up too.
export default function ChangesPanel({
  changes,
  onPrepareWorkflowDraft,
  onOpenInIDE,
  onCiteFile,
}) {
  const [selectedPath, setSelectedPath] = useState("");
  const [patches, setPatches] = useState({});
  const [loadingPath, setLoadingPath] = useState("");
  const [error, setError] = useState("");
  const [filter, setFilter] = useState("");
  // Two independent dimensions: how a single file's diff is drawn, and whether
  // the file list shows inline previews. Conflating them into one value made the
  // list flip back to "list" as soon as the user picked a diff style.
  const [diffMode, setDiffMode] = useState("inline");
  const [listExpanded, setListExpanded] = useState(false);
  const [detailCollapsed, setDetailCollapsed] = useState({});
  const inflight = useRef(new Set());
  // Bumping this on every scope switch lets a late patch response from the
  // previous scope be dropped instead of landing in the new scope's cache.
  const loadGen = useRef(0);
  const files = changes?.files || NO_FILES;
  const selected = files.find((file) => file.path === selectedPath) || null;
  const loadFile = changes?.loadFile;
  const repositories = changes?.repositories || [];
  const repository =
    repositories.find((repo) => Boolean(repo?.workBranch && repo.workBranch !== repo.baseBranch)) ||
    repositories[0] ||
    null;
  const hasBranch = repositories.some(
    (repo) => Boolean(repo?.workBranch && repo.workBranch !== repo.baseBranch),
  );
  const scope = changes?.scope || "working";
  const runId = changes?.runId || "";
  const setScope = changes?.setScope || (() => {});
  // Reset cached patches when the run or scope changes, or when the refreshed
  // file list actually changes (signature), not on every poll that returns a
  // fresh `files` array; otherwise the selected file would refetch every 6s.
  const scopeKey = `${runId}\u0000${scope}`;
  const filesSignature = files
    .map(
      (file) =>
        `${file.path}:${file.status}:${file.additions || 0}:${file.deletions || 0}:${file.patch ? "p" : ""}`,
    )
    .join("|");
  const query = filter.trim().toLocaleLowerCase();
  const visibleFiles = query
    ? files.filter((file) => file.path.toLocaleLowerCase().includes(query))
    : files;
  const selectedIndex = visibleFiles.findIndex((file) => file.path === selectedPath);

  useEffect(() => {
    if (selectedPath && !selected) setSelectedPath("");
  }, [selectedPath, selected]);

  useEffect(() => {
    setError("");
  }, [selectedPath]);

  useEffect(() => {
    loadGen.current += 1;
    inflight.current.clear();
    setPatches({});
    setError("");
    setLoadingPath("");
  }, [scopeKey, filesSignature]);

  useEffect(() => {
    if (
      !selected ||
      selected.patch ||
      Object.prototype.hasOwnProperty.call(patches, selected.path)
    )
      return;
    if (inflight.current.has(selected.path)) return;
    if (!loadFile) return;
    const gen = loadGen.current;
    inflight.current.add(selected.path);
    setLoadingPath(selected.path);
    setError("");
    loadFile(selected)
      .then((patch) => {
        if (loadGen.current !== gen) return;
        setPatches((previous) => ({ ...previous, [selected.path]: patch }));
      })
      .catch((reason) => {
        if (loadGen.current !== gen) return;
        setError(reason?.message || uiText("读取改动失败", "Failed to load diff"));
      })
      .finally(() => {
        inflight.current.delete(selected.path);
        if (loadGen.current !== gen) return;
        setLoadingPath("");
      });
  }, [selected, patches, loadFile]);

  // "全部展开" starts with the first fifteen non-oversized patched files so a
  // large generated diff cannot lock the panel while it renders.
  const initialExpand = useMemo(() => {
    const result = {};
    let count = 0;
    for (const file of files) {
      const patch = file.patch || patches[file.path];
      const rows = diffRows(patch).length;
      if (!patch || patch.binary || file.status === "D" || rows > MAX_ROWS) continue;
      result[file.path] = true;
      count += 1;
      if (count >= 15) break;
    }
    return result;
  }, [files, patches]);
  // The detail view keeps its own auto-expansion; the list previews only open
  // when the user explicitly asks for "全部展开".
  const listAutoExpand = listExpanded ? initialExpand : NO_EXPANSIONS;
  const totals = useMemo(() => diffTotals(files), [files]);

  const moveFile = (step) => {
    if (!visibleFiles.length) return;
    const next = selectedIndex < 0
      ? (step > 0 ? 0 : visibleFiles.length - 1)
      : (selectedIndex + step + visibleFiles.length) % visibleFiles.length;
    setSelectedPath(visibleFiles[next].path);
  };
  const copyPath = async () => {
    if (!selected) return;
    try {
      await navigator.clipboard?.writeText(selected.path);
    } catch {
      /* clipboard permission can be refused */
    }
  };

  const status = changes?.status || "idle";
  const toolbar = (
    <div className="changes-toolbar">
      <label className="changes-filter">
        <HarnessIcon name="search" size={13} />
        <input
          type="search"
          aria-label="筛选文件"
          placeholder="筛选文件"
          value={filter}
          onChange={(event) => setFilter(event.target.value)}
          onKeyDown={(event) => {
            if (event.key === "Escape" && filter) {
              event.preventDefault();
              event.stopPropagation();
              setFilter("");
            }
          }}
        />
        {filter ? (
          <IconButton label="清空文件筛选" onClick={() => setFilter("")}>
            <HarnessIcon name="close" size={12} />
          </IconButton>
        ) : null}
      </label>
      {hasBranch ? (
        <div className="changes-scope" role="group" aria-label="改动范围">
          <button
            type="button"
            className={scope === "working" ? "is-active" : ""}
            aria-pressed={scope === "working"}
            onClick={() => setScope("working")}
          >
            未提交
          </button>
          <button
            type="button"
            className={scope === "branch" ? "is-active" : ""}
            aria-pressed={scope === "branch"}
            onClick={() => setScope("branch")}
          >
            整个分支
          </button>
        </div>
      ) : null}
      <IconButton label="刷新改动" onClick={changes?.refresh}>
        <HarnessIcon name="refresh" size={14} />
      </IconButton>
    </div>
  );

  if (selected) {
    const patch = selected.patch || patches[selected.path] || null;
    const rows = diffRows(patch);
    const shown = rows.length > MAX_LINES ? rows.slice(0, MAX_LINES) : rows;
    const sideRows = diffMode === "side" ? buildSideBySideRows(patch, MAX_LINES) : [];
    const truncated =
      rows.length > shown.length || (diffMode === "side" && sideRows.length >= MAX_LINES);
    const language = languageForPath(selected.path);
    const expandedFile = !detailCollapsed[selected.path];
    const canOpen = onOpenInIDE && selected.status !== "D";
    const targetLine = firstChangedLine(patch);
    return (
      <div className="changes-panel is-detail">
        <div className="changes-detail-bar">
          <button
            type="button"
            className="changes-back"
            onClick={() => setSelectedPath("")}
          >
            <HarnessIcon name="chevron-left" size={13} />
            <span>返回改动列表</span>
          </button>
          <span className="changes-file-index">
            {selectedIndex >= 0 ? `${selectedIndex + 1}/${visibleFiles.length}` : "1/1"}
          </span>
          <IconButton label="上一个文件" onClick={() => moveFile(-1)}>
            <HarnessIcon name="chevron-left" size={13} />
          </IconButton>
          <IconButton label="下一个文件" onClick={() => moveFile(1)}>
            <HarnessIcon name="chevron-right" size={13} />
          </IconButton>
          <span className="changes-detail-path" data-i18n-skip="" title={selected.path}>
            {selected.path}
          </span>
          <IconButton label="复制路径" onClick={copyPath}>
            <HarnessIcon name="copy" size={13} />
          </IconButton>
          {canOpen ? (
            <IconButton
              label="在 IDE 打开"
              onClick={() => onOpenInIDE({ path: selected.path, line: targetLine })}
            >
              <HarnessIcon name="stage-ide" size={13} />
            </IconButton>
          ) : null}
          {onCiteFile && selected.status !== "D" ? (
            <IconButton
              label="引用到对话框"
              onClick={() => onCiteFile({ path: selected.path, line: targetLine })}
            >
              <HarnessIcon name="crosshair" size={13} />
            </IconButton>
          ) : null}
          {onPrepareWorkflowDraft && patch && !patch.binary && selected.status !== "D" && isWorkflowDocument(selected.path) ? (
            <button type="button" className="changes-back" onClick={() => onPrepareWorkflowDraft({ workspacePath: selected.path })}>
              <HarnessIcon name="workflow" size={13} />
              <span>存为流程草稿</span>
            </button>
          ) : null}
        </div>
        <div className="changes-diff">
          {loadingPath === selected.path ? (
            <p className="changes-note">正在读取改动…</p>
          ) : error ? (
            <p className="changes-note is-error" role="alert">
              {error}
            </p>
          ) : !patch ? (
            <p className="changes-note">
              这个文件没有可展示的文本改动（可能是二进制文件或内容过大）。
            </p>
          ) : patch.binary ? (
            <p className="changes-note">二进制文件，无法逐行展示。</p>
          ) : rows.length ? (
            <>
              {selected.untracked ? (
                <p className="changes-note">
                  该文件尚未纳入 git，下面是它的完整内容。
                </p>
              ) : null}
              <div className="changes-diff-tools">
                <div className="changes-view-mode" role="group" aria-label="改动显示方式">
                  <button
                    type="button"
                    className={diffMode === "inline" ? "is-active" : ""}
                    aria-pressed={diffMode === "inline"}
                    onClick={() => setDiffMode("inline")}
                  >
                    Inline
                  </button>
                  <button
                    type="button"
                    className={diffMode === "side" ? "is-active" : ""}
                    aria-pressed={diffMode === "side"}
                    onClick={() => setDiffMode("side")}
                  >
                    Side-by-Side
                  </button>
                </div>
                <button
                  type="button"
                  className="changes-expand"
                  onClick={() => {
                    setDetailCollapsed((previous) => ({
                      ...previous,
                      [selected.path]: expandedFile,
                    }));
                  }}
                >
                  {expandedFile ? "收起" : "展开"}
                </button>
              </div>
              {!expandedFile ? (
                <button
                  type="button"
                  className="changes-collapsed"
                  onClick={() =>
                    setDetailCollapsed((previous) => ({
                      ...previous,
                      [selected.path]: false,
                    }))
                  }
                >
                  {uiText("展开改动内容", "Expand diff")}
                </button>
              ) : (
                <>
                  <div className="diff-body" data-i18n-skip="">
                    {diffMode === "side" ? (
                      sideRows.map((row, index) =>
                        row.kind === "hunk" ? (
                          <div className="diff-hunk" key={`h${index}`}>
                            <span>{row.header}</span>
                            {row.section ? <em>{row.section}</em> : null}
                          </div>
                        ) : (
                          <div className={`diff-side-row is-${row.kind}`} key={`s${index}`}>
                            <SideBySideCell line={row.left} language={language} side="left" />
                            <SideBySideCell line={row.right} language={language} side="right" />
                          </div>
                        ),
                      )
                    ) : (
                      shown.map((row, index) =>
                        row.kind === "hunk" ? (
                          <div className="diff-hunk" key={`h${index}`}>
                            <span>{row.header}</span>
                            {row.section ? <em>{row.section}</em> : null}
                          </div>
                        ) : (
                          <DiffLine key={`l${index}`} line={row} language={language} />
                        ),
                      )
                    )}
                  </div>
                  {truncated ? (
                    <p className="changes-note">
                      {uiText(`改动较大，仅展示前 ${MAX_LINES} 行（共 ${rows.length} 行）。`, `Showing the first ${MAX_LINES} of ${rows.length} lines.`)}
                    </p>
                  ) : null}
                </>
              )}
            </>
          ) : (
            <p className="changes-note">这个文件没有内容差异。</p>
          )}
        </div>
      </div>
    );
  }

  return (
    <div className="changes-panel">
      {toolbar}
      {changes?.warning ? (
        <p className="changes-note is-error" role="alert">
          {changes.warning}
        </p>
      ) : null}
      {status === "loading" ? (
        <p className="changes-note">正在读取工作区改动…</p>
      ) : status === "unavailable" || status === "error" ? (
        <div className="changes-empty">
          <HarnessIcon name="git" size={24} />
          <p>{changes?.reason || "工作区不可用。"}</p>
          <small>工作区可用后，这里会显示本次会话的改动。</small>
          {status === "unavailable" ? <BranchEntry repository={repository} /> : null}
        </div>
      ) : status === "idle" ? (
        <div className="changes-empty">
          <HarnessIcon name="git" size={24} />
          <p>这个会话还没有工作区。</p>
          <small>助手开始改代码后，改动会出现在这里。</small>
        </div>
      ) : visibleFiles.length ? (
        <>
          <div className="changes-list-tools">
            <p className="changes-summary">
              <strong>{files.length}</strong>
              <span>个文件</span>
              {totals.additions ? <i className="is-add">+{totals.additions}</i> : null}
              {totals.deletions ? <i className="is-del">−{totals.deletions}</i> : null}
            </p>
            <button
              type="button"
              className="changes-expand"
              onClick={() => setListExpanded((previous) => !previous)}
            >
              {listExpanded ? "列表模式" : "全部展开"}
            </button>
          </div>
          <div className="changes-list" role="list">
            {visibleFiles.map((file) => (
              <div key={file.path} className="changes-list-item">
                <FileRow
                  file={file}
                  selected={file.path === selectedPath}
                  onSelect={() => setSelectedPath(file.path)}
                />
                {listAutoExpand[file.path] ? (
                  <div className="changes-inline-diff">
                    {(() => {
                      const inlinePatch = file.patch || patches[file.path];
                      if (!inlinePatch || inlinePatch.binary)
                        return (
                          <p className="changes-note">
                            {file.untracked ? "点击文件加载完整内容。" : "没有可展示的文本改动。"}
                          </p>
                        );
                      return (
                        <div className="diff-body" data-i18n-skip="">
                          {diffRows(inlinePatch).slice(0, MAX_LINES).map((row, index) =>
                            row.kind === "hunk" ? (
                              <div className="diff-hunk" key={`h${index}`}>
                                <span>{row.header}</span>
                                {row.section ? <em>{row.section}</em> : null}
                              </div>
                            ) : (
                              <DiffLine key={`l${index}`} line={row} language={languageForPath(file.path)} />
                            ),
                          )}
                        </div>
                      );
                    })()}
                  </div>
                ) : null}
              </div>
            ))}
          </div>
        </>
      ) : changes?.gitUnavailable ? null : query ? (
        <div className="changes-empty">
          <HarnessIcon name="search" size={24} />
          <p>没有匹配的文件。</p>
        </div>
      ) : (
        <EmptyChanges repository={repository} scope={scope} />
      )}
      {changes?.truncated ? (
        <p className="changes-note">
          改动内容超过预览上限，部分文件的行数统计可能不完整。
        </p>
      ) : null}
      <p className="changes-footnote">
        {scope === "branch"
          ? "对比分支基线；包含未提交与已提交的改动。"
          : "只统计相对 HEAD 的未提交改动，包含命令修改的文件；提交 MR 前请逐项核对。"}
      </p>
    </div>
  );
}
