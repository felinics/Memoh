import { create } from '@bufbuild/protobuf';
import {
  QuestionAnswerSchema,
  type AnsweredAsk,
  type AskQuestion,
  type PendingAsk,
  type QuestionAnswer,
} from '@memoh/api-sdk';

export type AskDraftAnswer =
  | { kind: 'option'; label: string }
  | { kind: 'freeForm'; text: string }
  | { kind: 'multiSelect'; selectedLabels: readonly string[]; otherSelected: boolean; otherText: string }
  | { kind: 'skipped' };

export type AskDraftMap = Record<string, AskDraftAnswer>;

export type AskSubmissionPhase =
  | { status: 'editing' }
  | { status: 'submitting' }
  | { status: 'accepted' }
  | { status: 'failed'; message: string };

export interface AskFormDraftState {
  askId: bigint;
  expectedRevertClock: bigint;
  revision: number;
  answers: AskDraftMap;
  submission: AskSubmissionPhase;
}

export function isValidUserNoteDraft(text: string): boolean {
  return text.trim().length > 0 && !text.includes('\u0000');
}

export function isOptionSelected(draft: AskDraftAnswer | undefined, label: string): boolean {
  if (!draft) return false;
  if (draft.kind === 'option') return draft.label === label;
  if (draft.kind === 'multiSelect') return draft.selectedLabels.includes(label);
  return false;
}

export function isOtherSelected(draft: AskDraftAnswer | undefined): boolean {
  if (!draft) return false;
  if (draft.kind === 'freeForm') return true;
  if (draft.kind === 'multiSelect') return draft.otherSelected;
  return false;
}

export function freeFormText(draft: AskDraftAnswer | undefined): string {
  if (!draft) return '';
  if (draft.kind === 'freeForm') return draft.text;
  if (draft.kind === 'multiSelect') return draft.otherSelected ? draft.otherText : '';
  return '';
}

export function showsFreeFormInput(question: AskQuestion, draft: AskDraftAnswer | undefined): boolean {
  return (question.options.length === 0 && draft?.kind !== 'skipped') || isOtherSelected(draft);
}

export function isQuestionAnswerValid(question: AskQuestion, draft: AskDraftAnswer | undefined): boolean {
  if (!draft) return false;
  switch (draft.kind) {
    case 'skipped':
      return true;
    case 'option':
      return !question.isMultiSelect && question.options.some((opt) => opt.label === draft.label);
    case 'freeForm':
      return isValidUserNoteDraft(draft.text);
    case 'multiSelect': {
      if (!question.isMultiSelect) return false;
      const declared = new Set(question.options.map((opt) => opt.label));
      const labelsValid = draft.selectedLabels.every((label) => declared.has(label));
      const otherValid = !draft.otherSelected || isValidUserNoteDraft(draft.otherText);
      return labelsValid && otherValid && (draft.selectedLabels.length > 0 || draft.otherSelected);
    }
  }
}

export function canEditAsk(submission: AskSubmissionPhase): boolean {
  return submission.status === 'editing' || submission.status === 'failed';
}

export function canSubmitAskForm(form: PendingAsk, state: AskFormDraftState): boolean {
  if (!canEditAsk(state.submission) || form.questions.length === 0) return false;
  return form.questions.every((question) => isQuestionAnswerValid(question, state.answers[question.id]));
}

export function createInitialAskState(askId: bigint, expectedRevertClock: bigint): AskFormDraftState {
  return {
    askId,
    expectedRevertClock,
    revision: 0,
    answers: {},
    submission: { status: 'editing' },
  };
}

export function selectAskOption(state: AskFormDraftState, question: AskQuestion, label: string): AskFormDraftState {
  if (!canEditAsk(state.submission)) return state;
  if (!question.options.some((opt) => opt.label === label)) return state;
  const nextAnswers: AskDraftMap = { ...state.answers };
  if (question.isMultiSelect) {
    const prev = state.answers[question.id];
    const existing =
      prev?.kind === 'multiSelect'
        ? prev
        : { kind: 'multiSelect' as const, selectedLabels: [], otherSelected: false, otherText: '' };
    const exists = existing.selectedLabels.includes(label);
    const selectedLabels = exists
      ? existing.selectedLabels.filter((item) => item !== label)
      : [...existing.selectedLabels, label];
    if (selectedLabels.length === 0 && !existing.otherSelected && existing.otherText.length === 0) {
      delete nextAnswers[question.id];
    } else {
      nextAnswers[question.id] = { ...existing, selectedLabels };
    }
  } else {
    nextAnswers[question.id] = { kind: 'option', label };
  }
  return {
    ...state,
    answers: nextAnswers,
    revision: state.revision + 1,
    submission: { status: 'editing' },
  };
}

