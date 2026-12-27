import {
  Button,
  Dialog,
  DialogBody,
  DialogFooter,
  FieldError,
  IconButton,
  Input,
  Menu,
  MenuContent,
  MenuGroupLabel,
  MenuItem,
  MenuSubmenu,
  MenuSubmenuContent,
  MenuSubmenuTrigger,
  MenuTrigger,
  Select,
  cn,
  selectQuietTriggerClass,
  useIsMobileViewport,
} from '@memoh/ui';
import type { UseQueryResult } from '@tanstack/react-query';
import { ArrowLeft, ChevronDown, Undo2 } from 'lucide-react';
import { useId, useLayoutEffect, useRef, useState, type ReactNode, type SubmitEvent } from 'react';
import { usePortalErrorFormatter, type PortalErrorFormatter } from '#shared/api/errorContext';
import { getMessages, useMessages } from '#shared/i18n';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import type { SubmissionResult } from './chatTurn';
import { modelOptions, targetLabel, tierLabel, useHttpModel, type HttpModel, type ModelSelection } from './providerApi';

export function queryError(query: UseQueryResult, compact = false) {
  if (!query.isError) return null;
  const props = { error: query.error, onRetry: () => void query.refetch(), retrying: query.isFetching };
  return query.data ? <InlineRefreshErrorBanner {...props} /> : <QueryErrorState compact={compact} {...props} />;
}

export function CatalogStatus({ query }: { query: UseQueryResult }) {
  const m = useMessages();
  if (query.isError || query.fetchStatus === 'idle') return queryError(query, true);
  return (
    <output className="px-2 text-[13px] text-ink-2">
      {query.isPaused ? m.error_offlineBanner() : m.common_loading()}
    </output>
  );
}

export function ModelStatus({ target, bound = false }: { target: HttpModel; bound?: boolean }) {
  const m = useMessages();
  if (target.providers.isError || (target.providerId && !target.providersReady)) {
    return <CatalogStatus query={target.providers} />;
  }
  let message: string;
  if (target.effortUnavailable) {
    message = target.levels.length ? m.chat_model_probeNeedsDefault() : m.chat_model_effortRefresh();
  } else if (bound && target.ready && target.invalidBudget) {
    message = m.chat_model_invalidBudget();
  } else if (target.unavailable || (bound && target.ready && !target.valid)) {
    message = !bound && target.models?.size === 0 ? m.chat_model_empty() : m.chat_turn_unavailable();
  } else return <CatalogStatus query={target.query} />;
  return (
    <p role="alert" className="px-2 text-[13px] text-danger">
      {message}
    </p>
  );
}

interface PickerProps {
  target: HttpModel;
  onChange: (next: ModelSelection) => void;
  disabled?: boolean;
}

interface TargetPickerProps extends Omit<PickerProps, 'onChange'> {
  onChange: (next: ModelSelection) => Promise<SubmissionResult | { status: 'local' }>;
  onRejection?: (messageId?: string) => void;
  onDismiss?: (messageId: string) => void;
  historyError?: ReactNode;
}

export function modelOption({ id, displayName }: { id: string; displayName: string }) {
  return {
    value: id,
    label: displayName && displayName !== id ? `${displayName} (${id})` : id,
    triggerLabel: id,
  };
}

const panelClass = 'max-h-[min(65dvh,var(--available-height))] w-72 max-w-[calc(100vw-1rem)] overflow-y-auto';

interface Row {
  label: string;
  checked: boolean;
  trailing?: string;
}

interface BranchProps extends Row {
  heading: string;
  mobile: boolean;
  children: () => ReactNode;
}

function Branch({ label, checked, trailing, heading, mobile, children }: BranchProps) {
  const m = useMessages();
  const [open, setOpen] = useState(false);
  const trigger = useRef<HTMLDivElement>(null);
  return (
    <MenuSubmenu open={open} onOpenChange={setOpen}>
      <MenuSubmenuTrigger
        ref={trigger}
        title={label}
        checked={checked}
        aria-current={checked}
        openOnHover={!mobile}
        trailing={trailing && <span className="max-w-36 truncate">{trailing}</span>}
      >
        {label}
      </MenuSubmenuTrigger>
      <MenuSubmenuContent className={panelClass} aria-label={heading} side={mobile ? 'bottom' : 'right'}>
        <MenuItem
          className="sticky top-0 bg-raised"
          icon={<ArrowLeft size={15} aria-hidden="true" />}
          trailing={heading}
          closeOnClick={false}
          onClick={() => {
            setOpen(false);
            trigger.current?.focus();
          }}
        >
          {m.common_back()}
        </MenuItem>
        {open && children()}
      </MenuSubmenuContent>
    </MenuSubmenu>
  );
}

