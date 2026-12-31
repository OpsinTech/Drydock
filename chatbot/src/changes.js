// Workspace diff helpers for the collaboration side panel.
//
// The platform already serves the workspace git state
// (`/api/runs/:id/workspace` for the changed file list and
// `/api/runs/:id/workspace/diff` for the unified patch). These functions turn
// that payload into file rows and line-by-line hunks so the panel can render
// the same changes the agent made without re-reading tool arguments.

import "../../web/app/git-ssh.js";

const HUNK = /^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@ ?(.*)$/;

// Git quotes path names containing non-ASCII bytes, control characters or
// quotes with C-style escapes (`"\344\270\255\346\226\207.md"`, `"a\\b"`).
// Decode them as UTF-8 bytes so Chinese and escaped paths stay usable.
export function unquoteGitPath(raw) {
  const value = String(raw ?? "").trim();
  if (!value.startsWith('"') || !value.endsWith('"') || value.length < 2)
    return value;
  const body = value.slice(1, -1);
  const bytes = [];
  const escapes = {
    a: 0x07,
    b: 0x08,
    t: 0x09,
    n: 0x0a,
    v: 0x0b,
    f: 0x0c,
    r: 0x0d,
    '"': 0x22,
    "\\": 0x5c,
  };
  for (let i = 0; i < body.length; i += 1) {
    const char = body[i];
    if (char !== "\\") {
      // Raw text outside an escape sequence is already UTF-8 in JS strings.
      const encoded = new TextEncoder().encode(char);
      for (const byte of encoded) bytes.push(byte);
      continue;
    }
    const next = body[i + 1];
    if (next === undefined) {
      bytes.push(0x5c);
      break;
    }
    if (/[0-7]/.test(next)) {
      const octal = body.slice(i + 1, i + 4);
      if (!/^[0-7]{3}$/.test(octal)) {
        bytes.push(0x5c);
        continue;
      }
      bytes.push(parseInt(octal, 8) & 0xff);
      i += 3;
      continue;
    }
    if (next in escapes) {
      bytes.push(escapes[next]);
      i += 1;
      continue;
    }
    bytes.push(0x5c);
  }
  try {
    return new TextDecoder("utf-8", { fatal: false }).decode(
      Uint8Array.from(bytes),
    );
  } catch {
    return value.slice(1, -1);
  }
}

// Parse a `diff --git <old> <new>` line, accounting for C-quoted paths that
// contain spaces.
function parseDiffGitLine(line) {
  const rest = line.slice("diff --git ".length);
  if (rest.startsWith('"')) {
    const endOld = findQuoteEnd(rest, 0);
    if (endOld > 0 && rest[endOld + 1] === " ") {
      const oldRaw = rest.slice(0, endOld + 1);
      const newRaw = rest.slice(endOld + 2);
      return {
        oldRaw,
        newRaw,
        oldPath: stripABPrefix(unquoteGitPath(oldRaw)),
        newPath: stripABPrefix(unquoteGitPath(newRaw)),
      };
    }
  }
  // Unquoted old path may be followed by a quoted new path or neither is
  // quoted; try unquoted split first when the new side starts with `"`.
  if (rest.endsWith('"')) {
    const quoteStart = rest.lastIndexOf(' "');
    const fallback = quoteStart > 0 ? quoteStart : rest.lastIndexOf(' b"');
    if (fallback > 0) {
      const oldRaw = rest.slice(0, fallback);
      const newRaw = rest.slice(fallback + 1);
      return {
        oldRaw,
        newRaw,
        oldPath: stripABPrefix(unquoteGitPath(oldRaw)),
        newPath: stripABPrefix(unquoteGitPath(newRaw)),
      };
    }
  }
  const match = rest.match(/^("?(?:a\/)?[\s\S]+?) ("?b\/[\s\S]+)$/);
  // Prefer the match anchored on ` b/` when available so paths with spaces
  // still split at the right boundary.
  const spaceIndex = findDiffSeparator(rest);
  const oldRaw = spaceIndex >= 0 ? rest.slice(0, spaceIndex) : match?.[1] || "";
  const newRaw = spaceIndex >= 0 ? rest.slice(spaceIndex + 1) : match?.[2] || "";
  return {
    oldRaw,
    newRaw,
    oldPath: stripABPrefix(unquoteGitPath(oldRaw)),
    newPath: stripABPrefix(unquoteGitPath(newRaw)),
  };
}

