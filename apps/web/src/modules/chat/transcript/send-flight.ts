import type { ChatMessage } from '@memohai/core/chat-engine'
import { prefersReducedMotion } from '@memohai/ui'
import { createContext, useContext, useState } from 'react'

const STIFFNESS = 198
const OVERSHOOT_PX = 1.5
const LIFT_DURATION_MS = 520
const CONTRACT_DURATION_MS = 205
const CONTRACT_EASING = 'cubic-bezier(0.4, 0.05, 0.27, 1)'
const SQUISH_X_PX = 12
const SQUISH_Y_PX = 2
const SQUISH_IN_EASING = 'cubic-bezier(0.42, 0, 0.32, 1)'
const SQUISH_OUT_EASING = 'cubic-bezier(0.2, 0.55, 0.28, 1)'
const CAPTURE_TTL_MS = 2500
// Memoh 1.0 welcome-to-dock composer drop curve (turn-entrance.ts).
const COMPOSER_DOCK_DURATION_MS = 400
const COMPOSER_DOCK_EASING = 'cubic-bezier(0.16, 1, 0.3, 1)'

export const SEND_BUTTON_SPRING = {
  durationMs: 220,
  easing: 'cubic-bezier(0.22, 1, 0.36, 1)',
} as const

const supportsLinear =
  typeof CSS !== 'undefined'
  && typeof CSS.supports === 'function'
  && CSS.supports('animation-timing-function', 'linear(0, 1)')