function ProviderModels({
  target,
  providerId,
  onChange,
  onCustom,
}: TargetPickerProps & { providerId: string; onCustom: () => void }) {
  const m = useMessages();
  const mobile = useIsMobileViewport();
  // Opening a branch reads its own authoritative catalog, never changes the committed target.
  const branch = useHttpModel(target.providers, { providerId }, 'chat');
  const { query, models, defaultModel, provider } = branch;
  if (query.isError) {
    return (
      <MenuItem closeOnClick={false} onClick={() => void query.refetch()} disabled={query.isFetching}>
        {m.common_retry()}
      </MenuItem>
    );
  }
  if (!branch.ready || !provider) {
    return <MenuGroupLabel>{query.isPaused ? m.error_offlineBanner() : m.common_loading()}</MenuGroupLabel>;
  }
  if (models?.size === 0) return <MenuGroupLabel>{m.chat_model_empty()}</MenuGroupLabel>;
  const active = target.providerId === providerId;
  const protocol = provider.protocol;
  const rows = models ? [...models.keys()] : defaultModel ? [defaultModel] : [];
  const deepSeek = protocol === 'deepSeekResponses';
  let missingLevels = deepSeek && !models;
  const items = rows.map((model) => {
    const spec = models?.get(model);
    const { levels, defaultLevel, tiers } = modelOptions(protocol, spec);
    const label = spec ? modelOption(spec).label : model;
    const checked = active && target.model === model;
    if (deepSeek && !levels.length) {
      missingLevels = true;
      return (
        <MenuItem key={model} disabled checked={checked}>
          {label}
        </MenuItem>
      );
    }
    const modelRow = { label, checked, trailing: model === defaultModel ? m.chat_model_default() : undefined };
    function service(row: Row, reasoningEffort?: string) {
      function choose(serviceTier?: string) {
        if (branch.isCurrent()) void onChange({ providerId, model, reasoningEffort, serviceTier });
      }
      const key = reasoningEffort ?? model;
      if (tiers.length < 2) {
        return (
          <MenuItem
            key={key}
            title={row.label}
            checked={row.checked}
            aria-current={row.checked}
            trailing={row.trailing}
            onClick={() => choose()}
          >
            {row.label}
          </MenuItem>
        );
      }
      return (
        <Branch key={key} {...row} mobile={mobile} heading={m.chat_control_serviceTier()}>
          {() =>
            tiers.map((tier) => {
              const current = row.checked && (target.serviceTier ?? 'default') === tier;
              return (
                <MenuItem key={tier} checked={current} aria-current={current} onClick={() => choose(tier)}>
                  {tierLabel(m, tier)}
                </MenuItem>
              );
            })
          }
        </Branch>
      );
    }
    if (!levels.length) return service(modelRow);
    return (
      <Branch key={model} {...modelRow} mobile={mobile} heading={m.chat_model_chooseEffort()}>
        {() =>
          levels.map(({ value, label: formatLevel }) =>
            service(
              {
                label: formatLevel(m),
                checked: checked && target.reasoningEffort === value,
                trailing: value === defaultLevel ? m.chat_model_default() : undefined,
              },
              value,
            ),
          )
        }
      </Branch>
    );
  });
  return (
    <>
      {items}
      {missingLevels && <MenuGroupLabel>{m.chat_model_effortRefresh()}</MenuGroupLabel>}
      {!models && !deepSeek && (
        <MenuItem checked={active && target.custom} onClick={() => branch.isCurrent() && onCustom()}>
          {m.chat_model_custom()}
        </MenuItem>
      )}
    </>
  );
}

