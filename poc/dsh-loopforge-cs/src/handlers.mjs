import { maskToken, resolveConfig, saveConfig, configPath } from './config.mjs'
import { detectGitContext } from './git.mjs'
import { LoopForgeClient, LoopForgeError } from './sdk.mjs'

const BOOLEAN_FLAGS = new Set(['rerun'])

export const HELP_TEXT = [
  'LoopForge C/S client — usage: /lf <command>',
  '  login <url> <token> [projectId]   save server + personal token (afp_...)',
  '  status                            show config, server health and git state',
  '  sync [projectId]                  pull team rules/skills into ./.dsh',
  '  inbox [projectId]                 open requirements, running runs, approvals waiting',
  '  pick <issueId>                    show a requirement with clarification and runs',
  '  create <title> [--desc t] [--workflow id] [--repo id] [--branch b] [--project id]',
  '  verify [issueId] [--workflow id] [--repo id] [--branch b] [--rerun] [--title t]',
  '                                    run the team LOOP (review/test/preview) on a pushed branch',
  '  watch <runId> [--timeout sec]     wait for a run to finish or need a decision',
  '  feedback <runId>                  review findings, failed nodes and logs of a run',
  '  approve <runId> [nodeId]          approve the waiting node',
  '  reject <runId> <reason> [--node id] [--target id]   send work back',
  '  inspect [jobId]                   list scheduled jobs, or trigger one',
].join('\n')

export function tokenize(input) {
  if (Array.isArray(input)) return input.map(String)
  const tokens = []
  const re = /"((?:[^"\\]|\\.)*)"|'((?:[^'\\]|\\.)*)'|(\S+)/gu
  for (const match of String(input ?? '').matchAll(re)) {
    tokens.push(match[1] !== undefined ? match[1].replace(/\\(.)/gu, '$1') : match[2] !== undefined ? match[2].replace(/\\(.)/gu, '$1') : match[3])
  }
  return tokens
}

export function parseCommandArgs(input) {
  const tokens = tokenize(input)
  const positional = []
  const flags = {}
  for (let i = 0; i < tokens.length; i++) {
    const token = tokens[i]
    if (token.startsWith('--') && token.length > 2) {
      const name = token.slice(2)
      const next = tokens[i + 1]
      if (BOOLEAN_FLAGS.has(name) || next === undefined || next.startsWith('--')) flags[name] = true
      else { flags[name] = next; i++ }
    } else positional.push(token)
  }
  return { positional, flags }
}

function defaultClientFactory() {
  const cfg = resolveConfig()
  return { client: new LoopForgeClient(cfg), cfg }
}

function build(clientFactory) {
  const made = (clientFactory ?? defaultClientFactory)()
  return made.client ? made : { client: made, cfg: resolveConfig() }
}

function requireProject(cfg, explicit) {
  const id = String(explicit || cfg.projectId || '').trim()
  if (!id) throw new LoopForgeError('no project selected: pass a project id or run `login <url> <token> <projectId>`')
  return id
}

function slimIssue(issue) {
  return {
    id: issue.id, number: issue.number, title: issue.title, description: issue.description, status: issue.status,
    repositoryId: issue.repositoryId, baseBranch: issue.baseBranch, repositoryBranches: issue.repositoryBranches,
    workflowId: issue.workflowId, clarification: issue.clarification?.summary ?? '', clarificationStatus: issue.clarification?.status ?? '',
    deliveryState: issue.deliveryState, deliveryMrUrl: issue.deliveryMrUrl,
  }
}

// ---- shared operations (used by slash commands, DSH tools and MCP tools) ----

export async function opInbox({ client, cfg }, args = {}) {
  return client.getInbox(requireProject(cfg, args.projectId))
}

export async function opSync({ client, cfg }, args = {}, { cwd }) {
  return client.syncAssets(cwd, requireProject(cfg, args.projectId))
}

export async function opReadIssue({ client }, args) {
  if (!args?.issueId) throw new LoopForgeError('issueId is required')
  const [detail, runs] = await Promise.all([client.getIssue(args.issueId), client.listIssueRuns(args.issueId).catch(() => [])])
  return {
    issue: slimIssue(detail.issue ?? detail),
    comments: (detail.comments ?? []).slice(-10).map(c => ({ author: c.authorId ?? c.authorType, body: c.body })),
    runs: (Array.isArray(runs) ? runs : []).slice(0, 5).map(r => ({ id: r.id, status: r.status, workflowId: r.workflowId })),
  }
}

