import React, { useCallback, useEffect, useRef } from "react";
import "./workspace-ide.css";

// The same vscode-web workbench the LOOP run record embeds (web/vscode.html),
// pointed at the conversation's workspace run. It only knows the run ID, so a
// conversation workspace and a borrowed LOOP workspace open the same way.
export function workspaceIDEURL(runId, { embed = false } = {}) {
  const params = new URLSearchParams({ run: runId });
  if (embed) params.set("embed", "1");
  return `/vscode.html?${params.toString()}`;
}

export function openWorkspaceIDEWindow(runId) {
  const name = "agentflow-vscode-" + String(runId || "").replace(/[^A-Za-z0-9_-]/g, "");
  const win = window.open(workspaceIDEURL(runId), name, "popup=yes,width=1440,height=900");
  try {
    win?.focus();
  } catch {
    /* cross-window focus can be refused */
  }
  return !!win;
}

export default function WorkspaceIDE({
  runId,
  active = true,
  openFileRequest = null,
  onOpenFileHandled = () => {},
  onMaximize = () => {},
}) {
  const iframeRef = useRef(null);
  const handledRef = useRef(null);
  // The iframe listens for openFile only after vscode.js boots; a request posted
  // before onLoad would be dropped silently, so it is parked here and flushed
  // once the workbench for this run is ready.
  const loadedRunRef = useRef("");
  const pendingOpenRef = useRef(null);
  const post = useCallback((message) => {
    iframeRef.current?.contentWindow?.postMessage(message, window.location.origin);
  }, []);
  const visibility = useCallback(
    (visible) => post({ type: "agentflow-vscode-host", action: "visibility", visible }),
    [post],
  );
  useEffect(() => {
    if (!runId) return undefined;
    const onMessage = (event) => {
      if (event.origin !== window.location.origin) return;
      const data = event.data;
      if (data?.type !== "agentflow-vscode" || data.runId !== runId) return;
      if (data.action === "popout") openWorkspaceIDEWindow(runId);
      if (data.action === "maximize") onMaximize();
    };
    window.addEventListener("message", onMessage);
    return () => window.removeEventListener("message", onMessage);
  }, [runId, onMaximize]);
  useEffect(() => {
    if (runId) visibility(!!active);
  }, [runId, active, visibility]);
  const flushOpenFile = useCallback(() => {
    const pending = pendingOpenRef.current;
    if (!pending || loadedRunRef.current !== runId) return;
    pendingOpenRef.current = null;
    post({
      type: "agentflow-vscode-host",
      action: "openFile",
      path: pending.path,
      line: pending.line || 1,
      runId,
    });
    onOpenFileHandled(pending.id);
  }, [onOpenFileHandled, post, runId]);
  useEffect(() => {
    if (!runId || !openFileRequest?.path) return;
    const key = `${openFileRequest.path}:${openFileRequest.line || 0}:${openFileRequest.id || ""}`;
    if (handledRef.current === key) return;
    handledRef.current = key;
    pendingOpenRef.current = openFileRequest;
    // The request is only acknowledged once the workbench has loaded and the
    // message was actually posted: acknowledging earlier would clear the
    // caller's pending request while the file never opens.
    flushOpenFile();
  }, [runId, openFileRequest, flushOpenFile]);
  return (
    <div className="workspace-ide">
      <iframe
        ref={iframeRef}
        className="workspace-ide-frame"
        aria-label="VS Code"
        src={workspaceIDEURL(runId, { embed: true })}
        allow="clipboard-read; clipboard-write"
        onLoad={() => {
          loadedRunRef.current = runId;
          visibility(!!active);
          flushOpenFile();
        }}
      />
    </div>
  );
}
