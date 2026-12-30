import { Progress, Spinner } from '@memohai/ui'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'

export type ContainerCreatePhase =
  | 'preserving'
  | 'pulling'
  | 'creating'
  | 'restoring'
  | 'complete'
  | 'error'

export interface ContainerCreateProgressState {
  readonly phase: ContainerCreatePhase
  readonly percent: number
  readonly image?: string
  readonly error?: string
  readonly errorDetails?: unknown
}

export interface ContainerCreateProgressProps {
  readonly progress: ContainerCreateProgressState
}

export function ContainerCreateProgress({ progress }: ContainerCreateProgressProps) {
  const m = useMessages()
  const { phase, percent, error, errorDetails } = progress

  function renderLabel() {
    switch (phase) {
      case 'preserving':
        return <span>{m.bots_container_preservingData()}</span>
      case 'pulling':
        return (
          <span>
            {m.bots_container_pullingImage()}
            {percent > 0 && <span className="ml-1.5 tabular-nums">{percent}%</span>}
          </span>
        )
      case 'creating':
        return <span>{m.bots_container_creatingContainer()}</span>
      case 'restoring':
        return <span>{m.bots_container_restoringData()}</span>
      case 'complete':
        return <span>{m.bots_container_createSuccess()}</span>
      case 'error':
        return (
          <span className="text-danger">
            {error || m.bots_container_createFailed()}
            {errorDetails ? <ErrorCorrelation error={errorDetails} compact /> : null}
          </span>
        )
    }
  }

  return (
    <div className="space-y-2 rounded-xl border border-line bg-rail px-3.5 py-3">
      <div className="flex items-center gap-2 text-[12.5px] text-ink-2">
        {phase !== 'error' && phase !== 'complete' && <Spinner size="xs" />}
        <div className="min-w-0 flex-1">{renderLabel()}</div>
      </div>

      {phase === 'pulling' ? (
        <Progress
          value={percent}
          max={100}
          tone="accent"
          size="md"
          aria-label={m.bots_container_pullingImage()}
        />
      ) : phase === 'creating' || phase === 'restoring' || phase === 'preserving' ? (
        <div className="h-2 w-full overflow-hidden rounded-full bg-switch-off">
          <div className="h-full w-full animate-pulse rounded-full bg-accent/60" />
        </div>
      ) : phase === 'complete' ? (
        <Progress
          value={100}
          max={100}
          tone="ok"
          size="md"
          aria-label={m.bots_container_createSuccess()}
        />
      ) : null}
    </div>
  )
}
