import type { AnsweredAsk, AskQuestion, PendingAsk } from '@memoh/api-sdk';
import { Button, Input, SecretInput, cn } from '@memoh/ui';
import { Check, HelpCircle } from 'lucide-react';
import { memo, useRef, useState } from 'react';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { useMessages } from '#shared/i18n';
import {
  buildAskResponseAnswers,
  canEditAsk,
  canSubmitAskForm,
  createInitialAskState,
  formatQuestionHeading,
  freeFormText,
  hostActionLabel,
  isOptionSelected,
  isOtherSelected,
  isQuestionAnswerValid,
  projectAnsweredAsk,
  selectAskOption,
  selectAskOther,
  selectAskSkip,
  showsFreeFormInput,
  updateAskFreeForm,
  type AskDraftAnswer,
  type AskFormDraftState,
} from './chatAskModel';
import type { AskAnswerSubmission } from './chatTurn';

interface ChoiceRowProps {
  label: string;
  description?: string;
  selected: boolean;
  disabled: boolean;
  multiSelect: boolean;
  buttonRef?: (node: HTMLButtonElement | null) => void;
  onClick: () => void;
}

function ChoiceRow({ label, description, selected, disabled, multiSelect, buttonRef, onClick }: ChoiceRowProps) {
  return (
    <button
      ref={buttonRef}
      type="button"
      role={multiSelect ? 'checkbox' : 'radio'}
      aria-checked={selected}
      disabled={disabled}
      onClick={onClick}
      className={cn(
        'flex min-h-8 w-full cursor-pointer items-start gap-2 rounded-xs border px-2 py-1.5 text-left text-[13px] leading-[19px] transition-colors outline-none focus-visible:ring-2 focus-visible:ring-accent disabled:cursor-not-allowed disabled:opacity-40',
        selected
          ? 'border-selected-ring bg-selected text-ink'
          : 'border-control-border bg-control text-ink hover:border-control-border-hover hover:bg-control-hover',
      )}
    >
      <span
        aria-hidden="true"
        className={cn(
          'mt-0.5 flex size-4 shrink-0 items-center justify-center border transition-colors',
          multiSelect ? 'rounded-[4px]' : 'rounded-full',
          selected ? 'border-accent bg-accent text-accent-ink' : 'border-control-border-hover bg-page',
        )}
      >
        {selected &&
          (multiSelect ? (
            <Check className="size-3" strokeWidth={2.5} />
          ) : (
            <span className="size-1.5 rounded-full bg-current" />
          ))}
      </span>
      <span className="min-w-0 flex-1 space-y-0.5">
        <span className="block font-normal [overflow-wrap:anywhere]">{label}</span>
        {description ? (
          <span className="block text-[12px] leading-[17px] text-ink-3 [overflow-wrap:anywhere]">{description}</span>
        ) : null}
      </span>
    </button>
  );
}

interface QuestionBlockProps {
  question: AskQuestion;
  draft: AskDraftAnswer | undefined;
  disabled: boolean;
  onSelectOption: (label: string) => void;
  onSelectOther: () => void;
  onSelectSkip: () => void;
  onFreeFormChange: (text: string) => void;
  onFreeFormEnter: () => void;
  firstOptionRef: (node: HTMLButtonElement | null) => void;
  freeFormRef: (node: HTMLInputElement | null) => void;
}

