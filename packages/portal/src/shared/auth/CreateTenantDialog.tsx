import { zodResolver } from '@hookform/resolvers/zod';
import { Button, Dialog, DialogBody, DialogFooter, FieldStack, Input } from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { useId } from 'react';
import { useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { tenantClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { upsertMyTenantsCache } from '#shared/auth/tenantLifecycle';
import { useSwitchTenant } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';

const createTenantSchema = z.object({
  displayName: z.string().trim().min(1).max(120),
});

type CreateTenantFormValues = z.infer<typeof createTenantSchema>;

export interface CreateTenantDialogProps {
  readonly open: boolean;
  readonly onOpenChange: (open: boolean) => void;
  readonly onCreated?: (tenantId: string) => void;
}

export function CreateTenantDialog({ open, onOpenChange, onCreated }: CreateTenantDialogProps) {
  const m = useMessages();
  const { applyFormError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const switchTenant = useSwitchTenant();
  const inputId = useId();

  const createForm = useForm<CreateTenantFormValues>({
    resolver: zodResolver(createTenantSchema),
    defaultValues: { displayName: '' },
  });

  const watchedName = useWatch({ control: createForm.control, name: 'displayName' }) ?? '';

  const createTenantMutation = useMutation({
    mutationFn: (values: CreateTenantFormValues) =>
      tenantClient.createTenant({
        displayName: values.displayName,
      }),
    async onSuccess(resp) {
      onOpenChange(false);
      createForm.reset({ displayName: '' });
      const membership = resp.membership;
      const createdId = membership?.tenant?.id;
      if (membership && createdId) {
        await queryClient.cancelQueries({ queryKey: portalQueryKeys.myTenants });
        upsertMyTenantsCache(queryClient, membership);
        switchTenant(createdId);
        onCreated?.(createdId);
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTenants });
      toast.success(m.common_saved());
    },
    onError(mutationError) {
      const result = applyFormError(mutationError, {
        fields: ['displayName'] as const,
        aliases: { display_name: 'displayName' },
        setError: createForm.setError,
        fieldLabels: { display_name: m.tenant_name() },
        fallback: m.common_unknownError(),
      });
      if (result.summary) {
        toast.error(result.summary);
      }
    },
  });

  function handleOpenChange(next: boolean) {
    if (!next && createTenantMutation.isPending) return;
    if (!next) {
      createForm.reset({ displayName: '' });
    }
    onOpenChange(next);
  }

  return (
    <Dialog
      open={open}
      onOpenChange={handleOpenChange}
      title={<span data-sentry-unmask="">{m.tenant_createTenantTitle()}</span>}
      mobilePresentation="sheet"
      closeLabel={m.common_close()}
      loading={createTenantMutation.isPending}
    >
      <form
        className="flex min-h-0 flex-1 flex-col"
        noValidate
        onSubmit={(event) =>
          void createForm.handleSubmit((values) => {
            if (createTenantMutation.isPending) return;
            createTenantMutation.mutate(values);
          })(event)
        }
      >
        <DialogBody className="flex flex-col gap-3.5">
          <FieldStack
            label={<span data-sentry-unmask="">{m.tenant_name()}</span>}
            htmlFor={inputId}
            error={createForm.formState.errors.displayName?.message}
            required
          >
            <Input
              id={inputId}
              placeholder={m.tenant_name()}
              disabled={createTenantMutation.isPending}
              aria-invalid={Boolean(createForm.formState.errors.displayName)}
              {...createForm.register('displayName')}
            />
          </FieldStack>
        </DialogBody>
        <DialogFooter>
          <Button
            variant="secondary"
            size="sm"
            data-sentry-unmask=""
            disabled={createTenantMutation.isPending}
            onClick={() => handleOpenChange(false)}
          >
            {m.common_cancel()}
          </Button>
          <Button
            type="submit"
            variant="primary"
            size="sm"
            data-sentry-unmask=""
            loading={createTenantMutation.isPending}
            disabled={!watchedName.trim()}
          >
            {m.common_create()}
          </Button>
        </DialogFooter>
      </form>
    </Dialog>
  );
}