export function selectAskOther(state: AskFormDraftState, question: AskQuestion): AskFormDraftState {
  if (!canEditAsk(state.submission) || question.options.length === 0) return state;
  const prev = state.answers[question.id];
  const nextAnswers: AskDraftMap = { ...state.answers };
  if (question.isMultiSelect) {
    const existing =
      prev?.kind === 'multiSelect'
        ? prev
        : { kind: 'multiSelect' as const, selectedLabels: [], otherSelected: false, otherText: '' };
    const otherSelected = !existing.otherSelected;
    if (!otherSelected && existing.selectedLabels.length === 0 && existing.otherText.length === 0) {
      delete nextAnswers[question.id];
    } else {
      nextAnswers[question.id] = { ...existing, otherSelected };
    }
  } else {
    if (prev?.kind === 'freeForm') {
      if (state.submission.status === 'editing') return state;
      return { ...state, revision: state.revision + 1, submission: { status: 'editing' } };
    }
    nextAnswers[question.id] = { kind: 'freeForm', text: '' };
  }
  return {
    ...state,
    answers: nextAnswers,
    revision: state.revision + 1,
    submission: { status: 'editing' },
  };
}

export function selectAskSkip(state: AskFormDraftState, question: AskQuestion): AskFormDraftState {
  if (!canEditAsk(state.submission)) return state;
  const prev = state.answers[question.id];
  const nextAnswers: AskDraftMap = { ...state.answers };
  if (prev?.kind === 'skipped') {
    if (question.options.length === 0 || question.isMultiSelect) {
      delete nextAnswers[question.id];
      return {
        ...state,
        answers: nextAnswers,
        revision: state.revision + 1,
        submission: { status: 'editing' },
      };
    }
    if (state.submission.status === 'editing') return state;
    return { ...state, revision: state.revision + 1, submission: { status: 'editing' } };
  }
  nextAnswers[question.id] = { kind: 'skipped' };
  return {
    ...state,
    answers: nextAnswers,
    revision: state.revision + 1,
    submission: { status: 'editing' },
  };
}

export function updateAskFreeForm(state: AskFormDraftState, question: AskQuestion, text: string): AskFormDraftState {
  if (!canEditAsk(state.submission)) return state;
  const prev = state.answers[question.id];
  if (prev?.kind === 'skipped') return state;
  const nextAnswers: AskDraftMap = { ...state.answers };
  if (question.options.length === 0) {
    if (prev?.kind === 'freeForm' && prev.text === text && state.submission.status === 'editing') return state;
    if (text.length === 0) {
      delete nextAnswers[question.id];
    } else {
      nextAnswers[question.id] = { kind: 'freeForm', text };
    }
  } else if (question.isMultiSelect) {
    if (prev?.kind !== 'multiSelect' || !prev.otherSelected) return state;
    if (prev.otherText === text && state.submission.status === 'editing') return state;
    nextAnswers[question.id] = { ...prev, otherText: text };
  } else {
    if (prev?.kind !== 'freeForm') return state;
    if (prev.text === text && state.submission.status === 'editing') return state;
    nextAnswers[question.id] = { kind: 'freeForm', text };
  }
  return {
    ...state,
    answers: nextAnswers,
    revision: state.revision + 1,
    submission: { status: 'editing' },
  };
}

/**
 * Serializes drafts into QuestionAnswer records in declared option order,
 * matching server-side domain.validAnswer checks.
 */