function TargetSummary({ model, effort, tier, text }: ReturnType<typeof targetLabel>) {
  if (!model) return <span className="min-w-0 flex-1 truncate text-left">{text}</span>;
  return (
    <span className="flex min-w-0 flex-auto flex-wrap items-baseline gap-x-2 text-left leading-4" title={text}>
      <span dir="auto" className="max-w-full truncate font-medium text-ink">
        {model}
      </span>
      {effort && <span className="text-xs text-ink-2">{effort}</span>}
      {tier && <span className="text-xs text-ink-2">{tier}</span>}
    </span>
  );
}

export function TargetPicker(props: TargetPickerProps) {
  const { target, onChange, disabled } = props;
  const m = useMessages();
  const mobile = useIsMobileViewport();
  const label = targetLabel(m, target);
  const [manual, setManual] = useState<ModelSelection>();
  return (
    <>
      <Menu disabled={disabled || !target.providersReady || !target.providerOptions.length}>
        <MenuTrigger
          render={
            <button
              type="button"
              title={label.text}
              aria-label={label.model ? `${m.chat_model_choose()} ${label.text}` : label.text}
              className={cn(selectQuietTriggerClass, 'h-auto min-h-7 py-1 max-md:h-auto max-md:min-h-9')}
            />
          }
        >
          <TargetSummary {...label} />
          <ChevronDown size={15} className="shrink-0" aria-hidden="true" />
        </MenuTrigger>
        <MenuContent className={panelClass} side="top" aria-label={m.chat_turn_provider()}>
          {target.providerOptions.map(({ value, label: providerName }) => (
            <Branch
              key={value}
              mobile={mobile}
              label={providerName}
              checked={value === target.providerId}
              heading={m.chat_turn_model()}
            >
              {() => (
                <ProviderModels
                  target={target}
                  providerId={value}
                  onChange={onChange}
                  onCustom={() =>
                    setManual({ providerId: value, model: value === target.providerId ? target.model : '' })
                  }
                />
              )}
            </Branch>
          ))}
        </MenuContent>
      </Menu>
      {manual && (
        <CustomModel
          {...props}
          initial={manual}
          close={() => setManual((current) => (current === manual ? undefined : current))}
        />
      )}
    </>
  );
}

type ModelSubmission = { status: 'pending' } | Extract<SubmissionResult, { status: 'rejected' | 'notSent' }>;

function modelErrors(failure: ModelSubmission | undefined, { applyFormError, locale }: PortalErrorFormatter) {
  if (!failure || failure.status === 'pending') return {};
  const m = getMessages(locale);
  if (failure.status === 'notSent') {
    return { summary: failure.reason === 'offline' ? m.error_offlineBanner() : m.chat_model_notSent() };
  }
  let fieldError: string | undefined;
  const { summary, described } = applyFormError(failure.error, {
    fields: ['model'],
    setError: (_, error) => {
      fieldError = error.message;
    },
  });
  if (described.apiError?.code === 'llmrequests.invalid_input') {
    const invalid = described.violations.find((v) => v.field === 'model' && v.code === 'invalid_format');
    if (invalid) fieldError = fieldError?.replace(invalid.reason, m.chat_model_invalidId());
  }
  return { fieldError, summary };
}

