import type { ToolCallBlock } from '@memohai/core/chat-engine'
import type { Messages } from '@/infra/i18n'
import type { CodeLineKind } from '@/shared/markdown'

export interface ToolView {
  readonly title: string
  readonly path: string
  readonly applied: boolean
  readonly input: string
  readonly language: string
  readonly lineKinds?: readonly CodeLineKind[]
  readonly output: string
  readonly added: number
  readonly removed: number
}

type Fields = Readonly<Record<string, unknown>>

// Models write the arguments, so even documented fields can have another type.
function fields(value: unknown): Fields {
  return value && typeof value === 'object' ? value as Fields : {}
}

function text(value: unknown): string {
  return typeof value === 'string' ? value : ''
}

// A read can split a UTF-8 character. The server then encodes the whole stream as Base64.
function streamText(value: unknown, encoding: unknown): string {
  const raw = text(value)
  if (encoding !== 'base64') return raw
  return new TextDecoder().decode(Uint8Array.from(atob(raw), (char) => char.charCodeAt(0)))
}

const PREFIX_KINDS: Readonly<Record<string, CodeLineKind>> = { '+': 'add', '-': 'remove', '@': 'gap' }

function baseName(path: string): string {
  return path.split('/').at(-1) ?? path
}

// Results list changes in patch order without paths, and count only confirmed edits.
function patchViews(patch: string, changes: unknown, output: string): ToolView[] {
  const sections = patch.split(/^\*\*\* (?:Add|Update|Delete) File: /m).slice(1)
  return sections.map((section, index) => {
    const [header = '', ...body] = section.trimEnd().split('\n')
    const path = header.trim()
    const movedTo = /^\*\*\* Move to: (.*)$/m.exec(section)?.[1]?.trim() ?? path
    const lines = body.filter((line) => !line.startsWith('*** '))
    if (lines[0]?.startsWith('@@')) lines.shift()
    const kinds = lines.map((line) => PREFIX_KINDS[line.charAt(0)] ?? 'context')
    const change = fields(Array.isArray(changes) ? changes[index] : undefined)
    return {
      title: [...new Set([baseName(path), baseName(movedTo)])].join(' → '),
      path: movedTo,
      applied: change.status === 'applied',
      input: lines.map((line, row) => kinds[row] === 'gap' ? '' : line.slice(1)).join('\n'),
      language: movedTo.split(/[./]/).at(-1) ?? '',
      // A new file has nothing to compare against, so coloring every line adds no information.
      lineKinds: kinds.every((kind) => kind === 'add') ? kinds.map(() => 'context') : kinds,
      // The result describes the whole patch, so show its message once.
      output: index === sections.length - 1 ? output : '',
      added: Number(change.added ?? 0),
      removed: Number(change.removed ?? 0),
    }
  })
}

/** Returns one view per changed file, or a single view for every other tool. */
export function toolViews(block: ToolCallBlock): readonly ToolView[] {
  const input = fields(block.input)
  const result = fields(block.result)
  const output = [
    streamText(result.stdout, result.stdout_encoding),
    streamText(result.stderr, result.stderr_encoding),
    text(result.command),
    text(block.result),
    text(result.error),
  ].map((part) => part.trimEnd()).filter(Boolean).join('\n')
  const files = patchViews(text(input.patch), result.changes, output)
  if (files.length > 0) return files
  const interpreter = text(input.executor) || text(input.interpreter) || text(input.shell) || 'bash'
  return [{
    title: block.title || block.name,
    path: '',
    applied: false,
    input: text(input.script) || text(input.data),
    language: interpreter === 'node' ? 'javascript' : interpreter,
    output,
    added: 0,
    removed: 0,
  }]
}

export function summarizeTools(blocks: readonly ToolCallBlock[], m: Messages): string {
  const commands = blocks.filter((block) => block.name === 'spawn_script').length
  const files = new Set(blocks.flatMap(toolViews).filter((view) => view.applied).map((view) => view.path)).size
  return [
    commands > 0 && m.chat_process_commands({ count: commands }),
    files > 0 && m.chat_process_files({ count: files }),
  ].filter(Boolean).join(m.chat_process_fragmentSeparator()) || m.chat_process_steps({ count: blocks.length })
}