export async function opCreateIssue({ client, cfg }, args) {
  if (!args?.title) throw new LoopForgeError('title is required')
  const issue = await client.createIssue({
    projectId: requireProject(cfg, args.projectId), title: args.title, description: args.description ?? '',
    workflowId: args.workflowId, repositoryId: args.repositoryId, baseBranch: args.baseBranch,
  })
  return { issue: slimIssue(issue) }
}

export async function opTriggerVerify({ client, cfg }, args = {}, { cwd }) {
  const warnings = []
  let issueId = args.issueId
  let issue
  if (!issueId) {
    const projectId = requireProject(cfg, args.projectId)
    const git = detectGitContext(cwd)
    const branch = args.branch || git.branch
    if (!branch) throw new LoopForgeError('cannot determine the branch (detached HEAD or not a git repo); pass --branch <name>')
    if (git.isGitRepo && git.dirty) warnings.push('working tree has uncommitted changes; the server only sees what you pushed to the remote branch')
    let repositoryId = args.repositoryId
    if (!repositoryId) {
      const repo = await client.matchRepository(projectId, git.remoteUrl)
      if (!repo) throw new LoopForgeError('no LoopForge repository matches this checkout; pass --repo <repositoryId>')
      repositoryId = repo.id
    }
    issue = await client.createIssue({
      projectId, title: args.title || `Verify branch ${branch}`, description: `Automated verification of branch \`${branch}\` requested from the DSH client.`,
      kind: 'issue', workflowId: args.workflowId, repositoryId, baseBranch: branch,
    })
    issueId = issue.id
  }
  const task = await client.dispatchIssue(issueId, { workflowId: args.workflowId, rerun: Boolean(args.rerun) })
  return { issueId, runId: task.runId, taskId: task.id, status: task.status, workflowId: task.workflowId, warnings }
}

export async function opRunFeedback({ client }, args) {
  if (!args?.runId) throw new LoopForgeError('runId is required')
  return client.getRunFeedback(args.runId)
}

// ---- tool catalogue ----

const obj = (properties, required = []) => ({ type: 'object', properties, required, additionalProperties: false })
const str = description => ({ type: 'string', description })

export const TOOL_DEFINITIONS = [
  {
    name: 'lf_inbox',
    description: 'List the team LoopForge inbox: open requirements, running runs and runs waiting for a human decision. Read-only.',
    parameters: obj({ projectId: str('Project id; defaults to the logged-in project') }),
    execute: (args, ctx) => withClient(ctx, c => opInbox(c, args)),
  },
  {
    name: 'lf_sync_assets',
    description: 'Download the team rules and skills from LoopForge into ./.dsh/rules and ./.dsh/skills of the current project.',
    parameters: obj({ projectId: str('Project id; defaults to the logged-in project') }),
    execute: (args, ctx) => withClient(ctx, c => opSync(c, args, ctx)),
  },
  {
    name: 'lf_read_issue',
    description: 'Read one LoopForge requirement with its clarification conclusion, comments and recent runs. Read-only.',
    parameters: obj({ issueId: str('Requirement id') }, ['issueId']),
    execute: (args, ctx) => withClient(ctx, c => opReadIssue(c, args)),
  },
  {
    name: 'lf_create_issue',
    description: 'Create a platform-local requirement in LoopForge (for example a PRD from a product manager).',
    parameters: obj({
      title: str('Requirement title'), description: str('Markdown description or PRD'), projectId: str('Project id'),
      workflowId: str('LOOP id to bind'), repositoryId: str('Repository id'), baseBranch: str('Existing work branch to continue'),
    }, ['title']),
    execute: (args, ctx) => withClient(ctx, c => opCreateIssue(c, args)),
  },
  {
    name: 'lf_trigger_verify',
    description: 'Start the team LOOP (independent review, tests, preview) for a branch that is already pushed. Returns a runId; poll it with lf_get_run_feedback.',
    parameters: obj({
      issueId: str('Existing requirement to dispatch; omit to create one from the current git branch'),
      branch: str('Branch to verify; defaults to the current git branch'), repositoryId: str('Repository id; auto-matched by git remote'),
      workflowId: str('LOOP id; defaults to the project/issue binding'), rerun: { type: 'boolean', description: 'Rerun an already executed issue' },
      projectId: str('Project id'),
    }),
    execute: (args, ctx) => withClient(ctx, c => opTriggerVerify(c, args, ctx)),
  },
  {
    name: 'lf_get_run_feedback',
    description: 'Fetch review findings, failed nodes, nodes waiting for approval and recent failure logs of a LoopForge run so they can be fixed locally.',
    parameters: obj({ runId: str('Run id') }, ['runId']),
    execute: (args, ctx) => withClient(ctx, c => opRunFeedback(c, args)),
  },
]