function QuestionBlock({
  question,
  draft,
  disabled,
  onSelectOption,
  onSelectOther,
  onSelectSkip,
  onFreeFormChange,
  onFreeFormEnter,
  firstOptionRef,
  freeFormRef,
}: QuestionBlockProps) {
  const m = useMessages();
  const heading = formatQuestionHeading(question);
  const headerBadge = question.header.trim();
  const declaredLabels = new Set(question.options.map((opt) => opt.label));
  const hasOptions = question.options.length > 0;
  const otherLabel = hostActionLabel(m.chat_ask_other(), m.chat_ask_otherWriteIn(), declaredLabels);
  const skipLabel = hostActionLabel(m.chat_ask_skip(), m.chat_ask_skipQuestion(), declaredLabels);
  const showFreeForm = showsFreeFormInput(question, draft);
  const inputLabel = m.chat_ask_answerFor({ question: heading });
  const text = freeFormText(draft);
  const otherMissingText = hasOptions && isOtherSelected(draft) && text.trim().length === 0;

  return (
    <fieldset className="space-y-1.5 border-0 p-0">
      <legend className="flex flex-wrap items-center gap-x-2 gap-y-1 text-[14px] leading-[20px] font-semibold text-ink [overflow-wrap:anywhere]">
        {headerBadge ? (
          <>
            <span className="inline-flex shrink-0 items-center rounded-xs bg-selected px-1.5 py-0.5 text-[11px] leading-[15px] font-medium text-ink-2">
              {headerBadge}
            </span>
            <span dir="auto">{question.question}</span>
          </>
        ) : (
          <span dir="auto">{question.question}</span>
        )}
        {hasOptions && (
          <span className="text-[11.5px] font-normal text-ink-3">
            {question.isMultiSelect ? m.chat_ask_selectMultiple() : m.chat_ask_selectOne()}
          </span>
        )}
      </legend>
      <div
        role={hasOptions && !question.isMultiSelect ? 'radiogroup' : 'group'}
        aria-label={heading}
        className="space-y-1"
      >
        {question.options.map((option, optionIndex) => (
          <ChoiceRow
            key={option.label}
            label={option.label}
            description={option.description}
            selected={isOptionSelected(draft, option.label)}
            disabled={disabled}
            multiSelect={question.isMultiSelect}
            buttonRef={optionIndex === 0 ? firstOptionRef : undefined}
            onClick={() => onSelectOption(option.label)}
          />
        ))}
        {hasOptions && (
          <ChoiceRow
            label={otherLabel}
            selected={isOtherSelected(draft)}
            disabled={disabled}
            multiSelect={question.isMultiSelect}
            onClick={onSelectOther}
          />
        )}
        <ChoiceRow
          label={skipLabel}
          selected={draft?.kind === 'skipped'}
          disabled={disabled}
          multiSelect={!hasOptions || question.isMultiSelect}
          buttonRef={!hasOptions ? firstOptionRef : undefined}
          onClick={onSelectSkip}
        />
      </div>
      {showFreeForm && (
        <div className="space-y-1 pt-0.5">
          {question.isSecret ? (
            <SecretInput
              ref={freeFormRef}
              aria-label={inputLabel}
              placeholder={m.chat_ask_secretPlaceholder()}
              value={text}
              disabled={disabled}
              autoComplete="off"
              onChange={(event) => onFreeFormChange(event.target.value)}
              onKeyDown={(event) => {
                if (event.key === 'Enter' && !event.nativeEvent.isComposing) {
                  event.preventDefault();
                  onFreeFormEnter();
                }
              }}
            />
          ) : (
            <Input
              ref={freeFormRef}
              aria-label={inputLabel}
              placeholder={m.chat_ask_answerPlaceholder()}
              value={text}
              disabled={disabled}
              onChange={(event) => onFreeFormChange(event.target.value)}
              onKeyDown={(event) => {
                if (event.key === 'Enter' && !event.nativeEvent.isComposing) {
                  event.preventDefault();
                  onFreeFormEnter();
                }
              }}
            />
          )}
          {otherMissingText && <p className="text-[12px] text-ink-3">{m.chat_ask_otherRequiredHint()}</p>}
        </div>
      )}
    </fieldset>
  );
}

export interface ChatAskFormProps {
  pendingAsks: readonly PendingAsk[];
  revertClock: bigint;
  canSubmitSession: boolean;
  idle?: boolean;
  onSubmit: (submission: AskAnswerSubmission) => Promise<void>;
}

export function ChatAskForm({ pendingAsks, revertClock, canSubmitSession, idle, onSubmit }: ChatAskFormProps) {
  const active = pendingAsks[0];
  if (!active || active.questions.length === 0) return null;
  return (
    <PendingAskCard
      key={`${active.askId.toString()}:${revertClock.toString()}`}
      form={active}
      totalPending={pendingAsks.length}
      revertClock={revertClock}
      canSubmitSession={canSubmitSession}
      idle={!!idle}
      onSubmit={onSubmit}
    />
  );
}

