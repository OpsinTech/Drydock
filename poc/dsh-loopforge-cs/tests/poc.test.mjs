import assert from 'node:assert/strict'
import { execFileSync, spawn } from 'node:child_process'
import { existsSync, mkdtempSync, readFileSync, rmSync, statSync } from 'node:fs'
import { createServer } from 'node:http'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import { after, before, beforeEach, describe, test } from 'node:test'
import { fileURLToPath } from 'node:url'

import { apply, inject, name } from '../index.js'
import { loadConfig, maskToken, resolveConfig, saveConfig } from '../src/config.mjs'
import { TOOL_DEFINITIONS, handleSlashCommand, parseCommandArgs } from '../src/handlers.mjs'
import { LoopForgeClient, LoopForgeError } from '../src/sdk.mjs'

const root = join(dirname(fileURLToPath(import.meta.url)), '..')
const TOKEN = 'afp_testtoken0123456789'

let server
let baseUrl
let tmp
let calls
let state

const json = (res, status, body) => {
  res.writeHead(status, { 'Content-Type': 'application/json' })
  res.end(JSON.stringify(body))
}
const text = (res, body) => {
  res.writeHead(200, { 'Content-Type': 'text/plain; charset=utf-8' })
  res.end(body)
}

function defaultState() {
  return {
    skills: [
      { id: 'skill-a', fileRefs: [{ path: 'SKILL.md', size: 10 }, { path: 'scripts/check.py', size: 5, mode: 0o755 }] },
      { id: 'skill-inline', content: '# inline skill\n' },
    ],
  }
}

function route(req, res, body) {
  const url = new URL(req.url, 'http://x')
  const path = url.pathname
  const key = `${req.method} ${path}`
  const run = id => ({ id, status: 'waiting', workflowId: 'wf-review', executionContext: { issueId: 'issue-1' }, nodes: { review: { status: 'succeeded' }, approval: { status: 'waiting' } } })
  if (key === 'GET /api/health') return json(res, 200, { status: 'ok', role: 'api' })
  if (key === 'GET /api/projects') return json(res, 200, [{ id: 'proj', name: 'Proj', defaultRepositoryId: 'repo1' }])
  if (key === 'GET /api/repositories') return json(res, 200, [{ id: 'repo1', projectId: 'proj', cloneUrl: 'https://git.example.com/team/app.git' }, { id: 'other', projectId: 'elsewhere', cloneUrl: 'https://x/y.git' }])
  if (key === 'GET /api/rules') return json(res, 200, [{ id: 'r1', name: 'Low', priority: 1, content: 'low rule' }, { id: 'r2', name: 'High', priority: 9, content: 'high rule' }])
  if (key === 'GET /api/skills') return json(res, 200, state.skills)
  if (key === 'GET /api/skills/skill-a/files/SKILL.md') return text(res, '# skill a\n')
  if (key === 'GET /api/skills/skill-a/files/scripts/check.py') return text(res, 'print("ok")\n')
  if (key === 'GET /api/issues') return json(res, 200, [
    { id: 'issue-1', number: 1, title: 'Audit log', status: 'todo' },
    { id: 'issue-2', number: 2, title: 'Done thing', status: 'done' },
  ])
  if (key === 'GET /api/issues/issue-1') return json(res, 200, { issue: { id: 'issue-1', number: 1, title: 'Audit log', description: 'record changes', status: 'todo', repositoryId: 'repo1', baseBranch: 'feat/audit', clarification: { status: 'ready', summary: 'Scope: config changes only' } }, comments: [{ authorId: 'pm', body: 'please hurry' }] })
  if (key === 'GET /api/issues/issue-1/runs') return json(res, 200, [{ id: 'run-w', status: 'waiting', workflowId: 'wf-review' }])
  if (key === 'POST /api/issues') return json(res, 200, { id: 'issue-new', number: 7, ...body })
  if (key === 'POST /api/issues/issue-1/dispatch' || key === 'POST /api/issues/issue-new/dispatch') return json(res, 201, { id: 'task-1', issueId: 'issue-1', runId: 'run-new', status: 'running', workflowId: 'wf-review' })
  if (key === 'GET /api/runs') return json(res, 200, [run('run-w'), { id: 'run-r', status: 'running', workflowId: 'wf-build' }])
  if (key === 'GET /api/runs/run-w') return json(res, 200, run('run-w'))
  if (key === 'GET /api/runs/run-done') return json(res, 200, { id: 'run-done', status: 'succeeded', nodes: { review: { status: 'succeeded' } } })
  if (key === 'GET /api/runs/run-f') return json(res, 200, {
    id: 'run-f', status: 'failed', executionContext: { issueId: 'issue-1' },
    nodes: { review: { status: 'succeeded' }, test: { status: 'failed', error: 'tests failed' } },
    artifacts: [{ id: 'art-1', name: 'review-report.md', nodeId: 'review' }, { id: 'art-2', name: 'binary.bin', nodeId: 'test' }],
  })
  if (key === 'GET /api/runs/run-f/artifacts/art-1') return text(res, '# Review\n- race condition in handler.go\n')
  if (key === 'GET /api/runs/run-f/logs') return json(res, 200, { logs: [{ stream: 'stderr', body: 'FAIL TestX boom' }] })
  if (key === 'GET /api/runs/run-w/wait') return json(res, 200, { runId: 'run-w', status: 'waiting', terminal: false, timedOut: false })
  if (key === 'GET /api/runs/run-done/wait') return json(res, 200, { runId: 'run-done', status: 'succeeded', terminal: true, timedOut: false })
  if (key === 'POST /api/runs/run-w/approve' || key === 'POST /api/runs/run-w/reject') return json(res, 200, { ok: true })
  if (key === 'GET /api/schedule-jobs') return json(res, 200, [{ id: 'job-1', name: 'nightly inspect', cron: '0 2 * * *', enabled: true }])
  if (key === 'POST /api/schedule-jobs/job-1/run') return json(res, 200, { ok: true })
  return json(res, 404, { error: `no mock for ${key}` })
}

