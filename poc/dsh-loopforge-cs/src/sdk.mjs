import { mkdirSync, writeFileSync } from 'node:fs'
import { dirname, join, resolve, sep } from 'node:path'
import { normalizeRemote } from './git.mjs'

const SAFE_SEGMENT = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/u
const ARTIFACT_HINT = /review|report|summary|test|result|findings|审查|报告|总结/iu
const MAX_ARTIFACT_CHARS = 4000

export class LoopForgeError extends Error {
  constructor(message, status = 0, payload = undefined) {
    super(message)
    this.name = 'LoopForgeError'
    this.status = status
    this.payload = payload
  }
}

function encodePath(path) {
  return String(path).split('/').map(encodeURIComponent).join('/')
}

// Rejects anything that could escape the skill directory.
export function safeRelativePath(path) {
  const value = String(path ?? '').replace(/\\/gu, '/')
  if (!value || value.startsWith('/') || /^[A-Za-z]:/u.test(value)) {
    throw new LoopForgeError(`unsafe skill file path: ${JSON.stringify(path)}`)
  }
  const parts = value.split('/')
  if (parts.some(part => part === '..' || part === '' || part === '.')) {
    throw new LoopForgeError(`unsafe skill file path: ${JSON.stringify(path)}`)
  }
  return parts.join('/')
}

function truncate(text, limit) {
  const value = String(text ?? '')
  return value.length > limit ? `${value.slice(0, limit)}\n…(truncated)` : value
}

export class LoopForgeClient {
  constructor({ serverUrl, token = '', projectId = '', fetchImpl } = {}) {
    if (!serverUrl) throw new LoopForgeError('serverUrl is not configured; run: lf-cs login <url> <token> [projectId]')
    this.serverUrl = String(serverUrl).replace(/\/+$/u, '')
    this.token = token
    this.projectId = projectId
    this.fetch = fetchImpl ?? globalThis.fetch
  }

  async request(method, path, { query, body, accept, signal, raw = false } = {}) {
    const url = new URL(this.serverUrl + path)
    for (const [key, value] of Object.entries(query ?? {})) {
      if (value !== undefined && value !== null && value !== '') url.searchParams.set(key, String(value))
    }
    const headers = { Accept: accept ?? 'application/json' }
    if (this.token) headers.Authorization = `Bearer ${this.token}`
    const init = { method, headers, signal }
    if (body !== undefined) {
      headers['Content-Type'] = 'application/json'
      init.body = JSON.stringify(body)
    }
    let res
    try {
      res = await this.fetch(url, init)
    } catch (error) {
      if (signal?.aborted) throw error
      throw new LoopForgeError(`cannot reach ${this.serverUrl}: ${error.message}`)
    }
    const text = await res.text()
    const contentType = res.headers.get('content-type') ?? ''
    let payload = text
    if (!raw && contentType.includes('json') && text) {
      try { payload = JSON.parse(text) } catch { payload = text }
    }
    if (!res.ok) {
      const message = payload && typeof payload === 'object' && payload.error
        ? payload.error
        : (typeof payload === 'string' && payload ? payload.slice(0, 300) : `HTTP ${res.status}`)
      throw new LoopForgeError(`${method} ${path} failed (${res.status}): ${message}`, res.status, payload)
    }
    return payload
  }

  health() { return this.request('GET', '/api/health') }
  listProjects() { return this.request('GET', '/api/projects') }

  async listRepositories(projectId) {
    const repos = await this.request('GET', '/api/repositories')
    return Array.isArray(repos) ? repos.filter(r => !projectId || r.projectId === projectId) : []
  }

  async listWorkflows(projectId) {
    const all = await this.request('GET', '/api/workflows')
    if (!Array.isArray(all)) return []
    return all.filter(w => !projectId || w.projectId === projectId || w.generic === true)
  }

  async listRules(projectId) {
    const rules = await this.request('GET', '/api/rules', { query: { projectId } })
    return Array.isArray(rules) ? rules : []
  }

  async listSkills(projectId) {
    const skills = await this.request('GET', '/api/skills', { query: { projectId } })
    return Array.isArray(skills) ? skills : []
  }

  downloadSkillFile(skillId, filePath) {
    return this.request('GET', `/api/skills/${encodeURIComponent(skillId)}/files/${encodePath(safeRelativePath(filePath))}`, { accept: '*/*', raw: true })
  }

