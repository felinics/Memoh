import { create } from '@bufbuild/protobuf';
import {
  AgentChatService,
  AgentStreamService,
  AnsweredAskSchema,
  ChatItemSchema,
  ChatWorkGroupSchema,
  PendingAskSchema,
  ProviderTransport,
} from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PortalErrorProvider } from '#shared/api/errorContext';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { AnsweredAskView, ChatAskForm } from './ChatAskForm';
import { ChatPage } from './ChatPage';
import { useChatSessions } from './ChatSessions';
import { ChatTranscript } from './ChatTranscript';
import { hostActionLabel } from './chatAskModel';
import { chatClient, chatStreamClient } from './chatHistory';
import { rememberSession, savedRows, type AskAnswerSubmission } from './chatTurn';
import { modelCatalogKey, providerKey } from './providerApi';

vi.mock('@tanstack/react-router', () => ({ useNavigate: () => vi.fn<() => void>() }));

const session = { userId: 'user-1', tenantId: 'team-1', conversationId: 'conv-ask', resume: true };
const m = getMessages('en-US');

function Harness() {
  const chats = useChatSessions(true, false);
  return chats ? <ChatPage chats={chats} /> : null;
}

beforeEach(() => {
  setActiveLocale('en-US');
  setActiveTenantId(session.tenantId, { userId: session.userId });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  rememberSession(session, true);
  setActiveTenantId(null);
});

