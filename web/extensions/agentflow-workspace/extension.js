'use strict';

const vscode = require('vscode');

const FileType = { Unknown: 0, File: 1, Directory: 2, SymbolicLink: 64 };
const BASE_SCHEME = 'agentflow-base';

function origin() {
  try { return self.location.origin; } catch (e) { return ''; }
}

async function fetchJSON(path) {
  const signal = globalThis.AbortSignal?.timeout?.(18000);
  const res = await fetch(`${origin()}${path}`, { credentials: 'same-origin', headers: { Accept: 'application/json' }, signal });
  const body = await res.json().catch(() => ({}));
  if (res.status === 401) throw vscode.FileSystemError.Unavailable(workspaceText('请先登录平台后再打开工作区','Sign in to open the workspace.'));
  if (res.status === 404) throw vscode.FileSystemError.FileNotFound();
  if (!res.ok) throw vscode.FileSystemError.Unavailable(body.error || `HTTP ${res.status}`);
  if (body?.gitUnavailable && !body.available) throw vscode.FileSystemError.Unavailable(body.warning);
  return body;
}

function uriQuery(uri) {
  const raw = String(uri && uri.query || '');
  if (!raw) return new URLSearchParams();
  try {
    const parsed = JSON.parse(raw);
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      const params = new URLSearchParams();
      for (const [key, value] of Object.entries(parsed)) {
        if (value != null) params.set(key, String(value));
      }
      return params;
    }
  } catch (err) {}
  return new URLSearchParams(raw);
}

function workspaceText(zh,en) {
  return uriQuery(vscode.workspace?.workspaceFolders?.[0]?.uri).get('lang') === 'en' ? en : zh;
}

function gitRefQuery(ref) {
  return JSON.stringify({ ref: String(ref || '') });
}

function uriPath(uri) {
  return String(uri.path || '/').replace(/^\/+/, '').replace(/\/+$/, '');
}

function File(name, size, mtime) {
  return { type: FileType.File, ctime: mtime, mtime, size, name };
}

function Dir(name, mtime) {
  return { type: FileType.Directory, ctime: mtime, mtime, size: 0, name };
}

function changeCode(change) {
  const index = String(change?.index || ' ');
  const worktree = String(change?.worktree || ' ');
  if (index === 'R' || worktree === 'R' || index === 'C' || worktree === 'C') return 'R';
  if (index === 'D' || worktree === 'D') return 'D';
  if (index === 'A' || worktree === 'A') return 'A';
  if (index === '?' || worktree === '?') return 'U';
  return 'M';
}

function changeDecoration(code) {
  switch (code) {
    case 'D':
      return { strikeThrough: true, tooltip: 'Deleted', color: new vscode.ThemeColor('gitDecoration.deletedResourceForeground') };
    case 'A':
      return { tooltip: 'Added', color: new vscode.ThemeColor('gitDecoration.addedResourceForeground') };
    case 'U':
      return { tooltip: 'Untracked', color: new vscode.ThemeColor('gitDecoration.untrackedResourceForeground') };
    case 'R':
      return { tooltip: 'Renamed', color: new vscode.ThemeColor('gitDecoration.renamedResourceForeground') };
    default:
      return { tooltip: 'Modified', color: new vscode.ThemeColor('gitDecoration.modifiedResourceForeground') };
  }
}

function workspaceRepoName(name) {
  const key = String(name || '').trim();
  if (!key || key === '.') return 'workspace';
  return key;
}

function workspaceRepoPath(body, fallback) {
  for (const value of [body?.path, body?.file?.path, body?.entry?.path]) {
    const path = String(value || '').trim();
    if (path) return path;
  }
  return String(fallback || '');
}

function parentPaths(path) {
  const parts = String(path || '').split('/').filter(Boolean);
  const parents = [];
  for (let index = 1; index < parts.length; index++) parents.push(parts.slice(0, index).join('/'));
  return parents;
}

function changeRepositoryName(change) {
  return workspaceRepoName(change && change.repository);
}

function sourceControlRootPath(name) {
  const key = workspaceRepoName(name);
  return key === 'workspace' ? '/' : '/' + key;
}

function repositoriesFromChanges(changes, tree, names) {
  const byRepo = new Map();
  const ensure = (path) => {
    const key = workspaceRepoName(path);
    if (!byRepo.has(key)) {
      byRepo.set(key, { path: key === 'workspace' ? '' : key, name: key, changes: [] });
    }
    return byRepo.get(key);
  };
  for (const name of names || []) ensure(name);
  for (const change of changes || []) {
    ensure(changeRepositoryName(change)).changes.push(change);
  }
  if (!byRepo.size) ensure('workspace');
  return [...byRepo.values()];
}

// workspaceGone marks an error for a workspace the platform reports as
// unavailable (cleaned after the run, runner uninstalled): a final state,
// not a failure to retry.
function workspaceGone(err) {
  err.workspaceGone = true;
  return err;
}

function workspaceFileError(kind, detail) {
  const factory = vscode.FileSystemError && vscode.FileSystemError[kind];
  if (typeof factory === 'function') return detail !== undefined ? factory(detail) : factory();
  const err = new Error(typeof detail === 'string' && detail ? detail : kind);
  err.code = kind;
  return err;
}

class AgentFlowFS {
  constructor(runId) {
    this.runId = runId;
    this._tree = null;
    this._treeGen = 0;
    this._pending = null;
    this._pinnedDirs = new Set();
    this._versions = new Map();
    this._changes = [];
    this._emitter = new vscode.EventEmitter();
    this.onDidChangeFile = this._emitter.event;
  }

  watch() {
    return new vscode.Disposable(() => {});
  }

  async _api(path) {
    return fetchJSON(path);
  }

  async _write(path, payload, method = 'POST') {
    const init = { method, credentials: 'same-origin', headers: { Accept: 'application/json' } };
    if (payload !== undefined) {
      init.headers['Content-Type'] = 'application/json';
      init.body = JSON.stringify(payload);
    }
    const res = await fetch(`${origin()}${path}`, init);
    const body = await res.json().catch(() => ({}));
    if (res.status === 401) throw workspaceFileError('Unavailable', workspaceText('请先登录平台后再打开工作区','Sign in to open the workspace.'));
    if (res.status === 404) throw workspaceFileError('FileNotFound', body.error);
    if (!res.ok) {
      const code = String(body.code || body.reason || '').toLowerCase();
      const message = String(body.error || '');
      if (res.status === 409 && (code === 'file_exists' || code === 'already_exists' || message.includes('目标已存在'))) {
        throw workspaceFileError('FileExists', message || undefined);
      }
      throw workspaceFileError('Unavailable', message || workspaceText('工作区操作失败','Workspace operation failed.'));
    }
    return body;
  }

