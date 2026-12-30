import { create } from '@bufbuild/protobuf';
import {
  AnsweredAskSchema,
  AskOptionSchema,
  AskQuestionSchema,
  ChatAttachmentSchema,
  ChatExternalEventSchema,
  ChatItemSchema,
  ChatPositionSchema,
  ChatScheduleEventSchema,
  ChatSubagentEventKind,
  ChatSubagentEventSchema,
  ChatWorkEventKind,
  ChatWorkEventSchema,
  ChatWorkGroupSchema,
  PendingAskSchema,
  QuestionAnswerSchema,
} from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { ChatTranscript } from './ChatTranscript';
import { savedRows } from './chatTurn';

const session = { tenantId: 'tenant-1', userId: 'user-1', conversationId: 'conv-1', resume: true };

function pos(commitIndex: bigint, partIndex = 0) {
  return create(ChatPositionSchema, { commitIndex, partIndex });
}

function renderTranscript(items: ReturnType<typeof savedRows>) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <ChatTranscript
        session={session}
        revertClock={0n}
        headCommitIndex={20n}
        stableItems={items}
        tailItems={[]}
        readOnly={false}
        sentVersion={0}
        onWorkConflict={() => {}}
        loadingOlder={false}
      />
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  setActiveLocale('en-US');
  setActiveTenantId(session.tenantId, { userId: session.userId });
  vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (this: HTMLElement) {
    const h = this.getAttribute('role') === 'log' ? 4000 : 40;
    return {
      x: 0,
      y: 0,
      width: 800,
      height: h,
      top: 0,
      left: 0,
      bottom: h,
      right: 800,
      toJSON: () => ({}),
    };
  });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

it('renders schedule, answered ask, external, subagent, compaction rejected, and work events without user-message styling', () => {
  const m = getMessages();
  const rows = savedRows([
    create(ChatItemSchema, {
      pos: pos(1n),
      content: {
        case: 'schedule',
        value: create(ChatScheduleEventSchema, {
          scheduleId: 'sched-7',
          description: 'Daily metrics',
          message: 'Summarize KPIs',
        }),
      },
    }),
    create(ChatItemSchema, {
      pos: pos(2n),
      content: {
        case: 'answeredAsk',
        value: create(AnsweredAskSchema, {
          form: create(PendingAskSchema, {
            askId: 5n,
            questions: [
              create(AskQuestionSchema, {
                id: 'env',
                header: 'Environment',
                question: 'Which cluster?',
                options: [create(AskOptionSchema, { label: 'Staging', description: 'Non-production cluster' })],
              }),
              create(AskQuestionSchema, {
                id: 'secret',
                header: 'Token',
                question: 'API key?',
                isSecret: true,
              }),
              create(AskQuestionSchema, {
                id: 'optional',
                question: 'Any extra note?',
              }),
            ],
          }),
          answers: {
            env: create(QuestionAnswerSchema, { answers: ['Staging'], userNote: 'us-east-1' }),
            secret: create(QuestionAnswerSchema, {}),
            optional: create(QuestionAnswerSchema, { skipped: true }),
          },
        }),
      },
    }),
    create(ChatItemSchema, {
      pos: pos(3n),
      content: {
        case: 'externalEvent',
        value: create(ChatExternalEventSchema, {
          source: 'feishu',
          eventId: 'ev-99',
          text: 'Webhook alert received',
        }),
      },
    }),
    create(ChatItemSchema, {
      pos: pos(4n),
      content: {
        case: 'subagentEvent',
        value: create(ChatSubagentEventSchema, {
          kind: ChatSubagentEventKind.FAILED,
          subagentId: 'sub-3',
          childName: 'auditor',
          summary: 'lint failed',
        }),
      },
    }),
    create(ChatItemSchema, {
      pos: pos(5n),
      content: {
        case: 'compactionRejected',
        value: { reason: 'Not enough tokens' },
      },
    }),
    create(ChatItemSchema, {
      pos: pos(6n),
      content: {
        case: 'work',
        value: create(ChatWorkGroupSchema, {
          first: pos(6n, 0),
          last: pos(6n, 2),
          eventCount: 3n,
          openPage: {
            segmented: true,
            items: [
              create(ChatItemSchema, {
                pos: pos(6n, 0),
                content: {
                  case: 'workEvent',
                  value: create(ChatWorkEventSchema, {
                    kind: ChatWorkEventKind.EXECUTION_UPDATED,
                    executionId: 'exec_01ARZ3NDEKTSV4RRFFQ69G5FAV',
                    status: 'finished',
                    exitCode: 2,
                  }),
                },
              }),
              create(ChatItemSchema, {
                pos: pos(6n, 1),
                content: {
                  case: 'workEvent',
                  value: create(ChatWorkEventSchema, {
                    kind: ChatWorkEventKind.DYNAMIC_EVENT_OBSERVED,
                    eventId: 'terminal:1:exited',
                  }),
                },
              }),
              create(ChatItemSchema, {
                pos: pos(6n, 2),
                content: {
                  case: 'workEvent',
                  value: create(ChatWorkEventSchema, {
                    kind: ChatWorkEventKind.AWAIT_TIMED_OUT,
                    eventIds: ['terminal:1:exited'],
                    message: 'waiting for tests',
                  }),
                },
              }),
            ],
          },
        }),
      },
    }),
  ]);

  renderTranscript(rows);

  // None of these injected events should ever render as a user message ("You").
  expect(screen.queryByText(m.chat_turn_you())).toBeNull();

  // Schedule event
  expect(screen.getByText(m.chat_event_scheduleWithId({ id: 'sched-7' }))).toBeTruthy();
  expect(screen.getByText('Daily metrics')).toBeTruthy();
  expect(screen.getByText('Summarize KPIs')).toBeTruthy();

  // Answered ask form
  expect(screen.getByText(m.chat_ask_label({ id: '5' }))).toBeTruthy();
  expect(screen.getByText('Environment: Which cluster?')).toBeTruthy();
  expect(screen.getByText('Staging')).toBeTruthy();
  expect(screen.getByText('Non-production cluster')).toBeTruthy();
  expect(screen.getByText('us-east-1')).toBeTruthy();
  expect(screen.getByText(m.chat_ask_hidden())).toBeTruthy();
  expect(screen.getByText(m.chat_ask_skipped())).toBeTruthy();

  // External event
  expect(screen.getByText(m.chat_event_externalSource({ source: 'feishu' }))).toBeTruthy();
  expect(screen.getByText('Webhook alert received')).toBeTruthy();

  // Subagent event
  expect(screen.getByText(m.chat_event_subagentFailed({ target: 'auditor (#sub-3)' }))).toBeTruthy();
  expect(screen.getByText('lint failed')).toBeTruthy();

  // Compaction rejected alert
  expect(screen.getByText(m.chat_event_compactionRejected())).toBeTruthy();
  expect(screen.getByText('Not enough tokens')).toBeTruthy();

  // Work events inside open work group + expandable execution exit
  const execSummary = m.chat_event_executionSummary({
    id: 'exec_01ARZ3NDEKTSV4RRFFQ69G5FAV',
    outcome: m.workspace_exit({ code: '2' }),
  });
  const execButton = screen.getByRole('button', { name: execSummary });
  expect(execButton.getAttribute('aria-expanded')).toBe('false');
  fireEvent.click(execButton);
  expect(execButton.getAttribute('aria-expanded')).toBe('true');
  expect(screen.getByText(`${m.chat_event_executionId()}: exec_01ARZ3NDEKTSV4RRFFQ69G5FAV`)).toBeTruthy();
  expect(screen.getByText(m.chat_event_dynamicObserved({ id: 'terminal:1:exited' }))).toBeTruthy();
  expect(
    screen.getByText(`${m.chat_event_awaitTimedOutFor({ ids: 'terminal:1:exited' })}: waiting for tests`),
  ).toBeTruthy();
});