before(async () => {
  tmp = mkdtempSync(join(tmpdir(), 'lfcs-'))
  server = createServer((req, res) => {
    const chunks = []
    req.on('data', c => chunks.push(c))
    req.on('end', () => {
      const raw = Buffer.concat(chunks).toString('utf8')
      const url = new URL(req.url, 'http://x')
      let body
      try { body = raw ? JSON.parse(raw) : undefined } catch { body = raw }
      calls.push({ method: req.method, path: url.pathname, query: Object.fromEntries(url.searchParams), body, auth: req.headers.authorization })
      if (!String(req.headers.authorization ?? '').startsWith('Bearer afp_')) return json(res, 401, { error: '请先登录' })
      route(req, res, body)
    })
  })
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
  baseUrl = `http://127.0.0.1:${server.address().port}`
  process.env.LOOPFORGE_CS_CONFIG = join(tmp, 'config.json')
  process.env.LOOPFORGE_URL = baseUrl
  process.env.LOOPFORGE_TOKEN = TOKEN
  process.env.LOOPFORGE_PROJECT_ID = 'proj'
})

after(async () => {
  await new Promise(resolve => server.close(resolve))
  rmSync(tmp, { recursive: true, force: true })
})

beforeEach(() => {
  calls = []
  state = defaultState()
})

const find = (method, path) => calls.find(c => c.method === method && c.path === path)

describe('config', () => {
  test('save/load/mask and env precedence', () => {
    const saved = { ...process.env }
    delete process.env.LOOPFORGE_URL; delete process.env.LOOPFORGE_TOKEN; delete process.env.LOOPFORGE_PROJECT_ID
    try {
      saveConfig({ serverUrl: 'http://lf.internal:8090///', token: TOKEN, projectId: 'p1' })
      assert.equal(loadConfig().serverUrl, 'http://lf.internal:8090')
      assert.equal(statSync(process.env.LOOPFORGE_CS_CONFIG).mode & 0o777, 0o600)
      assert.equal(resolveConfig().projectId, 'p1')
      process.env.LOOPFORGE_PROJECT_ID = 'from-env'
      assert.equal(resolveConfig().projectId, 'from-env')
      assert.throws(() => saveConfig({ serverUrl: 'ftp://nope' }), /http/)
      const masked = maskToken(TOKEN)
      assert.ok(!masked.includes(TOKEN) && masked.startsWith('afp_test'))
      assert.equal(maskToken('short'), '***')
      assert.equal(maskToken(''), '(none)')
    } finally {
      rmSync(process.env.LOOPFORGE_CS_CONFIG, { force: true })
      Object.assign(process.env, saved)
    }
  })

  test('parseCommandArgs keeps quoted strings and boolean flags', () => {
    const { positional, flags } = parseCommandArgs('create "Add audit log" --desc \'two words\' --rerun --workflow wf-1')
    assert.deepEqual(positional, ['create', 'Add audit log'])
    assert.deepEqual(flags, { desc: 'two words', rerun: true, workflow: 'wf-1' })
    assert.deepEqual(parseCommandArgs(['reject', 'run-1', 'needs tests']).positional, ['reject', 'run-1', 'needs tests'])
  })
})