  _addTreeEntry(path, type) {
    if (!path) return;
    if (type === 'directory') this._pinnedDirs.add(path);
    if (!this._tree) return;
    this._tree = this._tree.filter(item => item.path !== path);
    this._tree.push({ path, type, name: path.split('/').pop() || path });
  }

  _mergePinnedDirs(entries) {
    const list = Array.isArray(entries) ? entries.slice() : [];
    if (!this._pinnedDirs.size) return list;
    const present = new Set(list.map(item => item.path));
    for (const path of [...this._pinnedDirs]) {
      const parts = path.split('/').filter(Boolean);
      const stillPresent = list.some(item => item.path === path || (item.path.startsWith(path + '/') && item.type === 'file'));
      if (stillPresent) {
        // The server tree confirms the folder exists; it no longer needs a pin.
        this._pinnedDirs.delete(path);
        continue;
      }
      if (list.some(item => item.path.startsWith(path + '/'))) {
        // A descendant exists (e.g. a file), so this directory is implied by the tree.
        this._pinnedDirs.delete(path);
        continue;
      }
      for (let index = 1; index <= parts.length; index++) {
        const dir = parts.slice(0, index).join('/');
        if (!present.has(dir)) {
          present.add(dir);
          list.push({ path: dir, type: 'directory', name: parts[index - 1] });
        }
      }
    }
    return list;
  }

  _removeTreeEntry(path) {
    if (!path) return [];
    for (const item of [...this._pinnedDirs]) {
      if (item === path || item.startsWith(path + '/')) this._pinnedDirs.delete(item);
    }
    if (!this._tree) return [];
    const removed = this._tree.filter(item => item.path === path || item.path.startsWith(path + '/')).map(item => item.path);
    if (removed.length) this._tree = this._tree.filter(item => !removed.includes(item.path));
    return removed;
  }

  _moveTreeEntry(oldPath, newPath) {
    if (!oldPath || !newPath || oldPath === newPath) return [];
    if (this._pinnedDirs.size) {
      const next = new Set();
      for (const item of this._pinnedDirs) {
        if (item === oldPath || item.startsWith(oldPath + '/')) next.add(newPath + item.slice(oldPath.length));
        else next.add(item);
      }
      this._pinnedDirs = next;
    }
    if (!this._tree) return [];
    const moved = [];
    this._tree = this._tree.map(item => {
      if (item.path !== oldPath && !item.path.startsWith(oldPath + '/')) return item;
      const to = newPath + item.path.slice(oldPath.length);
      moved.push([item.path, to]);
      return { ...item, path: to, name: to.split('/').pop() || to };
    });
    return moved;
  }

  async _entries() {
    if (this._tree) return this._tree;
    if (this._pending && this._pending.gen === this._treeGen) return this._pending.promise;
    const gen = this._treeGen;
    const promise = (async () => {
      const tree = await this._api(`/api/runs/${encodeURIComponent(this.runId)}/workspace/tree`);
      const entries = this._mergePinnedDirs(Array.isArray(tree.entries) ? tree.entries : []);
      // Only commit the fetched tree if no invalidation/mutation raced with it.
      if (gen === this._treeGen) {
        this._tree = entries;
        if (this._pending && this._pending.gen === gen) this._pending = null;
      }
      return entries;
    })();
    this._pending = { gen, promise };
    try {
      return await promise;
    } catch (err) {
      if (this._pending && this._pending.gen === gen) this._pending = null;
      throw err;
    }
  }

  changeFor(path) {
    return (this._changes || []).find(item => item.path === path);
  }

  invalidate() {
    this._treeGen = (this._treeGen || 0) + 1;
    this._tree = null;
    this._pending = null;
  }

  async stat(uri) {
    const path = uriPath(uri);
    const ref = uriQuery(uri).get('ref');
    const now = Date.now();
    if (ref) {
      const content = await this.readFile(uri);
      return File(path.split('/').pop() || path, content.length, now);
    }
    if (!path) return Dir('', now);
    const entries = await this._entries();
    const exact = entries.find(item => item.path === path);
    if (exact) {
      const mtime = exact.modifiedAt ? Date.parse(exact.modifiedAt) || now : now;
      return exact.type === 'directory' ? Dir(exact.name, mtime) : File(exact.name, exact.size || 0, mtime);
    }
    if (entries.some(item => item.path.startsWith(path + '/'))) return Dir(path.split('/').pop(), now);
    throw vscode.FileSystemError.FileNotFound(uri);
  }

  async readDirectory(uri) {
    const path = uriPath(uri);
    const prefix = path ? path + '/' : '';
    const entries = await this._entries();
    const seen = new Map();
    for (const entry of entries) {
      if (prefix && !entry.path.startsWith(prefix)) continue;
      if (!prefix && entry.path === '') continue;
      const rest = prefix ? entry.path.slice(prefix.length) : entry.path;
      if (!rest) continue;
      const slash = rest.indexOf('/');
      const name = slash === -1 ? rest : rest.slice(0, slash);
      const type = slash === -1 && entry.type !== 'directory' ? FileType.File : FileType.Directory;
      if (!seen.has(name) || type === FileType.Directory) seen.set(name, type);
    }
    return [...seen.entries()];
  }

  async readFile(uri) {
    const path = uriPath(uri);
    if (!path) throw vscode.FileSystemError.FileIsADirectory(uri);
    const ref = uriQuery(uri).get('ref');
    if (ref === 'empty') return new TextEncoder().encode('');
    const q = ref ? `&ref=${encodeURIComponent(ref)}` : '';
    const file = await this._api(`/api/runs/${encodeURIComponent(this.runId)}/workspace/file?path=${encodeURIComponent(path)}${q}`);
    if(!ref && file.sha256)this._versions.set(path,file.sha256);
    return new TextEncoder().encode(file.content || '');
  }

