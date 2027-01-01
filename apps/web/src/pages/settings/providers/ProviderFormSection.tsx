import {
  Button,
  HoverCard,
  HoverCardContent,
  HoverCardTrigger,
  Spinner,
  cn,
  useIsMobileViewport,
} from '@memohai/ui'
import {
  AlertCircle,
  AlertTriangle,
  Check,
  RefreshCw,
} from 'lucide-react'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { ProviderConfiguration, ProviderField } from './ProviderEditor'
import type { ProviderFormState } from './useModelProviderEditor'

export function ProviderFormSection({ state }: { state: ProviderFormState }) {
  const config = state.configuration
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