function PendingAskCard({
  form,
  totalPending,
  revertClock,
  canSubmitSession,
  idle,
  onSubmit,
}: {
  form: PendingAsk;
  totalPending: number;
  revertClock: bigint;
  canSubmitSession: boolean;
  idle: boolean;
  onSubmit: (submission: AskAnswerSubmission) => Promise<void>;
}) {
  const m = useMessages();
  const { formatError } = usePortalErrorFormatter();
  const [draftState, setDraftState] = useState<AskFormDraftState>(() => createInitialAskState(form.askId, revertClock));
  const submitInFlight = useRef(false);
  const optionRefs = useRef<(HTMLButtonElement | null)[]>([]);
  const freeFormRefs = useRef<(HTMLInputElement | null)[]>([]);
  const submitButtonRef = useRef<HTMLButtonElement | null>(null);

  // Admission is not an answer. If the queue drained and this form is still
  // pending in the same revision, keep the user's choices available for retry.
  if (idle && draftState.submission.status === 'accepted') {
    setDraftState({
      ...draftState,
      revision: draftState.revision + 1,
      submission: { status: 'failed', message: m.chat_control_failed() },
    });
  }

  const editable = canEditAsk(draftState.submission);
  const allValid = canSubmitAskForm(form, draftState);
  const answeredCount = form.questions.reduce(
    (count, question) => count + (isQuestionAnswerValid(question, draftState.answers[question.id]) ? 1 : 0),
    0,
  );
  const submitEnabled = allValid && canSubmitSession && !submitInFlight.current;

  function focusNextTarget(currentIndex: number, nextState: AskFormDraftState) {
    if (!canEditAsk(nextState.submission)) return;
    const currentQuestion = form.questions[currentIndex];
    if (!currentQuestion || !isQuestionAnswerValid(currentQuestion, nextState.answers[currentQuestion.id])) return;
    if (canSubmitAskForm(form, nextState)) {
      submitButtonRef.current?.focus();
      return;
    }
    for (let offset = 1; offset < form.questions.length; offset += 1) {
      const idx = (currentIndex + offset) % form.questions.length;
      const candidate = form.questions[idx];
      if (candidate && !isQuestionAnswerValid(candidate, nextState.answers[candidate.id])) {
        if (showsFreeFormInput(candidate, nextState.answers[candidate.id])) {
          freeFormRefs.current[idx]?.focus();
        } else {
          optionRefs.current[idx]?.focus();
        }
        return;
      }
    }
  }

  async function handleSubmit() {
    if (!submitEnabled) return;
    const captured = draftState;
    let answers: AskAnswerSubmission['answers'];
    try {
      answers = buildAskResponseAnswers(form, captured.answers);
    } catch (error) {
      setDraftState((prev) =>
        prev.revision === captured.revision
          ? { ...prev, revision: prev.revision + 1, submission: { status: 'failed', message: formatError(error) } }
          : prev,
      );
      return;
    }
    submitInFlight.current = true;
    const submittingRev = captured.revision + 1;
    setDraftState({
      ...captured,
      revision: submittingRev,
      submission: { status: 'submitting' },
    });
    try {
      await onSubmit({
        askId: form.askId,
        expectedRevertClock: revertClock,
        answers,
      });
      setDraftState((prev) =>
        prev.askId === form.askId && prev.revision === submittingRev
          ? { ...prev, revision: prev.revision + 1, submission: { status: 'accepted' } }
          : prev,
      );
    } catch (error) {
      const message = formatError(error);
      setDraftState((prev) =>
        prev.askId === form.askId && prev.revision === submittingRev
          ? { ...prev, revision: prev.revision + 1, submission: { status: 'failed', message } }
          : prev,
      );
    } finally {
      submitInFlight.current = false;
    }
  }

  const submitLabel =
    draftState.submission.status === 'submitting'
      ? m.chat_ask_submitting()
      : draftState.submission.status === 'accepted'
        ? m.chat_ask_submitted()
        : m.chat_ask_submit();

  return (
    <section
      aria-label={m.chat_ask_title()}
      className="flex flex-col gap-2.5 rounded-panel border border-card-border bg-surface p-3.5 text-ink"
    >
      <header className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2 text-[13.5px] font-medium text-ink">
          <HelpCircle className="size-4 shrink-0 text-accent" aria-hidden="true" />
          <span>{m.chat_ask_title()}</span>
          <span className="text-[12px] font-normal text-ink-3 tabular-nums">
            {m.chat_ask_label({ id: form.askId.toString() })}
          </span>
        </div>
        <div className="flex items-center gap-2 text-[12px] text-ink-3 tabular-nums">
          {form.questions.length > 1 && (
            <span>{m.chat_ask_progress({ answered: answeredCount, total: form.questions.length })}</span>
          )}
          {totalPending > 1 && <span>{m.chat_ask_queue({ current: 1, total: totalPending })}</span>}
        </div>
      </header>

      <div className="scroll-thin max-h-[min(600px,45dvh)] space-y-3 overflow-y-auto pr-1">
        {form.questions.map((question, index) => (
          <QuestionBlock
            key={question.id}
            question={question}
            draft={draftState.answers[question.id]}
            disabled={!editable}
            firstOptionRef={(node) => {
              optionRefs.current[index] = node;
            }}
            freeFormRef={(node) => {
              freeFormRefs.current[index] = node;
            }}
            onSelectOption={(label) => {
              setDraftState((prev) => {
                const next = selectAskOption(prev, question, label);
                if (!question.isMultiSelect && next !== prev) {
                  queueMicrotask(() => focusNextTarget(index, next));
                }
                return next;
              });
            }}
            onSelectOther={() => {
              setDraftState((prev) => {
                const next = selectAskOther(prev, question);
                if (isOtherSelected(next.answers[question.id])) {
                  queueMicrotask(() => freeFormRefs.current[index]?.focus());
                }
                return next;
              });
            }}
            onSelectSkip={() => {
              setDraftState((prev) => {
                const next = selectAskSkip(prev, question);
                const updated = next.answers[question.id];
                if (updated?.kind === 'skipped') {
                  queueMicrotask(() => focusNextTarget(index, next));
                } else if (updated === undefined && question.options.length === 0) {
                  queueMicrotask(() => freeFormRefs.current[index]?.focus());
                }
                return next;
              });
            }}
            onFreeFormChange={(text) => {
              setDraftState((prev) => updateAskFreeForm(prev, question, text));
            }}
            onFreeFormEnter={() => {
              focusNextTarget(index, draftState);
            }}
          />
        ))}
      </div>

      {draftState.submission.status === 'failed' && (
        <p role="alert" className="text-[13px] text-danger [overflow-wrap:anywhere]">
          {draftState.submission.message}
        </p>
      )}

      {!canSubmitSession && draftState.submission.status === 'editing' && (
        <p className="text-[12px] text-ink-3">{m.chat_ask_unavailable()}</p>
      )}

      <div className="flex items-center justify-end gap-2">
        <Button
          ref={submitButtonRef}
          type="button"
          variant="primary"
          size="sm"
          loading={draftState.submission.status === 'submitting'}
          disabled={!submitEnabled}
          onClick={() => void handleSubmit()}
        >
          {submitLabel}
        </Button>
      </div>
    </section>
  );
}