describe('sdk', () => {
  const client = () => new LoopForgeClient({ serverUrl: baseUrl, token: TOKEN })

  test('syncAssets downloads rules, multi-file skills and inline skills', async () => {
    const cwd = mkdtempSync(join(tmp, 'sync-'))
    const res = await client().syncAssets(cwd, 'proj')
    assert.equal(res.rulesCount, 2)
    assert.equal(res.skillsCount, 2)
    const rules = readFileSync(join(cwd, '.dsh/rules/loopforge-rules.md'), 'utf8')
    assert.ok(rules.indexOf('## High') < rules.indexOf('## Low'), 'higher priority first')
    assert.equal(readFileSync(join(cwd, '.dsh/skills/skill-a/SKILL.md'), 'utf8'), '# skill a\n')
    assert.equal(readFileSync(join(cwd, '.dsh/skills/skill-a/scripts/check.py'), 'utf8'), 'print("ok")\n')
    assert.equal(readFileSync(join(cwd, '.dsh/skills/skill-inline/SKILL.md'), 'utf8'), '# inline skill\n')
    assert.equal(find('GET', '/api/rules').query.projectId, 'proj')
    assert.equal(find('GET', '/api/rules').auth, `Bearer ${TOKEN}`)
  })

  test('syncAssets rejects path traversal and unsafe ids', async () => {
    const cwd = mkdtempSync(join(tmp, 'evil-'))
    for (const skill of [
      { id: 'evil', fileRefs: [{ path: '../../etc/passwd' }] },
      { id: 'evil', fileRefs: ['/etc/passwd'] },
      { id: '../escape', content: 'x' },
    ]) {
      state.skills = [skill]
      await assert.rejects(client().syncAssets(cwd, 'proj'), LoopForgeError)
    }
    assert.ok(!existsSync(join(cwd, 'etc')))
  })

  test('errors carry status and server message', async () => {
    const bad = new LoopForgeClient({ serverUrl: baseUrl, token: 'nope' })
    await assert.rejects(bad.listProjects(), err => err instanceof LoopForgeError && err.status === 401 && /请先登录/.test(err.message))
  })

  test('approve resolves the waiting node; fails when none waits', async () => {
    const res = await client().approveRun('run-w')
    assert.equal(res.nodeId, 'approval')
    assert.deepEqual(find('POST', '/api/runs/run-w/approve').body, { nodeId: 'approval' })
    await assert.rejects(client().approveRun('run-done'), /no node waiting/)
  })
})

