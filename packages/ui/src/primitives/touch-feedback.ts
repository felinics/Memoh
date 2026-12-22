import type { PointerEvent } from 'react'

const rippleSelector = ':scope > .ui-touch-ripple'
const minimumPressMs = 170

function release(event: PointerEvent<HTMLElement>) {
  if (event.pointerType !== 'touch' || !event.isPrimary) return
  const ripple = event.currentTarget.querySelector<HTMLElement>(rippleSelector)
  // Implicit capture is lost after pointerup. Only the first event owns release.
  if (ripple?.dataset.touching === undefined) return
  const elapsed = performance.now() - Number(ripple.dataset.touching)
  delete ripple.dataset.touching

  if (event.type !== 'pointerup' || window.matchMedia('(prefers-reduced-motion: reduce)').matches) {
    ripple.remove()
    return
  }

  // Let a quick tap develop without delaying the action or navigation.
  const fade = ripple.animate({ opacity: 0 }, {
    delay: Math.max(0, minimumPressMs - elapsed),
    duration: 210,
    easing: 'linear',
    fill: 'forwards',
  })
  fade.onfinish = fade.oncancel = () => ripple.remove()
}

// Clip only the ink, leaving the control's badges and focus ring alone.
// Its child expands independently of the fade, even on a very short tap.
export const touchFeedback = {
  'data-touch-feedback': '',
  onPointerDownCapture(event: PointerEvent<HTMLElement>) {
    if (event.pointerType !== 'touch' || !event.isPrimary) return
    const control = event.currentTarget
    if (control.matches(':disabled, [aria-disabled="true"], [data-disabled]')) return
    if (event.target instanceof Element && event.target.closest('[data-touch-feedback]') !== control) return

    const rect = control.getBoundingClientRect()
    const width = control.clientWidth
    const height = control.clientHeight
    const dx = event.clientX - rect.left - control.clientLeft - width / 2
    const dy = event.clientY - rect.top - control.clientTop - height / 2

    control.querySelector(rippleSelector)?.remove()
    const ripple = document.createElement('span')
    ripple.className = 'ui-touch-ripple'
    ripple.setAttribute('aria-hidden', 'true')
    ripple.dataset.touching = String(performance.now())
    ripple.style.setProperty('--touch-dx', `${dx}px`)
    ripple.style.setProperty('--touch-dy', `${dy}px`)
    ripple.style.setProperty('--touch-size', `${Math.hypot(width, height)}px`)
    control.append(ripple)
  },
  onPointerUpCapture: release,
  onPointerCancelCapture: release,
  onLostPointerCaptureCapture: release,
  onPointerLeave: release,
}
