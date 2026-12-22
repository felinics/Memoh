import { Button, Input, SettingsSection, Spinner, cn } from '@memohai/ui'
import { Check, QrCode, Smartphone } from 'lucide-react'
import { useEffect, useRef, useState, type FormEvent } from 'react'
import { toast } from 'sonner'
import {
  usePollWeixinQrLoginMutation,
  useStartWeixinQrLoginMutation,
  type WeixinQrPollStatus,
} from '@/data'
import { type Messages, useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import { QrCodeSvg } from '@/shared/qr-code'

export interface WeixinQrLoginProps {
  readonly botId: string
  readonly teamId?: string
  readonly onLoginSuccess: () => void
}

type QrFlowState = 'idle' | 'starting' | 'showing' | 'success' | 'error'

interface QrErrorState {
  readonly message: string
  readonly error: unknown
}

function resolveStatusText(pollStatus: WeixinQrPollStatus, verifyCodeRejected: boolean, m: Messages): string {
  switch (pollStatus) {
    case 'wait':
      return m.bots_channels_weixinQr_waitingScan()
    case 'scanned':
      return m.bots_channels_weixinQr_scanned()
    case 'need_verify_code':
      return verifyCodeRejected
        ? m.bots_channels_weixinQr_verifyCodeWrong()
        : m.bots_channels_weixinQr_verifyCodePrompt()
    case 'verify_code_blocked':
      return m.bots_channels_weixinQr_verifyCodeBlocked()
    case 'expired':
      return m.bots_channels_weixinQr_expired()
    default:
      return m.bots_channels_weixinQr_waitingScan()
  }
}

export function WeixinQrLogin({ botId, teamId, onLoginSuccess }: WeixinQrLoginProps) {
  const m = useMessages()
  const startMutation = useStartWeixinQrLoginMutation()
  const pollMutation = usePollWeixinQrLoginMutation()

  const [qrState, setQrState] = useState<QrFlowState>('idle')
  const [qrContent, setQrContent] = useState('')
  const [pollStatus, setPollStatus] = useState<WeixinQrPollStatus>('')
  const [verifyCodeInput, setVerifyCodeInput] = useState('')
  const [verifyCodeRejected, setVerifyCodeRejected] = useState(false)
  const [alreadyBound, setAlreadyBound] = useState(false)
  const [errorState, setErrorState] = useState<QrErrorState | null>(null)

  const runIdRef = useRef(0)
  const pollTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const qrCodeRef = useRef('')
  const pollHostRef = useRef('')
  const pendingVerifyCodeRef = useRef('')

  function clearPollTimer() {
    if (pollTimerRef.current !== null) {
      clearTimeout(pollTimerRef.current)
      pollTimerRef.current = null
    }
  }

  function resetLoginState() {
    qrCodeRef.current = ''
    pollHostRef.current = ''
    pendingVerifyCodeRef.current = ''
    setVerifyCodeInput('')
    setVerifyCodeRejected(false)
    setAlreadyBound(false)
  }

  useEffect(() => {
    return () => {
      runIdRef.current += 1
      clearPollTimer()
    }
  }, [])

  async function pollOnce(runId: number) {
    if (runId !== runIdRef.current) return
    clearPollTimer()

    try {
      const data = await pollMutation.mutateAsync({
        botId,
        teamId,
        body: {
          qr_code: qrCodeRef.current,
          poll_host: pollHostRef.current || undefined,
          verify_code: pendingVerifyCodeRef.current || undefined,
        },
      })
      if (runId !== runIdRef.current) return

      const nextStatus: WeixinQrPollStatus = data.status ?? ''
      setPollStatus(nextStatus)
      if (data.poll_host) {
        pollHostRef.current = data.poll_host
      }

      switch (nextStatus) {
        case 'confirmed':
        case 'already_bound': {
          const isAlreadyBound = nextStatus === 'already_bound'
          setAlreadyBound(isAlreadyBound)
          setQrState('success')
          toast.success(
            isAlreadyBound
              ? m.bots_channels_weixinQr_alreadyBound()
              : m.bots_channels_weixinQr_success(),
          )
          onLoginSuccess()
          return
        }
        case 'need_verify_code': {
          setVerifyCodeRejected(pendingVerifyCodeRef.current !== '')
          pendingVerifyCodeRef.current = ''
          setVerifyCodeInput('')
          return
        }
        case 'expired':
        case 'verify_code_blocked':
          return
        case 'scanned': {
          pendingVerifyCodeRef.current = ''
          setVerifyCodeRejected(false)
          if (runId === runIdRef.current) {
            pollTimerRef.current = setTimeout(() => {
              void pollOnce(runId)
            }, 1500)
          }
          return
        }
        case 'wait': {
          if (runId === runIdRef.current) {
            pollTimerRef.current = setTimeout(() => {
              void pollOnce(runId)
            }, 1500)
          }
          return
        }
        default: {
          if (runId === runIdRef.current) {
            pollTimerRef.current = setTimeout(() => {
              void pollOnce(runId)
            }, 2000)
          }
        }
      }
    } catch (error) {
      if (runId !== runIdRef.current) return
      clearPollTimer()
      const view = formatLocalizedApiError(error, m.common_requestFailed())
      setErrorState({ message: view.message, error })
      setQrState('error')
    }
  }

  async function startLogin() {
    const runId = ++runIdRef.current
    clearPollTimer()
    setQrState('starting')
    setErrorState(null)
    setPollStatus('')
    setQrContent('')
    resetLoginState()

    try {
      const data = await startMutation.mutateAsync({ botId, teamId })
      if (runId !== runIdRef.current) return

      const content = (data.qr_code_url || data.qr_code || '').trim()
      if (!content) {
        throw new Error('No QR code data returned')
      }

      qrCodeRef.current = data.qr_code || ''
      setQrContent(content)
      setQrState('showing')
      void pollOnce(runId)
    } catch (error) {
      if (runId !== runIdRef.current) return
      const view = formatLocalizedApiError(error, m.bots_channels_weixinQr_startFailed())
      setErrorState({ message: view.message, error })
      setQrState('error')
    }
  }

  function handleSubmitVerifyCode(event: FormEvent) {
    event.preventDefault()
    const code = verifyCodeInput.trim()
    if (!code || qrState !== 'showing') return
    pendingVerifyCodeRef.current = code
    setPollStatus('scanned')
    void pollOnce(runIdRef.current)
  }

  function handleCancel() {
    runIdRef.current += 1
    clearPollTimer()
    setQrState('idle')
    setQrContent('')
    setPollStatus('')
    setErrorState(null)
    resetLoginState()
  }

  const statusText = resolveStatusText(pollStatus, verifyCodeRejected, m)
  const isScannedOverlay = pollStatus === 'scanned' || pollStatus === 'need_verify_code'
  const isExpiredOverlay = pollStatus === 'expired' || pollStatus === 'verify_code_blocked'

  return (
    <SettingsSection>
      <div className="space-y-4 px-4 py-4">
        <div>
          <h4 className="text-[13px] font-medium text-ink">
            {m.bots_channels_weixinQr_title()}
          </h4>
          <p className="mt-1 text-[12.5px] leading-relaxed text-ink-3">
            {m.bots_channels_weixinQr_description()}
          </p>
        </div>

        {(qrState === 'idle' || qrState === 'starting') && (
          <div className="flex flex-col items-center gap-3 py-4">
            <Button
              variant="primary"
              size="sm"
              loading={qrState === 'starting'}
              leadingIcon={<QrCode size={14} strokeWidth={1.75} aria-hidden="true" />}
              onClick={() => {
                void startLogin()
              }}
            >
              {m.bots_channels_weixinQr_startScan()}
            </Button>
          </div>
        )}

        {qrState === 'showing' && (
          <div className="flex flex-col items-center gap-4 py-4">
            <div className="relative inline-flex items-center justify-center">
              {qrContent ? (
                <QrCodeSvg
                  value={qrContent}
                  size={208}
                  alt={m.bots_channels_weixinQr_title()}
                />
              ) : (
                <div className="flex size-[208px] items-center justify-center rounded-xl border border-line bg-rail text-ink-3">
                  <Spinner size="md" />
                </div>
              )}

              {isScannedOverlay && (
                <div className="absolute inset-0 flex items-center justify-center rounded-xl bg-surface/85 backdrop-blur-xs">
                  <div className="flex flex-col items-center text-center">
                    <Smartphone size={28} strokeWidth={1.65} className="mb-2 text-accent" aria-hidden="true" />
                    <p className="px-3 text-[12.5px] font-medium text-ink">
                      {m.bots_channels_weixinQr_scanned()}
                    </p>
                  </div>
                </div>
              )}

              {isExpiredOverlay && (
                <div className="absolute inset-0 flex flex-col items-center justify-center gap-2 rounded-xl bg-surface/85 px-3 text-center backdrop-blur-xs">
                  <p className="text-[12.5px] text-ink-2">
                    {pollStatus === 'expired'
                      ? m.bots_channels_weixinQr_expired()
                      : m.bots_channels_weixinQr_verifyCodeBlocked()}
                  </p>
                  <Button
                    variant="secondary"
                    size="xs"
                    onClick={() => {
                      void startLogin()
                    }}
                  >
                    {m.bots_channels_weixinQr_refresh()}
                  </Button>
                </div>
              )}
            </div>

            <p
              className={cn(
                'max-w-xs text-center text-[12.5px]',
                verifyCodeRejected ? 'text-danger' : 'text-ink-3',
              )}
            >
              {statusText}
            </p>

            {pollStatus === 'need_verify_code' && (
              <form
                className="flex w-full max-w-xs items-center gap-2"
                onSubmit={handleSubmitVerifyCode}
              >
                <Input
                  size="sm"
                  value={verifyCodeInput}
                  inputMode="numeric"
                  autoComplete="one-time-code"
                  invalid={verifyCodeRejected}
                  placeholder={m.bots_channels_weixinQr_verifyCodePlaceholder()}
                  onChange={(event) => setVerifyCodeInput(event.target.value)}
                  className="flex-1"
                />
                <Button
                  type="submit"
                  variant="primary"
                  size="sm"
                  disabled={!verifyCodeInput.trim()}
                >
                  {m.bots_channels_weixinQr_verifyCodeSubmit()}
                </Button>
              </form>
            )}

            <Button variant="ghost" size="sm" onClick={handleCancel}>
              {m.common_cancel()}
            </Button>
          </div>
        )}

        {qrState === 'success' && (
          <div className="flex flex-col items-center gap-3 py-4">
            <div className="flex size-12 items-center justify-center rounded-full bg-status-ok/14 text-status-ok">
              <Check size={20} strokeWidth={2} aria-hidden="true" />
            </div>
            <p className="text-[13px] font-medium text-ink">
              {alreadyBound
                ? m.bots_channels_weixinQr_alreadyBound()
                : m.bots_channels_weixinQr_success()}
            </p>
          </div>
        )}

        {qrState === 'error' && (
          <div className="flex flex-col items-center gap-3 py-4 text-center">
            {errorState && (
              <div className="flex flex-col items-center gap-1">
                <p role="alert" className="text-[12.5px] text-danger">
                  {errorState.message}
                </p>
                <ErrorCorrelation error={errorState.error} compact />
              </div>
            )}
            <Button
              variant="secondary"
              size="sm"
              onClick={() => {
                void startLogin()
              }}
            >
              {m.bots_channels_weixinQr_retry()}
            </Button>
          </div>
        )}
      </div>
    </SettingsSection>
  )
}