  async syncAssets(cwd, projectId, { targetRoot = '.dsh' } = {}) {
    const [rules, skills] = await Promise.all([this.listRules(projectId), this.listSkills(projectId)])
    const base = resolve(cwd, targetRoot)
    const sortedRules = [...rules].sort((a, b) => (b.priority ?? 0) - (a.priority ?? 0) || String(a.name).localeCompare(String(b.name)))
    const rulesPath = join(base, 'rules', 'loopforge-rules.md')
    const rulesDoc = ['# LoopForge team rules', '', `> Synced from ${this.serverUrl} (project: ${projectId || 'all'}). Do not edit; run \`/lf sync\`.`, '',
      ...sortedRules.flatMap(rule => [`## ${rule.name}`, '', String(rule.content ?? '').trim(), ''])].join('\n')
    mkdirSync(dirname(rulesPath), { recursive: true })
    writeFileSync(rulesPath, rulesDoc)
    let filesWritten = 1
    const skillsDir = join(base, 'skills')
    for (const skill of skills) {
      if (!SAFE_SEGMENT.test(String(skill.id ?? ''))) throw new LoopForgeError(`unsafe skill id: ${JSON.stringify(skill.id)}`)
      const dir = join(skillsDir, skill.id)
      const refs = Array.isArray(skill.fileRefs) ? skill.fileRefs : []
      if (refs.length > 0) {
        for (const ref of refs) {
          const rel = safeRelativePath(typeof ref === 'string' ? ref : ref?.path)
          const target = resolve(dir, rel)
          if (target !== dir && !target.startsWith(dir + sep)) throw new LoopForgeError(`unsafe skill file path: ${rel}`)
          const content = await this.downloadSkillFile(skill.id, rel)
          mkdirSync(dirname(target), { recursive: true })
          writeFileSync(target, content, typeof ref === 'object' && ref?.mode ? { mode: ref.mode & 0o777 } : undefined)
          filesWritten++
        }
      } else if (String(skill.content ?? '').trim()) {
        mkdirSync(dir, { recursive: true })
        writeFileSync(join(dir, 'SKILL.md'), skill.content)
        filesWritten++
      }
    }
    return { projectId, rulesCount: rules.length, skillsCount: skills.length, filesWritten, rulesPath, skillsDir }
  }

  async listIssues({ projectId, status, q, limit } = {}) {
    const res = await this.request('GET', '/api/issues', { query: { projectId, status, q, limit } })
    if (Array.isArray(res)) return res
    return Array.isArray(res?.items) ? res.items : []
  }

  getIssue(issueId) { return this.request('GET', `/api/issues/${encodeURIComponent(issueId)}`) }
  listIssueRuns(issueId) { return this.request('GET', `/api/issues/${encodeURIComponent(issueId)}/runs`) }

  createIssue({ projectId, title, description = '', kind = 'requirement', workflowId, repositoryId, baseBranch }) {
    const body = { projectId, title, description, kind, syncTarget: 'local' }
    if (workflowId) body.workflowId = workflowId
    if (repositoryId) body.repositoryId = repositoryId
    if (baseBranch) body.baseBranch = baseBranch
    return this.request('POST', '/api/issues', { body })
  }

  dispatchIssue(issueId, { workflowId, rerun = false, clarification } = {}) {
    const body = {}
    if (workflowId) body.workflowId = workflowId
    if (rerun) body.rerun = true
    if (clarification) body.clarification = clarification
    return this.request('POST', `/api/issues/${encodeURIComponent(issueId)}/dispatch`, { body })
  }

  async listRuns({ projectId, responsibleMe = false } = {}) {
    const runs = await this.request('GET', '/api/runs', { query: { projectId, responsible: responsibleMe ? 'me' : undefined } })
    return Array.isArray(runs) ? runs : []
  }

  startRun({ workflowId, input, projectId }) {
    return this.request('POST', '/api/runs', { body: { workflowId, input, projectId } })
  }

  getRun(runId) { return this.request('GET', `/api/runs/${encodeURIComponent(runId)}`) }

  waitRun(runId, timeoutSec = 20, signal) {
    const seconds = Math.max(0, Math.min(25, Math.trunc(Number(timeoutSec) || 0)))
    return this.request('GET', `/api/runs/${encodeURIComponent(runId)}/wait`, { query: { timeoutSec: seconds }, signal })
  }

  getRunLogs(runId, { nodeId, after, limit = 50 } = {}) {
    return this.request('GET', `/api/runs/${encodeURIComponent(runId)}/logs`, { query: { nodeId, after, limit } })
  }

  getRunArtifact(runId, artifactId) {
    return this.request('GET', `/api/runs/${encodeURIComponent(runId)}/artifacts/${encodeURIComponent(artifactId)}`, { accept: '*/*', raw: true })
  }