  async writeFile(uri,content,options) {
    if(uriQuery(uri).get('ref'))throw vscode.FileSystemError.NoPermissions();
    const path=uriPath(uri),expected=this._versions.get(path);
    const known=this._entriesHas(path);
    if(!expected&&!options?.create)throw vscode.FileSystemError.Unavailable(workspaceText('请先读取文件后保存','Read the file before saving.'));
    // VS Code createFile passes {create:true, overwrite:false}; an existing
    // file must raise FileExists just like a local provider.
    if(known&&!expected&&options?.overwrite===false)throw workspaceFileError('FileExists',workspaceText('文件已存在','File already exists.'));
    const text=new TextDecoder().decode(content);
    const url=`${origin()}/api/runs/${encodeURIComponent(this.runId)}/workspace/file`;
    const putFile=expectedSha256=>fetch(url,{method:'PUT',credentials:'same-origin',headers:{'Content-Type':'application/json'},body:JSON.stringify({path,content:text,expectedSha256})});
    const fetchCurrentSha256=async()=>{
      const res=await fetch(`${url}?path=${encodeURIComponent(path)}`,{method:'GET',credentials:'same-origin'});
      if(res.status===404)return 'missing';
      if(!res.ok)return 'missing';
      const data=await res.json().catch(()=>({}));
      return data.sha256||'missing';
    };
    let usedSha=expected||'missing';
    let res;
    if(!expected&&options?.create&&options?.overwrite!==false){
      if(known)usedSha=await fetchCurrentSha256();
      res=await putFile(usedSha);
      if(!res.ok&&res.status===409&&!known){
        const current=await fetchCurrentSha256();
        usedSha=current;
        res=await putFile(current);
      }
      if(!res.ok&&res.status===409&&known){
        usedSha=await fetchCurrentSha256();
        res=await putFile(usedSha);
      }
    }else{
      res=await putFile(usedSha);
    }
    const body=await res.json().catch(()=>({}));
    if(!res.ok){
      const message=String(body.error||'');
      if(res.status===404)throw workspaceFileError('FileNotFound',message||undefined);
      if(res.status===409){
        if(!expected&&options?.create&&options?.overwrite===false)throw workspaceFileError('FileExists',message||undefined);
        if(body.code==='file_exists')throw workspaceFileError('FileExists',message||undefined);
      }
      throw workspaceFileError('Unavailable',message||workspaceText('保存失败','Could not save the file.'));
    }
    const wasNew=!expected&&!known&&usedSha==='missing';
    this._versions.set(path,body.sha256);
    if(wasNew){
      for(const ancestor of parentPaths(path))this._addTreeEntry(ancestor,'directory');
      this._addTreeEntry(path,'file');
    }
    this.invalidate();
    this._emitter.fire([{type:wasNew?vscode.FileChangeType.Created:vscode.FileChangeType.Changed,uri}]);
  }
  _entriesHas(path){
    return !!(this._tree&&this._tree.some(item=>item.path===path));
  }
  async createDirectory(uri, options) {
    const path = uriPath(uri);
    if (!path || uriQuery(uri).get('ref')) throw vscode.FileSystemError.NoPermissions();
    const body = await this._write(`/api/runs/${encodeURIComponent(this.runId)}/workspace/mkdir`, { path, recursive: options?.recursive !== false });
    const createdPath = workspaceRepoPath(body, path);
    // Cache the new directories before dropping the tree: _addTreeEntry bails
    // out once _tree is null, so the ordering matters.
    this._addTreeEntry(createdPath, 'directory');
    for (const ancestor of parentPaths(createdPath)) this._addTreeEntry(ancestor, 'directory');
    this._emitter.fire([{ type: vscode.FileChangeType.Created, uri: uri.with({ path: '/' + createdPath.replace(/^\/+/, '') }) }]);
    this.invalidate();
  }

  async delete(uri, options) {
    const path = uriPath(uri);
    if (!path || uriQuery(uri).get('ref')) throw vscode.FileSystemError.NoPermissions();
    const recursive = !!options?.recursive;
    await this._write(`/api/runs/${encodeURIComponent(this.runId)}/workspace/file?path=${encodeURIComponent(path)}&recursive=${recursive ? '1' : '0'}`, undefined, 'DELETE');
    // Collect the cached children before invalidate() clears the tree, so a
    // recursive delete can still emit Deleted for every removed descendant.
    const removed = this._removeTreeEntry(path);
    const all = [...new Set([path, ...removed])];
    for (const item of all) this._versions.delete(item);
    this._emitter.fire([{ type: vscode.FileChangeType.Deleted, uri }]);
    for (const child of removed) {
      if (child === path) continue;
      this._emitter.fire([{ type: vscode.FileChangeType.Deleted, uri: workspaceUri(this.runId, child, uri.scheme) }]);
    }
    this.invalidate();
  }

  async rename(oldUri, newUri, options) {
    const oldPath = uriPath(oldUri);
    const newPath = uriPath(newUri);
    if (!oldPath || !newPath || uriQuery(oldUri).get('ref') || uriQuery(newUri).get('ref')) throw vscode.FileSystemError.NoPermissions();
    if (oldPath === newPath) return;
    const body = await this._write(`/api/runs/${encodeURIComponent(this.runId)}/workspace/rename`, { oldPath, newPath, overwrite: !!options?.overwrite });
    const targetPath = workspaceRepoPath(body, newPath);
    if (oldPath === targetPath) return;
    // Compute the moved cache entries before invalidate() clears the tree;
    // without a cached tree fall back to the single pair we know moved.
    let moved = this._moveTreeEntry(oldPath, targetPath);
    if (!moved.length) moved = [[oldPath, targetPath]];
    // Move the cached content hash with the entry: VS Code keeps the open
    // buffer across a rename, so the next autosave still carries the hash of
    // the file we read. Dropping it would make that save look like a stale
    // write and the server answers 409.
    const carried = moved.map(([from, to]) => [from, to, this._versions.get(from)]);
    for (const [from, to] of moved) {
      this._versions.delete(from);
      this._versions.delete(to);
    }
    for (const [, to, previous] of carried) {
      if (previous) this._versions.set(to, previous);
    }
    this._emitter.fire(moved.flatMap(([from, to]) => [
      { type: vscode.FileChangeType.Deleted, uri: workspaceUri(this.runId, from, oldUri.scheme) },
      { type: vscode.FileChangeType.Created, uri: workspaceUri(this.runId, to, newUri.scheme) }
    ]));
    this.invalidate();
  }
}

