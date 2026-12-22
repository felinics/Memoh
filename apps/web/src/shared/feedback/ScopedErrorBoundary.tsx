import { Button, CalloutBanner, cn } from '@memohai/ui'
import { CircleAlert } from 'lucide-react'
import { Component, type ErrorInfo, type ReactNode } from 'react'
import { getMessages } from '@/infra/i18n'
import { captureException } from '@/infra/sentry'

export interface ScopedErrorBoundaryProps {
  /** Resets captured error state whenever this scope key changes (e.g. messageId, tabId, section). */
  readonly resetKey?: string | number | null
  /** Compact inline style for transcript rows vs padded panel style for workspace/settings panes. */
  readonly compact?: boolean
  readonly className?: string
  readonly children: ReactNode
  readonly fallback?: (retry: () => void) => ReactNode
}

interface ScopedErrorBoundaryState {
  readonly hasError: boolean
  readonly resetKey?: string | number | null
}

/**
 * Granular error boundary isolating render exceptions inside a single transcript message,
 * workspace tab, or settings section so one malformed payload cannot take down the app.
 */
export class ScopedErrorBoundary extends Component<
  ScopedErrorBoundaryProps,
  ScopedErrorBoundaryState
> {
  override state: ScopedErrorBoundaryState = {
    hasError: false,
    resetKey: this.props.resetKey,
  }

  static getDerivedStateFromError(): Partial<ScopedErrorBoundaryState> {
    return { hasError: true }
  }

  static getDerivedStateFromProps(
    props: ScopedErrorBoundaryProps,
    state: ScopedErrorBoundaryState,
  ): Partial<ScopedErrorBoundaryState> | null {
    if (props.resetKey !== state.resetKey) {
      return { hasError: false, resetKey: props.resetKey }
    }
    return null
  }

  override componentDidCatch(error: Error, info: ErrorInfo): void {
    captureException(error, { componentStack: info.componentStack })
  }

  private readonly handleRetry = () => {
    this.setState({ hasError: false })
  }

  override render(): ReactNode {
    if (!this.state.hasError) {
      return this.props.children
    }
    if (this.props.fallback) return this.props.fallback(this.handleRetry)
    const m = getMessages()
    if (this.props.compact) {
      return (
        <CalloutBanner
          tone="danger"
          className={cn('my-1', this.props.className)}
          description={m.common_somethingWentWrong()}
          action={
            <Button size="sm" variant="secondary" onClick={this.handleRetry}>
              {m.common_retry()}
            </Button>
          }
        />
      )
    }
    return (
      <div
        role="alert"
        className={cn(
          'flex min-h-[200px] flex-1 flex-col items-center justify-center gap-3 p-6 text-center text-[13.5px] text-ink-2',
          this.props.className,
        )}
      >
        <CircleAlert size={22} strokeWidth={1.65} className="text-danger" aria-hidden="true" />
        <p className="max-w-xs">{m.common_somethingWentWrong()}</p>
        <Button size="sm" variant="secondary" onClick={this.handleRetry}>
          {m.common_retry()}
        </Button>
      </div>
    )
  }
}
