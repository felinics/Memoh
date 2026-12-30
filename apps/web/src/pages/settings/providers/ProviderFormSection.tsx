import {
  Button,
  ConfirmPopover,
  DeviceCodePanel,
  HoverCard,
  HoverCardContent,
  HoverCardTrigger,
  SettingsRow,
  SettingsSection,
  Spinner,
  cn,
  useIsMobileViewport,
} from '@memohai/ui'
import {
  AlertCircle,
  AlertTriangle,
  Check,
  KeyRound,
  RefreshCw,
} from 'lucide-react'
import { toast } from 'sonner'
import { getBrowserHost } from '@/infra/browser-host'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { ProviderConfiguration, ProviderField } from './ProviderEditor'
import type { ProviderFormState } from './useModelProviderEditor'

export function ProviderFormSection({ state }: { state: ProviderFormState }) {
  return (
    <>
      {state.configuration && <ConfigurationEditor config={state.configuration} />}
      {state.authorization && <Authorization auth={state.authorization} />}
    </>
  )
}

function ConfigurationEditor({ config }: { config: NonNullable<ProviderFormState['configuration']> }) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const { test, testState, testStatus } = config
  const testButton = (
    <Button
      type="button"
      variant="secondary"
      size="sm"
      disabled={test.disabled}
      onClick={test.run}
      className="max-md:h-10 max-md:w-full"
      leadingIcon={
        testState.loading ? (
          <Spinner size="sm" />
        ) : testStatus === 'ok' ? (
          <Check size={14} strokeWidth={2} className="text-status-ok" aria-hidden="true" />
        ) : testStatus === 'unverified' ? (
          <AlertTriangle
            size={14}
            strokeWidth={1.75}
            className="text-status-warning"
            aria-hidden="true"
          />
        ) : testStatus === 'error' ? (
          <AlertCircle size={14} strokeWidth={1.75} className="text-danger" aria-hidden="true" />
        ) : (
          <RefreshCw size={14} strokeWidth={1.75} aria-hidden="true" />
        )
      }
    >
      {test.label}
    </Button>
  )

  const feedback = testState.error && (
    <>
      {testStatus === 'unverified' ? (
        <>
          <p className="text-ink">{m.provider_testUnverifiedHint()}</p>
          <p className="mt-1.5 text-ink-3">{testState.error}</p>
        </>
      ) : (
        <p>{testState.error}</p>
      )}
      {testState.upstreamError && (
        <p className="mt-2 border-t border-line pt-2 font-mono text-[11.5px] leading-relaxed text-ink-3 select-text">
          {testState.upstreamError}
        </p>
      )}
      <ErrorCorrelation error={testState.errorDetails} compact className="mt-2" />
    </>
  )
  return (
    <ProviderConfiguration
      title={config.title}
      saving={config.saving}
      save={config.save}
      beforeSave={
        <>
          {config.notice && (
            <span className="mr-auto text-[12px] text-ink-3 max-md:col-span-2 max-md:mr-0">{config.notice}</span>
          )}
          {feedback && !isMobile ? (
            <HoverCard>
              <HoverCardTrigger delay={120} render={testButton} />
              <HoverCardContent
                side="top"
                align="end"
                width="w-80 max-w-[calc(100vw-2rem)]"
                className={cn('text-[12.5px] whitespace-pre-wrap break-words', testStatus !== 'unverified' && 'text-danger')}
              >
                {feedback}
              </HoverCardContent>
            </HoverCard>
          ) : testButton}
        </>
      }
      afterSave={isMobile && feedback && (
        <div className={cn(
          'col-span-2 rounded-control bg-inset px-3 py-2 text-[12.5px] leading-relaxed whitespace-pre-wrap break-words',
          testStatus !== 'unverified' ? 'text-danger' : 'text-ink-2',
        )}>
          {feedback}
        </div>
      )}
    >
      {config.fields.map(item => <ProviderField key={item.id} prefix="model-provider" item={item} />)}
    </ProviderConfiguration>
  )
}

function Authorization({ auth }: { auth: NonNullable<ProviderFormState['authorization']> }) {
  const m = useMessages()
  return (
    <SettingsSection title={auth.title}>
      {auth.step === 'loading' ? (
        <div className="flex min-h-[60px] items-center justify-center py-3">
          <Spinner size="md" className="text-ink-3" />
        </div>
      ) : (
        <SettingsRow
          stack="sm"
          className="max-md:flex-col max-md:items-stretch max-md:gap-2.5"
          label={auth.accountLabel}
          description={auth.description}
        >
          {auth.step === 'connected' ? (
            <ConfirmPopover
              title={auth.action.confirm?.title}
              confirmLabel={auth.action.label}
              cancelLabel={m.common_cancel()}
              destructive
              loading={auth.action.disabled}
              onConfirm={auth.action.run}
              trigger={
                <Button variant="ghost" size="sm" className="max-md:h-10 max-md:w-full" disabled={auth.action.disabled}>
                  {auth.action.label}
                </Button>
              }
            />
          ) : auth.action && (
            <Button
              type="button"
              size="sm"
              variant="secondary"
              className="max-md:h-10 max-md:w-full"
              loading={auth.action.disabled}
              leadingIcon={auth.step === 'connect' && !auth.device && !auth.action.disabled ? (
                <KeyRound size={14} strokeWidth={1.75} aria-hidden="true" />
              ) : undefined}
              onClick={auth.action.run}
            >
              {auth.action.label}
            </Button>
          )}
        </SettingsRow>
      )}
      {auth.device && (
        <div className="border-t border-line px-4 py-5">
          <DeviceCodePanel
            code={auth.device.user_code ?? ''}
            verificationUri={auth.device.verification_uri ?? ''}
            expiresAt={auth.device.expires_at ?? ''}
            hint={auth.hint}
            retryLoading={auth.renew.disabled}
            copyAndOpenLabel={m.deviceCode_copyAndOpen()}
            retryLabel={auth.renew.label}
            expiredLabel={m.deviceCode_codeExpired()}
            formatExpiresIn={(time) => m.deviceCode_expiresIn({ time })}
            onRetry={auth.renew.run}
            onOpenUrl={(url) => void getBrowserHost().openExternal(url)}
            onCopyResult={(copied) => {
              if (!copied) toast.error(m.deviceCode_copyFailed())
            }}
            className="border-0 bg-transparent p-0"
          />
        </div>
      )}
    </SettingsSection>
  )
}