function CustomModel({
  target,
  initial,
  disabled,
  onChange,
  onRejection,
  onDismiss,
  historyError,
  close,
}: TargetPickerProps & { initial: ModelSelection; close: () => void }) {
  const m = useMessages();
  const [model, setModel] = useState(initial.model ?? '');
  const providerId = initial.providerId;
  const original = providerId === target.providerId && model === initial.model;
  const draft = useHttpModel(
    target.providers,
    { providerId, model: original ? model : model.trim() },
    original ? 'bound' : 'chat',
  );
  const input = useRef<HTMLInputElement>(null);
  const errorId = useId();
  const [submission, setSubmission] = useState<ModelSubmission>();
  const { fieldError, summary } = modelErrors(submission, usePortalErrorFormatter());
  const waiting = submission?.status === 'pending';
  const locked = waiting || disabled || !draft.ready || !!draft.models;
  const rejectedId = submission?.status === 'rejected' ? submission.messageId : undefined;
  // A readback can replace the picker. Only the mounted editor owns its rejection.
  useLayoutEffect(() => {
    if (!rejectedId) return undefined;
    onRejection?.(rejectedId);
    return () => onRejection?.();
  }, [onRejection, rejectedId]);
  const focused = useRef<string>(undefined);
  useLayoutEffect(() => {
    if (!locked && fieldError && rejectedId && focused.current !== rejectedId) {
      input.current?.focus();
      focused.current = rejectedId;
    }
  }, [locked, fieldError, rejectedId]);

  // Block a second form event even before React commits the pending state.
  const submitting = useRef(false);
  function dismiss() {
    if (rejectedId) onDismiss?.(rejectedId);
  }

  function cancel() {
    if (submitting.current) return;
    dismiss();
    close();
  }

  async function confirm(event: SubmitEvent<HTMLFormElement>) {
    event.preventDefault();
    event.stopPropagation();
    if (submitting.current) return;
    if (locked || !draft.canSubmit()) {
      setSubmission({ status: 'notSent', reason: 'unavailable' });
      return;
    }
    submitting.current = true;
    dismiss();
    setSubmission({ status: 'pending' });
    const result = await onChange({ providerId, model: draft.model });
    if (result.status === 'rejected' || result.status === 'notSent') {
      submitting.current = false;
      setSubmission(result);
    } else close();
  }

  return (
    <Dialog
      open
      loading={waiting}
      title={m.chat_model_custom()}
      description={draft.provider?.label}
      onOpenChange={(open) => !open && cancel()}
    >
      <form className="flex min-h-0 flex-col" onSubmit={(event) => void confirm(event)}>
        <DialogBody>
          {historyError}
          <Input
            ref={input}
            aria-label={m.chat_provider_probeModel()}
            aria-invalid={!!fieldError}
            aria-describedby={fieldError ? errorId : undefined}
            autoComplete="off"
            spellCheck={false}
            value={model}
            disabled={locked}
            onChange={(event) => {
              dismiss();
              setSubmission(undefined);
              setModel(event.target.value);
            }}
          />
          <FieldError id={errorId} message={fieldError} className="mt-0 text-[13px] leading-normal" />
          <FieldError message={summary} className="mt-0 text-[13px] leading-normal" />
          {draft.models?.size ? <p role="alert">{m.chat_model_choose()}</p> : <ModelStatus target={draft} />}
        </DialogBody>
        <DialogFooter>
          <Button type="button" variant="ghost" disabled={waiting} onClick={cancel}>
            {m.common_cancel()}
          </Button>
          <Button type="submit" variant="primary" disabled={locked || !draft.valid}>
            {m.common_confirm()}
          </Button>
        </DialogFooter>
      </form>
    </Dialog>
  );
}

export function ModelPicker({ target, onChange, disabled, field, id }: PickerProps & { id?: string; field?: boolean }) {
  const m = useMessages();
  const { providerId, models, defaultModel, model, custom, ready } = target;
  if (custom) {
    return (
      <div className="flex min-w-0 items-center gap-1">
        <Input
          id={id}
          aria-label={m.chat_provider_probeModel()}
          placeholder={m.chat_provider_probeModel()}
          className={field ? 'min-w-0' : 'min-w-0 max-w-56'}
          disabled={disabled || !ready}
          autoComplete="off"
          spellCheck={false}
          value={model}
          onChange={(event) => onChange({ providerId, model: event.target.value, custom: true })}
        />
        {defaultModel && (
          <IconButton
            type="button"
            tip
            label={m.chat_model_useDefault({ model: defaultModel })}
            disabled={disabled || !ready}
            onClick={() => onChange({ providerId, model: defaultModel })}
          >
            <Undo2 size={15} aria-hidden="true" />
          </IconButton>
        )}
      </div>
    );
  }

  const options = models
    ? Array.from(models.values(), (spec) => ({
        ...modelOption(spec),
        trailing: spec.id === defaultModel ? m.chat_model_default() : undefined,
      }))
    : defaultModel
      ? [
          { value: defaultModel, label: defaultModel, trailing: m.chat_model_default() },
          { value: '', label: m.chat_model_custom() },
        ]
      : [];
  return (
    <Select
      id={id}
      aria-label={m.chat_turn_model()}
      align="start"
      side={field ? 'bottom' : 'top'}
      variant={field ? 'field' : 'quiet'}
      value={model}
      placeholder={model || m.chat_turn_model()}
      disabled={disabled || !ready || !options.length}
      options={options}
      onValueChange={(value) => onChange({ providerId, model: value, custom: value === '' })}
    />
  );
}