class AgentFlowBaseFS {
  constructor(runId) {
    this.runId = runId;
    this._originals = new Map();
    this._emitter = new vscode.EventEmitter();
    this.onDidChangeFile = this._emitter.event;
  }

  watch() {
    return new vscode.Disposable(() => {});
  }

  async _load(path) {
    if (this._originals.has(path)) return this._originals.get(path);
    const body = await fetchJSON(`/api/runs/${encodeURIComponent(this.runId)}/workspace/diff?path=${encodeURIComponent(path)}`);
    const content = typeof body.original === 'string' ? body.original : '';
    this._originals.set(path, content);
    return content;
  }

  invalidate() {
    this._originals.clear();
  }

  async stat(uri) {
    const path = uriPath(uri);
    if (!path) return Dir('', Date.now());
    const content = await this._load(path);
    return File(path.split('/').pop(), new TextEncoder().encode(content).length, Date.now());
  }

  async readFile(uri) {
    const path = uriPath(uri);
    if (!path) throw vscode.FileSystemError.FileIsADirectory(uri);
    return new TextEncoder().encode(await this._load(path));
  }

  async readDirectory() { return []; }
  writeFile() { throw vscode.FileSystemError.NoPermissions(); }
  createDirectory() { throw vscode.FileSystemError.NoPermissions(); }
  delete() { throw vscode.FileSystemError.NoPermissions(); }
  rename() { throw vscode.FileSystemError.NoPermissions(); }
}

function workspaceUri(runId, path, scheme) {
  return vscode.Uri.from({
    scheme: scheme || 'agentflow',
    authority: runId,
    path: '/' + String(path || '').replace(/^\/+/, '')
  });
}

function changeResourceDecorations(code) {
  switch (code) {
    case 'D':
      return { strikeThrough: true, faded: true, tooltip: 'Deleted' };
    case 'A':
      return { tooltip: 'Added' };
    case 'U':
      return { tooltip: 'Untracked' };
    case 'R':
      return { tooltip: 'Renamed' };
    default:
      return { tooltip: 'Modified' };
  }
}

function shouldDiffChange(change) {
  return changeCode(change) !== 'U';
}

function changeResourceState(runId, change) {
  const code = changeCode(change);
  return {
    resourceUri: workspaceUri(runId, change.path, 'agentflow'),
    decorations: changeResourceDecorations(code),
    command: {
      command: 'agentflow.openChange',
      title: 'Open',
      arguments: [String(change.path || ''), code]
    }
  };
}

async function openAgentFlowFile(path, line) {
  const folder = vscode.workspace.workspaceFolders && vscode.workspace.workspaceFolders[0];
  const runId = folder && folder.uri.authority ? decodeURIComponent(folder.uri.authority) : '';
  if (!runId || !path) return;
  const uri = workspaceUri(runId, path, 'agentflow');
  const targetLine = Math.max(1, Number(line) || 1) - 1;
  try {
    await vscode.commands.executeCommand('agentflow.workspaceReady');
  } catch (err) {}
  const document = await vscode.workspace.openTextDocument(uri);
  const editor = await vscode.window.showTextDocument(document);
  const position = new vscode.Position(targetLine, 0);
  editor.selection = new vscode.Selection(position, position);
  editor.revealRange(new vscode.Range(position, position), vscode.TextEditorRevealType.InCenterIfOutsideViewport);
}

async function openChange(path, code) {
  const folder = vscode.workspace.workspaceFolders && vscode.workspace.workspaceFolders[0];
  const runId = folder && folder.uri.authority ? decodeURIComponent(folder.uri.authority) : '';
  if (!runId || !path) return;
  const uri = workspaceUri(runId, path, 'agentflow');
  try {
    if (code === 'U') {
      await vscode.commands.executeCommand('vscode.open', uri, { preview: true });
      return;
    }
    const original = workspaceUri(runId, path, BASE_SCHEME);
    const title = `${String(path).split('/').pop()} (Working Tree)`;
    await vscode.commands.executeCommand('vscode.diff', original, uri, title, { preview: true });
  } catch (err) {
    console.error('[agentflow] failed to open change', path, err);
    await vscode.commands.executeCommand('vscode.open', uri, { preview: true });
  }
}

function folderQueryValue(key) {
  const folder = vscode.workspace.workspaceFolders && vscode.workspace.workspaceFolders[0];
  const query = folder && folder.uri && folder.uri.query ? String(folder.uri.query) : '';
  if (!query) return null;
  try {
    const parsed = JSON.parse(new URLSearchParams(query).get(key) || 'null');
    return parsed;
  } catch (err) {
    return null;
  }
}

function repositoryNames(context) {
  const configured = vscode.workspace.getConfiguration('agentflow').get('repositories');
  if (Array.isArray(configured) && configured.length) {
    return configured.map(name => String(name || '').trim()).filter(Boolean);
  }
  const parsed = folderQueryValue('repos');
  if (Array.isArray(parsed) && parsed.length) {
    return parsed.map(name => String(name || '').trim()).filter(Boolean);
  }
  const uri = (context.extension && context.extension.extensionUri) || context.extensionUri;
  const fragment = uri && uri.fragment ? String(uri.fragment) : '';
  if (!fragment) return [];
  try {
    const parsed = JSON.parse(decodeURIComponent(fragment));
    return Array.isArray(parsed) ? parsed.map(name => String(name || '').trim()).filter(Boolean) : [];
  } catch (err) {
    return [];
  }
}

class AgentFlowHistoryProvider {
  constructor(runId, repoName) {
    this.runId = runId;
    this.repoName = repoName;
    this._log = null;
    this._emitter = new vscode.EventEmitter();
    this.onDidChangeCurrentHistoryItemGroup = this._emitter.event;
    this.currentHistoryItemGroup = {
      id: 'refs/heads/' + (repoName || 'HEAD'),
      name: repoName || 'HEAD'
    };
  }

  invalidate() {
    this._log = null;
    this._emitter.fire();
  }

