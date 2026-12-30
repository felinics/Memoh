import { ExternalLink, KeyRound } from 'lucide-react'
import { useState, type FormEvent, type ReactNode } from 'react'
import { toast } from 'sonner'
import {
  Button,
  DeviceCodePanel,
  Dialog,
  DialogBody,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  FieldStack,
  Input,
  RowLabel,
  SettingsRow,
} from '@memohai/ui'
import { getBrowserHost } from '@/infra/browser-host'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import {
  agentAuthModeLabel,
  deviceLoginCopy,
  type DeviceLoginAuthMode,
} from './agent-helpers'
import type { DirectAgentDeviceLogin } from './useDirectAgentOAuth'

export interface DeviceLoginPanelProps {
  readonly auth: DeviceLoginAuthMode
  readonly authorized: boolean
  readonly account?: string
  readonly note?: string
  readonly authorizing: boolean
  readonly disabled?: boolean
  readonly deviceLogin?: DirectAgentDeviceLogin | null
  readonly submitting?: boolean
  readonly error?: string
  readonly errorDetails?: unknown
  readonly onConnect: () => void
  readonly onCancel: () => void
  readonly onSubmitCode: (code: string) => void
  readonly children?: ReactNode
}

export function DeviceLoginPanel({
  auth,
  authorized,
  account,
  note,
  authorizing,
  disabled = false,
  deviceLogin,
  submitting = false,
  error,
  errorDetails,
  onConnect,
  onCancel,
  onSubmitCode,
  children,
}: DeviceLoginPanelProps) {
  const m = useMessages()
  const loginId = deviceLogin?.login_id ?? ''
  const [prevLoginId, setPrevLoginId] = useState(loginId)
  const [code, setCode] = useState('')

  if (loginId !== prevLoginId) {
    setPrevLoginId(loginId)
    setCode('')
  }

  const copy = deviceLoginCopy(auth, m)
  const label = agentAuthModeLabel(auth, m)
  const devicePending = Boolean(deviceLogin)

  const description = note
    ? note
    : !authorized
      ? copy.agentDescription
      : account
        ? m.bots_agent_signedInAs({ account })
        : copy.connectedDescription

  function handleCodeFormSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    const trimmed = code.trim()
    if (!trimmed || submitting) return
    onSubmitCode(trimmed)
  }

  function handleOpenAuthPage() {
    const url = deviceLogin?.verification_url?.trim()
    if (!url) return
    void getBrowserHost().openExternal(url)
  }

  return (
    <>
      <SettingsRow first stack="sm">
        <div className="min-w-0 flex-1">
          <RowLabel text={label} sub={description} />
          {error && (
            <div role="alert" className="mt-1 space-y-1 text-[12.5px] text-danger">
              <p className="break-words">{error}</p>
              <ErrorCorrelation error={errorDetails} compact />
            </div>
          )}
        </div>

        <div className="flex shrink-0 flex-wrap items-center gap-2">
          <Button
            type="button"
            variant="secondary"
            size="sm"
            loading={authorizing}
            disabled={disabled && !devicePending}
            leadingIcon={
              !authorizing && !devicePending ? (
                <KeyRound size={14} strokeWidth={1.7} aria-hidden="true" />
              ) : undefined
            }
            onClick={devicePending ? onCancel : onConnect}
          >
            {authorizing
              ? m.provider_oauth_connecting()
              : devicePending
                ? m.common_cancel()
                : authorized
                  ? m.bots_agent_reconnect()
                  : m.provider_oauth_connect()}
          </Button>
          {children}
        </div>
      </SettingsRow>

      <Dialog
        open={devicePending}
        disablePointerDismissal
        onOpenChange={(_nextOpen, eventDetails) => {
          if (
            eventDetails.reason === 'escape-key' ||
            eventDetails.reason === 'outside-press'
          ) {
            eventDetails.cancel()
          }
        }}
      >
        <DialogContent size="lg" showClose={false}>
          <DialogHeader>
            <DialogTitle>{label}</DialogTitle>
          </DialogHeader>

          {deviceLogin?.code_required ? (
            <>
              <DialogBody className="space-y-4">
                <p className="text-[13.5px] leading-relaxed text-ink-2">{copy.hint}</p>
                <Button
                  type="button"
                  variant="secondary"
                  size="sm"
                  leadingIcon={<ExternalLink size={14} strokeWidth={1.7} aria-hidden="true" />}
                  onClick={handleOpenAuthPage}
                >
                  {m.bots_agent_openAuthorizationPage()}
                </Button>
                <form
                  id="agent-login-code-form"
                  onSubmit={handleCodeFormSubmit}
                >
                  <FieldStack
                    label={m.bots_agent_authorizationCode()}
                    htmlFor="agent-login-code"
                  >
                    <Input
                      id="agent-login-code"
                      value={code}
                      onValueChange={setCode}
                      placeholder={m.bots_agent_authorizationCodePlaceholder()}
                      autoComplete="off"
                      spellCheck={false}
                      disabled={submitting}
                    />
                  </FieldStack>
                </form>
              </DialogBody>

              <DialogFooter>
                <Button
                  type="button"
                  variant="secondary"
                  size="sm"
                  disabled={submitting}
                  onClick={onCancel}
                >
                  {m.common_cancel()}
                </Button>
                <Button
                  type="submit"
                  form="agent-login-code-form"
                  variant="primary"
                  size="sm"
                  disabled={!code.trim() || submitting}
                  loading={submitting}
                >
                  {m.bots_agent_completeAuthorization()}
                </Button>
              </DialogFooter>
            </>
          ) : (
            <>
              <DialogBody>
                {deviceLogin?.user_code && (
                  <DeviceCodePanel
                    code={deviceLogin.user_code}
                    verificationUri={deviceLogin.verification_url}
                    hint={copy.hint}
                    retryLoading={authorizing}
                    copyAndOpenLabel={m.deviceCode_copyAndOpen()}
                    retryLabel={m.deviceCode_retry()}
                    expiredLabel={m.deviceCode_codeExpired()}
                    formatExpiresIn={(time) => m.deviceCode_expiresIn({ time })}
                    onOpenUrl={(url) => {
                      void getBrowserHost().openExternal(url)
                    }}
                    onCopyResult={(copied) => {
                      if (!copied) {
                        toast.error(m.deviceCode_copyFailed())
                      }
                    }}
                    onRetry={onConnect}
                  />
                )}
              </DialogBody>

              <DialogFooter>
                <Button
                  type="button"
                  variant="secondary"
                  size="sm"
                  onClick={onCancel}
                >
                  {m.common_cancel()}
                </Button>
              </DialogFooter>
            </>
          )}
        </DialogContent>
      </Dialog>
    </>
  )
}
