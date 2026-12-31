import React from "react";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, test, vi } from "vitest";
import ChangesPanel from "../src/ChangesPanel.jsx";
import { useWorkspaceChanges } from "../src/useWorkspaceChanges.js";
import { diffTotals, mergeChanges, parseUnifiedDiff } from "../src/changes.js";

afterEach(() => vi.unstubAllGlobals());

// Stub the HTTP layer the workspace hook talks to and record every request so a
// test can assert which scope a read was made against.
function stubFetch() {
  const requests = [];
  const fetchMock = vi.fn(async (path) => {
    const url = String(path);
    requests.push(url);
    const body = url.includes("/workspace/diff")
      ? { diff: "" }
      : {
          available: true,
          changes: [{ path: "web/app/plain.js", index: " ", worktree: "M" }],
          repositoryDetails: [],
        };
    return { ok: true, status: 200, json: async () => body };
  });
  vi.stubGlobal("fetch", fetchMock);
  return requests;
}

function ScopeHarness() {
  const changes = useWorkspaceChanges("run-9");
  return (
    <div>
      <button type="button" onClick={() => changes.setScope("branch")}>
        切到分支
      </button>
      <button type="button" onClick={() => changes.loadFile({ path: "web/app/plain.js" })}>
        读取文件
      </button>
      <span data-testid="scope">{changes.scope}</span>
    </div>
  );
}

test("loadFile reads a single file against the selected scope", async () => {
  const requests = stubFetch();
  render(<ScopeHarness />);
  expect(screen.getByTestId("scope")).toHaveTextContent("working");
  await waitFor(() =>
    expect(requests.some((url) => url.includes("/workspace/diff"))).toBe(true),
  );

  requests.length = 0;
  fireEvent.click(screen.getByRole("button", { name: "切到分支" }));
  expect(screen.getByTestId("scope")).toHaveTextContent("branch");
  await waitFor(() =>
    expect(requests.some((url) => url.includes("/workspace/diff?scope=branch"))).toBe(
      true,
    ),
  );

  requests.length = 0;
  fireEvent.click(screen.getByRole("button", { name: "读取文件" }));
  await waitFor(() =>
    expect(
      requests.some((url) =>
        url.includes("/workspace/diff?path=web%2Fapp%2Fplain.js&scope=branch"),
      ),
    ).toBe(true),
  );
});

test("switching the diff scope drops cached patches and reloads the file", async () => {
  const loadFile = vi.fn(async () => ({
    binary: false,
    hunks: [],
    additions: 0,
    deletions: 0,
  }));
  const files = mergeChanges(
    [{ path: "web/app/plain.js", index: " ", worktree: "M" }],
    parseUnifiedDiff(""),
  );
  const changes = {
    status: "ready",
    files,
    repositories: [],
    additions: diffTotals(files).additions,
    deletions: diffTotals(files).deletions,
    truncated: false,
    warning: "",
    reason: "",
    scope: "working",
    refresh: vi.fn(),
    setScope: vi.fn(),
    loadFile,
  };
  const { rerender } = render(<ChangesPanel changes={changes} />);
  fireEvent.click(screen.getByText("plain.js"));
  await waitFor(() => expect(loadFile).toHaveBeenCalledTimes(1));

  rerender(<ChangesPanel changes={{ ...changes, scope: "branch" }} />);
  // The cached patch belonged to the working tree; the branch view must fetch
  // its own copy instead of reusing it.
  await waitFor(() => expect(loadFile).toHaveBeenCalledTimes(2));
});

test("ChangesPanel shows branch scope toggle when a later repository has a work branch", () => {
  const changes = {
    status: "ready",
    files: [],
    repositories: [
      { name: "a", baseBranch: "main", workBranch: "" },
      { name: "b", baseBranch: "main", workBranch: "feat/x" },
    ],
    additions: 0,
    deletions: 0,
    truncated: false,
    warning: "",
    reason: "",
    scope: "working",
    refresh: vi.fn(),
    setScope: vi.fn(),
    loadFile: vi.fn(),
  };
  render(<ChangesPanel changes={changes} />);
  expect(screen.getByRole("button", { name: "整个分支" })).toBeTruthy();
});

test("useWorkspaceChanges clears previous run files and enters loading on runId change", async () => {
  let resolveSecond;
  const secondPatch = new Promise((resolve) => {
    resolveSecond = resolve;
  });
  const fetchMock = vi.fn(async (path) => {
    const url = String(path);
    if (url.includes("/run-2/")) {
      await secondPatch;
    }
    const body = url.includes("/workspace/diff")
      ? { diff: "" }
      : {
          available: true,
          changes: [{ path: `file-${url.includes("/run-1/") ? "1" : "2"}.js`, index: " ", worktree: "M" }],
          repositoryDetails: [],
        };
    return { ok: true, status: 200, json: async () => body };
  });
  vi.stubGlobal("fetch", fetchMock);

  function RunHarness({ runId }) {
    const changes = useWorkspaceChanges(runId);
    return (
      <div>
        <span data-testid="status">{changes.status}</span>
        <span data-testid="files">{changes.files.map((f) => f.path).join(",")}</span>
      </div>
    );
  }

  const { rerender } = render(<RunHarness runId="run-1" />);
  await waitFor(() => expect(screen.getByTestId("files")).toHaveTextContent("file-1.js"));

  rerender(<RunHarness runId="run-2" />);
  await waitFor(() => {
    expect(screen.getByTestId("status")).toHaveTextContent("loading");
    expect(screen.getByTestId("files")).toHaveTextContent("");
  });

  resolveSecond();
  await waitFor(() => expect(screen.getByTestId("files")).toHaveTextContent("file-2.js"));
});

test("branch scope keeps only untracked entries from workspace info", async () => {
  const fetchMock = vi.fn(async (path) => {
    const url = String(path);
    let body;
    if (!url.includes("/workspace/diff")) {
      body = {
        available: true,
        changes: [
          { path: "dirty-tracked.js", index: " ", worktree: "M" },
          { path: "brand-new.js", index: "?", worktree: "?" },
        ],
        repositoryDetails: [],
      };
    } else if (url.includes("/workspace/diff?scope=branch")) {
      body = {
        diff: [
          "diff --git a/committed.js b/committed.js",
          "--- a/committed.js",
          "+++ b/committed.js",
          "@@ -1 +1 @@",
          "-a",
          "+b",
        ].join("\n"),
      };
    } else {
      body = { diff: "" };
    }
    return { ok: true, status: 200, json: async () => body };
  });
  vi.stubGlobal("fetch", fetchMock);

  function BranchHarness() {
    const changes = useWorkspaceChanges("run-10");
    return (
      <div>
        <button type="button" onClick={() => changes.setScope("branch")}>
          切到分支
        </button>
        <span data-testid="files">
          {changes.files.map((f) => f.path).join(",")}
        </span>
      </div>
    );
  }

  render(<BranchHarness />);
  await waitFor(() =>
    expect(screen.getByTestId("files")).toHaveTextContent("dirty-tracked.js"),
  );
  fireEvent.click(screen.getByRole("button", { name: "切到分支" }));
  await waitFor(() => {
    const text = screen.getByTestId("files").textContent;
    expect(text).toContain("committed.js");
    expect(text).toContain("brand-new.js");
    expect(text).not.toContain("dirty-tracked.js");
  });
});