it('renders external event attachments with and without text', () => {
  const m = getMessages();
  renderTranscript(
    savedRows([
      create(ChatItemSchema, {
        pos: pos(1n),
        content: {
          case: 'externalEvent',
          value: create(ChatExternalEventSchema, {
            source: 'execution',
            eventId: 'exec_01ARZ3NDEKTSV4RRFFQ69G5FAV',
            text: 'inspect attachments',
            attachments: [
              create(ChatAttachmentSchema, {
                kind: 'file',
                mimeType: 'application/pdf',
                name: 'report.pdf',
                sizeBytes: 1024n,
              }),
            ],
          }),
        },
      }),
      create(ChatItemSchema, {
        pos: pos(2n),
        content: {
          case: 'externalEvent',
          value: create(ChatExternalEventSchema, {
            source: 'execution',
            eventId: 'exec_01ARZ3NDEKTSV4RRFFQ69G5FAB',
            attachments: [
              create(ChatAttachmentSchema, { kind: 'file', mimeType: 'text/plain', name: 'log.txt', sizeBytes: 64n }),
              create(ChatAttachmentSchema, {
                kind: 'image',
                mimeType: 'image/png',
                name: 'shot.png',
                url: 'data:image/png;base64,iVBORw0KGgo=',
                sizeBytes: 256n,
              }),
            ],
          }),
        },
      }),
    ]),
  );
  expect(screen.queryByText(m.chat_turn_you())).toBeNull();
  expect(screen.getByText('inspect attachments')).toBeTruthy();
  expect(screen.getByText('report.pdf')).toBeTruthy();
  expect(screen.getByText('log.txt')).toBeTruthy();
  expect(screen.getByAltText('shot.png')).toBeTruthy();
  expect(screen.getAllByTestId('history-external-event')).toHaveLength(2);
});
