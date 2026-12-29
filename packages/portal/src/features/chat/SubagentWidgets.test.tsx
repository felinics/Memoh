import { create } from '@bufbuild/protobuf';
import {
  ChatItemSchema,
  ChatOutcome,
  ChatPositionSchema,
  ChatSubagentEventKind,
  ChatSubagentEventSchema,
  ConversationSummarySchema,
} from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { ChatTranscript } from './ChatTranscript';
import { SubagentStatusBadge, SubagentStrip } from './SubagentWidgets';
import { savedRows } from './chatTurn';

const session = { tenantId: 'tenant-1', userId: 'user-1', conversationId: 'conv-parent', resume: true };

beforeEach(() => {
  setActiveLocale('en-US');
  setActiveTenantId(session.tenantId, { userId: session.userId });
  vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (this: HTMLElement) {
    const h = this.getAttribute('role') === 'log' ? 4000 : 40;
    return { x: 0, y: 0, width: 800, height: h, top: 0, left: 0, bottom: h, right: 800, toJSON: () => ({}) };
  });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe('SubagentWidgets', () => {
  it('renders distinct status badges for subagent states', () => {
    const { rerender } = render(
      <SubagentStatusBadge
        item={{ turnOpen: true, waiting: false, hasPendingAsk: false, latestOutcome: ChatOutcome.UNSPECIFIED }}
      />,
    );
    expect(screen.getByText('Running')).toBeTruthy();

    rerender(
      <SubagentStatusBadge
        item={{ turnOpen: false, waiting: true, hasPendingAsk: true, latestOutcome: ChatOutcome.UNSPECIFIED }}
      />,
    );
    expect(screen.getByText('Needs parent reply')).toBeTruthy();

    rerender(
      <SubagentStatusBadge
        item={{ turnOpen: false, waiting: false, hasPendingAsk: false, latestOutcome: ChatOutcome.SUCCESS }}
      />,
    );
    expect(screen.getByText('Completed')).toBeTruthy();

    rerender(
      <SubagentStatusBadge
        item={{ turnOpen: false, waiting: false, hasPendingAsk: false, latestOutcome: ChatOutcome.FAILED }}
      />,
    );
    expect(screen.getByText('Failed')).toBeTruthy();
  });

  it('navigates when clicking a child in SubagentStrip and SubagentEventRow', () => {
    const onSelect = vi.fn<(conversationId: string) => void>();
    const child = create(ConversationSummarySchema, {
      conversationId: 'conv-child-1',
      title: 'security-audit',
      turnOpen: true,
      sessionType: 'subagent',
      parentConversationId: 'conv-parent',
    });
    render(<SubagentStrip items={[child]} onSelect={onSelect} />);
    fireEvent.click(screen.getByText('security-audit'));
    expect(onSelect).toHaveBeenCalledWith('conv-child-1');

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const rows = savedRows([
      create(ChatItemSchema, {
        pos: create(ChatPositionSchema, { commitIndex: 1n, partIndex: 0 }),
        content: {
          case: 'subagentEvent',
          value: create(ChatSubagentEventSchema, {
            kind: ChatSubagentEventKind.COMPLETED,
            subagentId: 'asess_child_1',
            childConversationId: 'conv-child-1',
            childName: 'security-audit',
            summary: 'All checks passed',
          }),
        },
      }),
    ]);
    render(
      <QueryClientProvider client={client}>
        <ChatTranscript
          session={session}
          revertClock={0n}
          headCommitIndex={1n}
          stableItems={rows}
          tailItems={[]}
          readOnly={false}
          sentVersion={0}
          onWorkConflict={() => {}}
          loadingOlder={false}
          onSelectConversation={onSelect}
        />
      </QueryClientProvider>,
    );
    fireEvent.click(screen.getByText('View subagent'));
    expect(onSelect).toHaveBeenCalledTimes(2);
    expect(onSelect).toHaveBeenLastCalledWith('conv-child-1');
  });
});
