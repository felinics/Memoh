import {
  CalloutBanner,
  FieldStack,
  FormStack,
  Input,
  SecretInput,
  Select,
  cn,
} from '@memohai/ui'
import {
  useEffect,
  useId,
  useImperativeHandle,
  useRef,
  useState,
  type Ref,
} from 'react'
import {
  type AppAuthorizationTarget,
  apiErrorCorrelation,
  apiErrorStatus,
  UnconfirmedAppConnection,
  UserFacingError,
  hasApiErrorCorrelation,
  useConnectAppApiKeyMutation,
  useConnectAppOAuthMutation,
  useCurrentUserQuery,
} from '@/data'
import { onPageHide } from '@/infra/browser-host'
import { NativePanel, settings } from '@/shared/settings/native-panel'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import {
  canAutoStartConnectorOAuth,
  canOpenDesktopExternalUrl,
  connectorErrorMessage,
  openConnectorOAuthURL,
  prepareConnectorOAuthPopup,
} from './connector-oauth'

export type AppConnectorAuthPhase = 'idle' | 'submitting' | 'awaiting-oauth' | 'review'

export interface ConnectorCredentialFieldSpec {
  readonly key?: string
  readonly label?: string
  readonly description?: string
  readonly input_type?: string
  readonly options?: readonly string[]
  readonly default_value?: string
  readonly pattern?: string
  readonly required?: boolean
  readonly secret?: boolean
}

export interface ConnectorAuthMethodSpec {
  readonly key?: string
  readonly label?: string
  readonly type?: string
  readonly credential_fields?: readonly ConnectorCredentialFieldSpec[]
}

export interface ConnectorCatalogEntry {
  readonly type?: string
  readonly status?: string
  readonly name?: string
  readonly description?: string
  readonly icon_url?: string
  readonly auth_methods?: readonly ConnectorAuthMethodSpec[]
}

export interface AppConnectorTarget {
  readonly type?: string
  readonly status?: string
  readonly required?: boolean
  readonly connection_id?: string
  readonly connector?: {
    readonly status?: string
    readonly connection_id?: string
    readonly [key: string]: unknown
  } | null
}

export interface AppConnectorAuthFormHandle {
  readonly connect: () => Promise<void>
  readonly cancel: () => void
  readonly formId: string
}

export interface AppConnectorAuthFormProps {
  readonly nativePage?: { title: string; close: () => void }
  readonly target: AppAuthorizationTarget
  readonly botId: string
  readonly installationId: string
  readonly connector: AppConnectorTarget | null
  readonly catalog: ConnectorCatalogEntry | undefined
  readonly teamId?: string
  /** Automatically launch OAuth2 when a pre-opened popup or desktop external open is ready. */
  readonly autoStart?: boolean
  readonly oauthPopup?: Window | null
  readonly onPhaseChange?: (phase: AppConnectorAuthPhase) => void
  readonly onAuthorized?: () => void | Promise<void>
  readonly ref?: Ref<AppConnectorAuthFormHandle>
  readonly className?: string
}

function getMethodCredentialFields(
  method: ConnectorAuthMethodSpec | undefined,
): ConnectorCredentialFieldSpec[] {
  if (!method || method.type === 'oauth2') return []
  return (method.credential_fields ?? []).filter((field) => Boolean(field.key))
}

function buildCredentialDefaults(
  method: ConnectorAuthMethodSpec | undefined,
): Record<string, string> {
  const defaults: Record<string, string> = {}
  for (const field of getMethodCredentialFields(method)) {
    if (field.key) {
      defaults[field.key] = field.default_value ?? ''
    }
  }
  return defaults
}

