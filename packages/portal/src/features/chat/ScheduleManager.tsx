import { AgentScheduleService, createClient, isInvalidPageTokenError, type ConversationSchedule } from '@memoh/api-sdk';
import {
  AlertDialog,
  Button,
  Dialog,
  DialogBody,
  DialogFooter,
  FieldStack,
  Input,
  SettingsSection,
  Skeleton,
  Textarea,
} from '@memoh/ui';
import { useInfiniteQuery, useQueryClient } from '@tanstack/react-query';
import { useNavigate } from '@tanstack/react-router';
import { Plus } from 'lucide-react';
import { useId, useState, type ContextType, type FormEvent } from 'react';
import { toast } from 'sonner';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isTransientLoadError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { portalTransport } from '#shared/api/transport';
import { PORTAL_ROUTE_PATHS } from '#shared/deeplink/catalog';
import { useLocale, useMessages } from '#shared/i18n';
import { timestampToDate } from '#shared/lib/format';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import type { ChatSessions } from './ChatSessions';
import { currentTenant, readForTenant } from './chatHistory';
import { newChatId } from './chatTurn';
import { queryError } from './ModelPicker';
import { useChatMutation } from './providerApi';

export const scheduleClient = createClient(AgentScheduleService, portalTransport);
type Chats = NonNullable<ContextType<typeof ChatSessions>>;
type Change = Parameters<typeof scheduleClient.changeSchedule>[0];
// Keep uncertain writes across settings navigation, scoped to this tab's
// current account and team. An unrelated success must not erase another retry.
const pendingWrites = new WeakMap<Chats['drafts'], Map<string, { intent: string; requestId: string }>>();
function intentKey(input: Change) {
  return JSON.stringify(input, (_, value: unknown) => (typeof value === 'bigint' ? value.toString() : value));
}
// A different operation on the same definition supersedes its previous retry.
// Creates have no schedule ID yet, so their full normalized intent is the key.
function writeSlot(input: Change) {
  const action = input.action;
  if (action?.case === 'update') return action.value.scheduleId ?? '';
  if (action?.case === 'deleteScheduleId') return action.value;
  return intentKey(input);
}
type Panel = { kind: 'edit'; item?: ConversationSchedule } | { kind: 'delete'; item: ConversationSchedule };
const selectClass = 'w-full rounded-lg border border-card-border bg-surface px-3 py-2 text-sm text-ink';

function ruleFields(item?: ConversationSchedule) {
  const rule = item?.trigger?.rule;
  const cron = rule?.case === 'cron' ? rule.value : '';
  const [prefix, ...fields] = cron.split(' ');
  return {
    kind: rule?.case === 'at' ? 'at' : 'cron',
    at: rule?.case === 'at' ? rule.value : '',
    zone: prefix?.slice('CRON_TZ='.length) || Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC',
    expression: fields.join(' ') || '0 9 * * 1-5',
  };
}

function ScheduleRow({
  item,
  busy,
  open,
  panel,
  toggle,
}: {
  item: ConversationSchedule;
  busy: boolean;
  open: () => void;
  panel: (value: Panel) => void;
  toggle: () => void;
}) {
  const m = useMessages();
  const { locale } = useLocale();
  const { at, zone, expression } = ruleFields(item);
  const next = item.nextTriggerAt && timestampToDate(item.nextTriggerAt);
  let nextLabel = next?.toISOString();
  if (next) {
    try {
      nextLabel = next.toLocaleString(locale, { timeZone: at ? 'UTC' : zone, timeZoneName: 'short' });
    } catch {
      // An older browser may not know a zone accepted by the server.
    }
  }
  return (
    <li className="flex flex-wrap items-center gap-2 p-3.5">
      <div className="min-w-0 flex-[1_1_15rem] space-y-1">
        <p className="text-sm font-medium [overflow-wrap:anywhere]" dir="auto">
          {item.description}
        </p>
        <p className="text-xs text-ink-2 [overflow-wrap:anywhere]">
          {at ? (next ? m.schedule_once() : at) : `${expression} (${zone})`}
        </p>
        <p className="text-xs text-ink-2">{nextLabel ? m.schedule_next({ time: nextLabel }) : m.schedule_paused()}</p>
        <button
          type="button"
          className="block max-w-full truncate text-left text-xs underline underline-offset-2"
          onClick={open}
          title={item.conversationId}
        >
          {m.schedule_target()}: <bdi>{item.conversationPreview.trim() || item.conversationId}</bdi>
        </button>
      </div>
      <div className="flex flex-wrap gap-1">
        <Button size="xs" variant="ghost" disabled={busy} onClick={toggle}>
          {item.nextTriggerAt ? m.schedule_pause() : m.schedule_resume()}
        </Button>
        <Button size="xs" variant="ghost" disabled={busy} onClick={() => panel({ kind: 'edit', item })}>
          {m.common_edit()}
        </Button>
        <Button size="xs" variant="dangerGhost" disabled={busy} onClick={() => panel({ kind: 'delete', item })}>
          {m.common_delete()}
        </Button>
      </div>
    </li>
  );
}

