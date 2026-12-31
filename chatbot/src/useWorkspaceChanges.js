import { useCallback, useEffect, useRef, useState } from "react";
import { api } from "./api";
import { uiText } from "./display-copy.js";
import {
  addedFileDiff,
  diffTotals,
  findPatch,
  mergeChanges,
  parseUnifiedDiff,
} from "./changes";

const IDLE = {
  runId: "",
  status: "idle",
  reason: "",
  warning: "",
  truncated: false,
  files: [],
  repositories: [],
  additions: 0,
  deletions: 0,
};

export const workspacePath = (runId) => `/api/runs/${encodeURIComponent(runId)}/workspace`;

const scopePath = (runId, scope) =>
  `${workspacePath(runId)}/diff${scope === "branch" ? "?scope=branch" : ""}`;

// Read the conversation workspace git state: the changed file list plus the
// combined patch. Refreshes on demand and, while the panel is open, on a timer
// so edits streaming in from a running generation show up.
export function useWorkspaceChanges(runId, { active = false, interval = 6000 } = {}) {
  const [state, setState] = useState(IDLE);
  const [scopeState, setScopeState] = useState(() => ({
    runId,
    scope: "working",
  }));
  const [nonce, setNonce] = useState(0);
  const runIdRef = useRef(runId);
  runIdRef.current = runId;
  // A new run starts from the working-tree scope; a branch selection belongs
  // to the run it was made on.
  const scope = scopeState.runId === runId ? scopeState.scope : "working";
  const setScope = useCallback((next) => {
    setScopeState((previous) => {
      const current =
        previous.runId === runIdRef.current ? previous.scope : "working";
      return {
        runId: runIdRef.current,
        scope: typeof next === "function" ? next(current) : next,
      };
    });
  }, []);
  // The diff readers are callbacks created once; a scope switch must still be
  // visible to them or an untracked file would be read against the wrong base.
  const scopeRef = useRef(scope);
  scopeRef.current = scope;
  const keyRef = useRef("");
  const refresh = useCallback(() => setNonce((value) => value + 1), []);

  useEffect(() => {
    if (!runId) {
      keyRef.current = "";
      setState(IDLE);
      return undefined;
    }
    let current = true;
    const key = `${runId}\u0000${scope}`;
    const keyChanged = keyRef.current !== key;
    keyRef.current = key;
    setState((previous) =>
      !keyChanged && previous.runId === runId && previous.status === "ready"
        ? previous
        : { ...IDLE, runId, status: "loading" },
    );
    let patchError = "";
    Promise.all([
      api(workspacePath(runId)),
      api(scopePath(runId, scope)).catch((error) => {
        patchError =
          error?.message || uiText("读取改动差异失败", "Failed to load workspace diff");
        return null;
      }),
    ])
      .then(([info, patch]) => {
        if (!current) return;
        if (info?.available === false) {
          setState({
            ...IDLE,
            runId,
            status: "unavailable",
            reason: info.reason || "工作区不可用",
            // A reclaimed workspace is the usual state once the work is
            // pushed; the branch on the code host is still where its changes live.
            repositories: info.repositoryDetails || [],
          });
          return;
        }
        const statusChanges =
          scope === "branch"
            ? (info?.changes || []).filter((item) =>
                Boolean(
                  item?.untracked ||
                    item?.index === "?" ||
                    item?.worktree === "?" ||
                    item?.status === "??",
                ),
              )
            : info?.changes || [];
        const files = mergeChanges(
          statusChanges,
          parseUnifiedDiff(patch?.diff || ""),
        );
        setState({
          runId,
          status: "ready",
          reason: "",
          warning: patchError || info?.warning || patch?.warning || "",
          gitUnavailable: Boolean(info?.gitUnavailable || patch?.gitUnavailable),
          truncated: Boolean(patch?.truncated),
          files,
          // Branch names come from the run record, not the workspace: they let
          // the empty state point at the code host when everything is already committed.
          repositories: info?.repositoryDetails || [],
          ...diffTotals(files),
        });
      })
      .catch((error) => {
        if (current)
          setState({ ...IDLE, runId, status: "error", reason: error.message });
      });
    return () => {
      current = false;
    };
  }, [runId, nonce, scope]);

  useEffect(() => {
    if (!active || !runId) return undefined;
    // Reading the diff counts as workspace activity, so a hidden tab must not
    // keep polling or the workspace would never reach its idle cleanup.
    const timer = setInterval(() => {
      if (!document.hidden) refresh();
    }, interval);
    return () => clearInterval(timer);
  }, [active, runId, interval, refresh]);

  // Untracked files have no patch in the combined diff; load their content on
  // demand and present it as a fully added file.
  const loadFile = useCallback(async (file) => {
    const id = runIdRef.current;
    if (!id || !file) return null;
    if (file.patch) return file.patch;
    const query = `path=${encodeURIComponent(file.path)}${
      scopeRef.current === "branch" ? "&scope=branch" : ""
    }`;
    const payload = await api(`${workspacePath(id)}/diff?${query}`);
    const found = findPatch(parseUnifiedDiff(payload?.diff || ""), file.path);
    if (found) return found;
    if (typeof payload?.modified === "string" && payload.modified)
      return addedFileDiff(file.path, payload.modified);
    return null;
  }, []);

  return { ...state, scope, setScope, refresh, loadFile };
}
