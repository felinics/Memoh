import {
  parseApiError,
  type ChatItem,
  type ChatPosition,
  type ChatWorkGroup,
  type GetChatWorkResponse,
} from '@memoh/api-sdk';
import { useQueries, type UseQueryResult } from '@tanstack/react-query';
import { useCallback, useEffect, useMemo, useState } from 'react';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { chatClient, earlier, isReturnWithdrawalError, readForTenant, type ChatSession } from './chatHistory';
import type { ChatRow } from './chatTurn';

interface Scope {
  session: ChatSession;
  revertClock: bigint;
  active: boolean;
  onWorkConflict: (clock: bigint) => void;
  onAccessLost?: () => void;
}

export type DisplayRow = ChatRow & {
  parentKey?: string;
  depth?: number;
  anchorable?: boolean;
  disclosure?: { expanded: boolean; toggle: () => void; count?: bigint; loading?: boolean };
  page?: { error?: unknown; paused: boolean; loading: boolean; load?: () => void };
};

type Range = Pick<ChatWorkGroup, 'first' | 'last' | 'openPage'> & { before?: ChatPosition };
type Branch = { key: string; group: ChatWorkGroup };
type Page = GetChatWorkResponse;
const position = (p?: ChatPosition) => p && `${p.commitIndex}:${p.partIndex}`;
const start = (row?: ChatItem) => row?.progressWork?.first ?? row?.pos;

// Segments continue before a header in the same fixed span. Details (and
// legacy servers) continue at the first unread position, including tail growth.
function continuation(page: Page, range: Range, end?: ChatPosition, oldest?: ChatPosition): Range | undefined {
  const { first, last, before } = range;
  if (!first || !last || !end) return;
  if (page.segmented) {
    const next = page.nextBefore;
    if (!next || earlier(next, first) || earlier(last, next) || (before && !earlier(next, before))) return;
    return oldest && earlier(oldest, next) ? { first, last: end, before: oldest } : { first, last, before: next };
  }
  const next = page.nextFirst;
  if (next)
    return earlier(first, next) && !earlier(last, next) && !earlier(end, next) ? { first: next, last: end } : undefined;
  if (!earlier(last, end)) return;
  const after =
    last.partIndex === 0x7fffffff
      ? { ...last, commitIndex: last.commitIndex + 1n, partIndex: 0 }
      : { ...last, partIndex: last.partIndex + 1 };
  return { first: after, last: end };
}

// A note covers its preceding work. Only the prefix strictly before that
// interval survives replacement, whether the overlap is within or across pages.
function prefix(items: ChatItem[], boundary?: ChatPosition) {
  if (!boundary) return items;
  const i = items.findIndex(({ pos }) => pos && !earlier(pos, boundary));
  return i < 0 ? items : items.slice(0, i);
}

function windowFor({ first, last, openPage }: Range, saved?: Range[]): Range[] {
  const old = saved?.[0];
  if (!saved || !old) return [{ first, last, openPage }];
  if (position(last) === position(old.last) || !old.openPage) return saved;
  // When the final work and sealing anchor arrive together the replacement
  // head needs a read. Keep the old pages subscribed until that read succeeds.
  if (!openPage) return [{ first, last }, ...saved];
  const boundary = start(openPage.items[0]);
  if (!openPage.nextBefore || saved.length === 1 || !boundary || !old.last || earlier(old.last, boundary))
    return [{ first, last, openPage }];
  const keep = prefix(old.openPage.items, boundary);
  const page = keep.length
    ? { ...openPage, items: keep.concat(openPage.items), nextBefore: old.openPage.nextBefore }
    : openPage;
  return [{ first, last, openPage: page }, ...saved.slice(1)];
}

function selectPages(pages: UseQueryResult<Page>[]) {
  return pages.map(({ data, error, fetchStatus, refetch }) => ({ data, error, fetchStatus, refetch }));
}