export function escapeAttrValue(value: string): string {
  if (typeof CSS !== 'undefined' && typeof CSS.escape === 'function') {
    return CSS.escape(value)
  }
  return value.replace(/\\/g, '\\\\').replace(/"/g, '\\"')
}

function canAnimate(el: Element | null | undefined): el is HTMLElement {
  return Boolean(el && el instanceof HTMLElement && typeof el.animate === 'function')
}

/**
 * Computes a GPU-composited CSS `linear(...)` spring easing whose peak overshoot stays
 * constant in pixels (`OVERSHOOT_PX`) regardless of travel distance.
 */
function constantOvershootSpring(distancePx: number, durationMs: number): string {
  if (!supportsLinear) return 'cubic-bezier(0.22, 1, 0.36, 1)'

  const mp = distancePx > 1 ? Math.min(OVERSHOOT_PX / distancePx, 0.25) : 0
  const lnMp = mp > 0 ? -Math.log(mp) : 0
  const zeta = mp === 0 ? 1 : lnMp / Math.hypot(Math.PI, lnMp)

  const omega0 = Math.sqrt(STIFFNESS)
  const totalSec = durationMs / 1000
  const steps = 96
  const samples: string[] = ['0']

  for (let i = 1; i < steps; i += 1) {
    const t = (totalSec * i) / steps
    let v: number
    if (zeta >= 0.999) {
      v = 1 - Math.exp(-omega0 * t) * (1 + omega0 * t)
    } else {
      const root = Math.sqrt(1 - zeta * zeta)
      const wd = omega0 * root
      v = 1 - Math.exp(-zeta * omega0 * t) * (Math.cos(wd * t) + (zeta / root) * Math.sin(wd * t))
    }
    samples.push(String(Math.round(v * 10000) / 10000))
  }
  samples.push('1')
  return `linear(${samples.join(', ')})`
}

/**
 * Temporary 3-piece horizontal pill backdrop (left cap + scaleX center bridge + anchored right cap)
 * so width contraction preserves exact corner radii (pill for single-line, 20px for multi-line)
 * while keeping text at 1:1 scale with zero subpixel seams.
 */
function runHorizontalContraction(
  bubble: HTMLElement,
  textEl: HTMLElement,
  expandPx: number,
  endRect: DOMRect,
  radius: number,
  bgColor: string,
): Animation[] {
  const width = endRect.width
  const height = endRect.height
  const r = Math.min(radius, height / 2, width / 2)
  const capW = Math.max(1, Math.min(r, Math.floor(width / 2)))
  const overlap = Math.min(4, Math.max(1, Math.floor(width - capW)))
  const finalMidW = Math.max(0, width - 2 * capW)
  const startMidW = finalMidW + expandPx
  const endScaleX = startMidW > 0 ? finalMidW / startMidW : 1
  const fill = bgColor || 'var(--mine)'

  const stage = document.createElement('span')
  stage.setAttribute('aria-hidden', 'true')
  stage.style.cssText = 'position:absolute;inset:0;pointer-events:none;z-index:0;'

  const rightCap = document.createElement('span')
  rightCap.style.cssText = `position:absolute;top:0;bottom:0;right:0;z-index:1;width:${capW + overlap}px;border-radius:0 ${r}px ${r}px 0;background:${fill};`

  const midBar = document.createElement('span')
  midBar.style.cssText = `position:absolute;top:0;bottom:0;right:${capW}px;z-index:0;width:${startMidW}px;transform-origin:right center;background:${fill};`

  const leftCap = document.createElement('span')
  leftCap.style.cssText = `position:absolute;top:0;bottom:0;left:0;z-index:1;width:${capW + overlap}px;border-radius:${r}px 0 0 ${r}px;background:${fill};`

  stage.append(midBar, rightCap, leftCap)
  bubble.prepend(stage)
  bubble.style.backgroundColor = 'transparent'

  const opts: KeyframeAnimationOptions = {
    duration: CONTRACT_DURATION_MS,
    easing: CONTRACT_EASING,
    fill: 'both',
  }

  const aLeft = leftCap.animate([{ translate: `${-expandPx}px 0px` }, { translate: '0px 0px' }], opts)
  const aMid = midBar.animate([{ transform: 'scaleX(1)' }, { transform: `scaleX(${endScaleX})` }], opts)
  const aText = textEl.animate([{ translate: `${-expandPx}px 0px` }, { translate: '0px 0px' }], opts)

  const cleanup = () => {
    stage.remove()
    bubble.style.backgroundColor = ''
    aText.cancel()
  }
  void Promise.all([aLeft.finished, aMid.finished, aText.finished]).then(cleanup, cleanup)

  return [aLeft, aMid, aText]
}

interface ArmedSend {
  readonly scopeKey: string
  readonly startTextX: number
  readonly startTextY: number
  readonly composerTop: number
  readonly composerBottom: number
  readonly composerWidth: number
  readonly composerRight: number
  readonly composerCenterX: number
  readonly wasDraft: boolean
  readonly beforeTops: Map<HTMLElement, number>
  readonly previousMessageIds: ReadonlySet<string>
  readonly capturedAt: number
}

export interface CaptureSendOptions {
  readonly scopeKey: string
  readonly textarea: HTMLTextAreaElement | null
  readonly composer: HTMLElement | null
  readonly wasDraft: boolean
  readonly previousMessageIds: ReadonlySet<string>
}

export interface PendingSendTarget {
  readonly messageId: string
  readonly wasDraft: boolean
}

export interface SendFlightController {
  setListElement: (el: HTMLElement | null) => void
  capture: (opts: CaptureSendOptions) => void
  cancel: (scopeKey?: string) => void
  clearActiveGhosts: () => void
  promoteScopeKey: (fromKey: string, toKey: string) => void
  isScopePromoted: (fromKey: string, toKey: string) => boolean
  hasPendingScope: (scopeKey: string) => boolean
  findPendingTarget: (
    scopeKey: string,
    messages: readonly ChatMessage[],
  ) => PendingSendTarget | null
  play: (
    scopeKey: string,
    messageId: string,
    composerDock?: HTMLElement | null,
    flightLayer?: HTMLElement | null,
  ) => void
}

function nowMs(): number {
  return typeof performance !== 'undefined' ? performance.now() : Date.now()
}

export function createSendFlightController(): SendFlightController {
  let listEl: HTMLElement | null = null
  let armed: ArmedSend | null = null
  const promotedFromByTo = new Map<string, string>()
  const rowAnims = new WeakMap<HTMLElement, Animation>()
  const activeCleanups = new Set<() => void>()

  function getActiveArmed(scopeKey: string): ArmedSend | null {
    if (!armed) return null
    if (nowMs() - armed.capturedAt > CAPTURE_TTL_MS) {
      armed = null
      return null
    }
    if (armed.scopeKey !== scopeKey) return null
    return armed
  }

  return {
    setListElement(el) {
      listEl = el
    },

    capture({ scopeKey, textarea, composer, wasDraft, previousMessageIds }) {
      if (!scopeKey || prefersReducedMotion() || !textarea) {
        armed = null
        return
      }
      const tRect = textarea.getBoundingClientRect()
      const tStyle = getComputedStyle(textarea)
      const cRect = composer ? composer.getBoundingClientRect() : tRect
      const startTextX = tRect.left + (parseFloat(tStyle.paddingLeft) || 0)
      const startTextY = tRect.top + (parseFloat(tStyle.paddingTop) || 0)

      const beforeTops = new Map<HTMLElement, number>()
      if (listEl) {
        for (const el of listEl.querySelectorAll<HTMLElement>('[data-msg-row]')) {
          beforeTops.set(el, el.getBoundingClientRect().top)
        }
      }

      armed = {
        scopeKey,
        startTextX,
        startTextY,
        composerTop: cRect.top,
        composerBottom: cRect.bottom,
        composerWidth: cRect.width,
        composerRight: cRect.right,
        composerCenterX: cRect.left + cRect.width / 2,
        wasDraft,
        beforeTops,
        previousMessageIds,
        capturedAt: nowMs(),
      }
    },

    cancel(scopeKey) {
      if (!armed) return
      if (!scopeKey || armed.scopeKey === scopeKey) {
        armed = null
      }
    },

    clearActiveGhosts() {
      for (const cleanup of Array.from(activeCleanups)) {
        cleanup()
      }
    },

    promoteScopeKey(fromKey, toKey) {
      const from = fromKey.trim()
      const to = toKey.trim()
      if (!from || !to || from === to) return
      promotedFromByTo.delete(to)
      promotedFromByTo.set(to, from)
      while (promotedFromByTo.size > 64) {
        const oldest = promotedFromByTo.keys().next().value
        if (oldest === undefined) break
        promotedFromByTo.delete(oldest)
      }
      if (armed && armed.scopeKey === from) {
        armed = {
          ...armed,
          scopeKey: to,
        }
      }
    },

    isScopePromoted(fromKey, toKey) {
      const from = fromKey.trim()
      const to = toKey.trim()
      return Boolean(from && to && promotedFromByTo.get(to) === from)
    },

    hasPendingScope(scopeKey) {
      return Boolean(getActiveArmed(scopeKey.trim()))
    },

    findPendingTarget(scopeKey, messages) {
      const job = getActiveArmed(scopeKey)
      if (!job) return null
      for (let i = messages.length - 1; i >= 0; i -= 1) {
        const msg = messages[i]
        if (msg?.role === 'user' && !job.previousMessageIds.has(msg.id)) {
          return { messageId: msg.id, wasDraft: job.wasDraft }
        }
      }
      return null
    },

    play(scopeKey, messageId, composerDock, flightLayer) {
      const job = getActiveArmed(scopeKey)
      if (!job) return

      if (!listEl) return

      const escapedId = escapeAttrValue(messageId)
      const row = listEl.querySelector<HTMLElement>(`[data-msg-row="${escapedId}"]`)
      const bubble = listEl.querySelector<HTMLElement>(`[data-msg-bubble="${escapedId}"]`)
      const textEl = listEl.querySelector<HTMLElement>(`[data-msg-text="${escapedId}"]`)
      const actionsEl = row?.querySelector<HTMLElement>('[data-msg-actions]') ?? null
      // An attachment-only row is ready even though it has no text bubble.
      if (!job.wasDraft && !row) return
      armed = null

      if (row) {
        if (row.style.opacity === '0') row.style.opacity = ''
        if (row.style.visibility === 'hidden') row.style.visibility = ''
      }
      if (prefersReducedMotion()) return

      // 1. Existing rows shift upward in lockstep with horizontal contraction.
      const vh = window.innerHeight
      for (const [el, beforeTop] of job.beforeTops) {
        if (el === row || !el.isConnected || !canAnimate(el)) continue
        const prevAnim = rowAnims.get(el)
        if (prevAnim) {
          prevAnim.cancel()
          rowAnims.delete(el)
        }
        const afterTop = el.getBoundingClientRect().top
        const deltaY = beforeTop - afterTop
        if (Math.abs(deltaY) < 0.5) continue
        if (afterTop + el.offsetHeight < -240 || afterTop > vh + 240) continue
        const anim = el.animate([{ translate: `0px ${deltaY}px` }, { translate: '0px 0px' }], {
          duration: CONTRACT_DURATION_MS,
          easing: CONTRACT_EASING,
        })
        rowAnims.set(el, anim)
        void anim.finished.then(
          () => {
            if (rowAnims.get(el) === anim) rowAnims.delete(el)
          },
          () => {},
        )
      }

      // 2. First message from a centered welcome draft: glide the composer card down to the
      // bottom dock using Memoh 1.0's exact curve (400ms cubic-bezier(0.16, 1, 0.3, 1)) while
      // falling through into the bubble flight from the welcome textarea.
      if (job.wasDraft && composerDock) {
        const card = composerDock.querySelector<HTMLElement>('[data-composer-card]') ?? composerDock
        if (canAnimate(card)) {
          const nextRect = card.getBoundingClientRect()
          const compDeltaX = job.composerCenterX - (nextRect.left + nextRect.width / 2)
          const compDeltaY = job.composerTop - nextRect.top
          if (Math.hypot(compDeltaX, compDeltaY) > 4) {
            card.animate(
              [{ translate: `${compDeltaX}px ${compDeltaY}px` }, { translate: '0px 0px' }],
              {
                duration: COMPOSER_DOCK_DURATION_MS,
                easing: COMPOSER_DOCK_EASING,
              },
            )
          }
        }
      }

      // Fallback for attachment-only user turns with no text bubble.
      if (!row || !bubble || !textEl || !canAnimate(bubble) || !canAnimate(textEl)) {
        if (canAnimate(row)) {
          row.animate(
            [
              { opacity: 0, translate: '0px 10px' },
              { opacity: 1, translate: '0px 0px' },
            ],
            { duration: 220, easing: 'cubic-bezier(0.22, 1, 0.36, 1)' },
          )
        }
        return
      }

      const endRect = bubble.getBoundingClientRect()
      if (endRect.width < 1 || endRect.height < 1) return

      const bStyle = getComputedStyle(bubble)
      const bPadLeft = parseFloat(bStyle.paddingLeft) || 0
      const bPadTop = parseFloat(bStyle.paddingTop) || 0
      const bPadBottom = parseFloat(bStyle.paddingBottom) || 0
      const lineHeight = parseFloat(bStyle.lineHeight) || 22
      const isMultiline = bubble.clientHeight - bPadTop - bPadBottom > lineHeight * 1.5
      const radius = isMultiline ? 20 : endRect.height / 2
      const bubbleBg = bStyle.backgroundColor

      // Align right edge to composer right and clamp tall multi-line origins
      // so they never drop below the composer's bottom edge.
      const dx = job.composerRight - endRect.right
      const startLeft = job.startTextX - bPadLeft
      const expandPx = Math.max(0, endRect.left + dx - startLeft)
      const startTop = Math.min(job.startTextY - bPadTop, job.composerBottom - endRect.height)
      const dy = startTop - endRect.top
      const dist = Math.hypot(dx, dy)

      // Pixel-bounded momentum cushion anchored at bottom-right (100% 100%): small bubbles stay
      // crisp, tall multi-line bubbles never over-distort.
      const sizeScale = Math.min(1, Math.max(endRect.width, endRect.height) / 360)
      const sx = Math.max(0.5, 1 - (SQUISH_X_PX * sizeScale) / endRect.width)
      const sy = Math.max(0.5, 1 - (SQUISH_Y_PX * sizeScale) / endRect.height)

      // Fly an isolated ghost clone inside the dedicated z-15 flight overlay (strictly above
      // the z-10 composer dock while keeping ScrollArea at z-0 so assistant messages can never
      // paint on top of the composer). The ghost tracks the live bubble's viewport rect per
      // frame so streaming scroll adjustments land with zero seam and React reconciles cannot
      // interrupt or unmount the flight.
      if (flightLayer && flightLayer.isConnected) {
        const layerRect = flightLayer.getBoundingClientRect()
        const baseLeft = endRect.left - layerRect.left
        const baseTop = endRect.top - layerRect.top

        bubble.style.visibility = 'hidden'
        if (actionsEl) actionsEl.style.visibility = 'hidden'

        const track = document.createElement('div')
        track.style.cssText = `position:absolute;left:${baseLeft}px;top:${baseTop}px;width:${endRect.width}px;height:${endRect.height}px;pointer-events:none;will-change:transform;`

        const ghost = bubble.cloneNode(true) as HTMLElement
        ghost.removeAttribute('data-msg-bubble')
        ghost.style.visibility = 'visible'
        ghost.style.width = `${endRect.width}px`
        ghost.style.height = `${endRect.height}px`
        ghost.style.maxWidth = 'none'
        ghost.style.margin = '0'
        ghost.style.boxSizing = 'border-box'
        ghost.style.transformOrigin = '100% 100%'

        const ghostText = ghost.querySelector<HTMLElement>('[data-msg-text]')
        ghostText?.removeAttribute('data-msg-text')

        track.appendChild(ghost)
        flightLayer.appendChild(track)

        const anims: Animation[] = []
        if (expandPx > 4 && ghostText && canAnimate(ghostText)) {
          anims.push(...runHorizontalContraction(ghost, ghostText, expandPx, endRect, radius, bubbleBg))
        }
        if (dist > 0.5) {
          anims.push(
            ghost.animate([{ translate: `${dx}px ${dy}px` }, { translate: '0px 0px' }], {
              duration: LIFT_DURATION_MS,
              easing: constantOvershootSpring(dist, LIFT_DURATION_MS),
            }),
          )
        }
        anims.push(
          ghost.animate(
            [
              { transform: 'scale(1)', offset: 0, easing: SQUISH_IN_EASING },
              { transform: `scale(${sx}, ${sy})`, offset: 1 / 3, easing: SQUISH_OUT_EASING },
              { transform: 'scale(1)', offset: 0.9, easing: SQUISH_IN_EASING },
              { transform: 'scale(1)', offset: 1 },
            ],
            { duration: LIFT_DURATION_MS, easing: 'linear' },
          ),
        )

        let cleaned = false
        let trackRaf: number | null = null
        let lastHiddenBubble: HTMLElement | null = bubble
        let lastHiddenActions: HTMLElement | null = actionsEl

        const finishGhost = () => {
          if (cleaned) return
          cleaned = true
          activeCleanups.delete(finishGhost)
          if (trackRaf !== null) {
            cancelAnimationFrame(trackRaf)
            trackRaf = null
          }
          const curBubble = listEl?.querySelector<HTMLElement>(`[data-msg-bubble="${escapedId}"]`) ?? null
          const curRow = listEl?.querySelector<HTMLElement>(`[data-msg-row="${escapedId}"]`) ?? null
          const curActions = curRow?.querySelector<HTMLElement>('[data-msg-actions]') ?? null
          if (lastHiddenBubble) lastHiddenBubble.style.visibility = ''
          if (lastHiddenActions) lastHiddenActions.style.visibility = ''
          if (curBubble) curBubble.style.visibility = ''
          if (curActions) curActions.style.visibility = ''
          for (const anim of anims) {
            try {
              anim.cancel()
            } catch {
              // ignore already-finished animations
            }
          }
          track.remove()
        }

        const syncTrack = () => {
          if (cleaned) return
          if (!flightLayer.isConnected) {
            finishGhost()
            return
          }
          const curBubble = listEl?.querySelector<HTMLElement>(`[data-msg-bubble="${escapedId}"]`) ?? null
          if (curBubble && curBubble.isConnected) {
            const curRow = listEl?.querySelector<HTMLElement>(`[data-msg-row="${escapedId}"]`) ?? null
            const curActions = curRow?.querySelector<HTMLElement>('[data-msg-actions]') ?? null
            if (curBubble !== lastHiddenBubble) {
              if (lastHiddenBubble) lastHiddenBubble.style.visibility = ''
              lastHiddenBubble = curBubble
            }
            if (curActions !== lastHiddenActions) {
              if (lastHiddenActions) lastHiddenActions.style.visibility = ''
              lastHiddenActions = curActions
            }
            curBubble.style.visibility = 'hidden'
            if (curActions) curActions.style.visibility = 'hidden'

            const liveRect = curBubble.getBoundingClientRect()
            const curLayerRect = flightLayer.getBoundingClientRect()
            const shiftX = liveRect.left - curLayerRect.left - baseLeft
            const shiftY = liveRect.top - curLayerRect.top - baseTop
            track.style.transform = `translate3d(${shiftX}px, ${shiftY}px, 0)`
          }
          trackRaf = requestAnimationFrame(syncTrack)
        }

        activeCleanups.add(finishGhost)
        trackRaf = requestAnimationFrame(syncTrack)
        void Promise.all(anims.map((a) => a.finished)).then(finishGhost, finishGhost)
        return
      }

      // Fallback when no overlay container is mounted (e.g. unit tests / dense sub-session).
      bubble.style.transformOrigin = '100% 100%'
      if (actionsEl) actionsEl.style.visibility = 'hidden'

      const anims: Animation[] = []
      if (expandPx > 4) {
        anims.push(...runHorizontalContraction(bubble, textEl, expandPx, endRect, radius, bubbleBg))
      }
      if (dist > 0.5) {
        anims.push(
          bubble.animate([{ translate: `${dx}px ${dy}px` }, { translate: '0px 0px' }], {
            duration: LIFT_DURATION_MS,
            easing: constantOvershootSpring(dist, LIFT_DURATION_MS),
          }),
        )
      }
      anims.push(
        bubble.animate(
          [
            { transform: 'scale(1)', offset: 0, easing: SQUISH_IN_EASING },
            { transform: `scale(${sx}, ${sy})`, offset: 1 / 3, easing: SQUISH_OUT_EASING },
            { transform: 'scale(1)', offset: 0.9, easing: SQUISH_IN_EASING },
            { transform: 'scale(1)', offset: 1 },
          ],
          { duration: LIFT_DURATION_MS, easing: 'linear' },
        ),
      )

      let cleaned = false
      const finishRow = () => {
        if (cleaned) return
        cleaned = true
        bubble.style.transformOrigin = ''
        if (actionsEl) actionsEl.style.visibility = ''
      }
      void Promise.all(anims.map((a) => a.finished)).then(finishRow, finishRow)
    },
  }
}

export const SendFlightContext = createContext<SendFlightController | null>(null)

export function useSendFlight(): SendFlightController | null {
  return useContext(SendFlightContext)
}

export function useSendFlightController(): SendFlightController {
  const [controller] = useState<SendFlightController>(createSendFlightController)
  return controller
}

export function playSendButtonSpring(button: HTMLButtonElement | null): void {
  if (!canAnimate(button) || prefersReducedMotion()) return
  button.animate([{ transform: 'scale(0.86)' }, { transform: 'scale(1)' }], {
    duration: SEND_BUTTON_SPRING.durationMs,
    easing: SEND_BUTTON_SPRING.easing,
  })
}
