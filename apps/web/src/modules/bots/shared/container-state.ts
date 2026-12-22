export interface ContainerStatusLike {
  readonly status?: string | null
  readonly task_running?: boolean | null
}

export interface ContainerLiveState {
  readonly rawStatus: string
  readonly taskRunning: boolean | undefined
  readonly isZombie: boolean
  readonly isRunning: boolean
  readonly isPaused: boolean
  readonly isBusy: boolean
}

/**
 * Determines true container runtime liveness.
 * A container with `status === 'running'` but `task_running === false` is a zombie/stalled task
 * and must never be reported as healthy/running.
 */
export function resolveContainerLiveState(
  container: ContainerStatusLike | null | undefined,
  metricsTaskRunning?: boolean | null,
  actionPending = false,
): ContainerLiveState {
  const rawStatus = container?.status?.trim().toLowerCase() ?? ''
  const taskRunning =
    metricsTaskRunning != null
      ? metricsTaskRunning
      : container?.task_running != null
        ? container.task_running
        : undefined
  const isZombie = rawStatus === 'running' && taskRunning === false
  const isRunning = rawStatus === 'running' && taskRunning !== false
  const isPaused = rawStatus === 'paused' || rawStatus === 'sleeping'
  const isBusy =
    actionPending ||
    rawStatus === 'starting' ||
    rawStatus === 'creating' ||
    rawStatus === 'stopping'

  return {
    rawStatus,
    taskRunning,
    isZombie,
    isRunning,
    isPaused,
    isBusy,
  }
}