// One observer per requested range, owned by the branch rather than its DOM.
function useBranches(scope: Scope, branches: Branch[], segmented: boolean) {
  const { session, revertClock, onAccessLost, onWorkConflict } = scope;
  const { userId, tenantId, conversationId } = session;
  const [windows, setWindows] = useState(new Map<string, Range[]>());
  const plans = useMemo(
    () =>
      branches.map(({ key, group }) => ({
        key,
        group,
        ranges: windowFor(group, windows.get(key)),
      })),
    [windows, branches],
  );
  const pages = useQueries({
    queries: plans.flatMap(({ ranges }) =>
      ranges.map(({ openPage, ...range }) => ({
        queryKey: [
          ...portalQueryKeys.currentTenant(tenantId),
          'chat',
          userId,
          conversationId,
          'work',
          String(revertClock),
          segmented,
          position(range.first),
          position(range.last),
          position(range.before),
        ],
        initialData: openPage,
        enabled: !openPage,
        staleTime: Infinity,
        gcTime: 0,
        queryFn: ({ signal }: { signal: AbortSignal }) =>
          readForTenant(session, signal, (options) =>
            chatClient.getChatWork({ conversationId, expectedRevertClock: revertClock, segmented, ...range }, options),
          ),
      })),
    ),
    combine: selectPages,
  });
  useEffect(() => {
    if (pages.some((p) => p.error && isReturnWithdrawalError(p.error))) onAccessLost?.();
    else if (pages.some((p) => p.error && parseApiError(p.error).code === 'agentcore.clock_conflict'))
      onWorkConflict(revertClock);
  }, [pages, onAccessLost, onWorkConflict, revertClock]);

  const results = useMemo(() => {
    let offset = 0;
    return new Map(
      plans.map(({ key, group, ranges }) => {
        const sealing = !!ranges[1]?.openPage;
        const current = pages[offset + (sealing ? 0 : ranges.length - 1)];
        const { data, error, fetchStatus, refetch } = current;
        const backward = sealing || !!pages[offset].data?.segmented;
        let boundary: ChatPosition | undefined;
        const chunks = ranges.map((range) => {
          const result = pages[offset++];
          const chunk = prefix((range.openPage ?? result.data)?.items ?? [], boundary);
          if (backward && chunk.length) boundary = start(chunk[0]);
          return chunk;
        });
        const items = (backward ? chunks.reverse() : chunks)
          .flat()
          .filter(({ pos }) => !pos || !group.last || !earlier(group.last, pos));
        const next = data && continuation(data, ranges[ranges.length - 1], group.last, items[0]?.pos);
        const load = next
          ? () => setWindows((prev) => (prev.get(key) === ranges ? new Map(prev).set(key, [...ranges, next]) : prev))
          : undefined;
        const loading = fetchStatus !== 'idle';
        const page = {
          loading,
          paused: fetchStatus === 'paused',
          error,
          load: error ? () => void refetch({ cancelRefetch: false }) : load,
        };
        const follow = !loading && !error && data && !data.segmented && !data.nextFirst ? load : undefined;
        const retained = sealing && data ? windowFor({ ...group, openPage: data }, ranges.slice(1)) : ranges;
        return [key, { items, page, backward, follow, retained }] as const;
      }),
    );
  }, [plans, pages]);
  if (results.size !== windows.size || plans.some(({ key }) => results.get(key)?.retained !== windows.get(key))) {
    setWindows(new Map([...results].map(([key, b]) => [key, b.retained])));
  }
  useEffect(() => {
    for (const b of results.values()) b.follow?.();
  }, [results]);
  return results;
}

const noteKey = (item: ChatItem) => `note:${position(item.pos)}`;
function child({ pos, content }: ChatItem): ChatRow {
  const previewKey = content.case === 'tool' ? `tool:${content.value.instanceId}` : undefined;
  return { key: position(pos) ?? previewKey ?? '', pos, previewKey, content };
}