export const AnsweredAskView = memo(function AnsweredAskView({ answered }: { answered: AnsweredAsk }) {
  const m = useMessages();
  const askId = answered.form?.askId;
  const questions = projectAnsweredAsk(answered);

  return (
    <div data-testid="history-answered-ask" className="px-2 py-1 text-[14px] leading-[21px] text-ink select-text">
      {askId !== undefined && askId > 0n && (
        <p className="mb-1 text-[12px] leading-[17px] text-ink-3 tabular-nums">
          {m.chat_ask_label({ id: askId.toString() })}
        </p>
      )}
      {questions.length === 0 ? (
        <p className="text-[15px] leading-[22px] font-semibold text-ink">{m.chat_ask_answered()}</p>
      ) : (
        <div className="space-y-2.5 px-2">
          {questions.map((entry) => (
            <div key={entry.questionId} className="space-y-1">
              <p dir="auto" className="text-[15px] leading-[22px] font-semibold text-ink [overflow-wrap:anywhere]">
                {entry.heading}
              </p>
              {entry.rows.map((row, idx) => {
                switch (row.kind) {
                  case 'selectedOption':
                    return (
                      <div key={idx} className="space-y-0.5">
                        <div
                          data-testid="history-answered-option"
                          className="my-0.5 inline-flex max-w-full items-start rounded-sm bg-selected px-2 py-[3px] text-[14px] leading-[21px] text-ink"
                        >
                          <span
                            aria-hidden="true"
                            data-testid="history-answer-mark"
                            className="inline-block w-5 shrink-0 font-mono text-ink-3"
                          >
                            &gt;
                          </span>
                          <span dir="auto" className="[overflow-wrap:anywhere]">
                            {row.text}
                          </span>
                        </div>
                        {row.description && (
                          <p dir="auto" className="pl-3 text-[12px] leading-[17px] text-ink-3 [overflow-wrap:anywhere]">
                            {row.description}
                          </p>
                        )}
                      </div>
                    );
                  case 'freeText':
                    return (
                      <div key={idx} className="space-y-0.5">
                        {row.isOtherLabel && (
                          <p className="text-[12px] leading-[17px] text-ink-3">{m.chat_ask_other()}</p>
                        )}
                        <p
                          dir="auto"
                          className="pl-3 text-[14px] leading-[21px] whitespace-pre-wrap text-ink [overflow-wrap:anywhere]"
                        >
                          {row.text}
                        </p>
                      </div>
                    );
                  case 'skipped':
                    return (
                      <p key={idx} className="text-[12px] leading-[17px] text-ink-3">
                        {m.chat_ask_skipped()}
                      </p>
                    );
                  case 'hidden':
                    return (
                      <p key={idx} className="pl-3 font-mono text-[13px] leading-[19px] text-ink-3">
                        {m.chat_ask_hidden()}
                      </p>
                    );
                }
              })}
            </div>
          ))}
        </div>
      )}
    </div>
  );
});
