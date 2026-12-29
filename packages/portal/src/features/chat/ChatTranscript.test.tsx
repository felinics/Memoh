import { create } from '@bufbuild/protobuf';
import {
  AgentChatService,
  AnsweredAskSchema,
  ChatItemSchema,
  ChatOutcome,
  ChatPositionSchema,
  ChatToolSchema,
  ChatWorkGroupSchema,
  PendingAskSchema,
  QuestionAnswerSchema,
} from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { ChatTranscript } from './ChatTranscript';
import { chatClient } from './chatHistory';
import { savedRows, type ChatRow } from './chatTurn';

const session = { tenantId: 'tenant-1', userId: 'user-1', conversationId: 'conv-1', resume: true };
const m = getMessages('en-US');

function pos(commitIndex: bigint, partIndex = 0) {
  return create(ChatPositionSchema, { commitIndex, partIndex });
}

function renderTranscript(stableItems: ChatRow[], tailItems: ChatRow[] = []) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
  return render(
    <QueryClientProvider client={client}>
      <ChatTranscript
        session={session}
        revertClock={1n}
        headCommitIndex={10n}
        stableItems={stableItems}
        tailItems={tailItems}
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
});

afterEach(() => {
  cleanup();
  setActiveTenantId(null);
  vi.restoreAllMocks();
});