  async load() {
    if (this._log) return this._log;
    const q = this.repoName && this.repoName !== 'workspace' ? `?repository=${encodeURIComponent(this.repoName)}` : '';
    try {
      this._log = await fetchJSON(`/api/runs/${encodeURIComponent(this.runId)}/workspace/log${q}`);
    } catch (err) {
      console.error('[agentflow] failed to load git log', this.repoName, err);
      this._log = { branch: this.repoName, commits: [] };
    }
    const branch = this._log.branch || this.repoName || 'HEAD';
    this.currentHistoryItemGroup = { id: 'refs/heads/' + branch, name: branch };
    return this._log;
  }

  toHistoryItem(commit) {
    return {
      id: commit.id,
      parentIds: Array.isArray(commit.parentIds) ? commit.parentIds : [],
      message: String(commit.message || ''),
      author: String(commit.author || ''),
      timestamp: Number(commit.timestamp) || 0
    };
  }

  async provideHistoryItems() {
    const log = await this.load();
    return (log.commits || []).map(commit => this.toHistoryItem(commit));
  }

  async provideHistoryItems2() {
    return this.provideHistoryItems();
  }

  async provideHistoryItemChanges(historyItemId, historyItemParentId) {
    const q = [
      this.repoName && this.repoName !== 'workspace' ? `repository=${encodeURIComponent(this.repoName)}` : '',
      `id=${encodeURIComponent(historyItemId)}`
    ].filter(Boolean).join('&');
    let files = [];
    try {
      const body = await fetchJSON(`/api/runs/${encodeURIComponent(this.runId)}/workspace/commit?${q}`);
      files = Array.isArray(body.files) ? body.files : [];
    } catch (err) {
      console.error('[agentflow] failed to load commit files', historyItemId, err);
    }
    return files.map(file => {
      const modified = workspaceUri(this.runId, file.path, 'agentflow').with({ query: gitRefQuery(historyItemId) });
      const original = workspaceUri(this.runId, file.path, 'agentflow').with({
        query: gitRefQuery(historyItemParentId || 'empty')
      });
      return { uri: modified, originalUri: original, modifiedUri: modified };
    });
  }

  async resolveHistoryItemGroupCommonAncestor() {
    const log = await this.load();
    const commits = Array.isArray(log.commits) ? log.commits : [];
    if (!commits.length) {
      return { id: 'HEAD', ahead: 0, behind: 0 };
    }
    return {
      id: commits[commits.length - 1].id,
      ahead: commits.length,
      behind: 0
    };
  }
}

function hideInput(scm) {
  if (!scm.inputBox) return;
  scm.inputBox.enabled = false;
  scm.inputBox.placeholder = '';
  if ('visible' in scm.inputBox) scm.inputBox.visible = false;
}

function createRepoSourceControl(context, runId, name) {
  const key = workspaceRepoName(name);
  const id = 'agentflow-' + key.replace(/[^\w]+/g, '-').replace(/^-+|-+$/g, '');
  const root = vscode.Uri.from({ scheme: 'agentflow', authority: runId, path: sourceControlRootPath(key) });
  const scm = vscode.scm.createSourceControl(id, 'Git', root);
  hideInput(scm);
  scm.quickDiffProvider = {
    provideOriginalResource(uri) {
      if (!uri || uri.scheme !== 'agentflow') return;
      return uri.with({ scheme: BASE_SCHEME, query: '' });
    }
  };
  let history = null;
  try {
    history = new AgentFlowHistoryProvider(runId, key);
    scm.historyProvider = history;
    history.invalidate();
  } catch (err) {
    console.error('[agentflow] history provider unavailable for', key, err);
  }
  context.subscriptions.push(scm);
  return { name: key, scm, history, index: null, workingTree: null, untracked: null };
}

function attachRepoGroups(control) {
  if (control.index) return control;
  control.index = control.scm.createResourceGroup('index', 'Staged Changes');
  control.workingTree = control.scm.createResourceGroup('workingTree', 'Changes');
  control.untracked = control.scm.createResourceGroup('untracked', 'Untracked Files');
  control.index.hideWhenEmpty = false;
  control.workingTree.hideWhenEmpty = false;
  control.untracked.hideWhenEmpty = false;
  return control;
}

function changesForRepo(changes, name) {
  const key = workspaceRepoName(name);
  return (changes || []).filter(item => changeRepositoryName(item) === key);
}

function changesSignature(changes) {
  return (changes || []).map(item => [
    String(item.path || ''),
    String(item.repository || ''),
    String(item.index || ' '),
    String(item.worktree || ' ')
  ].join('\t')).sort().join('\n');
}

function applyRepoChanges(control, runId, changes) {
  if (!control.index) attachRepoGroups(control);
  const indexStates = [];
  const workStates = [];
  const untrackedStates = [];
  for (const change of changes || []) {
    const state = changeResourceState(runId, change);
    const idx = String(change.index || ' ');
    const wt = String(change.worktree || ' ');
    if (idx === '?' || wt === '?') {
      untrackedStates.push(state);
      continue;
    }
    if (idx !== ' ') indexStates.push(state);
    if (wt !== ' ' || idx === ' ') workStates.push(state);
  }
  control.index.resourceStates = indexStates;
  control.workingTree.resourceStates = workStates;
  control.untracked.resourceStates = untrackedStates;
  control.index.hideWhenEmpty = true;
  control.workingTree.hideWhenEmpty = true;
  control.untracked.hideWhenEmpty = true;
  control.scm.count = indexStates.length + workStates.length + untrackedStates.length;
}

