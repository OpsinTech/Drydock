import { chmodSync, existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { homedir } from 'node:os'
import { dirname, join } from 'node:path'

export function configPath() {
  return process.env.LOOPFORGE_CS_CONFIG || join(homedir(), '.loopforge-cs', 'config.json')
}

export function loadConfig() {
  const path = configPath()
  if (!existsSync(path)) return {}
  try {
    const parsed = JSON.parse(readFileSync(path, 'utf8'))
    return parsed && typeof parsed === 'object' ? parsed : {}
  } catch {
    return {}
  }
}

export function normalizeServerUrl(url) {
  const value = String(url ?? '').trim().replace(/\/+$/u, '')
  if (!value) return ''
  if (!/^https?:\/\//iu.test(value)) {
    throw new Error('serverUrl must start with http:// or https://')
  }
  return value
}

export function saveConfig(patch) {
  const path = configPath()
  const next = { ...loadConfig(), ...patch }
  if (next.serverUrl !== undefined) next.serverUrl = normalizeServerUrl(next.serverUrl)
  mkdirSync(dirname(path), { recursive: true, mode: 0o700 })
  writeFileSync(path, `${JSON.stringify(next, null, 2)}\n`, { mode: 0o600 })
  try { chmodSync(path, 0o600) } catch { /* best effort */ }
  return next
}

export function maskToken(token) {
  const value = String(token ?? '')
  if (!value) return '(none)'
  if (value.length <= 10) return '***'
  return `${value.slice(0, 8)}…${value.slice(-4)}`
}

// Environment variables win over the saved file so CI and containers can inject.
export function resolveConfig(overrides = {}) {
  const saved = loadConfig()
  const env = process.env
  const serverUrl = normalizeServerUrl(overrides.serverUrl ?? env.LOOPFORGE_URL ?? saved.serverUrl ?? '')
  return {
    serverUrl,
    token: String(overrides.token ?? env.LOOPFORGE_TOKEN ?? saved.token ?? '').trim(),
    projectId: String(overrides.projectId ?? env.LOOPFORGE_PROJECT_ID ?? saved.projectId ?? '').trim(),
    role: String(overrides.role ?? env.LOOPFORGE_ROLE ?? saved.role ?? '').trim(),
  }
}