function findQuoteEnd(text, start) {
  for (let i = start + 1; i < text.length; i += 1) {
    if (text[i] === "\\") {
      i += 1;
      continue;
    }
    if (text[i] === '"') return i;
  }
  return -1;
}

function stripABPrefix(path) {
  const value = String(path || "");
  if (value === "/dev/null") return "";
  return value.replace(/^[ab]\//, "");
}

// Multi-repo workspace diffs pass `--src-prefix=a/<label>/ --dst-prefix=b/<label>/`
// so the `diff --git` line carries the repository label after `a/` and `b/`,
// while `rename from`/`rename to` stay repository-relative. Re-attach whatever
// label the `diff --git` path had so the resulting path still addresses the
// workspace file (otherwise opening the renamed file 404s).
function repoPrefixFromPath(diffPath, renamePath) {
  const diff = String(diffPath || "");
  const raw = String(renamePath || "");
  if (!diff || !raw) return "";
  if (diff === raw || diff.endsWith(`/${raw}`)) {
    return diff.slice(0, diff.length - raw.length).replace(/\/$/, "");
  }
  return "";
}

function findDiffSeparator(rest) {
  // Unquoted `a/... b/...` paths: the split is at ` b/` (with spaces allowed
  // inside both sides). Fall back to the last space before `b/`.
  const index = rest.lastIndexOf(" b/");
  if (index > 0) return index;
  return rest.indexOf(" ");
}

const STATUS = {
  A: { code: "A", label: "新增" },
  M: { code: "M", label: "修改" },
  D: { code: "D", label: "删除" },
  R: { code: "R", label: "重命名" },
  C: { code: "C", label: "复制" },
  U: { code: "U", label: "冲突" },
};

export function statusLabel(code) {
  return (STATUS[code] || STATUS.M).label;
}

// Collapse the two porcelain status columns (index + worktree) into the one
// letter the panel shows next to a file.
export function changeState(change = {}) {
  const both = `${change.index || " "}${change.worktree || " "}`;
  if (both.includes("?")) return STATUS.A;
  if (both.includes("U")) return STATUS.U;
  if (both.includes("R")) return STATUS.R;
  if (both.includes("C")) return STATUS.C;
  if (both.includes("D")) return STATUS.D;
  if (both.includes("A")) return STATUS.A;
  return STATUS.M;
}

export function pathParts(path) {
  const parts = String(path || "").split("/").filter(Boolean);
  const name = parts.pop() || String(path || "");
  return { dir: parts.join("/"), name };
}

// Parse a unified diff, including several files concatenated into one patch
// (one `git diff` per repository). Unknown header lines are ignored so a
// truncated or extended diff still renders.
export function parseUnifiedDiff(text = "") {
  const files = [];
  let file = null;
  let hunk = null;
  let oldNo = 0;
  let newNo = 0;
  const flush = () => {
    if (file) {
      delete file._diffPath;
      delete file._diffOldPath;
      delete file._sawHunk;
      delete file._sawFileHeaders;
      delete file._hunkOpen;
      files.push(file);
    }
    file = null;
    hunk = null;
  };
  for (const line of String(text).replace(/\r\n/g, "\n").split("\n")) {
    if (line.startsWith("diff --git ")) {
      flush();
      const match = parseDiffGitLine(line);
      file = {
        path: match.newPath || "",
        oldPath: match.oldPath || "",
        _diffPath: match.newPath || match.oldPath || "",
        _diffOldPath: match.oldPath || match.newPath || "",
        _sawHunk: false,
        _sawFileHeaders: false,
        _hunkOpen: false,
        status: "M",
        binary: false,
        hunks: [],
        additions: 0,
        deletions: 0,
      };
      continue;
    }
    if (!file) continue;
    if (!line) {
      if (file._hunkOpen && hunk && hunk.remainingOld <= 0 && hunk.remainingNew <= 0) {
        hunk = null;
        file._hunkOpen = false;
      }
      continue;
    }
    if (hunk && hunk.remainingOld <= 0 && hunk.remainingNew <= 0) {
      hunk = null;
      file._hunkOpen = false;
    }
    if (!file._sawHunk) {
      if (!file._sawFileHeaders && line.startsWith("new file mode")) {
        file.status = "A";
        continue;
      }
      if (!file._sawFileHeaders && line.startsWith("deleted file mode")) {
        file.status = "D";
        continue;
      }
      if (!file._sawFileHeaders && line.startsWith("rename from ")) {
        const name = unquoteGitPath(line.slice(12));
        const oldStripped = stripABPrefix(name) || name;
        const diffOld = file._diffOldPath || file.oldPath;
        const prefix = repoPrefixFromPath(diffOld, oldStripped);
        file.oldPath =
          prefix && !oldStripped.startsWith(`${prefix}/`)
            ? `${prefix}/${oldStripped}`
            : oldStripped;
        file.status = "R";
        continue;
      }
      if (!file._sawFileHeaders && line.startsWith("rename to ")) {
        const name = unquoteGitPath(line.slice(10));
        const newStripped = stripABPrefix(name) || name;
        const prefix =
          repoPrefixFromPath(file._diffPath, newStripped) ||
          repoPrefixFromPath(file._diffOldPath || file.oldPath, newStripped);
        file.path =
          prefix && !newStripped.startsWith(`${prefix}/`)
            ? `${prefix}/${newStripped}`
            : newStripped;
        file.status = "R";
        continue;
      }
      if (!file._sawFileHeaders && line.startsWith("copy from ")) {
        const name = unquoteGitPath(line.slice(10));
        const oldStripped = stripABPrefix(name) || name;
        const diffOld = file._diffOldPath || file.oldPath;
        const prefix = repoPrefixFromPath(diffOld, oldStripped);
        file.oldPath =
          prefix && !oldStripped.startsWith(`${prefix}/`)
            ? `${prefix}/${oldStripped}`
            : oldStripped;
        file.status = "C";
        continue;
      }
      if (!file._sawFileHeaders && line.startsWith("copy to ")) {
        const name = unquoteGitPath(line.slice(8));
        const newStripped = stripABPrefix(name) || name;
        const prefix =
          repoPrefixFromPath(file._diffPath, newStripped) ||
          repoPrefixFromPath(file._diffOldPath || file.oldPath, newStripped);
        file.path =
          prefix && !newStripped.startsWith(`${prefix}/`)
            ? `${prefix}/${newStripped}`
            : newStripped;
        file.status = "C";
        continue;
      }
      if (line.startsWith("Binary files ") || line.startsWith("GIT binary patch")) {
        file.binary = true;
        continue;
      }
      if (line.startsWith("--- ")) {
        file._sawFileHeaders = true;
        const value = unquoteGitPath(line.slice(4));
        if (value !== "/dev/null") file.oldPath = stripABPrefix(value) || file.oldPath;
        continue;
      }
      if (line.startsWith("+++ ")) {
        file._sawFileHeaders = true;
        const value = unquoteGitPath(line.slice(4));
        if (value !== "/dev/null") file.path = stripABPrefix(value) || file.path;
        continue;
      }
      if (
        line.startsWith("index ") ||
        line.startsWith("similarity index") ||
        line.startsWith("old mode") ||
        line.startsWith("new mode")
      )
        continue;
    }
    const header = HUNK.exec(line);
    if (header) {
      file._sawHunk = true;
      file._hunkOpen = true;
      hunk = { header: line, section: (header[3] || "").trim(), lines: [], remainingOld: 0, remainingNew: 0 };
      const info = /^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@/.exec(line);
      if (info) {
        hunk.remainingOld = info[2] === undefined ? 1 : Number(info[2]);
        hunk.remainingNew = info[4] === undefined ? 1 : Number(info[4]);
      }
      file.hunks.push(hunk);
      oldNo = Number(header[1]);
      newNo = Number(header[2]);
      continue;
    }
    if (!hunk) continue;
    if (line.startsWith("\\")) continue; // "\ No newline at end of file"
    const mark = line[0];
    const body = line.slice(1);
    if (mark === "+") {
      hunk.lines.push({ kind: "add", text: body, oldNo: 0, newNo });
      newNo += 1;
      file.additions += 1;
      hunk.remainingNew = Math.max(0, hunk.remainingNew - 1);
      continue;
    }
    if (mark === "-") {
      hunk.lines.push({ kind: "del", text: body, oldNo, newNo: 0 });
      oldNo += 1;
      file.deletions += 1;
      hunk.remainingOld = Math.max(0, hunk.remainingOld - 1);
      continue;
    }
    if (mark === " ") {
      hunk.lines.push({ kind: "ctx", text: body, oldNo, newNo });
      oldNo += 1;
      newNo += 1;
      hunk.remainingOld = Math.max(0, hunk.remainingOld - 1);
      hunk.remainingNew = Math.max(0, hunk.remainingNew - 1);
      continue;
    }
    // A line that is neither a hunk body nor a known header ends this hunk.
    hunk = null;
    file._hunkOpen = false;
  }
  flush();
  return files;
}

// Untracked files have no patch: `git diff HEAD` ignores them. The panel shows
// their current content as a fully added file instead of an empty diff.
export function addedFileDiff(path, content = "") {
  const lines = String(content).replace(/\r\n/g, "\n").split("\n");
  if (lines.at(-1) === "") lines.pop();
  return {
    path,
    oldPath: path,
    status: "A",
    binary: false,
    hunks: lines.length
      ? [
          {
            header: `@@ -0,0 +1,${lines.length} @@`,
            section: "",
            lines: lines.map((text, index) => ({
              kind: "add",
              text,
              oldNo: 0,
              newNo: index + 1,
            })),
          },
        ]
      : [],
    additions: lines.length,
    deletions: 0,
  };
}

// Pair the contiguous deletion and addition runs of each hunk into side-by-side
// rows. Context lines occupy both columns; a run without a partner leaves one
// side blank. Hunk headers are preserved in place. `maxRows` caps the output so
// a huge diff cannot lock the panel in Side-by-Side view.
export function buildSideBySideRows(patch, maxRows = Infinity) {
  const rows = [];
  outer: for (const hunk of patch?.hunks || []) {
    if (rows.length >= maxRows) break;
    rows.push({ kind: "hunk", header: hunk.header, section: hunk.section });
    if (rows.length >= maxRows) break;
    const lines = hunk.lines || [];
    for (let index = 0; index < lines.length; ) {
      const line = lines[index];
      if (line.kind === "ctx") {
        rows.push({ kind: "ctx", left: line, right: line });
        index += 1;
        if (rows.length >= maxRows) break outer;
        continue;
      }
      // Unified diffs always write the deletions of a run before its
      // additions, so consume both runs instead of only the one that started
      // the block; otherwise every replacement row pairs against a blank.
      const dels = [], adds = [];
      while (lines[index]?.kind === "del") {
        dels.push(lines[index]);
        index += 1;
      }
      while (lines[index]?.kind === "add") {
        adds.push(lines[index]);
        index += 1;
      }
      const count = Math.max(dels.length, adds.length);
      for (let offset = 0; offset < count; offset += 1) {
        const left = dels[offset] || null;
        const right = adds[offset] || null;
        rows.push({
          kind: left && right ? "change" : left ? "del" : "add",
          left,
          right,
        });
        if (rows.length >= maxRows) break outer;
      }
    }
  }
  return rows;
}

// Workspace paths may carry a repository label prefix (multi-repo workspaces)
// while `git diff` paths are always repository-relative.
const normalizeComparePath = (value) =>
  String(value || "").replace(/\\/g, "/").replace(/^\.\//, "").replace(/^\/+|\/+$/g, "");

function pathMatchesTarget(filePath, target) {
  const file = normalizeComparePath(filePath);
  const want = normalizeComparePath(target);
  if (!file || !want) return false;
  return file === want || want.endsWith(`/${file}`) || file.endsWith(`/${want}`);
}

function targetRepoPrefix(filePath, target) {
  const file = normalizeComparePath(filePath);
  const want = normalizeComparePath(target);
  if (!file || !want) return "";
  if (want === file) return "";
  if (want.endsWith(`/${file}`)) return want.slice(0, -(file.length + 1));
  if (file.endsWith(`/${want}`)) return file.slice(0, -(want.length + 1));
  return "";
}

export function findPatch(files = [], path = "", { used = null, repository = "" } = {}) {
  const want = normalizeComparePath(path);
  if (!want) return null;
  const candidates = files.filter(
    (file) => file && file.path && !(used && used.has(file)),
  );
  const exact = candidates.find(
    (file) => normalizeComparePath(file.path) === want,
  );
  if (exact) return exact;
  const suffixed = candidates.filter((file) =>
    pathMatchesTarget(file.path, want),
  );
  if (!suffixed.length) return null;
  const repo = normalizeComparePath(repository);
  if (repo) {
    const sameRepo = suffixed.find((file) => {
      const prefix = targetRepoPrefix(file.path, want);
      return prefix && (prefix === repo || prefix.endsWith(`/${repo}`));
    });
    if (sameRepo) return sameRepo;
  }
  return suffixed[0];
}

export function diffTotals(files = []) {
  return files.reduce(
    (total, file) => ({
      additions: total.additions + (file.additions || 0),
      deletions: total.deletions + (file.deletions || 0),
    }),
    { additions: 0, deletions: 0 },
  );
}

// Merge the porcelain file list with the parsed patch: the list gives paths and
// statuses (including untracked files), the patch gives line counts and hunks.
export function mergeChanges(changes = [], patches = []) {
  const used = new Set();
  const files = [];
  for (const change of changes) {
    const state = changeState(change);
    const patch = findPatch(patches, change.path, {
      used,
      repository: change.repository,
    });
    if (patch) used.add(patch);
    const { dir, name } = pathParts(change.path);
    const untracked = Boolean(
      `${change.index || " "}${change.worktree || " "}`.includes("?") && !patch,
    );
    files.push({
      path: change.path,
      name,
      dir,
      repository: change.repository || "",
      status: state.code,
      label: state.label,
      additions: patch?.additions || 0,
      deletions: patch?.deletions || 0,
      patch: patch || null,
      untracked,
    });
  }
  for (const patch of patches) {
    if (used.has(patch)) continue;
    const { dir, name } = pathParts(patch.path);
    files.push({
      path: patch.path,
      name,
      dir,
      repository: "",
      status: patch.status,
      label: statusLabel(patch.status),
      additions: patch.additions || 0,
      deletions: patch.deletions || 0,
      patch,
      untracked: false,
    });
  }
  return files.sort((a, b) => a.path.localeCompare(b.path));
}

// The panel only ever sees the working tree (`git status` + `git diff HEAD`),
// so edits the agent committed or pushed disappear from it. When the run
// records its branches, a link to the hosting service keeps that part of the
// session reachable instead of leaving a bare "no changes" that reads like a bug.
// Branch names keep their slashes, as both hosts write them in their own
// links; an encoded %2F in the path depends on the gateway and can 404.
const refPath = (ref) => encodeURIComponent(ref).replace(/%2F/gi, "/");

export function branchCompareUrl(repository) {
  const work = String(repository?.workBranch || "").trim();
  if (!work) return "";
  const base = String(repository?.baseBranch || "").trim();
  const same = !base || base === work;
  const github = githubRepoPath(repository?.cloneUrl);
  if (github)
    return same
      ? `https://github.com/${github}/tree/${refPath(work)}`
      : `https://github.com/${github}/compare/${refPath(base)}...${refPath(work)}`;
  const address = repository?.webUrl || repository?.cloneUrl;
  let host = "";
  if (repository?.provider === "gongfeng") {
    const raw = String(address || "");
    try { host = new URL(raw).host; } catch { host = /^git@([^:]+):/.exec(raw)?.[1] || ""; }
  }
  const managed = globalThis.LoopForgeGongfengRepository(address, host);
  if (!managed) return "";
  if (same) return `${managed.webUrl}/-/tree/${refPath(work)}`;
  return `${managed.webUrl}/-/compare/${refPath(base)}...${refPath(work)}`;
}

export function githubRepoPath(remote) {
  const raw = String(remote || "").trim();
  const match =
    /^(?:git@|ssh:\/\/git@)github\.com[:/]([^/]+\/[^/]+?)(?:\.git)?\/?$/.exec(raw) ||
    /^https:\/\/github\.com\/([^/]+\/[^/]+?)(?:\.git)?\/?$/.exec(raw);
  return match ? match[1] : "";
}

export function gongfengProjectPath(remote) {
  return globalThis.LoopForgeGongfengRepository(remote)?.project || "";
}