async function refreshWorkspace(runId, fs, baseFs, controls, decorations, options = {}) {
  const info = await fetchJSON(`/api/runs/${encodeURIComponent(runId)}/workspace`);
  if (!info.available) {
    const err = new Error(info.reason || workspaceText('工作区不可用','Workspace unavailable'));
    throw info.unavailableStatus === 410 && !info.restorable ? workspaceGone(err) : err;
  }
  const changes = Array.isArray(info.changes) ? info.changes : [];
  const force = !!options.force;
  const gitUnavailable = Boolean(info.gitUnavailable);
  const gitStateChanged = Boolean(fs._gitUnavailable) !== gitUnavailable;
  if (gitStateChanged && gitUnavailable) vscode.window.setStatusBarMessage(info.warning, 8000);
  fs._gitUnavailable = gitUnavailable;
  const refreshHistory = force || options.history === true || gitStateChanged;
  if (!force && !gitStateChanged && changesSignature(changes) === changesSignature(fs._changes)) {
    return info;
  }
  fs.invalidate();
  if (baseFs && typeof baseFs.invalidate === 'function') baseFs.invalidate();
  fs._changes = changes;
  const changedPaths = changes.map(item => String(item.path || '')).filter(Boolean);
  const changedUris = force ? null : new Set(changedPaths.map(path => 'agentflow:' + path));
  const openPaths = new Set();
  for (const document of vscode.workspace.textDocuments || []) {
    if (!document || document.uri.scheme !== 'agentflow') continue;
    const path = uriPath(document.uri);
    if (!path || uriQuery(document.uri).get('ref')) continue;
    openPaths.add(path);
    if (document.isDirty) continue;
    if (!force && !changedUris.has('agentflow:' + path) && !changedPaths.some(item => path.startsWith(item + '/'))) continue;
    fs._versions.delete(path);
    fs._emitter.fire([{ type: vscode.FileChangeType.Changed, uri: document.uri }]);
  }
  for (const key of [...fs._versions.keys()]) {
    if (!openPaths.has(key)) fs._versions.delete(key);
  }
  for (const control of controls) {
    applyRepoChanges(control, runId, changesForRepo(changes, control.name));
    if (refreshHistory && control.history && typeof control.history.invalidate === 'function') {
      control.history.invalidate();
    }
  }
  decorations.fire(undefined);
  return info;
}

function startStatusAutoRefresh(context, runId, fs, baseFs, controls, decorations) {
  let inflight = null;
  let timer = 0;
  let disposed = false;
  let paused = false;
  let connected;
  const tick = (force) => {
    if (inflight) return inflight;
    inflight = refreshWorkspace(runId, fs, baseFs, controls, decorations, { force: !!force || connected === false }).then(() => {
      if (connected === false) vscode.window.setStatusBarMessage(workspaceText('工作区已重新连接','Workspace reconnected'), 5000);
      connected = true;
    }).catch(err => {
      if (connected) {
        const retry = workspaceText('刷新工作区','Refresh workspace');
        const message = workspaceText('工作区连接已断开。','Workspace disconnected.');
        vscode.window.showWarningMessage(`${message} ${err.message || ''}`, retry).then(choice => {
          if (choice === retry) tick(true);
        });
      }
      if (connected !== undefined) connected = false;
      if (err.workspaceGone) disposed = true;
    }).finally(() => {
      inflight = null;
    });
    return inflight;
  };
  const schedule = () => {
    if (disposed || paused) return;
    timer = setTimeout(() => {
      Promise.resolve(tick(false)).finally(schedule);
    }, 3000);
  };
  const setPaused = value => {
    const next = !!value;
    if (paused === next) return;
    paused = next;
    if (paused) {
      if (timer) clearTimeout(timer);
      timer = 0;
    } else {
      if (timer) clearTimeout(timer);
      tick(false).finally(schedule);
    }
  };
  context.subscriptions.push(vscode.commands.registerCommand('agentflow.setVisible', visible => setPaused(!visible)));
  const windowVisible = () => typeof document === 'undefined' || !('hidden' in document) || !document.hidden;
  if (typeof document !== 'undefined' && document.addEventListener) {
    document.addEventListener('visibilitychange', () => setPaused(!windowVisible()));
  }
  setPaused(!windowVisible());
  context.subscriptions.push(new vscode.Disposable(() => {
    disposed = true;
    if (timer) clearTimeout(timer);
  }));
  if (vscode.window.onDidChangeWindowState) {
    context.subscriptions.push(vscode.window.onDidChangeWindowState(state => {
      if (state && state.focused && !paused) tick(false);
    }));
  }
}

function configuredChanges() {
  const parsed = folderQueryValue('changes');
  if (Array.isArray(parsed)) return parsed;
  const raw = vscode.workspace.getConfiguration('agentflow').get('changes');
  return Array.isArray(raw) ? raw : [];
}

