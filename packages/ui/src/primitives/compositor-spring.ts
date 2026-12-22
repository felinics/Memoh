import { prefersReducedMotion } from '../targets/scroll'

export interface SpringConfig {
  readonly stiffness: number
  readonly damping: number
  readonly mass: number
  readonly onRest?: () => void
  readonly restDisplacement?: number
  readonly restVelocity?: number
  readonly maxDurationMs?: number
  readonly sampleHz?: number
}

/** Page switches (home ⇄ chat), sheets, and push/pop stacks tuned on device. */
export const PAGE_SPRING: SpringConfig = { stiffness: 500, damping: 50, mass: 0.8 }

const DEFAULT_SOLVE_SPRING: SpringConfig = { stiffness: 380, damping: 32, mass: 1 }

function clamp01(value: number): number {
  return Math.max(0, Math.min(1, value))
}

/** Resistance curve past an edge: the further the drag, the less it moves. */
export function rubberBand(distance: number, dimension: number, constant = 0.55): number {
  if (dimension <= 0) return 0
  const sign = distance < 0 ? -1 : 1
  const abs = Math.abs(distance)
  return sign * (1 - 1 / ((abs * constant) / dimension + 1)) * dimension
}

/** Release velocity tracker over the last ~85ms of pointer samples, in px/s. */
export class VelocityTracker {
  private samples: { pos: number; time: number }[] = []

  reset(): void {
    this.samples.length = 0
  }

  add(pos: number, time = performance.now()): void {
    this.samples.push({ pos, time })
    const cutoff = time - 85
    while (this.samples.length > 2 && this.samples[0]!.time < cutoff) {
      this.samples.shift()
    }
  }

  getVelocity(): number {
    if (this.samples.length < 2) return 0
    const first = this.samples[0]!
    const last = this.samples[this.samples.length - 1]!
    const dt = (last.time - first.time) / 1000
    return dt > 0.001 ? (last.pos - first.pos) / dt : 0
  }
}

interface SpringCurve {
  readonly values: number[]
  readonly velocities: number[]
  readonly durationMs: number
}

function solveSpringCurve(
  from: number,
  to: number,
  initialVelocity: number,
  config: Partial<SpringConfig> = {},
): SpringCurve {
  const m = config.mass ?? 1
  const k = (config.stiffness ?? DEFAULT_SOLVE_SPRING.stiffness) / m
  const c = (config.damping ?? DEFAULT_SOLVE_SPRING.damping) / m
  const hz = config.sampleHz ?? 120
  const dt = 1 / hz
  const substeps = 2
  const h = dt / substeps
  const values = [from]
  const velocities = [initialVelocity]

  let x = from
  let v = initialVelocity
  const span = Math.max(0.05, Math.abs(to - from))
  const restDelta = span * (config.restDisplacement ?? 0.0012)
  const restSpeed = span * (config.restVelocity ?? 0.008)
  const maxFrames = config.maxDurationMs
    ? Math.max(8, Math.ceil((config.maxDurationMs / 1000) * hz))
    : 108

  for (let frame = 0; frame < maxFrames; frame++) {
    for (let s = 0; s < substeps; s++) {
      const a = -k * (x - to) - c * v
      v += a * h
      x += v * h
    }
    values.push(x)
    velocities.push(v)
    if (Math.abs(x - to) <= restDelta && Math.abs(v) <= restSpeed && frame > 6) {
      break
    }
  }
  values[values.length - 1] = to
  velocities[velocities.length - 1] = 0
  return { values, velocities, durationMs: (values.length - 1) * (1000 / hz) }
}

export interface SpringBinding {
  readonly el: HTMLElement | null | undefined
  readonly prop: 'transform' | 'opacity'
  readonly format: (value: number) => string
}

export interface SpringAnimationHandle {
  readonly finished: Promise<void>
  readonly cancel: () => void
}

/**
 * 120Hz WAAPI compositor spring driver with multi-element binding and mid-air interruption.
 * Solved ahead of time as linear keyframes so transform/opacity run purely on the compositor.
 */
export class CompositorSpring {
  current: number
  velocity = 0
  private readonly defaultConfig: Partial<SpringConfig>
  private readonly bindingsFactory: () => SpringBinding[]
  private activeAnims: Animation[] = []
  private activeHandles = new Set<Animation>()
  private curve: SpringCurve | null = null
  private startTime = 0
  private animSeq = 0

  constructor(initialValue?: number, bindingsFactory?: () => SpringBinding[])
  constructor(config?: SpringConfig)
  constructor(
    initialValueOrConfig: number | SpringConfig = 0,
    bindingsFactory: () => SpringBinding[] = () => [],
  ) {
    if (typeof initialValueOrConfig === 'number') {
      this.current = initialValueOrConfig
      this.defaultConfig = DEFAULT_SOLVE_SPRING
      this.bindingsFactory = bindingsFactory
    } else {
      this.current = 0
      this.defaultConfig = initialValueOrConfig
      this.bindingsFactory = () => []
    }
  }