describe('ChatTranscript Kodex history parity', () => {
  it('renders user bubbles (including empty fallback) and deduplicated assistant/commentary headings', () => {
    const rows = savedRows([
      create(ChatItemSchema, {
        pos: pos(1n),
        content: { case: 'user', value: { messageId: 'm1', text: 'Ship the fix' } },
      }),
      create(ChatItemSchema, {
        pos: pos(2n),
        content: { case: 'user', value: { messageId: 'm2', text: '   ' } },
      }),
      create(ChatItemSchema, {
        pos: pos(3n),
        content: { case: 'commentary', value: 'Checking first file' },
      }),
      create(ChatItemSchema, {
        pos: pos(4n),
        content: { case: 'commentary', value: 'Checking second file' },
      }),
      create(ChatItemSchema, {
        pos: pos(5n),
        content: { case: 'finalText', value: 'All done.' },
      }),
      create(ChatItemSchema, {
        pos: pos(6n),
        content: { case: 'finalText', value: 'Continuation paragraph.' },
      }),
    ]);

    renderTranscript(rows);

    expect(screen.getAllByTestId('history-user-bubble')).toHaveLength(2);
    expect(screen.getByText('Ship the fix')).toBeTruthy();
    expect(screen.getByText(m.chat_turn_emptyUser())).toBeTruthy();
    // Consecutive commentary rows share one heading; consecutive finalText rows share one heading.
    expect(screen.getAllByText(m.chat_turn_commentary())).toHaveLength(1);
    expect(screen.getAllByText(m.chat_turn_assistant())).toHaveLength(1);
  });

  it('renders failure alerts and distinct outcome divider/warning/error variants', () => {
    const rows = savedRows([
      create(ChatItemSchema, {
        pos: pos(7n),
        content: { case: 'failureNotice', value: 'Backend timeout' },
      }),
      create(ChatItemSchema, {
        pos: pos(8n),
        content: { case: 'outcome', value: ChatOutcome.SUCCESS },
      }),
      create(ChatItemSchema, {
        pos: pos(9n),
        content: { case: 'outcome', value: ChatOutcome.MAX_TOKENS },
      }),
      create(ChatItemSchema, {
        pos: pos(10n),
        content: { case: 'outcome', value: ChatOutcome.FAILED },
      }),
    ]);

    const { container } = renderTranscript(rows);

    expect(screen.getByText(m.chat_turn_failureTitle())).toBeTruthy();
    expect(screen.getByText('Backend timeout')).toBeTruthy();
    expect(container.querySelector('[data-testid="history-turn-divider"]')?.textContent).toContain(m.chat_turn_done());
    expect(screen.getByText(m.chat_turn_limit())).toBeTruthy();
    expect(screen.getByText(m.chat_turn_failure())).toBeTruthy();
  });

  it('wraps unattached live tail work items in a collapsible streaming work group and preserves depth guides', () => {
    const tail: ChatRow[] = [
      {
        key: 'reasoning:m1:1:0',
        content: { case: 'reasoningText', value: 'Inspecting **state**' },
      },
      {
        key: 'tool:call-1',
        content: {
          case: 'tool',
          value: create(ChatToolSchema, {
            instanceId: 'call-1',
            name: 'spawn_script',
            argumentsJson: JSON.stringify({ name: 'Run checks', script: 'pnpm test' }),
          }),
        },
      },
      {
        key: 'reply:m1:1:1',
        content: { case: 'preview', value: 'Streaming reply' },
      },
    ];

    const { container } = renderTranscript([], tail);
    const streamGroupBtn = screen.getByRole('button', { name: /2 actions/ });
    expect(streamGroupBtn.getAttribute('aria-expanded')).toBe('true');
    expect(container.querySelectorAll('[data-nesting-depth="1"]')).toHaveLength(2);
    expect(screen.getByText('Run checks')).toBeTruthy();
    expect(screen.getByTestId('history-streaming-assistant-heading').textContent).toBe(m.chat_turn_assistant());

    fireEvent.click(streamGroupBtn);
    expect(streamGroupBtn.getAttribute('aria-expanded')).toBe('false');
    expect(screen.queryByText('Run checks')).toBeNull();
    expect(screen.getByText('Streaming reply')).toBeTruthy();
  });

  it('renders 3-level nesting guides for work group -> progress note -> nested tool, plus leaf dot and answered ask', async () => {
    vi.spyOn(chatClient, 'getChatWork')
      .mockResolvedValueOnce(
        create(AgentChatService.method.getChatWork.output, {
          segmented: true,
          items: [
            {
              pos: pos(2n, 2),
              content: { case: 'progress', value: 'Verify workspace' },
              progressWork: { first: pos(2n, 0), last: pos(2n, 1), toolCount: 1n },
            },
            {
              pos: pos(2n, 3),
              content: { case: 'progress', value: 'Leaf checkpoint' },
            },
          ],
        }),
      )
      .mockResolvedValueOnce(
        create(AgentChatService.method.getChatWork.output, {
          items: [
            {
              pos: pos(2n, 0),
              content: {
                case: 'tool',
                value: create(ChatToolSchema, {
                  instanceId: 'call-fail',
                  name: 'spawn_script',
                  argumentsJson: JSON.stringify({ name: 'Lint check', script: 'pnpm lint' }),
                  resultJson: JSON.stringify({
                    execution_id: 'exec_01h455vb4pex5vsknk084sn02q',
                    phase: 'finished',
                    exit_code: 1,
                  }),
                }),
              },
            },
          ],
        }),
      );

    const rows = savedRows([
      create(ChatItemSchema, {
        pos: pos(2n, 0),
        content: {
          case: 'work',
          value: create(ChatWorkGroupSchema, {
            first: pos(2n, 0),
            last: pos(2n, 3),
            toolCount: 1n,
            progressCount: 2n,
          }),
        },
      }),
      create(ChatItemSchema, {
        pos: pos(3n, 0),
        content: {
          case: 'answeredAsk',
          value: create(AnsweredAskSchema, {
            form: create(PendingAskSchema, {
              askId: 5n,
              questions: [
                {
                  id: 'q1',
                  header: 'Deploy',
                  question: 'Proceed?',
                  options: [{ label: 'Yes', description: 'Run rollout' }],
                },
              ],
            }),
            answers: {
              q1: create(QuestionAnswerSchema, { answers: ['Yes'] }),
            },
          }),
        },
      }),
    ]);

    const { container } = renderTranscript(rows);
    fireEvent.click(screen.getByRole('button', { name: /1 action/ }));

    const progressBtn = await screen.findByRole('button', { name: /Verify workspace/ });
    expect(screen.getByTestId('history-progress-note-leaf-marker')).toBeTruthy();
    expect(container.querySelector('[data-nesting-depth="1"]')).toBeTruthy();

    fireEvent.click(progressBtn);
    const nestedTool = await screen.findByRole('button', { name: /Lint check/ });
    await waitFor(() => expect(container.querySelector('[data-nesting-depth="2"]')).toBeTruthy());
    // Non-zero exit code highlights the tool header in danger tone even without isError.
    expect(nestedTool.className).toContain('text-danger');

    expect(screen.getByTestId('history-answered-ask')).toBeTruthy();
    expect(screen.getByTestId('history-answer-mark').textContent).toBe('>');
    expect(screen.getByText('Run rollout')).toBeTruthy();
  });
});