describe('ChatAskForm', () => {
  it('handles single-select, multi-select ordering, other write-in, secret input, skip, validation, and prevents double submit', async () => {
    let resolveSubmit!: () => void;
    const onSubmit = vi.fn<(submission: AskAnswerSubmission) => Promise<void>>(
      () =>
        new Promise<void>((resolve) => {
          resolveSubmit = resolve;
        }),
    );
    const ask = create(PendingAskSchema, {
      askId: 7n,
      questions: [
        {
          id: 'env',
          header: 'Target',
          question: 'Choose environment',
          options: [
            { label: 'Staging', description: 'Pre-production cluster' },
            { label: 'Prod', description: 'Live traffic' },
          ],
          isMultiSelect: false,
          isSecret: false,
        },
        {
          id: 'checks',
          header: 'Checks',
          question: 'Select checks to run',
          options: [
            { label: 'Lint', description: '' },
            { label: 'Tests', description: '' },
          ],
          isMultiSelect: true,
          isSecret: false,
        },
        {
          id: 'token',
          header: '',
          question: 'API token',
          options: [],
          isMultiSelect: false,
          isSecret: true,
        },
        {
          id: 'notes',
          header: 'Optional',
          question: 'Extra notes',
          options: [],
          isMultiSelect: false,
          isSecret: false,
        },
      ],
    });
    const queued = create(PendingAskSchema, {
      askId: 8n,
      questions: [{ id: 'next', question: 'Next form' }],
    });

    render(
      <PortalErrorProvider>
        <ChatAskForm pendingAsks={[ask, queued]} revertClock={4n} canSubmitSession onSubmit={onSubmit} />
      </PortalErrorProvider>,
    );

    expect(screen.getByText('Ask #7')).toBeTruthy();
    expect(screen.getByText('Form 1 of 2')).toBeTruthy();
    expect(screen.getByText('0 / 4 answered')).toBeTruthy();
    expect(screen.getByText('Pre-production cluster')).toBeTruthy();

    const submitButton = screen.getByRole('button', { name: m.chat_ask_submit() });
    expect(submitButton.hasAttribute('disabled')).toBe(true);

    fireEvent.click(screen.getByRole('radio', { name: /Prod/ }));
    fireEvent.click(screen.getByRole('checkbox', { name: 'Tests' }));
    fireEvent.click(screen.getByRole('checkbox', { name: 'Lint' }));
    const otherButtons = screen.getAllByText(m.chat_ask_other());
    fireEvent.click(otherButtons[1]);
    expect(screen.getByText(m.chat_ask_otherRequiredHint())).toBeTruthy();
    const otherInput = screen.getByLabelText(m.chat_ask_answerFor({ question: 'Checks: Select checks to run' }));
    fireEvent.change(otherInput, { target: { value: '  benchmark  ' } });
    expect(screen.queryByText(m.chat_ask_otherRequiredHint())).toBeNull();

    const secretInput = screen.getByLabelText(m.chat_ask_answerFor({ question: 'API token' }));
    expect(secretInput.getAttribute('type')).toBe('password');
    fireEvent.change(secretInput, { target: { value: 'top-secret' } });

    const skipControls = screen.getAllByRole('checkbox', { name: m.chat_ask_skip() });
    fireEvent.click(skipControls[skipControls.length - 1]);

    expect(screen.getByText('4 / 4 answered')).toBeTruthy();
    expect(submitButton.hasAttribute('disabled')).toBe(false);

    fireEvent.click(submitButton);
    fireEvent.click(submitButton);
    expect(onSubmit).toHaveBeenCalledTimes(1);
    expect(screen.getByRole('button', { name: m.chat_ask_submitting() }).hasAttribute('disabled')).toBe(true);

    const submitted = onSubmit.mock.calls[0][0];
    expect(submitted.askId).toBe(7n);
    expect(submitted.expectedRevertClock).toBe(4n);
    expect(submitted.answers.env.answers).toEqual(['Prod']);
    expect(submitted.answers.checks.answers).toEqual(['Lint', 'Tests']);
    expect(submitted.answers.checks.userNote).toBe('benchmark');
    expect(submitted.answers.token.userNote).toBe('top-secret');
    expect(submitted.answers.notes.skipped).toBe(true);
    expect(submitted.answers.notes.answers).toEqual([]);

    await act(async () => resolveSubmit());
    expect(screen.getByRole('button', { name: m.chat_ask_submitted() }).hasAttribute('disabled')).toBe(true);
  });

  it('keeps the answer locked only while its admitted delivery can still run', async () => {
    const ask = create(PendingAskSchema, { askId: 1n, questions: [{ id: 'q', question: 'Your name' }] });
    const onSubmit = vi.fn<() => Promise<void>>().mockResolvedValue(undefined);
    const card = (idle: boolean) => (
      <PortalErrorProvider>
        <ChatAskForm pendingAsks={[ask]} revertClock={1n} canSubmitSession idle={idle} onSubmit={onSubmit} />
      </PortalErrorProvider>
    );
    const { rerender } = render(card(false));
    const input = screen.getByLabelText(m.chat_ask_answerFor({ question: 'Your name' })) as HTMLInputElement;
    fireEvent.change(input, { target: { value: 'Alice' } });
    fireEvent.click(screen.getByRole('button', { name: m.chat_ask_submit() }));
    await screen.findByRole('button', { name: m.chat_ask_submitted() });
    expect(input.disabled).toBe(true);
    rerender(card(true));
    expect(input.disabled).toBe(false);
    expect(input.value).toBe('Alice');
    expect(screen.getByRole('alert').textContent).toBe(m.chat_control_failed());
    expect(onSubmit).toHaveBeenCalledTimes(1);
  });

  it('retains draft on failure, clears error on edit, and supports retry', async () => {
    const onSubmit = vi
      .fn<(submission: AskAnswerSubmission) => Promise<void>>()
      .mockRejectedValueOnce(new Error('Conflict'))
      .mockResolvedValueOnce(undefined);
    const ask = create(PendingAskSchema, {
      askId: 2n,
      questions: [{ id: 'q1', question: 'Your name' }],
    });

    render(
      <PortalErrorProvider>
        <ChatAskForm pendingAsks={[ask]} revertClock={1n} canSubmitSession onSubmit={onSubmit} />
      </PortalErrorProvider>,
    );

    const input = screen.getByLabelText(m.chat_ask_answerFor({ question: 'Your name' }));
    fireEvent.change(input, { target: { value: 'Alice' } });
    fireEvent.click(screen.getByRole('button', { name: m.chat_ask_submit() }));

    await screen.findByRole('alert');
    expect((input as HTMLInputElement).value).toBe('Alice');

    fireEvent.change(input, { target: { value: 'Alice B' } });
    expect(screen.queryByRole('alert')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: m.chat_ask_submit() }));
    await waitFor(() => expect(screen.getByRole('button', { name: m.chat_ask_submitted() })).toBeTruthy());
    expect(onSubmit).toHaveBeenCalledTimes(2);
  });

  it('avoids colliding with declared option labels for Other and Skip', () => {
    expect(hostActionLabel('Other', 'Other (write in)', new Set(['Other']))).toBe('Other (write in)');
    expect(hostActionLabel('Other', 'Other (write in)', new Set(['Other', 'Other (write in)']))).toBe(
      'Other (write in) (2)',
    );
  });
});

