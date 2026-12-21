import type { GetSiteMetaResponse, User } from '@memoh/api-sdk';
import { Avatar, FieldError, IconButton, InlineInput, SettingsRow, SettingsSection, Skeleton } from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Check, Pencil, X } from 'lucide-react';
import { useRef, useState } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useMessages } from '#shared/i18n';
import { signalCurrentPasskeyUserDetails, userIdToWebAuthnHandle } from '#shared/lib/webauthn';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

const MAX_DISPLAY_NAME_LENGTH = 120;

export interface ProfileCardProps {
  readonly user: User | undefined;
  readonly webAuthnRpId?: string;
  readonly loading?: boolean;
  readonly error?: unknown;
  /** Background refresh failure while previously loaded data stays on screen. */
  readonly refreshError?: unknown;
  readonly retrying?: boolean;
  readonly onRetry?: () => void;
}

export function ProfileCard({
  user,
  webAuthnRpId,
  loading = false,
  error = null,
  refreshError = null,
  retrying = false,
  onRetry,
}: ProfileCardProps) {
  const m = useMessages();
  const { applyFormError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();

  const [editingName, setEditingName] = useState<string | null>(null);
  const [editSessionKey, setEditSessionKey] = useState(0);
  const [inlineError, setInlineError] = useState<string | null>(null);
  const inputRef = useRef<HTMLInputElement>(null);
  const savingRef = useRef(false);

  const displayName = user?.displayName ?? '';

  const updateProfileMutation = useMutation({
    mutationFn: (input: { readonly nextName: string; readonly rawDraft: string }) =>
      accountClient.updateMyProfile({ displayName: input.nextName }),
    onSuccess(resp, variables) {
      setInlineError(null);
      const rpId = (
        webAuthnRpId ??
        queryClient.getQueryData<GetSiteMetaResponse>(portalQueryKeys.siteMeta)?.capabilities?.webauthnRpId ??
        ''
      ).trim();
      const updatedUser = resp?.user ?? user;
      const userHandle = userIdToWebAuthnHandle(updatedUser?.id ?? user?.id);
      const email = (updatedUser?.email ?? user?.email ?? '').trim();
      const updatedDisplayName = (updatedUser?.displayName ?? variables.nextName ?? '').trim();
      if (rpId && userHandle && email) {
        void signalCurrentPasskeyUserDetails(rpId, userHandle, email, updatedDisplayName);
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.me });
      toast.success(m.common_saved());
    },
    onError(mutationError, variables) {
      let fieldMessage: string | null = null;
      const result = applyFormError(mutationError, {
        fields: ['displayName'] as const,
        aliases: { display_name: 'displayName' },
        setError(_field, err) {
          fieldMessage = err.message ?? null;
        },
        fieldLabels: {
          display_name: m.account_displayName(),
        },
        fallback: m.common_unknownError(),
      });
      const message = fieldMessage ?? result.summary ?? m.common_unknownError();
      setInlineError(message);
      setEditingName(variables.rawDraft);
      setEditSessionKey((prev) => prev + 1);
      if (result.summary) {
        toast.error(result.summary);
      }
    },
    onSettled() {
      savingRef.current = false;
    },
  });

  function startEditing() {
    setInlineError(null);
    setEditingName(displayName);
    setEditSessionKey((prev) => prev + 1);
  }

  function handleCommit(rawValue: string) {
    if (savingRef.current || updateProfileMutation.isPending) return;
    const trimmed = rawValue.trim();
    if (trimmed.length > MAX_DISPLAY_NAME_LENGTH) {
      setInlineError(m.error_violation_max_length_max({ max: String(MAX_DISPLAY_NAME_LENGTH) }));
      setEditingName(rawValue);
      setEditSessionKey((prev) => prev + 1);
      return;
    }
    if (trimmed === displayName.trim()) {
      setInlineError(null);
      setEditingName(null);
      return;
    }
    // InlineInput settles on blur or Enter. A failed save mounts a fresh input
    // with the attempted draft so the user can correct it and retry.
    savingRef.current = true;
    setInlineError(null);
    setEditingName(null);
    updateProfileMutation.mutate({ nextName: trimmed, rawDraft: rawValue });
  }

  function handleCancel() {
    setInlineError(null);
    setEditingName(null);
  }

  const effectiveDisplayName = updateProfileMutation.isPending ? updateProfileMutation.variables.nextName : displayName;
  const identityName = (effectiveDisplayName || user?.email || '').trim();

  if (loading) {
    return (
      <SettingsSection>
        <SettingsRow summary>
          <div className="flex min-w-0 flex-1 items-center gap-4">
            <Skeleton className="size-14 shrink-0 rounded-full" />
            <div className="min-w-0 flex-1 space-y-1.5">
              <Skeleton className="h-4 w-36" />
              <Skeleton className="h-3 w-48" />
            </div>
          </div>
        </SettingsRow>
      </SettingsSection>
    );
  }

  if (error) {
    return (
      <SettingsSection>
        <QueryErrorState compact error={error} onRetry={onRetry} retrying={retrying} />
      </SettingsSection>
    );
  }

  return (
    <SettingsSection>
      {refreshError !== null && refreshError !== undefined && (
        <div className="p-3">
          <InlineRefreshErrorBanner error={refreshError} onRetry={onRetry} retrying={retrying} />
        </div>
      )}
      <SettingsRow summary>
        <div className="flex min-w-0 flex-1 items-center gap-4">
          <Avatar name={identityName || undefined} size="xl" />
          <div className="min-w-0 flex-1">
            <div className="flex h-8 items-center gap-1.5">
              {editingName !== null ? (
                <>
                  <div
                    role="presentation"
                    className="flex max-w-64 min-w-0 flex-1 max-md:max-w-none"
                    onKeyDown={(event) => {
                      if (event.key === 'Escape' && event.defaultPrevented) {
                        event.stopPropagation();
                        event.nativeEvent.stopPropagation();
                      }
                    }}
                  >
                    <InlineInput
                      key={editSessionKey}
                      ref={inputRef}
                      defaultValue={editingName}
                      allowEmpty
                      maxLength={MAX_DISPLAY_NAME_LENGTH}
                      selectOnMount
                      aria-label={m.account_displayName()}
                      aria-invalid={Boolean(inlineError)}
                      variant="field"
                      placeholder={user?.email || m.auth_displayNamePlaceholder()}
                      onCommit={handleCommit}
                      onCancel={handleCancel}
                    />
                  </div>
                  <IconButton
                    label={m.common_confirm()}
                    size="sm"
                    className="max-md:size-9"
                    disabled={updateProfileMutation.isPending}
                    onMouseDown={(event) => event.preventDefault()}
                    onClick={() => handleCommit(inputRef.current?.value ?? editingName)}
                  >
                    <Check size={14} strokeWidth={1.75} aria-hidden="true" />
                  </IconButton>
                  <IconButton
                    label={m.common_cancel()}
                    size="sm"
                    quiet
                    className="max-md:size-9"
                    disabled={updateProfileMutation.isPending}
                    onMouseDown={(event) => event.preventDefault()}
                    onClick={handleCancel}
                  >
                    <X size={14} strokeWidth={1.75} aria-hidden="true" />
                  </IconButton>
                </>
              ) : (
                <>
                  <span className="truncate text-[14.5px] font-medium text-ink">
                    {effectiveDisplayName || user?.email || '—'}
                  </span>
                  <IconButton
                    label={m.common_edit()}
                    size="sm"
                    quiet
                    className="shrink-0 opacity-0 transition-opacity group-hover/row:opacity-100 focus-visible:opacity-100 [@media(hover:none)]:opacity-100 max-md:size-9"
                    disabled={updateProfileMutation.isPending}
                    onClick={startEditing}
                  >
                    <Pencil size={13} strokeWidth={1.65} aria-hidden="true" />
                  </IconButton>
                </>
              )}
            </div>
            <FieldError message={inlineError ?? undefined} />
            {user?.email && <p className="mt-0.5 truncate text-[12.5px] text-ink-3 select-text">{user.email}</p>}
          </div>
        </div>
      </SettingsRow>
    </SettingsSection>
  );
}
