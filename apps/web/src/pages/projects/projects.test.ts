import { describe, expect, it } from 'vitest'
import JSZip from 'jszip'
import type { ProjectsOutput, ProjectsTask } from '@memohai/sdk'
import { applyProposal, assignComputer, canAssign, freshPlan, readyComputers, validOutputName } from './plan'
import { bundle, currentOutputs, fileIssue, fileSetKey, hasFile, recordCollection, replyFile, replyKey, supportsNodeTests, type ReviewMark } from './delivery'

const t = (key: string) => key
const bots = ['one', 'two', 'three'].map(id => ({ id, is_active: true, status: 'ready', current_user_permissions: ['manage'] }))

describe('parallel assignment editor', () => {
  it('offers only active workspaces with all required permissions', () => {
    const computers = readyComputers([
      ...bots,
      { ...bots[0], id: 'inactive', is_active: false },
      { ...bots[0], id: 'creating', status: 'creating' },
      { ...bots[0], id: 'read-only', current_user_permissions: ['chat', 'workspace_read'] },
      { ...bots[0], id: 'writer', current_user_permissions: ['chat', 'workspace_write', 'workspace_exec'] },
    ])
    expect(computers.map(b => b.id)).toEqual(['one', 'two', 'three', 'writer'])
  })

  it('uses a self-contained page with two machines and splits CSS with three', () => {
    const two = freshPlan('web', bots.slice(0, 2), t)
    const three = freshPlan('web', bots, t)
    expect(two.tasks.map(task => task.filename)).toEqual(['index.html', 'app.js'])
    expect(two.tasks[0]?.instruction).toContain('.page.')
    expect(three.tasks.map(task => task.filename)).toEqual(['index.html', 'app.js', 'style.css'])
    expect(three.tasks[0]?.instruction).toContain('.markup.')
    expect(canAssign(three.tasks, bots)).toBe(true)
    expect(canAssign(three.tasks, bots.slice(1))).toBe(false)
    expect(canAssign([two.tasks[0]!, two.tasks[0]!], bots)).toBe(false)
    expect(two.request_id).not.toBe(three.request_id)
  })

  it('keeps the right agent when swapping two occupied machines', () => {
    const { tasks } = freshPlan('module', bots, t)
    const first = { ...tasks[0]!, bot_agent_id: 'code' }
    tasks[0] = first
    tasks[1]!.bot_agent_id = 'test'
    assignComputer(tasks, 0, { ...first, bot_id: 'two', bot_agent_id: 'test' })
    expect(tasks.map(task => [task.bot_id, task.bot_agent_id])).toEqual([['two', 'test'], ['one', 'code'], ['three', undefined]])
    expect(tasks.map(task => task.filename)).toEqual(['index.mjs', 'index.test.mjs', 'README.md'])
    expect(canAssign(tasks, bots)).toBe(true)
  })

  it('does not guess a repository or base commit for a patch set', () => {
    const plan = freshPlan('patch', bots, t)
    expect(plan.goal).toBe('')
    expect(plan.tasks.map(item => item.filename)).toEqual(['01-source.patch', '02-tests.patch', '03-docs.patch'])
    expect(plan.tasks.every(item => item.instruction.includes('patch.check'))).toBe(true)
  })

  it('never takes agent or machine choices from a generated proposal', () => {
    const original = freshPlan('custom', bots, t)
    const proposed = original.tasks.map(item => ({ ...item, title: 'AI', bot_id: 'changed', bot_agent_id: 'unapproved' }))
    const result = applyProposal(original.tasks, { title: 'Suggested', tasks: proposed })
    expect(result[0]).toMatchObject({ bot_id: 'one', title: 'AI' })
    expect(result[0]?.bot_agent_id).toBeUndefined()
    expect(original.tasks[0]?.title).not.toBe('AI')
  })

  it('prevents path traversal and filenames that collide on extraction', () => {
    for (const path of ['.', '..', '.env', '/a', '../a', 'a/b', 'a\\b', 'a.', 'aux', 'LPT1.log', 'a'.repeat(81)]) {
      expect(validOutputName(path), path).toBe(false)
    }
    const { tasks } = freshPlan('module', bots, t)
    tasks[1]!.filename = 'INDEX.MJS'
    expect(canAssign(tasks, bots)).toBe(false)
  })
})