export function buildAskResponseAnswers(form: PendingAsk, drafts: AskDraftMap): Record<string, QuestionAnswer> {
  const result: Record<string, QuestionAnswer> = {};
  for (const question of form.questions) {
    const draft = drafts[question.id];
    if (!draft) {
      throw new Error(`Missing answer draft for question ${question.id}`);
    }
    switch (draft.kind) {
      case 'option':
        result[question.id] = create(QuestionAnswerSchema, {
          answers: [draft.label],
          skipped: false,
        });
        break;
      case 'freeForm':
        result[question.id] = create(QuestionAnswerSchema, {
          answers: [],
          userNote: draft.text.trim(),
          skipped: false,
        });
        break;
      case 'multiSelect': {
        const chosen = new Set(draft.selectedLabels);
        const ordered: string[] = [];
        for (const opt of question.options) {
          if (chosen.has(opt.label) && !ordered.includes(opt.label)) {
            ordered.push(opt.label);
          }
        }
        result[question.id] = create(QuestionAnswerSchema, {
          answers: ordered,
          userNote: draft.otherSelected ? draft.otherText.trim() : undefined,
          skipped: false,
        });
        break;
      }
      case 'skipped':
        result[question.id] = create(QuestionAnswerSchema, {
          answers: [],
          skipped: true,
        });
        break;
    }
  }
  return result;
}

export function hostActionLabel(baseLabel: string, fallbackLabel: string, declaredLabels: Set<string>): string {
  if (!declaredLabels.has(baseLabel)) return baseLabel;
  if (!declaredLabels.has(fallbackLabel)) return fallbackLabel;
  let suffix = 2;
  while (declaredLabels.has(`${fallbackLabel} (${suffix})`)) {
    suffix += 1;
  }
  return `${fallbackLabel} (${suffix})`;
}

export type AnsweredAskRow =
  | { kind: 'selectedOption'; text: string; description?: string }
  | { kind: 'freeText'; text: string; isOtherLabel?: boolean }
  | { kind: 'skipped' }
  | { kind: 'hidden' };

export interface AnsweredQuestionProjection {
  questionId: string;
  heading: string;
  rows: AnsweredAskRow[];
}

const USER_NOTE_PREFIX = 'user_note: ';

export function formatQuestionHeading(question: Pick<AskQuestion, 'header' | 'question'>): string {
  return question.header.trim() ? `${question.header}: ${question.question}` : question.question;
}

export function projectAnsweredAsk(answered: AnsweredAsk): AnsweredQuestionProjection[] {
  const questions = answered.form?.questions ?? [];
  return questions.map((question) => {
    const heading = formatQuestionHeading(question);
    const answer = answered.answers[question.id];
    const rows: AnsweredAskRow[] = [];
    if (!answer) {
      return { questionId: question.id, heading, rows };
    }
    const note = answer.userNote;
    if (answer.skipped && answer.answers.length === 0 && note === undefined) {
      rows.push({ kind: 'skipped' });
      return { questionId: question.id, heading, rows };
    }
    if (question.isSecret) {
      rows.push({ kind: 'hidden' });
      return { questionId: question.id, heading, rows };
    }
    if (answer.answers.length === 0 && note === undefined) {
      return { questionId: question.id, heading, rows };
    }
    const options = question.options;
    if (note !== undefined) {
      if (options.length === 0) {
        for (const value of answer.answers) {
          rows.push({ kind: 'freeText', text: value });
        }
        rows.push({ kind: 'freeText', text: note });
      } else {
        for (const value of answer.answers) {
          const matched = options.find((opt) => opt.label === value);
          rows.push({
            kind: 'selectedOption',
            text: value,
            description: matched?.description.trim() ? matched.description : undefined,
          });
        }
        rows.push({ kind: 'freeText', text: note, isOtherLabel: true });
      }
      return { questionId: question.id, heading, rows };
    }
    if (options.length === 0) {
      for (const value of answer.answers) {
        rows.push({
          kind: 'freeText',
          text: value.startsWith(USER_NOTE_PREFIX) ? value.slice(USER_NOTE_PREFIX.length) : value,
        });
      }
      return { questionId: question.id, heading, rows };
    }
    let renderedOther = false;
    for (const value of answer.answers) {
      const matched = options.find((opt) => opt.label === value);
      if (matched) {
        rows.push({
          kind: 'selectedOption',
          text: value,
          description: matched?.description.trim() ? matched.description : undefined,
        });
      } else if (value.startsWith(USER_NOTE_PREFIX)) {
        rows.push({
          kind: 'freeText',
          text: value.slice(USER_NOTE_PREFIX.length),
          isOtherLabel: !renderedOther,
        });
        renderedOther = true;
      } else {
        rows.push({ kind: 'selectedOption', text: value });
      }
    }
    return { questionId: question.id, heading, rows };
  });
}