describe('AnsweredAskView', () => {
  it('renders selected options with descriptions, other notes, skipped state, and hides secret answers', () => {
    const answered = create(AnsweredAskSchema, {
      messageId: 'msg-1',
      form: {
        askId: 5n,
        questions: [
          {
            id: 'q1',
            header: 'Deploy',
            question: 'Which targets?',
            isMultiSelect: true,
            options: [
              { label: 'US', description: 'us-east-1' },
              { label: 'EU', description: 'eu-west-1' },
            ],
          },
          { id: 'q2', question: 'Secret key', isSecret: true },
          { id: 'q3', question: 'Comment' },
        ],
      },
      answers: {
        q1: { answers: ['US'], userNote: 'and ap-east-1', skipped: false },
        q2: { answers: [], skipped: false },
        q3: { answers: [], skipped: true },
      },
    });

    render(<AnsweredAskView answered={answered} />);
    expect(screen.getByText('Ask #5')).toBeTruthy();
    expect(screen.getByText('Deploy: Which targets?')).toBeTruthy();
    expect(screen.getByText('US')).toBeTruthy();
    expect(screen.getByText('us-east-1')).toBeTruthy();
    expect(screen.getByText(m.chat_ask_other())).toBeTruthy();
    expect(screen.getByText('and ap-east-1')).toBeTruthy();
    expect(screen.getByText(m.chat_ask_hidden())).toBeTruthy();
    expect(screen.getByText(m.chat_ask_skipped())).toBeTruthy();
  });
});

