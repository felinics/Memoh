import {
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
import { useRef, useState, type ReactNode } from 'react';
import { useMessages } from '#shared/i18n';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import {
  modelOptions,
  protocolLabels,
  targetLabel,
  tierLabel,
  useHttpModel,
  type HttpModel,
  type ModelSelection,
} from './providerApi';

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
    message = target.needsCatalog
      ? m.chat_model_noCatalog()
      : target.windowUnavailable
        ? m.chat_model_window()
        : !bound && target.models?.size === 0
          ? m.chat_model_empty()
          : m.chat_turn_unavailable();
  } else return <CatalogStatus query={target.query} />;
  return (
    <p role="alert" className="px-2 text-[13px] text-danger">
      {bound && target.provider && `${protocolLabels(m)[target.provider.protocol]}: `}
      {message}
    </p>
  );
}

interface PickerProps {
  target: HttpModel;
  onChange: (next: ModelSelection) => void;
  disabled?: boolean;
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

function ProviderModels({ target, providerId, onChange }: PickerProps & { providerId: string }) {
  const m = useMessages();
  const mobile = useIsMobileViewport();
  // Opening a branch reads its own authoritative catalog, never changes the committed target.
  const branch = useHttpModel(target.providers, { providerId }, 'chat');
  const { query, models, defaultModel, provider } = branch;
  if (branch.isAcp && branch.acpConfig) {
    const active = target.providerId === providerId;
    const currentOverrides = active ? { ...target.acpConfigOverrides } : { ...branch.acpConfig.defaultConfigOverrides };
    const activeModel = active ? target.model : (currentOverrides['model'] ?? '');
    const modelOpt = branch.acpOptions.find((opt) => opt.id === 'model');
    const otherOpts = branch.acpOptions.filter((opt) => opt.id !== 'model');

    function selectAcp(nextModel: string, extraOverrides?: Record<string, string>) {
      const merged: Record<string, string> = { ...currentOverrides, ...extraOverrides };
      if (nextModel) merged['model'] = nextModel;
      else delete merged['model'];
      onChange({ providerId, model: nextModel, acpConfigOverrides: merged });
    }

    return (
      <>
        {modelOpt && modelOpt.choices.length > 0 ? (
          modelOpt.choices.map((choice) => {
            const checked = active && activeModel === choice.value;
            const choiceLabel =
              choice.name && choice.name !== choice.value ? `${choice.name} (${choice.value})` : choice.value;
            const isDefault = choice.value === (branch.defaultModel || modelOpt.currentValue);
            return (
              <MenuItem
                key={choice.value}
                title={choice.description || choiceLabel}
                checked={checked}
                aria-current={checked}
                trailing={isDefault ? m.chat_model_default() : undefined}
                onClick={() => selectAcp(choice.value)}
              >
                {choiceLabel}
              </MenuItem>
            );
          })
        ) : (
          <MenuItem
            checked={active && activeModel === branch.defaultModel}
            aria-current={active && activeModel === branch.defaultModel}
            trailing={m.chat_model_default()}
            onClick={() => selectAcp(branch.defaultModel)}
          >
            {branch.defaultModel || m.chat_provider_acpDefaultModel()}
          </MenuItem>
        )}
        {otherOpts.length > 0 && (
          <>
            <MenuGroupLabel>{m.chat_provider_acpOptions()}</MenuGroupLabel>
            {otherOpts.map((opt) => {
              const optLabel = opt.name || opt.id;
              const currentVal = currentOverrides[opt.id] || opt.currentValue;
              return (
                <Branch
                  key={opt.id}
                  mobile={mobile}
                  label={optLabel}
                  checked={active && !!currentOverrides[opt.id]}
                  trailing={currentVal || undefined}
                  heading={m.chat_provider_acpChooseOption({ name: optLabel })}
                >
                  {() =>
                    opt.choices.map((choice) => {
                      const choiceChecked = active && currentVal === choice.value;
                      const choiceText = choice.name || choice.value;
                      return (
                        <MenuItem
                          key={choice.value}
                          title={choice.description || choiceText}
                          checked={choiceChecked}
                          aria-current={choiceChecked}
                          trailing={choice.value === opt.currentValue ? m.chat_model_default() : undefined}
                          onClick={() => selectAcp(activeModel, { [opt.id]: choice.value })}
                        >
                          {choiceText}
                        </MenuItem>
                      );
                    })
                  }
                </Branch>
              );
            })}
          </>
        )}
      </>
    );
  }
  if (query.isError) {
    return (
      <MenuItem closeOnClick={false} onClick={() => void query.refetch()} disabled={query.isFetching}>
        {m.common_retry()}
      </MenuItem>
    );
  }
  if (!branch.ready || !provider || provider.isAcp) {
    return <MenuGroupLabel>{query.isPaused ? m.error_offlineBanner() : m.common_loading()}</MenuGroupLabel>;
  }
  if (!models || !models.size) {
    return (
      <MenuGroupLabel className="whitespace-normal">
        {!models ? m.chat_model_noCatalog() : branch.windowUnavailable ? m.chat_model_window() : m.chat_model_empty()}
      </MenuGroupLabel>
    );
  }
  const active = target.providerId === providerId;
  const protocol = provider.protocol;
  const deepSeek = protocol === 'deepSeekResponses';
  const rows = Array.from(models.values(), (spec) => ({ spec, ...modelOptions(protocol, spec) }));
  const missingLevels = deepSeek && rows.some(({ levels }) => !levels.length);
  const items = rows.map(({ spec, levels, defaultLevel, tiers }) => {
    const model = spec.id;
    const label = modelOption(spec).label;
    const checked = active && target.model === model;
    if (deepSeek && !levels.length) {
      return (
        <MenuItem key={model} disabled checked={checked} title={m.chat_model_effortRefresh()}>
          {label}
        </MenuItem>
      );
    }
    const modelRow = { label, checked, trailing: model === defaultModel ? m.chat_model_default() : undefined };
    function service(row: Row, reasoningEffort?: string) {
      function choose(serviceTier?: string) {
        if (branch.isCurrent()) onChange({ providerId, model, reasoningEffort, serviceTier });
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

export function TargetPicker({ target, onChange, disabled }: PickerProps) {
  const m = useMessages();
  const mobile = useIsMobileViewport();
  const label = targetLabel(m, target);
  return (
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
        {target.providerOptions.map(({ value, label: providerName, isAcp, environmentOnline }) => (
          <Branch
            key={value}
            mobile={mobile}
            label={providerName}
            checked={value === target.providerId}
            trailing={isAcp ? (environmentOnline === false ? m.chat_provider_acpOffline() : 'ACP') : undefined}
            heading={m.chat_turn_model()}
          >
            {() => <ProviderModels target={target} providerId={value} onChange={onChange} />}
          </Branch>
        ))}
      </MenuContent>
    </Menu>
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
