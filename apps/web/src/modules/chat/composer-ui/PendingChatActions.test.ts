import { create } from '@bufbuild/protobuf'
import { PendingAskSchema } from '@memoh/api-sdk'
import { expect, it } from 'vitest'
import { buildAnswers } from './PendingChatActions'

const form = create(PendingAskSchema, {
  askId: 123n,
  questions: [
    { id: 'mode', options: [{ label: 'a' }, { label: 'b' }], isMultiSelect: true },
    { id: 'other', isSecret: true },
  ],
})

it('keeps declared option order, free text and an explicit skip in the SubmitAskResponse payload', () => {
  expect(buildAnswers(form, new Map([
    ['mode', { selected: ['b', 'a'], note: ' more ', skipped: false }],
    ['other', { selected: [], note: 'not submitted', skipped: true }],
  ]))).toEqual({
    mode: { answers: ['a', 'b'], userNote: 'more', skipped: false },
    other: { answers: [], skipped: true },
  })
})

it('requires every question to have a valid answer or skip before sending', () => {
  const choices = new Map([['mode', { selected: ['a'], note: '', skipped: false }]])
  expect(buildAnswers(form, choices)).toBeUndefined()
  for (const note of [' ', 'bad\0value']) {
    choices.set('other', { selected: [], note, skipped: false })
    expect(buildAnswers(form, choices)).toBeUndefined()
  }
  choices.set('other', { selected: [], note: 'free text', skipped: false })
  expect(buildAnswers(form, choices)?.other.userNote).toBe('free text')
})