describe('ChatPage Ask integration & 3-level transcript nesting', () => {
  it('submits pending ask via SubmitControl and renders answeredAsk in history', async () => {
    rememberSession(session);
    const pendingAsk = create(PendingAskSchema, {
      askId: 3n,
      questions: [
        {
          id: 'mode',
          question: 'Pick a mode',
          options: [{ label: 'Fast', description: 'Quick pass' }],
        },
      ],
    });
    const baseState = {
      conversationId: session.conversationId,
      initialized: true,
      revertClock: 2n,
      headCommitIndex: 5n,
      turnClock: 1n,
      stage: 'completed_success',
      settings: { providerId: 'provider', model: 'model-a' },
    };
    const initialPage = create(AgentChatService.method.getConversation.output, {
      state: baseState,
      pendingAsks: [pendingAsk],
      items: [
        create(ChatItemSchema, {
          pos: { commitIndex: 1n, partIndex: 0 },
          content: { case: 'user', value: { messageId: 'u1', text: 'Start' } },
        }),
      ],
    });
    const afterPage = create(AgentChatService.method.getConversation.output, {
      state: { ...baseState, headCommitIndex: 6n, turnClock: 2n },
      pendingAsks: [],
      items: [
        ...initialPage.items,
        create(ChatItemSchema, {
          pos: { commitIndex: 6n, partIndex: 0 },
          content: {
            case: 'answeredAsk',
            value: {
              form: pendingAsk,
              messageId: 'ans-msg',
              answers: { mode: { answers: ['Fast'], skipped: false } },
            },
          },
        }),
      ],
    });
    vi.spyOn(chatClient, 'getConversation').mockResolvedValueOnce(initialPage).mockResolvedValue(afterPage);
    const submitSpy = vi.spyOn(chatClient, 'submitControl').mockImplementation(async (req) =>
      create(AgentChatService.method.submitControl.output, {
        conversationId: req.conversationId,
        messageId: req.messageId,
      }),
    );
    vi.spyOn(chatStreamClient, 'observe').mockImplementation(async function* (_, options) {
      yield create(AgentStreamService.method.observe.output, { state: initialPage.state });
      const signal = options?.signal;
      if (signal && !signal.aborted) {
        await new Promise((resolve) => signal.addEventListener('abort', resolve, { once: true }));
      }
    });
    vi.spyOn(chatStreamClient, 'watchTurn').mockImplementation(async function* () {
      yield create(AgentStreamService.method.watchTurn.output, {
        event: { case: 'completedTurnClock', value: 2n },
      });
    });

    const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, gcTime: Infinity } } });
    const models = [{ id: 'model-a', contextWindow: 256000n }];
    client.setQueryData(providerKey(session.tenantId, session.userId), [
      {
        id: 'provider',
        displayName: 'Provider',
        enabled: true,
        capabilities: { transport: ProviderTransport.HTTP },
        protocolConfig: { case: 'responses', value: {} },
        hasModelCatalog: true,
        models,
      },
    ]);
    client.setQueryData(modelCatalogKey(session.tenantId, session.userId, 'provider'), {
      case: 'http',
      value: { catalog: { models } },
    });

    render(
      <QueryClientProvider client={client}>
        <PortalErrorProvider>
          <Harness />
        </PortalErrorProvider>
      </QueryClientProvider>,
    );

    const option = await screen.findByRole('radio', { name: /Fast/ });
    fireEvent.click(option);
    fireEvent.click(screen.getByRole('button', { name: m.chat_ask_submit() }));

    await waitFor(() => expect(submitSpy).toHaveBeenCalledTimes(1));
    const req = submitSpy.mock.calls[0][0];
    expect(req.expectedTurnClock).toBe(1n);
    expect(req.action).toMatchObject({
      case: 'submitAskResponse',
      value: {
        askId: 3n,
        expectedRevertClock: 2n,
        answers: { mode: { answers: ['Fast'] } },
      },
    });

    await screen.findByText('Pick a mode');
    await waitFor(() => expect(screen.queryByRole('button', { name: m.chat_ask_submit() })).toBeNull());
  });

  it('renders 3-level nesting guides across work group, progress note, and expanded tool rows', async () => {
    const group = create(ChatWorkGroupSchema, {
      first: { commitIndex: 1n, partIndex: 0 },
      last: { commitIndex: 3n, partIndex: 0 },
      toolCount: 1n,
      progressCount: 1n,
      openPage: {
        segmented: true,
        items: [
          {
            pos: { commitIndex: 2n, partIndex: 0 },
            content: { case: 'progress', value: 'Investigated workspace' },
            progressWork: {
              first: { commitIndex: 1n, partIndex: 0 },
              last: { commitIndex: 1n, partIndex: 0 },
              toolCount: 1n,
            },
          },
        ],
      },
    });
    vi.spyOn(chatClient, 'getChatWork').mockResolvedValueOnce(
      create(AgentChatService.method.getChatWork.output, {
        items: [
          {
            pos: { commitIndex: 1n, partIndex: 0 },
            content: {
              case: 'tool',
              value: {
                instanceId: 'call-1',
                name: 'spawn_script',
                argumentsJson: JSON.stringify({ name: 'List files', script: 'ls -la' }),
                resultJson: JSON.stringify({
                  phase: 'finished',
                  exit_code: 0,
                  stdout: 'README.md\n',
                  next_offset: 10,
                  eof: true,
                }),
              },
            },
          },
        ],
      }),
    );

    const rows = savedRows([
      create(ChatItemSchema, {
        pos: { commitIndex: 1n, partIndex: 0 },
        content: { case: 'work', value: group },
      }),
    ]);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
    const { container } = render(
      <QueryClientProvider client={client}>
        <ChatTranscript
          session={session}
          revertClock={1n}
          headCommitIndex={3n}
          stableItems={rows}
          tailItems={[]}
          readOnly={false}
          sentVersion={0}
          onWorkConflict={() => {}}
          loadingOlder={false}
        />
      </QueryClientProvider>,
    );

    const noteBtn = await screen.findByRole('button', { name: /Investigated workspace/ });
    expect(container.querySelector('[data-nesting-depth="1"]')).toBeTruthy();

    fireEvent.click(noteBtn);
    const toolBtn = await screen.findByRole('button', { name: /List files/ });
    expect(container.querySelector('[data-nesting-depth="2"]')).toBeTruthy();

    fireEvent.click(toolBtn);
    expect(screen.getByText('ls -la')).toBeTruthy();
    expect(screen.getByText('README.md')).toBeTruthy();
  });
});
