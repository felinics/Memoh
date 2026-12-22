import { toast, type ExternalToast } from 'sonner'
import {
  apiErrorFault,
  apiErrorStatus,
  resolveApiError,
  type ApiErrorView,
  type ErrorCorrelation,
  type ResolveApiErrorMessageOptions,
} from '@/data'
import { getMessages, type Messages } from '@/infra/i18n'
import { lookupErrorMessage, lookupHttpStatusMessage } from '@/shared/i18n/error-messages'
import { hasActiveTargetInvoker, invokeRegisteredTarget } from '@/shared/targets'

const COMPACT_ID_MAX_LENGTH = 14
const COMPACT_ID_PREFIX_LENGTH = 13

export interface LocalizedApiError extends ApiErrorView {
  canceled: boolean
  correlationText?: string
}

export interface FormatLocalizedApiErrorOptions extends ResolveApiErrorMessageOptions {
  m?: Messages
}

export interface ToastApiErrorOptions extends FormatLocalizedApiErrorOptions {
  toastOptions?: ExternalToast
  targetParams?: Readonly<Record<string, string>>
  onCopyCorrelation?: (text: string) => void | Promise<void>
}

export function formatErrorCorrelationText(
  correlation: ErrorCorrelation,
  m: Messages = getMessages(),
): string | undefined {
  const parts: string[] = []
  if (correlation.requestId) parts.push(`${m.common_requestId()}: ${correlation.requestId}`)
  if (correlation.traceId) parts.push(`${m.common_traceId()}: ${correlation.traceId}`)
  return parts.length > 0 ? parts.join(', ') : undefined
}

function formatCompactCorrelationDisplay(
  correlation: ErrorCorrelation,
  m: Messages,
): string | undefined {
  const requestId = correlation.requestId?.trim()
  const traceId = correlation.traceId?.trim()
  const id = requestId || traceId
  if (!id) return undefined
  const label = requestId ? m.common_requestId() : m.common_traceId()
  const displayId = id.length > COMPACT_ID_MAX_LENGTH
    ? `${id.slice(0, COMPACT_ID_PREFIX_LENGTH)}…`
    : id
  return `${label}: ${displayId}`
}

export function formatLocalizedApiError(
  error: unknown,
  fallback?: string,
  options: FormatLocalizedApiErrorOptions = {},
): LocalizedApiError {
  const m = options.m ?? getMessages()
  const defaultFallback = fallback ?? m.common_requestFailed()
  const canceled = apiErrorStatus(error) === 499 || apiErrorFault(error) === 'canceled'
  if (canceled) {
    return {
      message: '',
      status: apiErrorStatus(error),
      canceled: true,
    }
  }

  const resolved = resolveApiError(error, defaultFallback, options)
  const codeOrReason = resolved.code ?? resolved.reason
  const localizedByCode = lookupErrorMessage(codeOrReason, resolved.args, resolved.subkey, m)
  const isHttpCode = Boolean(codeOrReason && /^http[._]/i.test(codeOrReason))
  const localizedByStatus = !localizedByCode && (!codeOrReason || isHttpCode)
    ? lookupHttpStatusMessage(resolved.status, m)
    : undefined

  let message = localizedByCode ?? localizedByStatus ?? resolved.message
  if (options.prefixFallback && (localizedByCode || localizedByStatus)) {
    message = `${defaultFallback}: ${message}`
  }

  const correlationText = formatErrorCorrelationText(resolved, m)

  return {
    ...resolved,
    message: message || defaultFallback,
    canceled: false,
    ...(correlationText ? { correlationText } : {}),
  }
}

function copyTextToClipboard(text: string, m: Messages): void {
  if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
    void navigator.clipboard.writeText(text).then(
      () => {
        toast.success(m.common_copied(), { duration: 2000 })
      },
      () => {
        toast.error(m.common_copyFailed(), { duration: 2000 })
      },
    )
  }
}

export interface ToastTargetAction {
  readonly target: string
  readonly label: string
  readonly params?: Readonly<Record<string, string>>
}

let editionTargetAction: ((view: LocalizedApiError, m: Messages) => ToastTargetAction | null) | undefined

export function registerEditionToastActions(resolver: typeof editionTargetAction): void {
  editionTargetAction = resolver
}