export function ScheduleManager({ chats }: { chats: Chats }) {
  const m = useMessages();
  const { formatError } = usePortalErrorFormatter();
  const navigate = useNavigate();
  const client = useQueryClient();
  const { session } = chats;
  const key = [...portalQueryKeys.currentTenant(session.tenantId), 'chatSchedules', session.userId] as const;
  const query = useInfiniteQuery({
    queryKey: key,
    initialPageParam: '',
    queryFn: ({ signal, pageParam }) =>
      readForTenant(session, signal, (options) =>
        scheduleClient.listSchedules({ pageSize: 30, pageToken: pageParam }, options),
      ),
    getNextPageParam: ({ nextPageToken }) => nextPageToken || undefined,
    staleTime: 0,
  });
  const [panel, setPanel] = useState<Panel>();
  const [error, setError] = useState('');
  const reset = (value?: Panel) => {
    setPanel(value);
    setError('');
  };
  const invalidPage = isInvalidPageTokenError(query.error);
  const denied = query.isError && !isTransientLoadError(query.error);
  const mutation = useChatMutation<Change, Awaited<ReturnType<typeof scheduleClient.changeSchedule>>>(
    session.tenantId,
    [...key, 'write'],
    (input, options) => {
      const intent = intentKey(input);
      const pending = pendingWrites.get(chats.drafts) ?? new Map<string, { intent: string; requestId: string }>();
      const slot = writeSlot(input);
      const prior = pending.get(slot);
      const requestId = prior?.intent === intent ? prior.requestId : newChatId();
      pending.set(slot, { intent, requestId });
      pendingWrites.set(chats.drafts, pending);
      return scheduleClient.changeSchedule({ ...input, requestId }, options);
    },
    {
      onSuccess: (receipt, input) => {
        pendingWrites.get(chats.drafts)?.delete(writeSlot(input));
        reset();
        void client.cancelQueries({ queryKey: key, exact: true });
        void client.invalidateQueries({ queryKey: key, exact: true });
        toast.success(input.action?.case === 'deleteScheduleId' ? m.schedule_removed() : m.schedule_updated(), {
          description: receipt.schedule?.description,
        });
      },
      onError: (reason) => {
        if (panel?.kind === 'edit') setError(formatError(reason));
        else toast.error(formatError(reason));
        void client.invalidateQueries({ queryKey: key, exact: true });
      },
    },
  );
  const busy = mutation.isPending || !query.data;
  const rows = new Map<string, ConversationSchedule>();
  for (const page of query.data?.pages ?? []) for (const item of page.items) rows.set(item.scheduleId, item);
  if (denied || invalidPage)
    return (
      <QueryErrorState
        error={query.error}
        onResetPage={invalidPage ? () => void client.resetQueries({ queryKey: key, exact: true }) : undefined}
        onRetry={() => void query.refetch()}
      />
    );
  return (
    <SettingsSection
      unframed
      action={
        <Button size="sm" variant="primary" disabled={busy || query.isPending} onClick={() => reset({ kind: 'edit' })}>
          <Plus size={14} aria-hidden="true" />
          {m.schedule_add()}
        </Button>
      }
    >
      <p className="text-sm text-ink-2">{m.schedule_storage()}</p>
      {query.isPending && <Skeleton className="h-20 w-full" />}
      {queryError(query)}
      {query.data && (
        <ul className="divide-y divide-card-border rounded-[var(--radius-card)] border border-card-border bg-surface">
          {!rows.size && !query.hasNextPage && (
            <li className="p-6 text-center text-sm text-ink-2">{m.schedule_empty()}</li>
          )}
          {Array.from(rows.values()).map((item) => (
            <ScheduleRow
              key={item.scheduleId}
              item={item}
              busy={busy}
              panel={reset}
              open={() => {
                if (!currentTenant(session)) return;
                chats.select(item.conversationId);
                void navigate({ to: PORTAL_ROUTE_PATHS.chat, replace: true });
              }}
              toggle={() =>
                void mutation.submit({
                  conversationId: item.conversationId,
                  action: { case: 'update', value: { scheduleId: item.scheduleId, enabled: !item.nextTriggerAt } },
                })
              }
            />
          ))}
        </ul>
      )}
      {query.hasNextPage && (
        <Button variant="ghost" disabled={query.isFetching} onClick={() => void query.fetchNextPage()}>
          {m.common_showMore()}
        </Button>
      )}
      {panel?.kind === 'delete' && (
        <AlertDialog
          open
          title={m.schedule_delete()}
          description={m.schedule_deleteHint()}
          detail={panel.item.description}
          confirmLabel={m.common_delete()}
          loading={mutation.isPending}
          onOpenChange={(open) => {
            if (!open) reset();
          }}
          onConfirm={() => {
            if (!busy)
              void mutation.submit({
                conversationId: panel.item.conversationId,
                action: { case: 'deleteScheduleId', value: panel.item.scheduleId },
              });
          }}
        />
      )}
      {panel?.kind === 'edit' && (
        <ScheduleEditor
          chats={chats}
          item={panel.item}
          busy={mutation.isPending}
          error={error}
          close={() => reset()}
          save={(input) => mutation.submit(input)}
        />
      )}
    </SettingsSection>
  );
}

