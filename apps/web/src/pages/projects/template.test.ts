import { describe, expect, it, vi } from 'vitest'
import { readTemplate, templateDraft, toTemplate } from './template'
import { freshPlan } from './plan'

const computers = ['alpha', 'beta', 'gamma'].map(id => ({ id }))
const source = freshPlan('module', computers, key => key)
const portable = toTemplate(source)
const file = (value: unknown) => ({ size: 1024, text: async () => JSON.stringify(value) })

describe('portable project templates', () => {
  it('round trips only the brief and rebinds the receiving computers with a fresh identity', async () => {
    const original = { ...source, team_id: 'private', tasks: source.tasks.map(task => ({
      ...task, bot_agent_id: 'private', session_id: 'private', run_id: 'private', path: 'private', content: 'private',
    })) }
    const saved = toTemplate(original)
    expect(JSON.stringify(saved)).not.toContain('private')
    expect(JSON.stringify(saved)).not.toContain('alpha')
    const brief = await readTemplate(file(saved))
    const next = templateDraft(brief, [{ id: 'other' }])
    expect(next.request_id).not.toBe(source.request_id)
    expect(next.tasks.map(task => task.bot_id)).toEqual(['other', '', ''])
    expect(toTemplate(next)).toEqual(saved)
    next.tasks[0]!.instruction = 'new'
    expect(brief.tasks[0]?.instruction).not.toBe('new')
  })

  it('refuses extra bindings, execution flags, invalid names and ambiguous plans', async () => {
    const a = portable.tasks[0]!
    for (const bad of [
      null, [], {}, { ...portable, format: 'other' }, { ...portable, title: ' ' },
      { ...portable, goal: 'x'.repeat(8001) }, { ...portable, goal: 'x\0' },
      { ...portable, run_node_tests: true }, { ...portable, request_id: 'reuse' },
      { ...portable, tasks: [a] }, { ...portable, tasks: [...portable.tasks, ...portable.tasks, a] },
      ...[{ bot_id: 'x' }, { bot_agent_id: 'x' }, { filename: '../a' }, { filename: 'index.MJS' },
        { instruction: '' }, { title: 'z'.repeat(81) }].map(change => ({
        ...portable, tasks: [a, { ...portable.tasks[1], ...change }],
      })),
    ]) await expect(readTemplate(file(bad))).rejects.toThrow()
  })

  it('bounds the input before allocating its text and rejects malformed JSON', async () => {
    const text = vi.fn(async () => '{')
    await expect(readTemplate({ size: 256 * 1024 + 1, text })).rejects.toThrow()
    expect(text).not.toHaveBeenCalled()
    await expect(readTemplate({ size: 1, text })).rejects.toThrow()
  })
})