function resolveToastTargetAction(
  view: LocalizedApiError,
  m: Messages,
  targetParams?: Readonly<Record<string, string>>,
): ToastTargetAction | null {
  if (!hasActiveTargetInvoker()) return null
  const code = (view.code ?? view.reason ?? '').trim()
  switch (code) {
    case 'agent.chat_model_not_configured':
      return {
        target: 'bot.model.chat-model',
        label: m.bots_overview_reminderAction(),
        params: targetParams,
      }
    case 'tts.model_not_configured':
      return {
        target: 'bot.model.tts',
        label: m.bots_overview_reminderAction(),
        params: targetParams,
      }
    case 'slash.skill_disabled':
    case 'slash.skill_ambiguous':
      return {
        target: 'bot.skills.skills',
        label: m.supermarket_skillsSection(),
        params: targetParams,
      }
    case 'external_runtime.auth_required':
      return {
        target: 'bot.agents.list',
        label: m.targets_inlinePhrase_agentSettings(),
        params: targetParams,
      }
    case 'hook.user_message_failed':
      return {
        target: 'bot.schedules.hooks',
        label: m.bots_tabs_hooks(),
        params: targetParams,
      }
    case 'agent.dependency_missing':
      return {
        target: 'bot.apps.installed',
        label: m.targets_actions_openApps(),
        params: targetParams,
      }
    case 'acp.agent_not_configured':
    case 'acp.command_not_found':
      return {
        target: 'bot.agents.list',
        label: m.targets_inlinePhrase_agentSettings(),
        params: targetParams,
      }
    case 'external_agent.container_workspace_required':
    case 'workspace.setup_timeout':
      return {
        target: 'bot.container.runtime',
        label: m.targets_actions_openRuntime(),
        params: targetParams,
      }
    case 'workspace.setup_failed':
      return {
        target: 'bot.container.rebuild',
        label: m.targets_actions_openRuntime(),
        params: targetParams,
      }
    case 'network.provider_not_configured':
      return {
        target: 'bot.model.context',
        label: m.bots_overview_reminderAction(),
        params: targetParams,
      }
    case 'agent.provider_quota_exhausted':
      return {
        target: 'settings.providers',
        label: m.chat_errorActions_providerSettings(),
      }
    case 'external_agent.account_unbound':
      return {
        target: 'settings.account.connected-accounts',
        label: m.settings_connectedAccounts_title(),
      }
    default:
      return editionTargetAction?.(view, m) ?? null
  }
}

export function buildTargetToastOptions(
  target: string,
  label: string,
  options: {
    readonly params?: Readonly<Record<string, string>>
    readonly toastOptions?: ExternalToast
  } = {},
): ExternalToast {
  const base: ExternalToast = { ...options.toastOptions }
  if (!hasActiveTargetInvoker() || base.action) return base
  return {
    ...base,
    action: {
      label,
      onClick: () => {
        invokeRegisteredTarget({
          target,
          ...(options.params ? { params: options.params } : {}),
        })
      },
    },
  }
}

export function buildApiErrorToastOptions(
  view: LocalizedApiError,
  options: ToastApiErrorOptions = {},
): ExternalToast {
  const m = options.m ?? getMessages()
  const base: ExternalToast = { ...options.toastOptions }
  const targetAction = resolveToastTargetAction(view, m, options.targetParams)

  if (!view.correlationText) {
    if (!targetAction || base.action) return base
    return {
      ...base,
      action: {
        label: targetAction.label,
        onClick: () => {
          invokeRegisteredTarget({
            target: targetAction.target,
            ...(targetAction.params ? { params: targetAction.params } : {}),
          })
        },
      },
    }
  }

  const copyPayload = view.correlationText
  const compactDisplay = formatCompactCorrelationDisplay(view, m) ?? copyPayload
  const copyHandler = options.onCopyCorrelation ?? ((text: string) => copyTextToClipboard(text, m))
  const hasCustomDescription = base.description !== undefined

  return {
    ...base,
    description: hasCustomDescription ? base.description : compactDisplay,
    ...(!hasCustomDescription && !base.descriptionClassName
      ? { descriptionClassName: 'memoh-toast__correlation' }
      : {}),
    action: base.action ?? {
      label: m.common_copy(),
      onClick: () => {
        void copyHandler(copyPayload)
      },
    },
    ...(targetAction && !base.cancel
      ? {
          cancel: {
            label: targetAction.label,
            onClick: () => {
              invokeRegisteredTarget({
                target: targetAction.target,
                ...(targetAction.params ? { params: targetAction.params } : {}),
              })
            },
          },
        }
      : {}),
  }
}

export function toastApiError(
  error: unknown,
  fallback?: string,
  options: ToastApiErrorOptions = {},
): LocalizedApiError {
  const view = formatLocalizedApiError(error, fallback, options)
  if (view.canceled || !view.message) {
    return view
  }

  toast.error(view.message, buildApiErrorToastOptions(view, options))
  return view
}