  findWaitingNodeId(run) {
    for (const [id, node] of Object.entries(run?.nodes ?? {})) {
      if (node?.status === 'waiting') return id
    }
    return ''
  }

  async resolveWaitingNode(runId, nodeId) {
    if (nodeId) return nodeId
    const run = await this.getRun(runId)
    const found = this.findWaitingNodeId(run)
    if (!found) throw new LoopForgeError(`run ${runId} has no node waiting for a decision (status: ${run?.status ?? 'unknown'})`)
    return found
  }

  async approveRun(runId, nodeId) {
    const node = await this.resolveWaitingNode(runId, nodeId)
    await this.request('POST', `/api/runs/${encodeURIComponent(runId)}/approve`, { body: { nodeId: node } })
    return { ok: true, runId, nodeId: node }
  }

  async rejectRun(runId, { nodeId, targetId, reason } = {}) {
    const node = await this.resolveWaitingNode(runId, nodeId)
    const body = { nodeId: node, reason: reason ?? '' }
    if (targetId) body.targetId = targetId
    await this.request('POST', `/api/runs/${encodeURIComponent(runId)}/reject`, { body })
    return { ok: true, runId, nodeId: node, targetId: targetId ?? '' }
  }

  async listScheduleJobs(projectId) {
    const jobs = await this.request('GET', '/api/schedule-jobs')
    return Array.isArray(jobs) ? jobs.filter(j => !projectId || !j.projectId || j.projectId === projectId) : []
  }

  runScheduleJob(jobId) { return this.request('POST', `/api/schedule-jobs/${encodeURIComponent(jobId)}/run`, { body: {} }) }

  async getInbox(projectId) {
    const [issues, runs] = await Promise.all([this.listIssues({ projectId }), this.listRuns({ projectId })])
    const open = new Set(['backlog', 'todo', 'in_progress', 'in_review', 'blocked'])
    return {
      projectId,
      waitingApprovals: runs.filter(r => r.status === 'waiting').map(r => ({ runId: r.id, workflowId: r.workflowId, issueId: r.executionContext?.issueId ?? '' })),
      runningRuns: runs.filter(r => r.status === 'running').map(r => ({ runId: r.id, workflowId: r.workflowId })),
      openIssues: issues.filter(i => open.has(i.status)).map(i => ({ id: i.id, number: i.number, title: i.title, status: i.status })),
    }
  }

  async getRunFeedback(runId) {
    const run = await this.getRun(runId)
    const nodes = Object.entries(run?.nodes ?? {})
    const waitingNodes = nodes.filter(([, n]) => n?.status === 'waiting').map(([id]) => id)
    const failedNodes = nodes.filter(([, n]) => n?.status === 'failed').map(([id, n]) => ({ id, error: truncate(n.error, 1000) }))
    const candidates = (run?.artifacts ?? []).filter(a => ARTIFACT_HINT.test(`${a.name ?? ''} ${a.path ?? ''}`)).slice(0, 3)
    const artifacts = []
    for (const art of candidates) {
      try {
        artifacts.push({ id: art.id, name: art.name, nodeId: art.nodeId, content: truncate(await this.getRunArtifact(runId, art.id), MAX_ARTIFACT_CHARS) })
      } catch (error) {
        artifacts.push({ id: art.id, name: art.name, nodeId: art.nodeId, error: error.message })
      }
    }
    const recentLogs = []
    for (const failed of failedNodes.slice(0, 2)) {
      try {
        const res = await this.getRunLogs(runId, { nodeId: failed.id, limit: 30 })
        for (const log of res?.logs ?? []) recentLogs.push({ nodeId: failed.id, stream: log.stream, body: log.body })
      } catch { /* logs are best effort */ }
    }
    return {
      runId, status: run?.status ?? '', issueId: run?.executionContext?.issueId ?? '',
      waitingNodes, failedNodes, artifacts, recentLogs,
      previewDownloadPath: `/api/runs/${encodeURIComponent(runId)}/preview/download`,
    }
  }

  // Picks the repository whose remote matches the local checkout, else the project default.
  async matchRepository(projectId, remoteUrl) {
    const repos = await this.listRepositories(projectId)
    const wanted = normalizeRemote(remoteUrl)
    if (wanted) {
      const hit = repos.find(r => [r.cloneUrl, r.webUrl].some(u => normalizeRemote(u) === wanted))
      if (hit) return hit
    }
    const projects = await this.listProjects()
    const project = Array.isArray(projects) ? projects.find(p => p.id === projectId) : undefined
    return repos.find(r => r.id === project?.defaultRepositoryId) ?? (repos.length === 1 ? repos[0] : undefined)
  }
}