export function useWorkRows(rows: ChatRow[], scope: Scope) {
  const [choices, setChoices] = useState(new Map<string, boolean>());
  const open = useMemo(() => rows.findLast((r) => r.content.case === 'work' && r.content.value.openPage)?.key, [rows]);
  if (scope.active && open && !choices.has(open)) setChoices(new Map(choices).set(open, true));
  const disclosure = useCallback(
    (key: string, initial = false, count?: bigint) => {
      const expanded = choices.get(key) ?? initial;
      return { expanded, count, toggle: () => setChoices((prev) => new Map(prev).set(key, !expanded)) };
    },
    [choices],
  );

  const groups = useMemo(
    () =>
      scope.active
        ? rows.flatMap(({ key, content }) =>
            content.case === 'work' && choices.get(key) ? [{ key, group: content.value }] : [],
          )
        : [],
    [rows, choices, scope.active],
  );
  const outer = useBranches(scope, groups, true);
  const notes = useMemo(
    () =>
      [...outer.values()].flatMap((b) =>
        b.items.flatMap((item) =>
          item.progressWork && choices.get(noteKey(item)) ? [{ key: noteKey(item), group: item.progressWork }] : [],
        ),
      ),
    [outer, choices],
  );
  const inner = useBranches(scope, notes, false);

  const display = useMemo(() => {
    const out: DisplayRow[] = [];
    let openGroupKey: string | undefined;
    let openGroupExpanded = false;
    function emitPage(parentKey: string, depth: number, page?: DisplayRow['page']) {
      if (page && (page.load || page.loading || page.error))
        out.push({ key: `page:${parentKey}`, anchorable: false, content: { case: undefined }, parentKey, depth, page });
    }
    for (const row of rows) {
      if (row.content.case !== 'work') {
        if (row.content.case === 'tool' && !row.pos && openGroupKey) {
          if (openGroupExpanded) {
            out.push({ ...row, parentKey: openGroupKey, depth: 1 });
          }
          continue;
        }
        openGroupKey = undefined;
        openGroupExpanded = false;
        if (!row.hasNotice && !(row.content.case === 'outcome' && !row.content.value)) out.push(row);
        continue;
      }
      const { key } = row;
      const branch = outer.get(key);
      const baseControl = scope.active ? disclosure(key) : undefined;
      const groupControl = baseControl
        ? { ...baseControl, loading: !!branch?.page.loading && branch.items.length === 0 }
        : undefined;
      out.push({ ...row, disclosure: groupControl });
      if (row.content.value.openPage) {
        openGroupKey = key;
        openGroupExpanded = !!groupControl?.expanded;
      } else {
        openGroupKey = undefined;
        openGroupExpanded = false;
      }
      if (!branch) continue;
      const { items, backward, page } = branch;
      if (backward) emitPage(key, 1, page);
      // A legacy progress header owns the contiguous run since the previous
      // header. Segmented responses already contain that range, not its items.
      let from = 0;
      for (let i = 0; i < items.length; i++) {
        const item = items[i];
        if (item.content.case !== 'progress') {
          if (backward) out.push({ ...child(item), parentKey: key, depth: 1 });
          continue;
        }
        const note = noteKey(item);
        const local = backward ? [] : items.slice(from, i).map(child);
        from = i + 1;
        const span = item.progressWork;
        const count = span ? span.toolCount + span.reasoningCount + span.eventCount : BigInt(local.length);
        const baseNoteControl = count
          ? disclosure(
              note,
              local.some((r) => choices.get(r.previewKey ?? r.key)),
              count,
            )
          : undefined;
        const nested = baseNoteControl?.expanded ? inner.get(note) : undefined;
        const control = baseNoteControl
          ? { ...baseNoteControl, loading: !!nested?.page.loading && nested.items.length === 0 }
          : undefined;
        out.push({ ...child(item), key: note, parentKey: key, depth: 1, disclosure: control });
        if (!control?.expanded) continue;
        for (const action of nested?.items.map(child) ?? local) out.push({ ...action, parentKey: note, depth: 2 });
        emitPage(note, 2, nested?.page);
      }
      if (!backward) {
        for (const action of items.slice(from)) out.push({ ...child(action), parentKey: key, depth: 1 });
        emitPage(key, 1, page);
      }
    }
    return out;
  }, [rows, outer, inner, choices, disclosure, scope.active]);
  const openWorkExpanded = !!(open && choices.get(open));
  return { display, disclosure, openWorkKey: open, openWorkExpanded };
}
