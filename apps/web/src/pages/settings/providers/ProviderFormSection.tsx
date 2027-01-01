import {
  Button,
  HoverCard,
  HoverCardContent,
  HoverCardTrigger,
  Spinner,
  useIsMobileViewport,
} from '@memohai/ui'
import {
  AlertCircle,
  Check,
  RefreshCw,
} from 'lucide-react'
import { ErrorCorrelation } from '@/shared/errors'
import { ProviderConfiguration, ProviderField } from './ProviderEditor'
import type { ProviderFormState } from './useModelProviderEditor'

export function ProviderFormSection({ state }: { state: ProviderFormState }) {
  const config = state.configuration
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
      <p>{testState.error}</p>
      <ErrorCorrelation error={testState.errorDetails} className="mt-2" />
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
                className="text-[12.5px] whitespace-pre-wrap break-words text-danger"
              >
                {feedback}
              </HoverCardContent>
            </HoverCard>
          ) : testButton}
        </>
      }
      afterSave={isMobile && feedback && (
        <div className="col-span-2 rounded-control bg-inset px-3 py-2 text-[12.5px] leading-relaxed whitespace-pre-wrap break-words text-danger">
          {feedback}
        </div>
      )}
    >
      {config.fields.map(item => <ProviderField key={item.id} prefix="model-provider" item={item} />)}
    </ProviderConfiguration>
  )
}
