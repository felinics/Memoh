import { getMessages, type Messages } from '@/infra/i18n'
import { formatMetricBytes, formatMetricPercent } from '@/shared/format'

export interface RuntimeMetricsSource {
  readonly supported?: boolean
  readonly metrics?: {
    readonly cpu?: { readonly usage_percent?: number; readonly cores?: number }
    readonly memory?: { readonly usage_bytes?: number; readonly limit_bytes?: number }
    readonly storage?: { readonly used_bytes?: number; readonly limit_bytes?: number }
  }
  readonly resource_limits?: {
    readonly desired?: {
      readonly cpu_millicores?: number
      readonly memory_bytes?: number
      readonly storage_bytes?: number
    }
  }
}

export interface RuntimeMetricCard {
  readonly key: 'cpu' | 'memory' | 'storage'
  readonly label: string
  readonly value: string
  readonly sub?: string
}

export function buildRuntimeMetricCards(
  source: RuntimeMetricsSource | null | undefined,
  m: Messages = getMessages(),
): RuntimeMetricCard[] {
  if (!source?.metrics || source.supported === false) return []

  const cpu = source.metrics.cpu
  const mem = source.metrics.memory
  const storage = source.metrics.storage
  const desired = source.resource_limits?.desired

  const cores = cpu?.cores || (desired?.cpu_millicores ? desired.cpu_millicores / 1000 : 0)
  const memLimit = mem?.limit_bytes || desired?.memory_bytes || 0
  const storageLimit = storage?.limit_bytes || desired?.storage_bytes || 0

  const cards: RuntimeMetricCard[] = [
    {
      key: 'cpu',
      label: m.bots_container_metricsLabels_cpu(),
      value: formatMetricPercent(cpu?.usage_percent),
      sub: cores > 0
        ? m.bots_overview_runtimeCpuCores({ count: Number(cores.toFixed(3)) })
        : undefined,
    },
    {
      key: 'memory',
      label: m.bots_container_metricsLabels_memory(),
      value: mem?.usage_bytes === 0 ? '0 MiB' : formatMetricBytes(mem?.usage_bytes),
      sub: memLimit > 0 ? formatMetricBytes(memLimit) : undefined,
    },
    {
      key: 'storage',
      label: m.bots_container_metricsLabels_storage(),
      value: formatMetricBytes(storage?.used_bytes),
      sub: storageLimit > 0 ? formatMetricBytes(storageLimit) : undefined,
    },
  ]
  const readings = { cpu: cpu?.usage_percent, memory: mem?.usage_bytes, storage: storage?.used_bytes }
  return cards.filter(({ key }) => Number.isFinite(readings[key]))
}