// A VS Code Pseudoterminal backed by a real PTY on the workspace owner.
function registerWorkspaceTerminal(context,runId){
  context.subscriptions.push(vscode.commands.registerCommand('agentflow.newTerminal',()=>{
    let id='',closed=false,timer,inputChain=Promise.resolve(),queue=Promise.resolve(),closeRequested=false;
    let resolveIdReady;
    const idReady=new Promise(resolve=>{resolveIdReady=resolve});
    const write=new vscode.EventEmitter(),exit=new vscode.EventEmitter(),decoder=new TextDecoder();
    let socket=null,socketOpen=false,socketFailed=false,socketCloseRequested=false,socketClosed=false,latestDimensions=null;
    async function request(operation,extra){
      for(let attempt=0;;attempt++){
        if(closed&&operation!=='close')throw new Error(workspaceText('终端已关闭','The terminal is closed.'));
        const res=await fetch(`${origin()}/api/runs/${encodeURIComponent(runId)}/workspace/terminal`,{method:'POST',credentials:'same-origin',headers:{'Content-Type':'application/json'},body:JSON.stringify({operation,id,...extra})});
        const body=await res.json().catch(()=>({}));
        if(res.ok)return body;
        // Only a refused lease is safe to replay, including input/open.
        // Network failures and all other errors may already have taken effect.
        if(res.status===409&&body.code==='workspace_busy'&&attempt<6){
          await new Promise(resolve=>setTimeout(resolve,Math.min(1000,125*2**attempt)));
          continue;
        }
        throw new Error(body.error||workspaceText(`终端连接失败（HTTP ${res.status}）`,`Terminal connection failed (HTTP ${res.status}).`));
      }
    }
    function decodeData(data){
      try{
        const raw=atob(String(data||''));
        const bytes=Uint8Array.from(raw,ch=>ch.charCodeAt(0));
        return decoder.decode(bytes,{stream:true});
      }catch(err){console.error('[agentflow] invalid terminal payload',err);return ''}
    }
    function terminateSocket(code=1000,reason=''){
      socketCloseRequested=true;
      socketClosed=true;
      socketOpen=false;
      try{socket?.close(code,reason)}catch(err){}
    }
    function markSocketFailed(){
      const wasOpen=socketOpen;
      socketOpen=false;
      socketFailed=true;
      socketClosed=true;
      terminateSocket();
      if(wasOpen&&!closed)poll();
    }
    function fallbackClose(){
      if(id&&!closeRequested&&!socketOpen)closeRemote();
    }
    async function connectSocket(terminalId,dimensions){
      if(typeof WebSocket==='undefined')return false;
      const url=new URL(`/api/runs/${encodeURIComponent(runId)}/workspace/terminal/stream`,origin());
      url.searchParams.set('id',terminalId);
      url.protocol=url.protocol==='https:'?'wss:':'ws:';
      let settleOpened;
      const opened=new Promise(resolve=>{settleOpened=resolve});
      opened.settled=false;
      const settle=value=>{if(opened.settled)return;opened.settled=true;settleOpened(!!value)};
      let ws=null;
      try{
        ws=new WebSocket(url.toString());
        socket=ws;
        socketClosed=false;
        socketFailed=false;
        socketCloseRequested=false;
        ws.binaryType='arraybuffer';
        ws.addEventListener('open',()=>{
          if(socket!==ws||socketClosed||closed||socketCloseRequested||socketFailed){settle(false);try{ws.close()}catch(err){}return}
          socketOpen=true;
          settle(true);
          const dims=latestDimensions||dimensions;
          if(dims&&!socketSend({type:'resize',cols:dims.columns,rows:dims.rows}))markSocketFailed();
        });
        ws.addEventListener('message',event=>{
          if(socket!==ws)return;
          let message;
          try{message=JSON.parse(typeof event.data==='string'?event.data:new TextDecoder().decode(event.data))}catch(err){return}
          if(message?.type==='data'){const text=decodeData(message.data||message.payload);if(text)write.fire(text)}
          else if(message?.type==='handshake'){}
          else if(message?.type==='exit'){closed=true;socketCloseRequested=true;write.fire(decoder.decode());exit.fire(Number(message.code)||0)}
          else if(message?.type==='error'){
            // Surface the server's own message: fail() bails out while the
            // socket looks open, so drop the stream first.
            const msg=message.error||workspaceText('终端连接失败','Terminal connection failed.');
            const replaced=message.code==='replaced'||String(message.error||'').includes('终端已在其他窗口连接');
            if(socketOpen){socketOpen=false;terminateSocket();fail(new Error(msg),{closeRemote:!replaced});}
            else settle(false);
          }
        });
        ws.addEventListener('error',()=>{
          if(socket!==ws)return;
          if(!opened.settled){
            // Fail the handshake right away instead of waiting for the 3s
            // timeout; retire the socket before settling so a late open event
            // cannot resurrect it alongside HTTP polling.
            socketClosed=true;socketOpen=false;socketFailed=true;socketCloseRequested=true;
            try{ws.close()}catch(err){}
          }
          settle(false);
        });
        ws.addEventListener('close',()=>{
          if(socket!==ws)return;
          const wasOpen=socketOpen;socketOpen=false;socketClosed=true;
          if(!wasOpen||socketCloseRequested||closed||socketFailed)return;
          // A dropped stream is not a dead shell: the server keeps the PTY for
          // a short grace window, so resume on the same id through HTTP polling
          // instead of tearing the terminal down.
          socketFailed=true;
          poll();
        });
        const timeout=setTimeout(()=>{
          if(opened.settled)return;
          // The handshake timed out: retire this socket before settling so a
          // late open event can never resurrect it alongside HTTP polling.
          socketClosed=true;socketOpen=false;socketFailed=true;socketCloseRequested=true;
          try{ws.close()}catch(err){}
          settle(false);
        },3000);
        opened.finally(()=>clearTimeout(timeout));
      }catch(err){settle(false)}
      const connected=await opened;
      if(!connected){
        socketFailed=true;
        if(socket===ws){socket=null;socketClosed=true;socketOpen=false;}
        if(ws){try{ws.close()}catch(err){}}
        return false;
      }
      return true;
    }
    function socketSend(payload){
      if(!socket||!socketOpen||socketFailed)return false;
      try{socket.send(JSON.stringify(payload));return true}catch(err){return false}
    }

    function rpc(operation,extra={}){
      // Poll, resize, input and close all share one queue; window resizing
      // must not compete with the first read for the workspace-use lease.
      const pending=queue.then(()=>request(operation,extra));queue=pending.catch(()=>{});return pending;
    }
    function closeRemote(){if(id&&!closeRequested){closeRequested=true;rpc('close').catch(()=>{})}}
    function fail(err,{closeRemote:shouldCloseRemote=true}={}){
      if(closed||socketOpen)return;
      closed=true;clearTimeout(timer);resolveIdReady?.();const message=err?.message||String(err);
      write.fire('\r\n'+workspaceText('[终端连接失败]','[Terminal connection failed]')+' '+message+'\r\n'+workspaceText('请关闭此终端后重新打开。','Close this terminal and open a new one.')+'\r\n');
      vscode.window.showErrorMessage(workspaceText('任务终端：','Task terminal: ')+message);
      if(shouldCloseRemote)closeRemote();
      // This was an API/connection error, not a shell exit. Keep its real
      // reason visible instead of replacing it with VS Code's exit-code toast.
    }
    async function poll(){
      if(closed||socketOpen)return;
      try{
        const data=await rpc('read');if(closed)return;
        if(data.data){const raw=atob(data.data),bytes=Uint8Array.from(raw,c=>c.charCodeAt(0));write.fire(decoder.decode(bytes,{stream:true}))}
        if(data.exited){closed=true;write.fire(decoder.decode());exit.fire(0);return}
        timer=setTimeout(poll,150);
      }catch(err){fail(err)}
    }
    const pty={onDidWrite:write.event,onDidClose:exit.event,
      open:async dimensions=>{
        if(dimensions)latestDimensions=dimensions;
        try{
          const data=await rpc('open',{cols:dimensions?.columns,rows:dimensions?.rows});
          id=data.id;
          resolveIdReady?.();
          if(closed){closeRemote();return}
          // The stream attaches to an already-open PTY; open it first so a
          // failed websocket can still fall back to HTTP polling on this id.
          if(await connectSocket(id,dimensions))return;
          poll();
        }catch(err){resolveIdReady?.();fail(err)}
      },
      close:()=>{
        closed=true;clearTimeout(timer);resolveIdReady?.();
        if(socketOpen){
          const sent=socketSend({type:'close'});
          socketFailed=true;
          terminateSocket();
          if(!sent)closeRemote();
          return;
        }
        socketFailed=true;socketClosed=true;socketOpen=false;
        if(socket){try{socket.close()}catch(err){}socket=null}
        fallbackClose();
      },
      handleInput:data=>{
        if(!data||closed)return;
        inputChain=inputChain.then(async()=>{
          if(closed)return;
          if(!id)await idReady;
          if(!id||closed)return;
          for(let i=0;i<data.length;i+=4096){
            const chunk=data.slice(i,i+4096);
            if(socketOpen){
              if(socketSend({type:'input',data:chunk}))continue;
              markSocketFailed();
            }
            await rpc('input',{data:chunk});
          }
        }).catch(fail);
      },
      setDimensions:dimensions=>{
        if(dimensions)latestDimensions=dimensions;
        if(socketOpen){
          if(socketSend({type:'resize',cols:dimensions.columns,rows:dimensions.rows}))return;
          markSocketFailed();
        }
        if(id&&!closed)rpc('resize',{cols:dimensions.columns,rows:dimensions.rows}).catch(fail);
      }
    };const term=vscode.window.createTerminal({name:workspaceText('任务终端','Task terminal'),pty});context.subscriptions.push(term,write,exit);term.show();
  }));
}

