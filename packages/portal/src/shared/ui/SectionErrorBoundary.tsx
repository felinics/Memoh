import type { ErrorBoundaryMetadata, ErrorBoundaryMetadataCarrier } from '@memoh/api-sdk';
import { Button, CalloutBanner, SurfaceCard } from '@memoh/ui';
import { AlertTriangle, RotateCcw } from 'lucide-react';
import { Component, useEffect, type ReactNode } from 'react';
import { useMessages } from '#shared/i18n';
import { resetFailedLazyPanels } from './lazyPanel';

export interface SectionErrorBoundaryProps {
  /** Stable feature or section identifier attached to React 19 onCaughtError telemetry metadata. */
  readonly featureName: string;
  /** Changing this key clears an active error state so section/tenant switches recover cleanly. */
  readonly resetKey?: string;
  /** Renders a compact inline fallback suitable for cards or narrow panels. */
  readonly compact?: boolean;
  readonly children: ReactNode;
}

interface SectionErrorBoundaryState {
  readonly hasError: boolean;
  readonly caughtError: unknown;
  readonly prevResetKey: string | undefined;
}

function SectionErrorFallback({
  compact,
  caughtError,
  onRetry,
}: {
  readonly compact?: boolean;
  readonly caughtError: unknown;
  readonly onRetry: () => void;
}) {
  const m = useMessages();

  useEffect(() => {
    if (caughtError !== undefined) {
      resetFailedLazyPanels(caughtError);
    }
  }, [caughtError]);

  if (compact) {
    return (
      <CalloutBanner
        tone="danger"
        title={<span data-sentry-unmask="">{m.error_sectionTitle()}</span>}
        action={
          <Button variant="secondary" size="xs" data-sentry-unmask="" onClick={onRetry}>
            <RotateCcw size={13} aria-hidden="true" />
            {m.common_retry()}
          </Button>
        }
      >
        <span data-sentry-unmask="">{m.error_sectionDesc()}</span>
      </CalloutBanner>
    );
  }

  return (
    <SurfaceCard className="flex flex-col items-center justify-center gap-3 px-6 py-10 text-center" role="alert">
      <span className="grid size-10 place-items-center rounded-full bg-danger/10 text-danger">
        <AlertTriangle size={18} aria-hidden="true" />
      </span>
      <div className="space-y-1">
        <div data-sentry-unmask="" className="text-[14.5px] font-medium text-ink">
          {m.error_sectionTitle()}
        </div>
        <p data-sentry-unmask="" className="max-w-sm text-[13px] leading-relaxed text-ink-3">
          {m.error_sectionDesc()}
        </p>
      </div>
      <Button variant="secondary" size="sm" data-sentry-unmask="" onClick={onRetry} className="mt-1">
        <RotateCcw size={14} aria-hidden="true" />
        {m.common_retry()}
      </Button>
    </SurfaceCard>
  );
}

/**
 * Isolates rendering errors within a settings section or feature widget without tearing down
 * the surrounding app shell. Exposes ErrorBoundaryMetadataCarrier so React 19's root
 * onCaughtError handler serves as the single error-tracking capture point.
 */
export class SectionErrorBoundary
  extends Component<SectionErrorBoundaryProps, SectionErrorBoundaryState>
  implements ErrorBoundaryMetadataCarrier
{
  constructor(props: SectionErrorBoundaryProps) {
    super(props);
    this.state = {
      hasError: false,
      caughtError: undefined,
      prevResetKey: props.resetKey,
    };
  }

  static getDerivedStateFromError(error: unknown): Partial<SectionErrorBoundaryState> {
    return { hasError: true, caughtError: error };
  }

  static getDerivedStateFromProps(
    props: SectionErrorBoundaryProps,
    state: SectionErrorBoundaryState,
  ): Partial<SectionErrorBoundaryState> | null {
    if (props.resetKey !== state.prevResetKey) {
      return {
        hasError: false,
        caughtError: undefined,
        prevResetKey: props.resetKey,
      };
    }
    return null;
  }

  getErrorTrackingMetadata(): ErrorBoundaryMetadata {
    return {
      boundary: 'section',
      feature: this.props.featureName,
    };
  }

  private readonly handleReset = (): void => {
    if (this.state.caughtError !== undefined) {
      resetFailedLazyPanels(this.state.caughtError);
    }
    this.setState({ hasError: false, caughtError: undefined });
  };

  override render(): ReactNode {
    if (!this.state.hasError) {
      return this.props.children;
    }
    return (
      <SectionErrorFallback
        compact={this.props.compact}
        caughtError={this.state.caughtError}
        onRetry={this.handleReset}
      />
    );
  }
}