function ScheduleEditor({
  chats,
  item,
  busy,
  error,
  close,
  save,
}: {
  chats: Chats;
  item?: ConversationSchedule;
  busy: boolean;
  error: string;
  close: () => void;
  save: (input: Change) => Promise<void>;
}) {
  const m = useMessages();
  const id = useId();
  const { query, byId } = chats.directory;
  const initial = ruleFields(item);
  const [target, setTarget] = useState(
    item?.conversationId ?? (byId.has(chats.session.conversationId) ? chats.session.conversationId : ''),
  );
  const [name, setName] = useState(item?.description ?? '');
  const [message, setMessage] = useState(item?.message ?? '');
  const [kind, setKind] = useState(initial.kind);
  const [at, setAt] = useState(initial.at);
  const [zone, setZone] = useState(initial.zone);
  const [cron, setCron] = useState(initial.expression);
  const [delay, setDelay] = useState('600');
  const [invalid, setInvalid] = useState(false);
  const validTarget = item ? item.conversationId === target : byId.has(target) && !query.isError;
  const canonical = `CRON_TZ=${zone.trim()} ${cron.trim().split(/\s+/).join(' ')}`;
  const changed =
    !item || initial.kind !== kind || (kind === 'cron' ? canonical !== item.trigger?.rule.value : at !== initial.at);
  function submit(e: FormEvent) {
    e.preventDefault();
    if (!validTarget || busy || !name.trim() || !message.trim()) return;
    if (
      changed &&
      ((kind === 'cron' && (!zone.trim() || /\s/.test(zone.trim()) || !cron.trim())) ||
        (kind === 'delay' && (!/^\d+$/.test(delay) || !Number.isSafeInteger(Number(delay)) || Number(delay) < 1)) ||
        (kind === 'at' && !at.trim()))
    ) {
      setInvalid(true);
      return;
    }
    setInvalid(false);
    const trigger = !changed
      ? undefined
      : {
          rule:
            kind === 'cron'
              ? { case: 'cron' as const, value: canonical }
              : kind === 'delay'
                ? { case: 'delaySeconds' as const, value: BigInt(delay) }
                : { case: 'at' as const, value: at.trim() },
        };
    void save({
      conversationId: target,
      action: item
        ? {
            case: 'update',
            value: {
              scheduleId: item.scheduleId,
              description: name !== item.description ? name : undefined,
              message: message !== item.message ? message : undefined,
              trigger,
            },
          }
        : { case: 'create', value: { description: name, message, trigger } },
    });
  }
  return (
    <Dialog
      open
      title={item ? m.common_edit() : m.schedule_add()}
      description={m.schedule_storage()}
      loading={busy}
      onOpenChange={(open) => {
        if (!open) close();
      }}
    >
      <form onSubmit={submit}>
        <DialogBody>
          <div className="flex flex-col gap-4">
            <FieldStack label={m.schedule_target()} htmlFor={`${id}-target`}>
              <select
                className={selectClass}
                id={`${id}-target`}
                disabled={!!item || busy}
                value={validTarget ? target : ''}
                onChange={(e) => setTarget(e.target.value)}
              >
                {item ? (
                  <option value={target}>{item.conversationPreview || target}</option>
                ) : (
                  <>
                    <option value="">{m.schedule_choose()}</option>
                    {Array.from(byId.values()).map((c) => (
                      <option key={c.conversationId} value={c.conversationId}>
                        {c.preview.trim()
                          ? `${c.preview.slice(0, 60)} (${c.conversationId.slice(-8)})`
                          : c.conversationId}
                      </option>
                    ))}
                  </>
                )}
              </select>
              {!item && queryError(query, true)}
              {!item && query.isSuccess && !byId.size && !query.hasNextPage && <p>{m.schedule_noTargets()}</p>}
              {!item && query.hasNextPage && (
                <Button
                  type="button"
                  size="sm"
                  variant="ghost"
                  disabled={query.isFetching}
                  onClick={() => void query.fetchNextPage()}
                >
                  {m.chat_history_more()}
                </Button>
              )}
            </FieldStack>
            <FieldStack label={m.schedule_name()} htmlFor={`${id}-name`}>
              <Input
                id={`${id}-name`}
                value={name}
                required
                maxLength={160}
                disabled={busy}
                onChange={(e) => setName(e.target.value)}
              />
            </FieldStack>
            <FieldStack label={m.schedule_message()} htmlFor={`${id}-message`}>
              <Textarea
                id={`${id}-message`}
                rows={3}
                required
                maxLength={16000}
                value={message}
                disabled={busy}
                onChange={(e) => setMessage(e.target.value)}
              />
            </FieldStack>
            <FieldStack label={m.schedule_kind()} htmlFor={`${id}-kind`}>
              <select
                className={selectClass}
                id={`${id}-kind`}
                value={kind}
                disabled={busy}
                onChange={(e) => setKind(e.target.value)}
              >
                <option value="cron">{m.schedule_cron()}</option>
                <option value="at">{m.schedule_once()}</option>
                <option value="delay">{m.schedule_delay()}</option>
              </select>
            </FieldStack>
            {kind === 'cron' ? (
              <>
                <FieldStack label={m.schedule_expression()} htmlFor={`${id}-cron`}>
                  <Input
                    id={`${id}-cron`}
                    required
                    value={cron}
                    disabled={busy}
                    onChange={(e) => setCron(e.target.value)}
                  />
                </FieldStack>
                <FieldStack label={m.schedule_zone()} htmlFor={`${id}-zone`}>
                  <Input
                    id={`${id}-zone`}
                    required
                    placeholder="Asia/Shanghai"
                    value={zone}
                    disabled={busy}
                    onChange={(e) => setZone(e.target.value)}
                  />
                </FieldStack>
              </>
            ) : kind === 'at' ? (
              <FieldStack label={m.schedule_at()} htmlFor={`${id}-at`}>
                <Input
                  id={`${id}-at`}
                  placeholder="2030-01-01T09:00:00+08:00"
                  required
                  disabled={busy}
                  value={at}
                  onChange={(e) => setAt(e.target.value)}
                />
              </FieldStack>
            ) : (
              <FieldStack label={m.schedule_delaySeconds()} htmlFor={`${id}-delay`}>
                <Input
                  id={`${id}-delay`}
                  type="number"
                  min={1}
                  step={1}
                  required
                  disabled={busy}
                  value={delay}
                  onChange={(e) => setDelay(e.target.value)}
                />
              </FieldStack>
            )}
            {(invalid || error) && (
              <p role="alert" className="text-sm text-danger">
                {invalid ? m.schedule_invalid() : error}
              </p>
            )}
          </div>
        </DialogBody>
        <DialogFooter>
          <Button variant="ghost" type="button" disabled={busy} onClick={close}>
            {m.common_cancel()}
          </Button>
          <Button
            variant="primary"
            type="submit"
            disabled={
              busy ||
              !validTarget ||
              !name.trim() ||
              !message.trim() ||
              (!changed && name === item?.description && message === item.message)
            }
          >
            {m.common_save()}
          </Button>
        </DialogFooter>
      </form>
    </Dialog>
  );
}
