import {
  Button,
  CalloutBanner,
  Checkbox,
  Dialog,
  DialogBody,
  DialogFooter,
  FieldStack,
  Input,
  Select,
  Switch,
  Textarea,
} from '@memoh/ui';
import { useId, useRef, type ReactElement } from 'react';
import { Controller, useForm, useWatch } from 'react-hook-form';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { useMessages } from '#shared/i18n';
import { CatalogStatus, modelOption } from './ModelPicker';
import {
  deepSeekBaseUrl,
  editableProtocolFields,
  eligibleWindow,
  protocolLabels,
  providerDefaults,
  saveProvider,
  supportsChat,
  useAcpEnvironments,
  useModelCatalog,
  useProviderMutation,
  type LlmProvider,
  type ProviderFields,
  type SavedProvider,
} from './providerApi';

interface ProviderEditorProps {
  tenantId: string;
  provider?: LlmProvider;
  refreshError: ReactElement | null;
  onClose: () => void;
  onSaved: (result: SavedProvider) => void;
}

type ErrorField = keyof ProviderFields | 'root.key' | 'root.clearSecret';
const advancedFields: ErrorField[] = ['organization', 'apiVersion', 'betaHeaders', 'store'];

export function ProviderEditor({ tenantId, provider, refreshError, onClose, onSaved }: ProviderEditorProps) {
  const m = useMessages();
  const { applyFormError } = usePortalErrorFormatter();
  const id = useId();
  const keyInput = useRef<HTMLInputElement>(null);
  const advanced = useRef<HTMLDetailsElement>(null);
  const labels = protocolLabels(m);
  const protocols = Object.keys(labels).filter((key): key is ProviderFields['protocol'] =>
    Object.hasOwn(editableProtocolFields, key),
  );
  const {
    clearErrors,
    control,
    getValues,
    register,
    handleSubmit,
    reset,
    setError,
    setValue,
    formState: { errors, isSubmitting: submitting },
  } = useForm<ProviderFields>({
    defaultValues: providerDefaults(provider),
  });
  const [protocol, auth, enabled, clearSecret] = useWatch({
    control,
    name: ['protocol', 'auth', 'enabled', 'clearSecret'],
  });
  const isAcp = protocol === 'acp';
  const acpEnvs = useAcpEnvironments(isAcp && !provider);
  const acpEnvId = useWatch({ control, name: 'acpEnvironmentId' });
  const acpCurrentModel = useWatch({ control, name: 'defaultModel' });
  const acpCachedModelOption =
    provider?.protocolConfig.case === 'acp'
      ? provider.protocolConfig.value.cachedConfigOptions.find((opt) => opt.id === 'model')
      : undefined;
  const needsCustomUrl = !isAcp && (protocol === 'chatCompletions' || auth === 'none');
  const needsKey = !isAcp && auth === 'key' && enabled && !provider?.hasSecret;
  const canClear = !isAcp && provider?.hasSecret && (auth === 'none' || !enabled);
  const { query } = useModelCatalog(!isAcp ? provider?.id : undefined, 'http');
  const http = query.data?.case === 'http' ? query.data.value : undefined;
  const choices = http?.catalog?.models.filter(supportsChat).map(modelOption) ?? [];
  const modelsReady = query.isEnabled && query.isSuccess && query.fetchStatus === 'idle' && !!http;
  // Read the password only at dispatch, never from mutation variables or form state.
  const save = useProviderMutation(
    tenantId,
    (values: ProviderFields, options) =>
      saveProvider(options, provider, values, keyInput.current?.value.trim() || undefined),
    {
      onSuccess: (result) => (result ? onSaved(result) : onClose()),
      onError(error, values) {
        const prefix = editableProtocolFields[values.protocol];
        const { summary } = applyFormError<ErrorField>(error, {
          fields: [
            'displayName',
            'baseUrl',
            'defaultModel',
            'auth',
            'acpEnvironmentId',
            'acpCommand',
            'acpArgs',
            'root.key',
            'root.clearSecret',
            ...advancedFields,
          ],
          aliases: {
            display_name: 'displayName',
            base_url: 'baseUrl',
            default_model: 'defaultModel',
            auth_mode: 'auth',
            api_key: 'root.key',
            clear_secret: 'root.clearSecret',
            [`${prefix}.base_url`]: 'baseUrl',
            [`${prefix}.default_model`]: 'defaultModel',
            'deepseek_responses.base_url': 'baseUrl',
            'deepseek_responses.default_model': 'defaultModel',
            'responses.organization': 'organization',
            'chat_completions.organization': 'organization',
            'gemini_interactions.store': 'store',
            'messages.api_version': 'apiVersion',
            'messages.beta_headers': 'betaHeaders',
            'acp.environment_id': 'acpEnvironmentId',
            'acp.command': 'acpCommand',
            'acp.args': 'acpArgs',
          },
          setError(name, fieldError, options) {
            if (advanced.current && advancedFields.includes(name)) advanced.current.open = true;
            setError(name, fieldError, options);
          },
        });
        if (summary) setError('root.server', { message: summary });
      },
    },
  );

  const isSubmitting = submitting || save.isPending;
  const canSubmit = !refreshError && !isSubmitting;
  const clearError = errors.root?.clearSecret?.message;
  const summary = [!canClear && clearError, errors.root?.server?.message].filter(Boolean).join(' ');

  function editSecret(clear?: boolean) {
    clearErrors('root.key');
    clearErrors('root.clearSecret');
    if (clear !== undefined) setValue('clearSecret', clear);
  }

  function changeProtocol(next: ProviderFields['protocol']) {
    reset({
      ...providerDefaults(),
      displayName: getValues('displayName'),
      ownerScope: getValues('ownerScope'),
      enabled,
      protocol: next,
      auth: next === 'acp' ? 'none' : 'key',
      baseUrl: next === 'deepSeekResponses' ? deepSeekBaseUrl : '',
    });
  }

  function updateDefaultUrl(nextAuth: string) {
    const current = getValues('baseUrl').trim();
    if (current && !(protocol === 'deepSeekResponses' && current === deepSeekBaseUrl)) return;
    clearErrors('baseUrl');
    setValue('baseUrl', protocol === 'deepSeekResponses' && nextAuth === 'key' ? deepSeekBaseUrl : '');
  }

  async function submit(values: ProviderFields) {
    if (
      values.protocol !== 'acp' &&
      values.defaultModel &&
      values.defaultModel !== providerDefaults(provider).defaultModel &&
      (!modelsReady || !choices.some(({ value }) => value === values.defaultModel))
    ) {
      setError('defaultModel', { message: m.chat_provider_notListed() });
      return;
    }
    if (values.protocol !== 'acp' && values.auth === 'none' && provider?.hasSecret && !values.clearSecret) {
      setError('root.clearSecret', { message: m.chat_provider_confirmClear() });
      return;
    }
    if (needsKey && !keyInput.current?.value.trim()) {
      setError('root.key', { message: m.error_violation_required() });
      keyInput.current?.focus();
      return;
    }
    // Errors are mapped to fields by the mutation callback; keep the form submitting until settlement.
    await save.submit(values);
  }

  function defaultModelField() {
    const fieldId = `${id}-defaultModel`;
    return (
      <Controller
        control={control}
        name="defaultModel"
        render={({ field, fieldState }) => (
          <FieldStack
            label={m.chat_provider_model()}
            htmlFor={fieldId}
            error={fieldState.error?.message}
            hint={
              modelsReady && http.catalog && field.value && !choices.some((choice) => choice.value === field.value)
                ? m.chat_provider_notListed()
                : undefined
            }
          >
            <Select
              id={fieldId}
              ref={field.ref}
              variant="field"
              value={field.value}
              placeholder={field.value}
              aria-invalid={fieldState.invalid}
              disabled={isSubmitting || !modelsReady || (!choices.length && !field.value)}
              options={[{ value: '', label: m.chat_provider_noDefault() }, ...choices]}
              onValueChange={field.onChange}
            />
          </FieldStack>
        )}
      />
    );
  }

  return (
    <Dialog
      open
      size="lg"
      mobilePresentation="sheet"
      title={provider ? m.chat_provider_edit() : m.chat_provider_add()}
      loading={isSubmitting}
      onOpenChange={(open) => !open && onClose()}
    >
      <form
        className="flex min-h-0 flex-1 flex-col"
        autoComplete="off"
        noValidate
        onSubmit={(event) => (canSubmit ? void handleSubmit(submit)(event) : event.preventDefault())}
      >
        <DialogBody>
          {refreshError}
          <fieldset disabled={isSubmitting} className="grid min-w-0 gap-3 sm:grid-cols-2">
            <FieldStack
              label={m.chat_provider_name()}
              htmlFor={`${id}-name`}
              error={errors.displayName?.message}
              required
            >
              <Input
                id={`${id}-name`}
                invalid={!!errors.displayName}
                {...register('displayName', { validate: (name) => !!name.trim() || m.error_violation_required() })}
              />
            </FieldStack>
            <FieldStack label={m.chat_provider_protocol()} htmlFor={`${id}-protocol`}>
              <Controller
                control={control}
                name="protocol"
                render={({ field }) => (
                  <Select
                    id={`${id}-protocol`}
                    variant="field"
                    disabled={!!provider || isSubmitting}
                    value={field.value}
                    onValueChange={changeProtocol}
                    options={protocols.map((value) => ({ value, label: labels[value] }))}
                  />
                )}
              />
            </FieldStack>
            {!provider && (
              <FieldStack className="sm:col-span-2" label={m.chat_provider_scope()} htmlFor={`${id}-scope`}>
                <Controller
                  control={control}
                  name="ownerScope"
                  render={({ field }) => (
                    <Select
                      id={`${id}-scope`}
                      variant="field"
                      disabled={isSubmitting}
                      value={field.value}
                      onValueChange={field.onChange}
                      options={[
                        { value: 'tenant', label: m.chat_provider_scopeTenant() },
                        { value: 'user', label: m.chat_provider_scopeUser() },
                      ]}
                    />
                  )}
                />
              </FieldStack>
            )}
            {isAcp ? (
              <>
                <FieldStack
                  label={m.chat_provider_acpEnvironment()}
                  htmlFor={`${id}-acp-env`}
                  error={errors.acpEnvironmentId?.message}
                  required
                >
                  <Input
                    id={`${id}-acp-env`}
                    disabled={!!provider || isSubmitting}
                    invalid={!!errors.acpEnvironmentId}
                    {...register('acpEnvironmentId', {
                      validate: (val) => !!val.trim() || m.error_violation_required(),
                    })}
                  />
                  {!provider && (acpEnvs.data?.length ?? 0) > 0 && (
                    <div className="flex flex-wrap gap-1 pt-1">
                      {acpEnvs.data!.map((env) => (
                        <Button
                          key={env.workspaceId}
                          type="button"
                          size="xs"
                          variant={acpEnvId.trim() === env.workspaceId ? 'secondary' : 'ghost'}
                          disabled={isSubmitting}
                          onClick={() => {
                            clearErrors('acpEnvironmentId');
                            setValue('acpEnvironmentId', env.workspaceId, { shouldDirty: true });
                          }}
                        >
                          {env.name || env.workspaceId} (
                          {env.online ? m.chat_provider_acpOnline() : m.chat_provider_acpOffline()})
                        </Button>
                      ))}
                    </div>
                  )}
                </FieldStack>
                <FieldStack
                  label={m.chat_provider_acpCommand()}
                  htmlFor={`${id}-acp-cmd`}
                  error={errors.acpCommand?.message}
                  required
                >
                  <Input
                    id={`${id}-acp-cmd`}
                    placeholder="claude"
                    invalid={!!errors.acpCommand}
                    {...register('acpCommand', {
                      validate: (val) => !!val.trim() || m.error_violation_required(),
                    })}
                  />
                </FieldStack>
                <FieldStack
                  className="sm:col-span-2"
                  label={m.chat_provider_acpArgs()}
                  htmlFor={`${id}-acp-args`}
                  error={errors.acpArgs?.message}
                >
                  <Textarea id={`${id}-acp-args`} rows={2} invalid={!!errors.acpArgs} {...register('acpArgs')} />
                </FieldStack>
                <FieldStack
                  className="sm:col-span-2"
                  label={m.chat_provider_acpModel()}
                  htmlFor={`${id}-acp-model`}
                  error={errors.defaultModel?.message}
                >
                  <Input id={`${id}-acp-model`} invalid={!!errors.defaultModel} {...register('defaultModel')} />
                  {acpCachedModelOption && acpCachedModelOption.choices.length > 0 && (
                    <div className="flex flex-wrap gap-1 pt-1">
                      {acpCachedModelOption.choices.map((choice) => (
                        <Button
                          key={choice.value}
                          type="button"
                          size="xs"
                          variant={acpCurrentModel.trim() === choice.value ? 'secondary' : 'ghost'}
                          disabled={isSubmitting}
                          onClick={() => {
                            clearErrors('defaultModel');
                            setValue('defaultModel', choice.value, { shouldDirty: true });
                          }}
                        >
                          {choice.name || choice.value}
                        </Button>
                      ))}
                    </div>
                  )}
                </FieldStack>
              </>
            ) : (
              <>
                <FieldStack
                  className="sm:col-span-2"
                  label={m.chat_provider_url()}
                  htmlFor={`${id}-url`}
                  error={errors.baseUrl?.message}
                  required={needsCustomUrl}
                >
                  <Input
                    id={`${id}-url`}
                    type="url"
                    placeholder={needsCustomUrl ? undefined : m.chat_provider_defaultUrl()}
                    invalid={!!errors.baseUrl}
                    {...register('baseUrl', {
                      validate: (url) => {
                        if (!needsCustomUrl || url.trim()) return true;
                        if (protocol === 'chatCompletions') return m.chat_provider_compatibleUrl();
                        return m.chat_provider_customUrl();
                      },
                    })}
                  />
                </FieldStack>
                <FieldStack label={m.chat_provider_auth()} htmlFor={`${id}-auth`} error={errors.auth?.message}>
                  <Controller
                    control={control}
                    name="auth"
                    render={({ field }) => (
                      <Select
                        id={`${id}-auth`}
                        ref={field.ref}
                        variant="field"
                        value={field.value}
                        disabled={isSubmitting}
                        options={[
                          { value: 'key', label: m.chat_provider_key() },
                          { value: 'none', label: m.chat_provider_none() },
                        ]}
                        onValueChange={(value) => {
                          updateDefaultUrl(value);
                          clearErrors('auth');
                          field.onChange(value);
                          editSecret(false);
                        }}
                      />
                    )}
                  />
                </FieldStack>
              </>
            )}
            {auth === 'key' && !clearSecret && !isAcp && (
              <FieldStack
                label={m.chat_provider_key()}
                htmlFor={`${id}-key`}
                required={needsKey}
                error={errors.root?.key?.message}
              >
                <Input
                  key={protocol}
                  id={`${id}-key`}
                  ref={keyInput}
                  type="password"
                  autoComplete="new-password"
                  data-sentry-block=""
                  invalid={!!errors.root?.key}
                  onChange={() => editSecret()}
                  placeholder={provider?.hasSecret ? m.chat_provider_keep() : undefined}
                />
              </FieldStack>
            )}
            {canClear && (
              <FieldStack className="sm:col-span-2" error={clearError}>
                <label className="flex items-center gap-2 text-[13px] text-ink">
                  <Checkbox checked={clearSecret} disabled={isSubmitting} onCheckedChange={editSecret} />
                  {m.chat_provider_clear()}
                </label>
              </FieldStack>
            )}
            {!isAcp &&
              (provider ? (
                <div className="grid min-w-0 gap-3 sm:col-span-2">
                  <CatalogStatus query={query} />
                  {modelsReady && !choices.length && (
                    <p className="text-[13px] text-ink-2">
                      {!http.catalog
                        ? m.chat_model_noCatalog()
                        : http.catalog.models.some((spec) => !eligibleWindow(spec))
                          ? m.chat_model_window()
                          : m.chat_model_empty()}
                    </p>
                  )}
                  {defaultModelField()}
                </div>
              ) : (
                <p className="text-[13px] text-ink-2 sm:col-span-2">{m.chat_provider_discoverHint()}</p>
              ))}
            {protocol !== 'deepSeekResponses' && !isAcp && (
              <details key={protocol} ref={advanced} className="min-w-0 sm:col-span-2">
                <summary className="cursor-pointer text-[13px] font-medium text-ink">
                  {m.chat_provider_advanced()}
                </summary>
                <div className="mt-3 grid min-w-0 gap-3 sm:grid-cols-2">
                  {(protocol === 'responses' || protocol === 'chatCompletions') && (
                    <FieldStack
                      className="sm:col-span-2"
                      label={m.chat_provider_org()}
                      htmlFor={`${id}-org`}
                      error={errors.organization?.message}
                    >
                      <Input id={`${id}-org`} invalid={!!errors.organization} {...register('organization')} />
                    </FieldStack>
                  )}
                  {protocol === 'chatCompletions' && (
                    <Controller
                      control={control}
                      name="systemForDeveloper"
                      render={({ field }) => (
                        <label className="flex items-center gap-2 text-[13px] text-ink sm:col-span-2">
                          <Checkbox checked={field.value} onCheckedChange={field.onChange} disabled={isSubmitting} />
                          {m.chat_provider_systemForDeveloper()}
                        </label>
                      )}
                    />
                  )}
                  {protocol === 'messages' && (
                    <>
                      <FieldStack
                        label={m.chat_provider_version()}
                        htmlFor={`${id}-version`}
                        error={errors.apiVersion?.message}
                      >
                        <Input id={`${id}-version`} invalid={!!errors.apiVersion} {...register('apiVersion')} />
                      </FieldStack>
                      <FieldStack
                        label={m.chat_provider_beta()}
                        htmlFor={`${id}-beta`}
                        error={errors.betaHeaders?.message}
                      >
                        <Textarea
                          id={`${id}-beta`}
                          rows={2}
                          invalid={!!errors.betaHeaders}
                          {...register('betaHeaders')}
                        />
                      </FieldStack>
                    </>
                  )}
                  {protocol === 'geminiInteractions' && (
                    <FieldStack
                      className="sm:col-span-2"
                      label={m.chat_provider_store()}
                      htmlFor={`${id}-store`}
                      error={errors.store?.message}
                    >
                      <Controller
                        control={control}
                        name="store"
                        render={({ field }) => (
                          <Select
                            id={`${id}-store`}
                            ref={field.ref}
                            variant="field"
                            value={field.value}
                            onValueChange={field.onChange}
                            aria-invalid={!!errors.store}
                            disabled={isSubmitting}
                            options={[
                              { value: 'default', label: m.chat_provider_storeDefault() },
                              { value: 'true', label: m.chat_provider_storeOn() },
                              { value: 'false', label: m.chat_provider_storeOff() },
                            ]}
                          />
                        )}
                      />
                    </FieldStack>
                  )}
                </div>
              </details>
            )}
            <label className="flex items-center gap-2 text-[13px] text-ink sm:col-span-2">
              <Switch
                checked={enabled}
                disabled={isSubmitting}
                onCheckedChange={(checked) => {
                  setValue('enabled', checked);
                  if (auth === 'key') editSecret(checked ? false : undefined);
                  else clearErrors('root.key');
                }}
              />
              {m.common_enabled()}
            </label>
          </fieldset>
          {summary && (
            <CalloutBanner className="mt-3" tone="danger">
              {summary}
            </CalloutBanner>
          )}
        </DialogBody>
        <DialogFooter>
          <Button type="button" variant="ghost" disabled={isSubmitting} onClick={onClose}>
            {m.common_cancel()}
          </Button>
          <Button type="submit" variant="primary" loading={isSubmitting} disabled={!canSubmit}>
            {provider ? m.common_save() : m.common_create()}
          </Button>
        </DialogFooter>
      </form>
    </Dialog>
  );
}