async function withClient(ctx, fn) {
  return fn(build(ctx?.clientFactory))
}

// ---- slash commands ----

function line(...parts) { return parts.filter(Boolean).join('\n') }

export async function handleSlashCommand(input, { cwd = process.cwd(), signal, clientFactory } = {}) {
  const { positional, flags } = parseCommandArgs(input)
  const [command = 'help', ...rest] = positional
  const ctx = { cwd, signal, clientFactory }
  try {
    return { kind: 'success', text: await dispatch(command, rest, flags, ctx) }
  } catch (error) {
    return { kind: 'error', text: error?.message ?? String(error) }
  }
}

async function dispatch(command, rest, flags, ctx) {
  switch (command) {
    case 'help': return HELP_TEXT
    case 'login': return login(rest, ctx)
    case 'status': return status(ctx)
    case 'sync': {
      const res = await withClient(ctx, c => opSync(c, { projectId: rest[0] }, ctx))
      return `Synced ${res.rulesCount} rule(s) and ${res.skillsCount} skill(s) for project ${res.projectId}\nrules:  ${res.rulesPath}\nskills: ${res.skillsDir}\nfiles written: ${res.filesWritten}`
    }
    case 'inbox': return renderInbox(await withClient(ctx, c => opInbox(c, { projectId: rest[0] })))
    case 'pick': {
      if (!rest[0]) throw new LoopForgeError('usage: pick <issueId>')
      return renderIssue(await withClient(ctx, c => opReadIssue(c, { issueId: rest[0] })))
    }
    case 'create': {
      if (!rest[0]) throw new LoopForgeError('usage: create <title> [--desc text] [--workflow id] [--repo id] [--branch b] [--project id]')
      const res = await withClient(ctx, c => opCreateIssue(c, {
        title: rest.join(' '), description: flags.desc, workflowId: flags.workflow, repositoryId: flags.repo, baseBranch: flags.branch, projectId: flags.project,
      }))
      return `Created requirement ${res.issue.id} (#${res.issue.number ?? '-'}): ${res.issue.title}`
    }
    case 'verify': {
      const res = await withClient(ctx, c => opTriggerVerify(c, {
        issueId: rest[0], workflowId: flags.workflow, repositoryId: flags.repo, branch: flags.branch, rerun: flags.rerun, title: flags.title,
      }, ctx))
      return line(`Started run ${res.runId} (issue ${res.issueId}, LOOP ${res.workflowId || 'default'}).`, ...res.warnings.map(w => `warning: ${w}`), `Next: /lf watch ${res.runId}`)
    }
    case 'watch': return watch(rest[0], flags, ctx)
    case 'feedback': {
      if (!rest[0]) throw new LoopForgeError('usage: feedback <runId>')
      return renderFeedback(await withClient(ctx, c => opRunFeedback(c, { runId: rest[0] })))
    }
    case 'approve': {
      if (!rest[0]) throw new LoopForgeError('usage: approve <runId> [nodeId]')
      const res = await withClient(ctx, ({ client }) => client.approveRun(rest[0], rest[1]))
      return `Approved node ${res.nodeId} of run ${res.runId}.`
    }
    case 'reject': {
      if (!rest[0] || !rest[1]) throw new LoopForgeError('usage: reject <runId> <reason> [--node id] [--target id]')
      const res = await withClient(ctx, ({ client }) => client.rejectRun(rest[0], { nodeId: flags.node, targetId: flags.target, reason: rest.slice(1).join(' ') }))
      return `Sent node ${res.nodeId} of run ${res.runId} back${res.targetId ? ` to ${res.targetId}` : ''}.`
    }
    case 'inspect': return inspect(rest[0], ctx)
    default: throw new LoopForgeError(`unknown command "${command}"\n${HELP_TEXT}`)
  }
}

async function login(rest, ctx) {
  const [url, token, projectId] = rest
  if (!url || !token) throw new LoopForgeError('usage: login <url> <token> [projectId]')
  const client = new LoopForgeClient({ serverUrl: url, token })
  await client.health()
  const projects = await client.listProjects()
  const list = Array.isArray(projects) ? projects : []
  let chosen = projectId
  if (chosen && !list.some(p => p.id === chosen)) throw new LoopForgeError(`project "${chosen}" is not visible to this token; available: ${list.map(p => p.id).join(', ') || '(none)'}`)
  if (!chosen && list.length === 1) chosen = list[0].id
  saveConfig({ serverUrl: url, token, projectId: chosen ?? '' })
  return line(`Logged in to ${url} as token ${maskToken(token)}.`, chosen ? `Project: ${chosen}` : `Projects: ${list.map(p => p.id).join(', ') || '(none)'} — pass one as the third argument.`, `Config: ${configPath()}`)
}