describe('file review', () => {
  const file: ProjectsOutput = { filename: 'a.js', content: 'source\n', run_id: 'first', size: 7, sha256: 'hash' }
  const task: ProjectsTask = { title: 'A', instruction: 'Write', filename: 'a.js', path: '/data/projects/p/a.js', state: 'completed', stopping: false, run_id: 'first' }

  it('discards old snapshots when a task restarts, is revoked, or cannot be read', () => {
    expect(currentOutputs([task], [file])).toEqual([file])
    expect(currentOutputs([{ ...task, run_id: 'other' }], [file])).toEqual([])
    expect(currentOutputs([{ ...task, state: 'running' }], [file])).toEqual([])
    expect(currentOutputs([{ ...task, state: 'unavailable' }], [file])).toEqual([])
    expect(hasFile({ ...file, error_code: 'workspace.unreachable' })).toBe(false)
    expect(hasFile({ ...file, filename: '../escape' })).toBe(false)
  })

  it('packages only the reviewed bytes including exact UTF-8 and line endings', async () => {
    const content = 'const label = "时间"\r\n'
    const files = [file, { ...file, filename: 'b.js', content }].filter(hasFile)
    const blob = await bundle(files)
    const bytes = await new Promise<ArrayBuffer>((resolve, reject) => {
      const reader = new FileReader()
      reader.onload = () => resolve(reader.result as ArrayBuffer)
      reader.onerror = () => reject(reader.error)
      reader.readAsArrayBuffer(blob)
    })
    const zip = await JSZip.loadAsync(bytes)
    expect(Object.keys(zip.files)).toEqual(['a.js', 'b.js'])
    expect(await zip.file('b.js')!.async('string')).toBe(content)
  })
})

describe('project delivery checks', () => {
  it('only allows opt-in tests for a complete Node module layout', () => {
    const code = { filename: 'index.mjs' }
    const tests = { filename: 'index.test.mjs' }
    const docs = { filename: 'README.md' }
    expect(supportsNodeTests([code, tests])).toBe(true)
    expect(supportsNodeTests([docs, tests, code])).toBe(true)
    expect(supportsNodeTests([docs, tests, code, { filename: 'parse.mjs' }, { filename: 'example.txt' }])).toBe(true)
    for (const files of [[code], [docs, tests], [code, tests, tests], [code, tests, { filename: 'package.json' }]]) {
      expect(supportsNodeTests(files)).toBe(false)
    }
  })

  it('distinguishes missing files from connection and validation errors', () => {
    const item = { filename: 'index.mjs', run_id: 'first', size: 0 }
    expect(fileIssue(undefined)).toBe('')
    expect(fileIssue({ ...item, error_code: 'workspace_file.not_found' })).toBe('missingFile')
    expect(fileIssue({ ...item, error_code: 'project.output_invalid' })).toBe('fileBlocked')
    expect(fileIssue({ ...item, error_code: 'workspace.unreachable' })).toBe('fileBlocked')
  })
})

it('marks unchanged bytes on a new run without treating repeated reads as revisions', () => {
  const marks = new Map<string, ReviewMark>()
  const original = { filename: 'out.md', run_id: 'initial', content: 'ok', sha256: 'sha', size: 2 }
  recordCollection(marks, [original])
  recordCollection(marks, [original])
  expect(marks.get('out.md')?.unchanged).toBe(false)
  const retry = { ...original, run_id: 'retry' }
  expect(fileSetKey([original])).not.toBe(fileSetKey([retry]))
  recordCollection(marks, [retry])
  recordCollection(marks, [retry])
  expect(marks.get('out.md')?.unchanged).toBe(true)
  recordCollection(marks, [{ ...retry, error_code: 'missing' }])
  expect(marks.get('out.md')?.hash).toBe('sha')
  recordCollection(marks, [{ ...retry, content: 'updated', size: 7, sha256: 'different' }])
  expect(marks.get('out.md')?.unchanged).toBe(false)
})

it('keeps a chat block separate until approval for this exact run and content', () => {
  const task = { filename: 'index.mjs', run_id: 'latest', state: 'completed' } as ProjectsTask
  const missing = {
    filename: task.filename, run_id: 'latest', error_code: 'workspace_file.not_found', size: 0,
    reply: { content: 'source', size: 6, sha256: 'digest' },
  }
  const suggestion = replyFile(missing)!
  const approved = new Set([replyKey(suggestion)])
  expect(currentOutputs([task], [missing]).filter(hasFile)).toHaveLength(0)
  expect(currentOutputs([task], [missing], approved).filter(hasFile)).toEqual([suggestion])
  expect(replyFile({ ...missing, error_code: 'project.output_invalid' })).toBeUndefined()
  const edited = { ...missing, reply: { ...missing.reply, sha256: 'different' } }
  expect(currentOutputs([task], [edited], approved).filter(hasFile)).toHaveLength(0)
  expect(currentOutputs([{ ...task, run_id: 'next' }], [{ ...missing, run_id: 'next' }], approved).filter(hasFile)).toHaveLength(0)
  expect(fileSetKey([suggestion])).not.toBe(fileSetKey([{ ...suggestion, reply: undefined }]))
  expect(missing.size).toBe(0)
})
