import { Button, Checkbox, FieldError, Skeleton, cn } from '@memoh/ui';
import { useId } from 'react';
import { useScopeLabels } from '#shared/api/scopeContext';
import {
  formatScopeDomainLabel,
  lookupScopeLabel,
  type ScopeDomainLabelResolver,
  type ScopeLabelResolver,
} from '#shared/api/scopes';
import { useMessages, type PortalMessages } from '#shared/i18n';
import { groupScopesByDomain, haveSameScopeSet, type CredentialExpiryOption } from '#shared/lib/credentialScopes';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

export function resolveScopeDomainLabel(domain: string, m: PortalMessages): string {
  return formatScopeDomainLabel(domain, { messages: m });
}

export function resolveScopeLabel(scope: string, m: PortalMessages): string | null {
  return lookupScopeLabel(scope, { messages: m }) ?? null;
}

export function resolveExpiryOptionLabel(option: CredentialExpiryOption, m: PortalMessages): string {
  switch (option) {
    case '30d':
      return m.credential_expiry30Days();
    case '90d':
      return m.credential_expiry90Days();
    case '180d':
      return m.credential_expiry180Days();
    case '365d':
      return m.credential_expiry365Days();
    case 'never':
    default:
      return m.credential_expiryNever();
  }
}

export interface CredentialScopePickerProps {
  readonly grantableScopes: readonly string[];
  readonly selectedScopes: readonly string[];
  readonly defaultScopes: readonly string[];
  readonly loading?: boolean;
  readonly error?: unknown;
  readonly retrying?: boolean;
  readonly disabled?: boolean;
  readonly validationError?: string;
  /** Optional local domain label resolver merged ahead of PortalProviders and built-in OSS domains. */
  readonly resolveScopeDomain?: ScopeDomainLabelResolver;
  /** Optional local scope label resolver merged ahead of PortalProviders and built-in OSS scopes. */
  readonly resolveScopeLabel?: ScopeLabelResolver;
  readonly onRetry?: () => void;
  readonly onChange: (scopes: string[]) => void;
  readonly onResetDefault: () => void;
}

export function CredentialScopePicker({
  grantableScopes,
  selectedScopes,
  defaultScopes,
  loading = false,
  error = null,
  retrying = false,
  disabled = false,
  validationError,
  resolveScopeDomain: resolveScopeDomainProp,
  resolveScopeLabel: resolveScopeLabelProp,
  onRetry,
  onChange,
  onResetDefault,
}: CredentialScopePickerProps) {
  const m = useMessages();
  const baseId = useId();
  const { formatDomain, lookupScope } = useScopeLabels({
    resolveScopeDomain: resolveScopeDomainProp,
    resolveScopeLabel: resolveScopeLabelProp,
  });
  const groups = groupScopesByDomain(grantableScopes);
  const selectedSet = new Set(selectedScopes);
  const allGrantable = groups.flatMap((group) => group.scopes);
  const allSelected = allGrantable.length > 0 && selectedScopes.length === allGrantable.length;
  const isDefaultSelection = haveSameScopeSet(selectedScopes, defaultScopes);
  const controlsDisabled = disabled || loading || Boolean(error) || allGrantable.length === 0;

  function toggleScope(scope: string, checked: boolean) {
    if (disabled) return;
    const nextSet = new Set(selectedScopes);
    if (checked) {
      nextSet.add(scope);
    } else {
      nextSet.delete(scope);
    }
    onChange(allGrantable.filter((item) => nextSet.has(item)));
  }

  return (
    <div className="flex flex-col gap-1.5">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2">
          <span data-sentry-unmask="" className="text-[12.5px] font-medium text-ink-2">
            {m.credential_scopesLabel()}
            <span className="ml-0.5 text-danger" aria-hidden="true">
              *
            </span>
          </span>
          {!loading && !error && allGrantable.length > 0 && (
            <span className="text-[11.5px] text-ink-3">
              {m.credential_scopesSelectedCount({
                count: String(selectedScopes.length),
                total: String(allGrantable.length),
              })}
            </span>
          )}
        </div>
        <div className="flex items-center gap-1.5">
          <Button
            type="button"
            variant="ghost"
            size="xs"
            data-sentry-unmask=""
            disabled={controlsDisabled || allSelected}
            onClick={() => onChange([...allGrantable])}
          >
            {m.credential_scopesSelectAll()}
          </Button>
          <Button
            type="button"
            variant="ghost"
            size="xs"
            data-sentry-unmask=""
            disabled={controlsDisabled || isDefaultSelection}
            onClick={onResetDefault}
          >
            {m.credential_scopesResetDefault()}
          </Button>
        </div>
      </div>

      {loading ? (
        <div
          aria-busy="true"
          className="flex flex-col gap-3 rounded-[var(--radius-control)] border border-line bg-inset/50 p-3"
        >
          {[0, 1].map((groupIdx) => (
            <div key={groupIdx} className="flex flex-col gap-2">
              <Skeleton className="h-3.5 w-24" />
              <div className="flex flex-col gap-1.5 pl-0.5">
                <Skeleton className="h-4 w-52" />
                <Skeleton className="h-4 w-44" />
              </div>
            </div>
          ))}
        </div>
      ) : error ? (
        <div className="rounded-[var(--radius-control)] border border-line bg-inset/50">
          <QueryErrorState
            compact
            error={error}
            fallback={m.credential_scopesLoadError()}
            onRetry={onRetry}
            retrying={retrying}
          />
        </div>
      ) : groups.length === 0 ? (
        <div
          data-sentry-unmask=""
          className="rounded-[var(--radius-control)] border border-line bg-inset/50 p-3 text-[12.5px] text-ink-3"
        >
          {m.credential_scopesEmpty()}
        </div>
      ) : (
        <div className="flex max-h-56 flex-col gap-3 overflow-y-auto rounded-[var(--radius-control)] border border-line bg-inset/40 p-3">
          {groups.map((group) => (
            <fieldset key={group.domain} className="flex flex-col gap-1.5 border-0 p-0">
              <legend data-sentry-unmask="" className="mb-1 text-[11.5px] font-medium text-ink-3">
                {formatDomain(group.domain)}
              </legend>
              <div className="flex flex-col gap-1.5">
                {group.scopes.map((scope) => {
                  const checkboxId = `${baseId}-${scope}`;
                  const label = lookupScope(scope);
                  const checked = selectedSet.has(scope);
                  return (
                    <div key={scope} className="flex items-start gap-2.5">
                      <Checkbox
                        id={checkboxId}
                        checked={checked}
                        disabled={disabled}
                        onCheckedChange={(next) => toggleScope(scope, next)}
                        className="mt-0.5"
                      />
                      <label
                        htmlFor={checkboxId}
                        data-sentry-unmask=""
                        className={cn(
                          'flex min-w-0 flex-1 flex-col gap-0.5 select-none',
                          disabled ? 'cursor-not-allowed opacity-45' : 'cursor-pointer',
                        )}
                      >
                        {label ? (
                          <>
                            <span className="text-[13px] leading-snug text-ink">{label}</span>
                            <span className="font-mono text-[11.5px] text-ink-3">{scope}</span>
                          </>
                        ) : (
                          <span className="font-mono text-[12.5px] leading-snug text-ink">{scope}</span>
                        )}
                      </label>
                    </div>
                  );
                })}
              </div>
            </fieldset>
          ))}
        </div>
      )}

      <FieldError message={validationError} />
    </div>
  );
}
