import { resolve } from 'node:path'
import { HELP_TEXT, TOOL_DEFINITIONS, handleSlashCommand } from './src/handlers.mjs'

export const name = 'loopforge-cs'
export const inject = ['commands', 'tools']

function cwdOf(owner) {
  const agent = owner?.agent
  const session = agent?.session
  const service = agent?.ctx?.workingDirectory
    ?? agent?.ctx?.get?.('workingDirectory')
    ?? owner?.ctx?.workingDirectory
    ?? owner?.ctx?.get?.('workingDirectory')
  const candidate = typeof service?.get === 'function' && session
    ? service.get(session)
    : session?.header?.cwd
    ?? process.env.DSH_PROJECT_ROOT
    ?? process.cwd()
  return resolve(candidate)
}

export function apply(ctx) {
  ctx.commands.register({
    name: 'lf',
    description: 'Team LoopForge client: sync assets, pick requirements, verify branches, approve runs',
    input: { hint: HELP_TEXT.split('\n')[0] },
    handler: invocation => handleSlashCommand(invocation.rawInput ?? '', { cwd: cwdOf(invocation), signal: invocation.signal }),
  })
  for (const tool of TOOL_DEFINITIONS) {
    ctx.tools.register({
      name: tool.name,
      description: tool.description,
      parameters: tool.parameters,
      output: {
        schema: { type: 'object', additionalProperties: true },
        render: (_args, value) => [{ type: 'text', text: JSON.stringify(value) }],
      },
      execute: (args, exec) => tool.execute(args ?? {}, { cwd: cwdOf(exec), signal: exec?.signal }),
    })
  }
}