  sampleMidAirIfRunning(): void {
    if (!this.curve || this.activeAnims.length === 0) return
    const elapsed = performance.now() - this.startTime
    const progress = clamp01(elapsed / Math.max(1, this.curve.durationMs))
    const idxFloat = progress * (this.curve.values.length - 1)
    const i0 = Math.floor(idxFloat)
    const i1 = Math.min(this.curve.values.length - 1, i0 + 1)
    const frac = idxFloat - i0
    const values = this.curve.values
    const velocities = this.curve.velocities
    this.current = values[i0]! + (values[i1]! - values[i0]!) * frac
    this.velocity = velocities[i0]! + (velocities[i1]! - velocities[i0]!) * frac
    this.cancelAnims()
  }

  cancelAnims(): void {
    this.animSeq += 1
    for (const anim of this.activeAnims) {
      try {
        anim.cancel()
      } catch {
        // Ignore already-detached animations.
      }
    }
    this.activeAnims.length = 0
    this.curve = null
  }

  private applyInline(val: number): void {
    for (const binding of this.bindingsFactory()) {
      if (binding.el) {
        binding.el.style[binding.prop] = binding.format(val)
      }
    }
  }

  setImmediate(val: number, vel = 0): void {
    this.cancelAnims()
    this.current = val
    this.velocity = vel
    this.applyInline(val)
  }

  springTo(
    target: number,
    initialVelocity: number | null = null,
    config: Partial<SpringConfig> = {},
  ): void {
    this.sampleMidAirIfRunning()
    const v0 = initialVelocity !== null ? initialVelocity : this.velocity

    if (prefersReducedMotion()) {
      this.setImmediate(target)
      config.onRest?.()
      return
    }

    if (Math.abs(this.current - target) < 0.001 && Math.abs(v0) < 0.01) {
      this.setImmediate(target)
      config.onRest?.()
      return
    }

    const mergedConfig: Partial<SpringConfig> = { ...this.defaultConfig, ...config }
    const curve = solveSpringCurve(this.current, target, v0, mergedConfig)
    const seq = ++this.animSeq
    this.curve = curve
    this.startTime = performance.now()
    this.current = target
    this.velocity = 0
    // Resting inline style holds the target; the running WAAPI animation overrides it until finish.
    this.applyInline(target)

    const bindings = this.bindingsFactory()
    let attachedOnFinish = false
    for (const binding of bindings) {
      if (!binding.el || typeof binding.el.animate !== 'function') continue
      const frames = curve.values.map((value) => ({
        [binding.prop]: binding.format(value),
      }))
      const anim = binding.el.animate(frames, {
        duration: Math.max(1, curve.durationMs),
        easing: 'linear',
      })
      if (!attachedOnFinish) {
        attachedOnFinish = true
        anim.onfinish = () => {
          if (this.animSeq !== seq) return
          this.activeAnims.length = 0
          this.curve = null
          config.onRest?.()
        }
      }
      this.activeAnims.push(anim)
    }

    if (this.activeAnims.length === 0) {
      this.curve = null
      config.onRest?.()
    }
  }

  animateTranslateXPercent(
    element: HTMLElement,
    fromPercent: number,
    toPercent: number,
    initialVelocity = 0,
  ): SpringAnimationHandle {
    if (
      prefersReducedMotion()
      || typeof element.animate !== 'function'
      || fromPercent === toPercent
    ) {
      element.style.transform = `translate3d(${toPercent}%, 0, 0)`
      return {
        finished: Promise.resolve(),
        cancel: () => {},
      }
    }

    const curve = solveSpringCurve(fromPercent, toPercent, initialVelocity, this.defaultConfig)
    const keyframes: Keyframe[] = curve.values.map((val) => ({
      transform: `translate3d(${val.toFixed(4)}%, 0, 0)`,
    }))

    const animation = element.animate(keyframes, {
      duration: Math.max(16, Math.round(curve.durationMs)),
      easing: 'linear',
      fill: 'forwards',
    })
    this.activeHandles.add(animation)

    const finished = animation.finished
      .then(() => {
        element.style.transform = `translate3d(${toPercent}%, 0, 0)`
        animation.cancel()
      })
      .catch(() => {
        // Cancelled mid-flight by a subsequent transition.
      })
      .finally(() => {
        this.activeHandles.delete(animation)
      })

    return {
      finished,
      cancel: () => {
        this.activeHandles.delete(animation)
        animation.cancel()
      },
    }
  }

  cancelAll(): void {
    this.cancelAnims()
    for (const animation of this.activeHandles) {
      animation.cancel()
    }
    this.activeHandles.clear()
  }
}