async function status(ctx) {
  const cfg = resolveConfig()
  const git = detectGitContext(ctx.cwd)
  const lines = [`server:  ${cfg.serverUrl || '(not set)'}`, `token:   ${maskToken(cfg.token)}`, `project: ${cfg.projectId || '(not set)'}`, `config:  ${configPath()}`]
  if (cfg.serverUrl) {
    try {
      const { client } = build(ctx.clientFactory)
      const health = await client.health()
      lines.push(`health:  ${health?.status ?? 'ok'}`)
    } catch (error) { lines.push(`health:  FAILED — ${error.message}`) }
  }
  lines.push(git.isGitRepo ? `git:     ${git.branch || '(detached)'}${git.dirty ? ' (dirty)' : ''} ${git.remoteUrl}` : 'git:     not a git repository')
  return lines.join('\n')
}

async function watch(runId, flags, ctx) {
  if (!runId) throw new LoopForgeError('usage: watch <runId> [--timeout sec]')
  const total = Math.max(1, Number(flags.timeout) || 20)
  const deadline = Date.now() + total * 1000
  const { client } = build(ctx.clientFactory)
  let res
  do {
    res = await client.waitRun(runId, Math.min(25, Math.ceil((deadline - Date.now()) / 1000)), ctx.signal)
  } while (!res.terminal && res.status !== 'waiting' && res.status !== 'paused' && Date.now() < deadline)
  const hint = res.terminal ? `Finished. Next: /lf feedback ${runId}` : res.status === 'waiting' ? `Waiting for a decision. Next: /lf approve ${runId} or /lf reject ${runId} <reason>` : 'Still running; run /lf watch again.'
  return `Run ${runId}: ${res.status}${res.timedOut ? ' (wait timed out)' : ''}\n${hint}`
}

async function inspect(jobId, ctx) {
  const { client, cfg } = build(ctx.clientFactory)
  if (jobId) {
    const res = await client.runScheduleJob(jobId)
    return `Triggered scheduled job ${jobId}.\n${JSON.stringify(res)}`
  }
  const jobs = await client.listScheduleJobs(cfg.projectId)
  if (!jobs.length) return 'No scheduled jobs.'
  return jobs.map(j => `- ${j.id}  ${j.name ?? ''}  ${j.cron ?? j.schedule ?? ''}  ${j.enabled === false ? 'disabled' : 'enabled'}`).join('\n')
}

function renderInbox(inbox) {
  const section = (title, items, fmt) => `${title} (${items.length})${items.length ? '\n' + items.map(fmt).join('\n') : ''}`
  return [
    `Project ${inbox.projectId}`,
    section('Waiting for your decision', inbox.waitingApprovals, a => `  - run ${a.runId}  ${a.workflowId}  issue ${a.issueId || '-'}`),
    section('Running', inbox.runningRuns, r => `  - run ${r.runId}  ${r.workflowId}`),
    section('Open requirements', inbox.openIssues, i => `  - ${i.id}  #${i.number ?? '-'}  [${i.status}]  ${i.title}`),
  ].join('\n')
}

function renderIssue({ issue, comments, runs }) {
  return [
    `${issue.id} #${issue.number ?? '-'} [${issue.status}] ${issue.title}`,
    issue.repositoryId ? `repository: ${issue.repositoryId}  branch: ${issue.baseBranch || '(new work branch)'}` : '',
    issue.clarification ? `\nClarification (${issue.clarificationStatus}):\n${issue.clarification}` : '',
    issue.description ? `\nDescription:\n${issue.description}` : '',
    comments.length ? `\nComments:\n${comments.map(c => `- ${c.author}: ${c.body}`).join('\n')}` : '',
    runs.length ? `\nRuns:\n${runs.map(r => `- ${r.id} ${r.status} ${r.workflowId}`).join('\n')}` : '',
  ].filter(Boolean).join('\n')
}

function renderFeedback(f) {
  return [
    `Run ${f.runId}: ${f.status}${f.issueId ? ` (issue ${f.issueId})` : ''}`,
    f.waitingNodes.length ? `Waiting nodes: ${f.waitingNodes.join(', ')}` : '',
    ...f.failedNodes.map(n => `Failed node ${n.id}: ${n.error}`),
    ...f.artifacts.map(a => `\n--- ${a.name} (${a.nodeId}) ---\n${a.content ?? a.error}`),
    f.recentLogs.length ? `\nRecent failure logs:\n${f.recentLogs.map(l => `[${l.nodeId}] ${l.body}`).join('\n')}` : '',
  ].filter(Boolean).join('\n')
}