describe('slash commands', () => {
  const run = (input, extra = {}) => handleSlashCommand(input, { cwd: tmp, ...extra })

  test('login validates, saves config and masks the token', async () => {
    const out = await run(['login', baseUrl, TOKEN, 'proj'])
    assert.equal(out.kind, 'success', out.text)
    assert.ok(!out.text.includes(TOKEN))
    assert.equal(loadConfig().projectId, 'proj')
    assert.equal(loadConfig().token, TOKEN)
    const bad = await run(['login', baseUrl, 'bad', 'proj'])
    assert.equal(bad.kind, 'error')
    const unknown = await run(['login', baseUrl, TOKEN, 'nope'])
    assert.match(unknown.text, /not visible/)
    rmSync(process.env.LOOPFORGE_CS_CONFIG, { force: true })
  })

  test('status, inbox, pick, sync', async () => {
    assert.match((await run('status')).text, /health:\s+ok/)
    const inbox = await run('inbox')
    assert.match(inbox.text, /Waiting for your decision \(1\)/)
    assert.match(inbox.text, /run run-w/)
    assert.match(inbox.text, /issue-1/)
    assert.ok(!inbox.text.includes('issue-2'), 'done issues are not in the inbox')
    const pick = await run('pick issue-1')
    assert.match(pick.text, /Scope: config changes only/)
    assert.match(pick.text, /feat\/audit/)
    assert.match(pick.text, /please hurry/)
    const cwd = mkdtempSync(join(tmp, 'cmd-sync-'))
    const sync = await handleSlashCommand('sync', { cwd })
    assert.equal(sync.kind, 'success', sync.text)
    assert.ok(existsSync(join(cwd, '.dsh/skills/skill-a/SKILL.md')))
  })

  test('create posts a local requirement', async () => {
    const out = await run(['create', 'Add audit log', '--desc', 'record config changes', '--workflow', 'wf-review'])
    assert.equal(out.kind, 'success', out.text)
    assert.deepEqual(find('POST', '/api/issues').body, {
      projectId: 'proj', title: 'Add audit log', description: 'record config changes', kind: 'requirement', syncTarget: 'local', workflowId: 'wf-review',
    })
  })

  test('verify dispatches an existing issue', async () => {
    const out = await run(['verify', 'issue-1', '--rerun', '--workflow', 'wf-review'])
    assert.equal(out.kind, 'success', out.text)
    assert.match(out.text, /run-new/)
    assert.deepEqual(find('POST', '/api/issues/issue-1/dispatch').body, { workflowId: 'wf-review', rerun: true })
    assert.equal(find('POST', '/api/issues'), undefined)
  })

  test('verify from a git checkout creates a branch-bound issue and warns on dirty tree', async () => {
    const repo = mkdtempSync(join(tmp, 'git-'))
    const git = (...args) => execFileSync('git', ['-c', 'user.name=t', '-c', 'user.email=t@example.com', ...args], { cwd: repo, stdio: 'ignore' })
    git('init', '-q', '-b', 'feat/pay-retry')
    git('remote', 'add', 'origin', 'git@git.example.com:team/app.git')
    execFileSync('node', ['-e', "require('fs').writeFileSync('a.txt','1')"], { cwd: repo })
    git('add', '.'); git('commit', '-q', '-m', 'init')
    execFileSync('node', ['-e', "require('fs').writeFileSync('a.txt','2')"], { cwd: repo })
    const out = await handleSlashCommand(['verify'], { cwd: repo })
    assert.equal(out.kind, 'success', out.text)
    assert.match(out.text, /uncommitted changes/)
    const created = find('POST', '/api/issues').body
    assert.equal(created.baseBranch, 'feat/pay-retry')
    assert.equal(created.repositoryId, 'repo1', 'repo matched through normalized ssh/https remote')
    assert.equal(created.kind, 'issue')
    assert.ok(find('POST', '/api/issues/issue-new/dispatch'))
    const none = await handleSlashCommand(['verify'], { cwd: mkdtempSync(join(tmp, 'nogit-')) })
    assert.equal(none.kind, 'error')
    assert.match(none.text, /--branch/)
  })

  test('watch reports waiting and finished runs', async () => {
    const waiting = await run('watch run-w --timeout 5')
    assert.match(waiting.text, /waiting/)
    assert.match(waiting.text, /\/lf approve run-w/)
    assert.equal(find('GET', '/api/runs/run-w/wait').query.timeoutSec, '5')
    const done = await run('watch run-done')
    assert.match(done.text, /Finished/)
  })

  test('feedback collects artifact and failure logs', async () => {
    const out = await run('feedback run-f')
    assert.match(out.text, /race condition in handler\.go/)
    assert.match(out.text, /Failed node test: tests failed/)
    assert.match(out.text, /FAIL TestX boom/)
    assert.equal(find('GET', '/api/runs/run-f/artifacts/art-2'), undefined, 'non-report artifacts are skipped')
    assert.equal(find('GET', '/api/runs/run-f/logs').query.nodeId, 'test')
  })

  test('approve and reject auto-resolve the waiting node', async () => {
    const ok = await run('approve run-w')
    assert.match(ok.text, /Approved node approval/)
    const rej = await run(['reject', 'run-w', 'needs', 'more tests', '--target', 'implement'])
    assert.equal(rej.kind, 'success', rej.text)
    assert.deepEqual(find('POST', '/api/runs/run-w/reject').body, { nodeId: 'approval', reason: 'needs more tests', targetId: 'implement' })
    assert.equal((await run('approve run-done')).kind, 'error')
  })

  test('inspect lists and triggers scheduled jobs', async () => {
    assert.match((await run('inspect')).text, /job-1.*nightly inspect/)
    assert.equal((await run('inspect job-1')).kind, 'success')
    assert.ok(find('POST', '/api/schedule-jobs/job-1/run'))
  })

  test('unknown command and help', async () => {
    assert.equal((await run('')).kind, 'success')
    assert.equal((await run('bogus')).kind, 'error')
  })
})

