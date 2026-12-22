import type { GetMeResponse, GetSiteMetaResponse, SiteCapabilities, User } from '@memoh/api-sdk';
import { FieldError, IconButton, InlineEditField, SettingsRow, SettingsSection, Skeleton } from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Pencil } from 'lucide-react';
import { useEffect, useRef, useState } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { FEATURE_IAM_AVATAR_UPLOAD, hasSiteFeature } from '#shared/auth/capabilities';
import { useMessages } from '#shared/i18n';
import { signalCurrentPasskeyUserDetails, userIdToWebAuthnHandle } from '#shared/lib/webauthn';
import { AvatarEditor, type AvatarUploadPayload } from '#shared/ui/AvatarEditor';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

const MAX_DISPLAY_NAME_LENGTH = 120;

export interface ProfileCardProps {
  readonly user: User | undefined;
  readonly capabilities?: SiteCapabilities;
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
  capabilities,
  webAuthnRpId,
  loading = false,
  error = null,
  refreshError = null,
  retrying = false,
  onRetry,
}: ProfileCardProps) {
  const m = useMessages();
  const { applyFormError, formatError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();

  const [editing, setEditing] = useState(false);
  const [inlineError, setInlineError] = useState<string | null>(null);
  const savingRef = useRef(false);
  const mountedRef = useRef(true);
  const activeUserIdRef = useRef<string | null>(user?.id ?? null);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  useEffect(() => {
    activeUserIdRef.current = user?.id ?? null;
  }, [user?.id]);

  const displayName = user?.displayName ?? '';

  const updateProfileMutation = useMutation({
    mutationFn: (input: { readonly nextName: string }) =>
      accountClient.updateMyProfile({ displayName: input.nextName }),
    onSuccess(resp, variables) {
      setInlineError(null);
      setEditing(false);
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
    onError(mutationError) {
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
      setInlineError(fieldMessage ?? result.summary ?? m.common_unknownError());
    },
    onSettled() {
      savingRef.current = false;
    },
  });

  function isSameActingUser(actingUserId: string | null): boolean {
    if (!mountedRef.current) return false;
    if (!actingUserId) return true;
    if (activeUserIdRef.current !== actingUserId) return false;
    const cachedMe = queryClient.getQueryData<GetMeResponse>(portalQueryKeys.me);
    return cachedMe?.user?.id === actingUserId;
  }

  function applyUserAvatarUpdate(updatedUser: User | undefined, actingUserId: string | null) {
    if (!isSameActingUser(actingUserId)) return;
    if (updatedUser) {
      queryClient.setQueryData<GetMeResponse>(portalQueryKeys.me, (prev) =>
        prev ? { ...prev, user: updatedUser } : prev,
      );
    }
    void queryClient.invalidateQueries({ queryKey: portalQueryKeys.me });
    void queryClient.invalidateQueries({ queryKey: portalQueryKeys.tenantMembersAll });
    toast.success(m.common_saved());
  }

  const uploadAvatarMutation = useMutation({
    mutationFn: ({ payload }: { readonly payload: AvatarUploadPayload; readonly actingUserId: string | null }) =>
      accountClient.uploadMyAvatar({
        imageData: payload.imageData,
        contentType: payload.contentType,
      }),
    onSuccess(resp, variables) {
      applyUserAvatarUpdate(resp?.user, variables.actingUserId);
    },
    onError(mutationError, variables) {
      if (!isSameActingUser(variables.actingUserId)) return;
      toast.error(formatError(mutationError, m.common_unknownError()));
    },
  });

  const deleteAvatarMutation = useMutation({
    mutationFn: (_variables: { readonly actingUserId: string | null }) => accountClient.deleteMyAvatar({}),
    onSuccess(resp, variables) {
      applyUserAvatarUpdate(resp?.user, variables.actingUserId);
    },
    onError(mutationError, variables) {
      if (!isSameActingUser(variables.actingUserId)) return;
      toast.error(formatError(mutationError, m.common_unknownError()));
    },
  });

  function startEditing() {
    setInlineError(null);
    setEditing(true);
  }

  function handleCommit(rawValue: string) {
    if (savingRef.current || updateProfileMutation.isPending) return;
    const trimmed = rawValue.trim();
    if (trimmed.length > MAX_DISPLAY_NAME_LENGTH) {
      setInlineError(m.error_violation_max_length_max({ max: String(MAX_DISPLAY_NAME_LENGTH) }));
      return;
    }
    if (trimmed === displayName.trim()) {
      setInlineError(null);
      setEditing(false);
      return;
    }
    savingRef.current = true;
    setInlineError(null);
    updateProfileMutation.mutate({ nextName: trimmed });
  }

  function handleCancel() {
    if (savingRef.current || updateProfileMutation.isPending) return;
    setInlineError(null);
    setEditing(false);
  }

  const effectiveDisplayName = updateProfileMutation.isPending ? updateProfileMutation.variables.nextName : displayName;
  const identityName = (effectiveDisplayName || user?.email || '').trim();
  const canEditAvatar = Boolean(user) && hasSiteFeature(capabilities, FEATURE_IAM_AVATAR_UPLOAD);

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
          <AvatarEditor
            shape="circle"
            size="xl"
            src={user?.avatarUrl || null}
            name={identityName || undefined}
            editable={canEditAvatar}
            uploading={uploadAvatarMutation.isPending}
            deleting={deleteAvatarMutation.isPending}
            dialogTitle={m.avatar_change()}
            triggerLabel={m.avatar_change()}
            onUpload={(payload) => uploadAvatarMutation.mutateAsync({ payload, actingUserId: user?.id ?? null })}
            onDelete={() => deleteAvatarMutation.mutateAsync({ actingUserId: user?.id ?? null })}
          />
          <div className="min-w-0 flex-1">
            <div className="flex h-8 items-center gap-1.5">
              {editing ? (
                <InlineEditField
                  defaultValue={displayName}
                  allowEmpty
                  maxLength={MAX_DISPLAY_NAME_LENGTH}
                  selectOnMount
                  pending={updateProfileMutation.isPending}
                  confirmLabel={m.common_confirm()}
                  cancelLabel={m.common_cancel()}
                  aria-label={m.account_displayName()}
                  aria-invalid={Boolean(inlineError)}
                  placeholder={user?.email || m.auth_displayNamePlaceholder()}
                  onValueChange={() => {
                    if (inlineError) setInlineError(null);
                  }}
                  onCommit={handleCommit}
                  onCancel={handleCancel}
                />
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