function activate(context) {
  const folder = vscode.workspace.workspaceFolders && vscode.workspace.workspaceFolders[0];
  const runId = folder && folder.uri.authority ? decodeURIComponent(folder.uri.authority) : '';
  if (!runId) {
    vscode.window.showErrorMessage(workspaceText('缺少 Run ID，无法打开 LOOP 工作区','No run ID was provided for the LOOP workspace.'));
    return;
  }
  registerWorkspaceTerminal(context,runId);
  const names = repositoryNames(context);
  const initialChanges = configuredChanges();
  const controls = [];
  context.subscriptions.push(vscode.commands.registerCommand('agentflow.openChange', openChange));
  context.subscriptions.push(vscode.commands.registerCommand('agentflow.openFile', (path, line) => {
    const value = path && typeof path === 'object' ? path : { path, line };
    return openAgentFlowFile(value.path, value.line);
  }));
  context.subscriptions.push(vscode.commands.registerCommand('agentflow.refresh', async () => {
    try {
      await refreshWorkspace(runId, fs, baseFs, controls, decorations, { force: true });
    } catch (err) {
      console.error('[agentflow] refresh failed', err);
      vscode.window.showErrorMessage(workspaceText('刷新工作区失败','Could not refresh the workspace.'));
    }
  }));
  for (const name of (names.length ? names : ['workspace'])) {
    try {
      const control = attachRepoGroups(createRepoSourceControl(context, runId, name));
      applyRepoChanges(control, runId, changesForRepo(initialChanges, name));
      controls.push(control);
    } catch (err) {
      console.error('[agentflow] failed to register SCM for', name, err);
    }
  }
  const fs = new AgentFlowFS(runId);
  if (initialChanges.length) fs._changes = initialChanges;
  const baseFs = new AgentFlowBaseFS(runId);
  const decorations = new vscode.EventEmitter();
  context.subscriptions.push(decorations);
  context.subscriptions.push(vscode.workspace.registerFileSystemProvider('agentflow', fs, { isCaseSensitive: true, isReadonly: uriQuery(folder.uri).get('writable') !== '1' }));
  context.subscriptions.push(vscode.workspace.registerFileSystemProvider(BASE_SCHEME, baseFs, { isCaseSensitive: true, isReadonly: true }));
  context.subscriptions.push(vscode.commands.registerCommand('agentflow.workspaceReady', async () => { await fs._entries(); }));
  if (typeof vscode.workspace.registerFileSearchProvider === 'function') {
    context.subscriptions.push(vscode.workspace.registerFileSearchProvider('agentflow', {
      async provideFileSearchResults(query) {
        const needle = String(query.pattern || '').toLowerCase();
        const entries = await fs._entries();
        return entries.filter(item => item.type === 'file' && (!needle || item.path.toLowerCase().includes(needle))).map(item => vscode.Uri.from({ scheme: 'agentflow', authority: runId, path: '/' + item.path }));
      }
    }));
  }
  if (typeof vscode.workspace.registerTextSearchProvider === 'function') {
    context.subscriptions.push(vscode.workspace.registerTextSearchProvider('agentflow', {
      async provideTextSearchResults(query, options, progress) {
        const q = String(query.pattern || '').trim();
        if (q.length < 2) return { limitHit: false };
        const result = await fs._api(`/api/runs/${encodeURIComponent(runId)}/workspace/search?q=${encodeURIComponent(q)}`);
        for (const item of result.results || []) {
          progress.report({
            uri: vscode.Uri.from({ scheme: 'agentflow', authority: runId, path: '/' + item.path }),
            ranges: [new vscode.Range(Math.max(0, (item.line || 1) - 1), 0, Math.max(0, (item.line || 1) - 1), 1000)],
            preview: { text: item.preview || '', matches: [new vscode.Range(0, 0, 0, (item.preview || '').length)] }
          });
        }
        return { limitHit: !!result.truncated };
      }
    }));
  }
  context.subscriptions.push(vscode.window.registerFileDecorationProvider({
    onDidChangeFileDecorations: decorations.event,
    provideFileDecoration(uri) {
      if (uri.scheme !== 'agentflow') return;
      const path = uriPath(uri);
      const exact = fs.changeFor(path);
      if (exact) {
        const code = changeCode(exact);
        const deco = changeDecoration(code);
        return { badge: code, tooltip: deco.tooltip, color: deco.color, propagate: true };
      }
      if ((fs._changes || []).some(item => item.path.startsWith(path + '/'))) {
        return { badge: '•', tooltip: 'Contains Git changes', color: new vscode.ThemeColor('gitDecoration.modifiedResourceForeground'), propagate: false };
      }
    }
  }));
  decorations.fire(undefined);
  startStatusAutoRefresh(context, runId, fs, baseFs, controls, decorations);
}

exports.activate = activate;
exports.deactivate = function () {};
exports.changeCode = changeCode;
exports.shouldDiffChange = shouldDiffChange;
exports.repositoriesFromChanges = repositoriesFromChanges;
exports.changesSignature = changesSignature;