describe('DSH plugin (Cordis contract)', () => {
  test('registers /lf and six tools that execute against the server', async () => {
    const commands = []
    const tools = []
    apply({ commands: { register: c => commands.push(c) }, tools: { register: t => tools.push(t) } })
    assert.equal(name, 'loopforge-cs')
    assert.deepEqual(inject, ['commands', 'tools'])
    assert.equal(commands.length, 1)
    assert.equal(commands[0].name, 'lf')
    assert.equal(tools.length, 6)
    for (const tool of tools) {
      assert.equal(tool.parameters.type, 'object')
      assert.equal(typeof tool.execute, 'function')
      assert.equal(typeof tool.output.render, 'function')
      assert.ok(tool.output.schema)
    }
    assert.deepEqual(tools.map(t => t.name), TOOL_DEFINITIONS.map(t => t.name))
    const result = await commands[0].handler({ rawInput: 'inbox', signal: undefined, agent: { session: { header: { cwd: tmp } } } })
    assert.equal(result.kind, 'success')
    const feedback = await tools.find(t => t.name === 'lf_get_run_feedback').execute({ runId: 'run-f' }, { agent: { session: { header: { cwd: tmp } } } })
    assert.equal(feedback.status, 'failed')
    assert.equal(feedback.failedNodes[0].id, 'test')
    assert.ok(feedback.previewDownloadPath.endsWith('/preview/download'))
  })
})

function runProcess(args, { input, env } = {}) {
  return new Promise((resolve, reject) => {
    const child = spawn('node', args, { cwd: tmp, env: { ...process.env, ...env }, stdio: ['pipe', 'pipe', 'pipe'] })
    let stdout = ''
    let stderr = ''
    const timer = setTimeout(() => { child.kill('SIGKILL'); reject(new Error(`timeout\n${stdout}\n${stderr}`)) }, 20000)
    child.stdout.on('data', d => { stdout += d })
    child.stderr.on('data', d => { stderr += d })
    child.on('close', code => { clearTimeout(timer); resolve({ code, stdout, stderr }) })
    child.stdin.end(input ?? '')
  })
}

describe('standalone entry points', () => {
  test('CLI prints help (exit 0) and reports errors (exit 1)', async () => {
    const help = await runProcess([join(root, 'bin/lf-cs.mjs'), 'help'])
    assert.equal(help.code, 0)
    assert.match(help.stdout, /usage: \/lf/)
    const inbox = await runProcess([join(root, 'bin/lf-cs.mjs'), 'inbox'])
    assert.equal(inbox.code, 0, inbox.stderr)
    assert.match(inbox.stdout, /Open requirements \(1\)/)
    const bad = await runProcess([join(root, 'bin/lf-cs.mjs'), 'pick'])
    assert.equal(bad.code, 1)
    assert.match(bad.stderr, /usage: pick/)
    const quoted = await runProcess([join(root, 'bin/lf-cs.mjs'), 'create', 'Title with spaces'])
    assert.equal(quoted.code, 0, quoted.stderr)
    assert.equal(find('POST', '/api/issues').body.title, 'Title with spaces')
  })

  test('stdio MCP lists six tools and calls them', async () => {
    const lines = [
      { jsonrpc: '2.0', id: 1, method: 'initialize', params: { protocolVersion: '2024-11-05', capabilities: {}, clientInfo: { name: 't', version: '1' } } },
      { jsonrpc: '2.0', method: 'notifications/initialized' },
      { jsonrpc: '2.0', id: 2, method: 'tools/list' },
      { jsonrpc: '2.0', id: 3, method: 'tools/call', params: { name: 'lf_inbox', arguments: {} } },
      { jsonrpc: '2.0', id: 4, method: 'tools/call', params: { name: 'lf_get_run_feedback', arguments: { runId: 'run-f' } } },
      { jsonrpc: '2.0', id: 5, method: 'tools/call', params: { name: 'lf_read_issue', arguments: {} } },
      { jsonrpc: '2.0', id: 6, method: 'nope' },
    ].map(m => JSON.stringify(m)).join('\n') + '\n'
    const res = await runProcess([join(root, 'bin/lf-cs-mcp.mjs')], { input: lines })
    assert.equal(res.code, 0, res.stderr)
    const byId = Object.fromEntries(res.stdout.trim().split('\n').map(l => JSON.parse(l)).map(m => [m.id, m]))
    assert.equal(byId[1].result.serverInfo.name, 'loopforge-dsh-cs')
    assert.equal(byId[2].result.tools.length, 6)
    assert.ok(byId[2].result.tools.every(t => t.inputSchema.type === 'object'))
    assert.equal(JSON.parse(byId[3].result.content[0].text).waitingApprovals[0].runId, 'run-w')
    assert.equal(JSON.parse(byId[4].result.content[0].text).failedNodes[0].id, 'test')
    assert.equal(byId[5].result.isError, true)
    assert.equal(byId[6].error.code, -32601)
    assert.equal(byId[1].error, undefined)
  })
})

