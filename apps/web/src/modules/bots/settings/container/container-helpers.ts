import { getMessages, type Messages } from '@/infra/i18n'

export {
  buildRuntimeMetricCards,
  type RuntimeMetricCard,
  type RuntimeMetricsSource,
} from '../../shared/runtime-metrics'

export const BYTES_PER_GIB = 1024 ** 3

export function shortenImageRef(value: string | null | undefined): string {
  const ref = value?.trim() ?? ''
  if (!ref) return ''
  if (ref.startsWith('docker.io/library/')) return ref.slice('docker.io/library/'.length)
  if (ref.startsWith('docker.io/')) return ref.slice('docker.io/'.length)
  return ref
}

export interface CapacityHeadroom {
  readonly cpuMillicores: number
  readonly memoryBytes: number
}

export interface CapacityParties {
  readonly maxCpuMillicores?: number
  readonly maxMemoryBytes?: number
  readonly usedCpuMillicores?: number
  readonly usedMemoryBytes?: number
  readonly currentCpuMillicores?: number
  readonly currentMemoryBytes?: number
}

export function capacityHeadroom(parties: CapacityParties): CapacityHeadroom | null {
  const {
    maxCpuMillicores,
    maxMemoryBytes,
    usedCpuMillicores,
    usedMemoryBytes,
    currentCpuMillicores,
    currentMemoryBytes,
  } = parties
  if (maxCpuMillicores === undefined || maxMemoryBytes === undefined) return null
  if (usedCpuMillicores === undefined || usedMemoryBytes === undefined) return null
  if (currentCpuMillicores === undefined || currentMemoryBytes === undefined) return null
  return {
    cpuMillicores: maxCpuMillicores - (usedCpuMillicores - currentCpuMillicores),
    memoryBytes: maxMemoryBytes - (usedMemoryBytes - currentMemoryBytes),
  }
}

export function fitsHeadroom(
  target: { readonly cpuMillicores: number; readonly memoryBytes: number },
  headroom: CapacityHeadroom,
): boolean {
  return (
    target.cpuMillicores <= headroom.cpuMillicores
    && target.memoryBytes <= headroom.memoryBytes
  )
}

/**
 * Largest catalog class this Bot can move to now, or null when none fits.
 * Ported from 1.0 `lib/computer-capacity.ts`.
 */
export function affordableUpgrade<T extends { readonly cpu_millicores: number; readonly memory_bytes: number }>(
  classes: readonly T[],
  current: { readonly cpuMillicores?: number; readonly memoryBytes?: number },
  headroom: CapacityHeadroom,
): T | null {
  const currentCpu = current.cpuMillicores ?? 0
  const currentMemory = current.memoryBytes ?? 0
  let best: T | null = null
  for (const candidate of classes) {
    // A class may add memory without changing CPU, or the reverse. Neither
    // dimension may shrink, and at least one must grow.
    if (candidate.cpu_millicores < currentCpu || candidate.memory_bytes < currentMemory) continue
    if (candidate.cpu_millicores === currentCpu && candidate.memory_bytes === currentMemory) continue
    if (!fitsHeadroom({ cpuMillicores: candidate.cpu_millicores, memoryBytes: candidate.memory_bytes }, headroom)) continue
    if (!best || candidate.cpu_millicores > best.cpu_millicores
      || (candidate.cpu_millicores === best.cpu_millicores && candidate.memory_bytes > best.memory_bytes)) best = candidate
  }
  return best
}

export function rememberedWorkspaceImage(
  metadata: Record<string, unknown> | null | undefined,
): string {
  const workspace = metadata?.workspace
  if (!workspace || typeof workspace !== 'object' || Array.isArray(workspace)) return ''
  const image = (workspace as Record<string, unknown>).image
  return typeof image === 'string' ? shortenImageRef(image) : ''
}

export interface RememberedWorkspaceGPU {
  readonly exists: boolean
  readonly devices: readonly string[]
}

export function rememberedWorkspaceGPU(
  metadata: Record<string, unknown> | null | undefined,
): RememberedWorkspaceGPU {
  const workspace = metadata?.workspace
  if (!workspace || typeof workspace !== 'object' || Array.isArray(workspace)) {
    return { exists: false, devices: [] }
  }

  const workspaceRecord = workspace as Record<string, unknown>
  if (!Object.prototype.hasOwnProperty.call(workspaceRecord, 'gpu')) {
    return { exists: false, devices: [] }
  }

  const gpu = workspaceRecord.gpu
  if (!gpu || typeof gpu !== 'object' || Array.isArray(gpu)) {
    return { exists: true, devices: [] }
  }

  const rawDevices = (gpu as Record<string, unknown>).devices
  const devices = Array.isArray(rawDevices)
    ? rawDevices
        .filter((value): value is string => typeof value === 'string')
        .map((value) => value.trim())
        .filter(Boolean)
    : []

  return { exists: true, devices: [...new Set(devices)] }
}

export function parseCDIDevices(value: string): string[] {
  return [
    ...new Set(
      value
        .split(/[\n,]/)
        .map((item) => item.trim())
        .filter(Boolean),
    ),
  ]
}

export interface ContainerSnapshotLike {
  readonly name?: string
  readonly display_name?: string
  readonly runtime_snapshot_name?: string
  readonly snapshotter?: string
  readonly source?: string
  readonly kind?: string
  readonly managed?: boolean
  readonly version?: number
  readonly created_at?: string
}

export function snapshotDisplayName(value: ContainerSnapshotLike): string {
  return (value.display_name ?? value.name ?? value.runtime_snapshot_name ?? '').trim() || '-'
}

export function snapshotSourceText(
  value: ContainerSnapshotLike,
  m: Messages = getMessages(),
): string {
  const source = (value.source ?? '').trim().toLowerCase()
  if (!source) return '-'
  switch (source) {
    case 'manual':
      return m.bots_container_sourceManual()
    case 'pre_exec':
      return m.bots_container_sourcePreExec()
    case 'rollback':
      return m.bots_container_sourceRollback()
    default:
      return source
  }
}

export function canRollbackSnapshot(value: ContainerSnapshotLike): boolean {
  return Boolean(value.managed) && typeof value.version === 'number' && value.version > 0
}

function snapshotCreatedAtMs(value: ContainerSnapshotLike): number {
  const ts = Date.parse(value.created_at ?? '')
  return Number.isNaN(ts) ? Number.NEGATIVE_INFINITY : ts
}

/**
 * Only user-managed snapshots are restore points; read-only base image layers
 * (`managed !== true`, e.g. `sha256:...` layers) must never appear with rollback controls.
 */
export function sortManagedSnapshots<T extends ContainerSnapshotLike>(items: readonly T[]): T[] {
  return items
    .filter((item) => item.managed === true)
    .sort((left, right) => {
      const leftVersion = left.version ?? Number.NEGATIVE_INFINITY
      const rightVersion = right.version ?? Number.NEGATIVE_INFINITY
      if (leftVersion !== rightVersion) return rightVersion - leftVersion

      const createdDiff = snapshotCreatedAtMs(right) - snapshotCreatedAtMs(left)
      if (createdDiff !== 0) return createdDiff

      return snapshotDisplayName(left).localeCompare(snapshotDisplayName(right))
    })
}

export function parentPath(path: string): string {
  const trimmed = path.replace(/\/+$/, '')
  if (!trimmed || trimmed === '/') return '/'
  const idx = trimmed.lastIndexOf('/')
  if (idx <= 0) return '/'
  return trimmed.slice(0, idx)
}
