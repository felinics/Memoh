import { Button, CalloutBanner, Checkbox, FieldError, Skeleton } from '@memoh/ui';
import { useId } from 'react';
import { formatErrorMessage } from '#shared/api/errors';
import { useMessages, type PortalMessages } from '#shared/i18n';
import {
  formatFallbackDomainTitle,
  groupScopesByDomain,
  haveSameScopeSet,
  type CredentialExpiryOption,
} from '#shared/lib/credentialScopes';

export function resolveScopeDomainLabel(domain: string, m: PortalMessages): string {
  switch (domain) {
    case 'iam':
      return m.credential_scopeGroup_iam();
    case 'notifications':
      return m.credential_scopeGroup_notifications();
    default:
      return formatFallbackDomainTitle(domain);
  }
}

export function resolveScopeLabel(scope: string, m: PortalMessages): string | null {
  switch (scope) {
    case 'iam:self:read':
      return m.credential_scope_iam_self_read();
    case 'iam:team:read':
      return m.credential_scope_iam_team_read();
    case 'iam:team:write':
      return m.credential_scope_iam_team_write();
    case 'iam:team:delete':
      return m.credential_scope_iam_team_delete();
    case 'iam:team:transfer':
      return m.credential_scope_iam_team_transfer();
    case 'iam:member:read':
      return m.credential_scope_iam_member_read();
    case 'iam:member:write':
      return m.credential_scope_iam_member_write();
    case 'iam:member:manage':
      return m.credential_scope_iam_member_manage();
    case 'iam:invitation:manage':
      return m.credential_scope_iam_invitation_manage();
    case 'iam:team_key:manage':
      return m.credential_scope_iam_team_key_manage();
    case 'notifications:inbox:read':
      return m.credential_scope_notifications_inbox_read();
    case 'notifications:inbox:write':
      return m.credential_scope_notifications_inbox_write();
    default:
      return null;
  }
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
  onRetry,
  onChange,
  onResetDefault,
}: CredentialScopePickerProps) {
  const m = useMessages();
  const baseId = useId();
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
          <span className="text-[12.5px] font-medium text-ink-2">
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
            disabled={controlsDisabled || allSelected}
            onClick={() => onChange([...allGrantable])}
          >
            {m.credential_scopesSelectAll()}
          </Button>
          <Button
            type="button"
            variant="ghost"
            size="xs"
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
        <div className="flex flex-col gap-2.5 rounded-[var(--radius-control)] border border-line bg-inset/50 p-3">
          <CalloutBanner tone="danger">{formatErrorMessage(error, m.credential_scopesLoadError())}</CalloutBanner>
          {onRetry && (
            <div className="flex justify-end">
              <Button type="button" variant="secondary" size="xs" loading={retrying} onClick={onRetry}>
                {m.common_retry()}
              </Button>
            </div>
          )}
        </div>
      ) : groups.length === 0 ? (
        <div className="rounded-[var(--radius-control)] border border-line bg-inset/50 p-3 text-[12.5px] text-ink-3">
          {m.credential_scopesEmpty()}
        </div>
      ) : (
        <div className="flex max-h-56 flex-col gap-3 overflow-y-auto rounded-[var(--radius-control)] border border-line bg-inset/40 p-3">
          {groups.map((group) => (
            <fieldset key={group.domain} className="flex flex-col gap-1.5 border-0 p-0">
              <legend className="mb-1 text-[11.5px] font-medium text-ink-3">
                {resolveScopeDomainLabel(group.domain, m)}
              </legend>
              <div className="flex flex-col gap-1.5">
                {group.scopes.map((scope) => {
                  const checkboxId = `${baseId}-${scope}`;
                  const label = resolveScopeLabel(scope, m);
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
                        className="flex min-w-0 flex-1 cursor-pointer flex-col gap-0.5 select-none"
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
