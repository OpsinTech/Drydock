import { execFileSync } from 'node:child_process'

function git(cwd, args) {
  return execFileSync('git', args, { cwd, encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'] }).trim()
}

export function detectGitContext(cwd) {
  const empty = { isGitRepo: false, branch: '', remoteUrl: '', dirty: false }
  let branch
  try {
    branch = git(cwd, ['rev-parse', '--abbrev-ref', 'HEAD'])
  } catch {
    return empty
  }
  let remoteUrl = ''
  let dirty = false
  try { remoteUrl = git(cwd, ['remote', 'get-url', 'origin']) } catch { /* no origin */ }
  try { dirty = git(cwd, ['status', '--porcelain']) !== '' } catch { /* ignore */ }
  return { isGitRepo: true, branch: branch === 'HEAD' ? '' : branch, remoteUrl, dirty }
}

// Normalizes ssh/https remotes so "git@host:org/repo.git" and
// "https://host/org/repo" compare equal.
export function normalizeRemote(url) {
  let value = String(url ?? '').trim().toLowerCase()
  if (!value) return ''
  value = value.replace(/^git@([^:]+):/u, '$1/').replace(/^[a-z+]+:\/\//u, '')
  value = value.replace(/^[^@/]+@/u, '').replace(/\.git$/u, '').replace(/\/+$/u, '')
  return value
}