export function AppConnectorAuthForm({
  target,
  botId,
  installationId,
  connector,
  catalog,
  teamId,
  autoStart = false,
  oauthPopup,
  onPhaseChange,
  onAuthorized,
  nativePage,
  ref,
  className,
}: AppConnectorAuthFormProps) {
  const m = useMessages()
  const formId = useId()
  const formElementRef = useRef<HTMLFormElement>(null)
  const attemptRef = useRef<AbortController | null>(null)
  const reservedPopupRef = useRef<Window | null>(oauthPopup ?? null)

  const currentUserQuery = useCurrentUserQuery()
  const connectOAuthMutation = useConnectAppOAuthMutation()
  const connectApiKeyMutation = useConnectAppApiKeyMutation()

  const authMethods = (catalog?.auth_methods ?? []).filter((method) => Boolean(method.key))
  const defaultMethod = authMethods[0]
  const connectorIdentity = `${installationId}:${connector?.type ?? ''}`

  const [prevIdentity, setPrevIdentity] = useState(connectorIdentity)
  const [selectedMethodKey, setSelectedMethodKey] = useState(defaultMethod?.key ?? '')
  const [fieldValues, setFieldValues] = useState<Record<string, string>>(() =>
    buildCredentialDefaults(defaultMethod),
  )
  const [fieldErrors, setFieldErrors] = useState<Record<string, string>>({})
  const [phase, setPhase] = useState<AppConnectorAuthPhase>('idle')
  const [errorMessage, setErrorMessage] = useState('')
  const [errorDetails, setErrorDetails] = useState<
    ReturnType<typeof apiErrorCorrelation> & { unconfirmed: boolean }
  >()

  if (connectorIdentity !== prevIdentity) {
    setPrevIdentity(connectorIdentity)
    setSelectedMethodKey(defaultMethod?.key ?? '')
    setFieldValues(buildCredentialDefaults(defaultMethod))
    setFieldErrors({})
    setErrorMessage('')
    setErrorDetails(undefined)
  }

  const effectiveMethodKey =
    authMethods.some((method) => method.key === selectedMethodKey)
      ? selectedMethodKey
      : (defaultMethod?.key ?? '')
  const selectedMethod = authMethods.find((method) => method.key === effectiveMethodKey)
  const credentialFields = getMethodCredentialFields(selectedMethod)

  function updatePhase(nextPhase: AppConnectorAuthPhase) {
    setPhase(nextPhase)
    onPhaseChange?.(nextPhase)
  }

  function cancel() {
    attemptRef.current?.abort()
  }

  function handleMethodChange(nextKey: string) {
    if (nextKey === effectiveMethodKey) return
    const nextMethod = authMethods.find((method) => method.key === nextKey)
    setSelectedMethodKey(nextKey)
    setFieldValues(buildCredentialDefaults(nextMethod))
    setFieldErrors({})
    setErrorMessage('')
    setErrorDetails(undefined)
  }

  async function connect() {
    if (phase !== 'idle' || attemptRef.current) return
    const method = selectedMethod
    const connectorType = connector?.type?.trim() ?? ''
    setErrorMessage('')
    setErrorDetails(undefined)

    const popup =
      method?.type === 'oauth2'
        ? (reservedPopupRef.current && !reservedPopupRef.current.closed
            ? reservedPopupRef.current
            : prepareConnectorOAuthPopup(m.common_loading()))
        : null
    reservedPopupRef.current = null

    if (method?.type === 'oauth2' && !popup && !canOpenDesktopExternalUrl()) {
      setErrorMessage(m.connectors_oauthPopupBlocked())
      return
    }

    const nextFieldErrors: Record<string, string> = {}
    if (!method?.key) {
      nextFieldErrors.__auth_method = m.connectors_validation_authMethodRequired()
    }
    for (const field of credentialFields) {
      if (!field.key) continue
      const rawValue = String(fieldValues[field.key] ?? '').trim()
      const fieldLabel = field.label || field.key
      if (field.required && !rawValue) {
        nextFieldErrors[field.key] = m.connectors_validation_fieldRequired({ field: fieldLabel })
        continue
      }
      if (rawValue && field.pattern) {
        try {
          if (!new RegExp(field.pattern).test(rawValue)) {
            nextFieldErrors[field.key] = m.connectors_validation_fieldInvalid({ field: fieldLabel })
          }
        } catch {
          // Ignore malformed regex patterns from catalog metadata.
        }
      }
    }

    if (Object.keys(nextFieldErrors).length > 0 || !connectorType || !method?.key) {
      setFieldErrors(nextFieldErrors)
      popup?.close()
      return
    }
    setFieldErrors({})

    let needsReview = false
    const flow = new AbortController()
    const unsubscribe = onPageHide(() => {
      flow.abort()
      popup?.close()
    })
    attemptRef.current = flow
    updatePhase('submitting')

    try {
      if (method.type === 'oauth2') {
        await connectOAuthMutation.mutateAsync({
          botId,
          installationId,
          connectorType,
          body: { auth_method: method.key },
          teamId,
          target,
          required: connector?.required,
          signal: flow.signal,
          window: {
            open: async url => {
              await openConnectorOAuthURL(url, popup)
              updatePhase('awaiting-oauth')
            },
            closed: popup ? () => popup.closed : undefined,
            close: popup ? () => popup.close() : undefined,
          },
        })
      } else {
        const fieldsPayload: Record<string, string> = {}
        for (const field of credentialFields) {
          if (!field.key) continue
          fieldsPayload[field.key] = String(fieldValues[field.key] ?? '').trim()
        }
        await connectApiKeyMutation.mutateAsync({
          target,
          required: connector?.required,
          signal: flow.signal,
          botId,
          installationId,
          connectorType,
          body: {
            auth_method: method.key,
            fields: fieldsPayload,
          },
          teamId,
        })
      }

      if (!flow.signal.aborted) {
        await onAuthorized?.()
      }
    } catch (error) {
      popup?.close()
      if (flow.signal.aborted) {
        if (method.type === 'oauth2' && attemptRef.current === flow) {
          needsReview = true
          setErrorDetails({ unconfirmed: true })
          setErrorMessage(m.connectors_waitStopped())
        }
        return
      }
      const status = apiErrorStatus(error)
      if (error instanceof UserFacingError || status === 401 || status === 403 || status === 404) {
        setFieldValues({})
        needsReview = true
      }
      setErrorDetails({ ...apiErrorCorrelation(error), unconfirmed: error instanceof UnconfirmedAppConnection })
      const message = connectorErrorMessage(error, {
        role: currentUserQuery.data?.role,
        connector: catalog?.name || connector?.type || '',
        fallback: m.connectors_connectFailed(),
      })
      const echoed = credentialFields.some(field => {
        if (!field.key || (!field.secret && field.input_type !== 'password')) return false
        const value = fieldValues[field.key]?.trim()
        return value && message.includes(value)
      })
      setErrorMessage(echoed ? m.connectors_connectFailed() : message)
    } finally {
      unsubscribe()
      if (flow.signal.aborted) {
        popup?.close()
      }
      connectApiKeyMutation.reset()
      connectOAuthMutation.reset()
      if (attemptRef.current === flow) {
        attemptRef.current = null
        updatePhase(needsReview ? 'review' : 'idle')
      }
    }
  }

  useImperativeHandle(ref, () => ({
    connect,
    cancel,
    formId,
  }))

  useEffect(() => {
    const firstControl = formElementRef.current?.querySelector<HTMLElement>('input, button')
    firstControl?.focus()

    // Only the mounted form may consume the window reserved by the install
    // click. A replayed mount must not start a second pending connection.
    let disposed = false
    queueMicrotask(() => {
      if (disposed) return
      const reserved = reservedPopupRef.current
      if (autoStart && selectedMethod?.type === 'oauth2' && canAutoStartConnectorOAuth(catalog?.status)
        && ((reserved && !reserved.closed) || canOpenDesktopExternalUrl())) {
        void connect()
      } else {
        reserved?.close()
        reservedPopupRef.current = null
      }
    })

    return () => {
      disposed = true
      attemptRef.current?.abort()
      attemptRef.current = null
    }
    // Mount/unmount lifecycle for a single connector instance (keyed by installation/type).
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  function changeField(key: string, value: string) {
    setFieldValues(prev => ({ ...prev, [key]: value }))
    if (!fieldErrors[key]) return
    setFieldErrors(prev => {
      const next = { ...prev }
      delete next[key]
      return next
    })
  }

  const isDisabled = phase !== 'idle'
  if (nativePage) {
    return (
      <NativePanel
        name={`supermarket/authorize/${connectorIdentity}`}
        title={nativePage.title}
        onBack={nativePage.close}
        loading={phase === 'submitting' || phase === 'awaiting-oauth'}
        groups={[
          settings.group(undefined,
            authMethods.length > 1 && settings.choice('method', m.connectors_authMethod(), effectiveMethodKey,
              authMethods.map(method => ({ value: method.key!, label: method.label || method.key! })), handleMethodChange,
              { description: fieldErrors.__auth_method, disabled: isDisabled }),
            ...credentialFields.map(field => {
              const key = field.key!
              const id = `field:${effectiveMethodKey}:${key}`
              const label = field.label || key
              const value = fieldValues[key] ?? ''
              const change = (next: string) => changeField(key, next)
              const extra = { disabled: isDisabled, description: fieldErrors[key] || field.description }
              return field.input_type === 'select'
                ? settings.choice(id, label, value, (field.options ?? []).map(option => ({
                    value: option, label: option,
                  })), change, extra)
                : settings.field(id, label, value, change, {
                    ...extra, hint: m.connectors_credentialPlaceholder({ field: label }),
                    format: field.secret || field.input_type === 'password' ? 'password' : undefined,
                  })
            })),
          settings.group(undefined,
            !errorMessage && phase === 'idle' && selectedMethod?.type === 'oauth2' && catalog?.status === 'needs_config' &&
              settings.info(m.connectors_setupRequired({ connector: catalog.name || connector?.type || '' })),
            Boolean(errorMessage) && settings.info(errorDetails?.unconfirmed
              ? m.apps_progress_unknownTitle() : m.connectors_connectFailed(), errorMessage),
          ),
        ]}
        footer={[
          phase === 'awaiting-oauth'
            ? { id: 'cancel', label: m.common_cancel(), run: cancel }
            : { id: 'connect', label: m.connectors_connect(), run: connect, disabled: isDisabled, tone: 'primary' },
        ]}
      />
    )
  }

  return (
    <div data-slot="app-connector-auth-form" className={cn('space-y-4', className)}>
      <form
        id={formId}
        ref={formElementRef}
        onSubmit={(event) => {
          event.preventDefault()
          void connect()
        }}
      >
        <FormStack>
          {authMethods.length > 1 && (
            <FieldStack
              label={m.connectors_authMethod()}
              error={fieldErrors.__auth_method}
            >
              <Select
                variant="field"
                label={m.connectors_authMethod()}
                value={effectiveMethodKey}
                options={authMethods.map((method) => ({ value: method.key!, label: method.label || method.key }))}
                placeholder={m.connectors_selectAuthMethod()}
                invalid={Boolean(fieldErrors.__auth_method)}
                disabled={isDisabled}
                onValueChange={handleMethodChange}
              />
            </FieldStack>
          )}

          {credentialFields.map((field) => {
            const key = field.key!
            const fieldLabel = field.label || key
            const fieldValue = fieldValues[key] ?? ''
            const fieldError = fieldErrors[key]
            const inputId = `${formId}-${key}`

            return (
              <FieldStack
                key={key}
                label={fieldLabel}
                htmlFor={inputId}
                help={field.description}
                error={fieldError}
                required={field.required}
              >
                {field.input_type === 'select' ? (
                  <Select
                    id={inputId}
                    variant="field"
                    label={fieldLabel}
                    value={fieldValue}
                    options={field.options ?? []}
                    placeholder={fieldLabel}
                    invalid={Boolean(fieldError)}
                    disabled={isDisabled}
                    onValueChange={nextVal => changeField(key, nextVal)}
                  />
                ) : field.secret ? (
                  <SecretInput
                    invalid={Boolean(fieldError)}
                    id={inputId}
                    value={fieldValue}
                    disabled={isDisabled}
                    placeholder={m.connectors_credentialPlaceholder({ field: fieldLabel })}
                    showLabel={m.common_showSecretField({ field: fieldLabel })}
                    hideLabel={m.common_hideSecretField({ field: fieldLabel })}
                    aria-label={fieldLabel}
                    onChange={nextVal => changeField(key, nextVal)}
                  />
                ) : (
                  <Input
                    id={inputId}
                    type="text"
                    value={fieldValue}
                    disabled={isDisabled}
                    invalid={Boolean(fieldError)}
                    placeholder={m.connectors_credentialPlaceholder({ field: fieldLabel })}
                    onChange={event => changeField(key, event.target.value)}
                  />
                )}
              </FieldStack>
            )
          })}
        </FormStack>
      </form>

      {!errorMessage && phase === 'idle' && selectedMethod?.type === 'oauth2' && catalog?.status === 'needs_config' && (
        <CalloutBanner
          tone="neutral"
          description={m.connectors_setupRequired({ connector: catalog.name || connector?.type || '' })}
        />
      )}

      {errorMessage && (
        <CalloutBanner
          tone="danger"
          title={errorDetails?.unconfirmed ? m.apps_progress_unknownTitle() : m.connectors_connectFailed()}
          description={errorMessage === m.connectors_connectFailed() ? undefined : errorMessage}
          details={
            hasApiErrorCorrelation(errorDetails) ? (
              <ErrorCorrelation error={errorDetails} compact />
            ) : undefined
          }
        />
      )}
    </div>
  )
}
