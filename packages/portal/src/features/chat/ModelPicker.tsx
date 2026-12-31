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
  CatalogAdmissionMode,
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
  if (target.modelDisabled || target.allKnownDisabled) {
    message = m.chat_model_disabled();
  } else if (target.effortUnavailable) {
    message = target.levels.length ? m.chat_model_probeNeedsDefault() : m.chat_model_effortRefresh();
  } else if (bound && target.ready && target.invalidBudget) {
    message = m.chat_model_invalidBudget();
  } else if (target.unavailable || (bound && target.ready && !target.valid)) {
    message =
      target.admission === CatalogAdmissionMode.EMPTY
        ? m.chat_model_empty()
        : target.needsCatalog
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
// NUL-prefixed sentinel cannot collide with valid model IDs or an unset '' value.
const CUSTOM_MODEL_OPTION = '\u0000custom';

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
  const [customModelId, setCustomModelId] = useState(
    target.providerId === providerId && target.custom ? target.model : '',
  );
  // Opening a branch reads its own authoritative catalog, never changes the committed target.
  const branch = useHttpModel(target.providers, { providerId }, 'chat');
  const { query, models, knownModels, admission, allowCustom, defaultModel, provider } = branch;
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
  if (admission === CatalogAdmissionMode.EMPTY) {
    return <MenuGroupLabel className="whitespace-normal">{m.chat_model_empty()}</MenuGroupLabel>;
  }
  if (admission === CatalogAdmissionMode.OPEN) {
    if (!allowCustom) {
      return <MenuGroupLabel className="whitespace-normal">{m.chat_model_noCatalog()}</MenuGroupLabel>;
    }
    const active = target.providerId === providerId;
    const openChoices = Array.from(knownModels.values());
    const hasDefaultChoice = !!defaultModel && !knownModels.has(defaultModel);
    return (
      <>
        {hasDefaultChoice && (
          <MenuItem
            key={defaultModel}
            title={defaultModel}
            checked={active && target.model === defaultModel}
            aria-current={active && target.model === defaultModel}
            trailing={m.chat_model_default()}
            onClick={() => {
              if (branch.isCurrent()) onChange({ providerId, model: defaultModel });
            }}
          >
            {defaultModel}
          </MenuItem>
        )}
        {openChoices.map((spec) => {
          const checked = active && target.model === spec.id;
          const label = modelOption(spec).label;
          return (
            <MenuItem
              key={spec.id}
              title={label}
              checked={checked}
              aria-current={checked}
              trailing={spec.id === defaultModel ? m.chat_model_default() : undefined}
              onClick={() => {
                if (branch.isCurrent()) onChange({ providerId, model: spec.id });
              }}
            >
              {label}
            </MenuItem>
          );
        })}
        <div className="grid gap-1.5 border-t border-card-border p-2">
          <span className="text-[11.5px] leading-snug text-ink-2">{m.chat_model_openCustomHint()}</span>
          <Input
            aria-label={m.chat_model_custom()}
            placeholder={m.chat_provider_probeModel()}
            className="font-mono"
            autoComplete="off"
            spellCheck={false}
            value={customModelId}
            onChange={(event) => setCustomModelId(event.target.value)}
            onKeyDown={(event) => {
              event.stopPropagation();
              if (event.key === 'Enter') {
                event.preventDefault();
                const trimmed = customModelId.trim();
                if (trimmed && branch.isCurrent()) {
                  onChange({ providerId, model: trimmed, custom: true });
                }
              }
            }}
          />
        </div>
      </>
    );
  }
  if (!models || !models.size) {
    return (
      <MenuGroupLabel className="whitespace-normal">
        {branch.allKnownDisabled
          ? m.chat_model_disabled()
          : branch.windowUnavailable
            ? m.chat_model_window()
            : m.chat_model_empty()}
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
  const { providerId, admission, allowCustom, models, knownModels, defaultModel, model, custom, ready } = target;
  if (admission === CatalogAdmissionMode.EMPTY) {
    return (
      <Select
        id={id}
        aria-label={m.chat_turn_model()}
        align="start"
        side={field ? 'bottom' : 'top'}
        variant={field ? 'field' : 'quiet'}
        value=""
        placeholder={m.chat_model_empty()}
        disabled
        options={[]}
        onValueChange={() => undefined}
      />
    );
  }
  if (custom && allowCustom) {
    const fallbackChoice = defaultModel || knownModels.keys().next().value || '';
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
        {fallbackChoice && (
          <IconButton
            type="button"
            tip
            label={m.chat_model_useDefault({ model: fallbackChoice })}
            disabled={disabled || !ready}
            onClick={() => onChange({ providerId, model: fallbackChoice, custom: false })}
          >
            <Undo2 size={15} aria-hidden="true" />
          </IconButton>
        )}
      </div>
    );
  }

  const openOptions = allowCustom
    ? [
        ...(defaultModel && !knownModels.has(defaultModel)
          ? [{ value: defaultModel, label: defaultModel, trailing: m.chat_model_default() }]
          : []),
        ...Array.from(knownModels.values(), (spec) => ({
          ...modelOption(spec),
          trailing: spec.id === defaultModel ? m.chat_model_default() : undefined,
        })),
        { value: CUSTOM_MODEL_OPTION, label: m.chat_model_custom() },
      ]
    : [];

  const options = models
    ? Array.from(models.values(), (spec) => ({
        ...modelOption(spec),
        trailing: spec.id === defaultModel ? m.chat_model_default() : undefined,
      }))
    : openOptions;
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
      onValueChange={(value) =>
        onChange({
          providerId,
          model: value === CUSTOM_MODEL_OPTION ? '' : value,
          custom: value === CUSTOM_MODEL_OPTION,
        })
      }
    />
  );
}
