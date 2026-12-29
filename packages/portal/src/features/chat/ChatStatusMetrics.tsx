import type { ObservedUsage } from '@memoh/api-sdk';
import { cn } from '@memoh/ui';
import { useMessages } from '#shared/i18n';

/** Formats token counts identically to Kodex AgentStatusMetrics.formatCompactTokenCount. */
export function formatCompactTokenCount(tokens: number): string {
  if (tokens < 1_000) return `${tokens}t`;
  if (tokens < 999_500) return `${Math.floor((tokens + 500) / 1_000)}k`;
  const hundredths = Math.floor(tokens / 10_000) + (tokens % 10_000 >= 5_000 ? 1 : 0);
  const decimal = String(hundredths % 100)
    .padStart(2, '0')
    .replace(/0+$/, '');
  const whole = Math.floor(hundredths / 100);
  return decimal ? `${whole}.${decimal}M` : `${whole}M`;
}

export interface ContextUsageMetrics {
  usedTokens: number;
  contextWindow: number | null;
  percent: number | null;
  label: string;
}

export function computeContextUsageMetrics(
  usage?: ObservedUsage,
  fallbackContextWindow?: bigint,
): ContextUsageMetrics | null {
  if (!usage) return null;
  const rawUsed =
    usage.totalTokens !== undefined
      ? Number(usage.totalTokens)
      : usage.inputTokens !== undefined || usage.outputTokens !== undefined
        ? Number((usage.inputTokens ?? 0n) + (usage.outputTokens ?? 0n))
        : null;
  if (rawUsed === null || !Number.isFinite(rawUsed) || rawUsed < 0) return null;
  const rawWindow =
    usage.contextWindowTokens !== undefined && usage.contextWindowTokens > 0n
      ? Number(usage.contextWindowTokens)
      : fallbackContextWindow !== undefined && fallbackContextWindow > 0n
        ? Number(fallbackContextWindow)
        : null;
  if (rawUsed === 0 && rawWindow === null) return null;
  const usedLabel = formatCompactTokenCount(rawUsed);
  if (rawWindow !== null && rawWindow > 0) {
    const percent = Math.round((rawUsed * 100) / rawWindow);
    const windowLabel = formatCompactTokenCount(rawWindow);
    return {
      usedTokens: rawUsed,
      contextWindow: rawWindow,
      percent,
      label: `${usedLabel}/${windowLabel} (${percent}%)`,
    };
  }
  return {
    usedTokens: rawUsed,
    contextWindow: null,
    percent: null,
    label: usedLabel,
  };
}

export function ChatStatusMetrics({
  usage,
  fallbackContextWindow,
}: {
  usage?: ObservedUsage;
  fallbackContextWindow?: bigint;
}) {
  const m = useMessages();
  const metrics = computeContextUsageMetrics(usage, fallbackContextWindow);
  if (!metrics) return null;
  const tooltip =
    metrics.contextWindow !== null && metrics.percent !== null
      ? m.chat_metrics_contextTooltip({
          used: metrics.usedTokens.toLocaleString(),
          window: metrics.contextWindow.toLocaleString(),
          percent: metrics.percent,
        })
      : m.chat_metrics_contextTooltipUnknown({ used: metrics.usedTokens.toLocaleString() });
  const high = metrics.percent !== null && metrics.percent >= 85;
  return (
    <span
      data-testid="chat-context-metrics"
      title={tooltip}
      className={cn(
        'inline-flex shrink-0 items-center gap-1.5 rounded-control px-1.5 py-0.5 text-[12px] tabular-nums',
        high ? 'bg-danger/10 text-danger' : 'text-ink-3',
      )}
    >
      {metrics.percent !== null && (
        <span aria-hidden="true" className="inline-block h-1.5 w-8 overflow-hidden rounded-full bg-line">
          <span
            className={cn('block h-full rounded-full', high ? 'bg-danger' : 'bg-accent')}
            style={{ width: `${Math.min(100, Math.max(2, metrics.percent))}%` }}
          />
        </span>
      )}
      <span>{metrics.label}</span>
    </span>
  );
}
