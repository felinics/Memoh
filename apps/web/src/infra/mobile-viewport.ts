const HEIGHT = '--app-viewport-height'
const TOP = '--app-viewport-top'

// Browsers that resize the layout viewport already get the right geometry from
// dvh. Safari in a browser tab can pan the visible rectangle as well.
function observeVisibleViewport(style: CSSStyleDeclaration) {
  const viewport = window.visualViewport
  if (!viewport) return
  const sync = () => {
    const scale = viewport.scale > 0 ? viewport.scale : 1
    if (!viewport.height || viewport.height * scale >= window.innerHeight - 1) {
      style.removeProperty(HEIGHT)
      style.removeProperty(TOP)
      return
    }
    style.setProperty(HEIGHT, viewport.height + 'px')
    style.setProperty(TOP, viewport.offsetTop + 'px')
  }
  sync()
  viewport.addEventListener('resize', sync)
  viewport.addEventListener('scroll', sync)
  window.addEventListener('resize', sync)
  return () => {
    viewport.removeEventListener('resize', sync)
    viewport.removeEventListener('scroll', sync)
    window.removeEventListener('resize', sync)
  }
}

// A field can already have focus when a smaller viewport cuts it off.
// Check after layout so the browser can scroll only the necessary distance.
function observeFieldVisibility() {
  const root = document.getElementById('root')
  if (!root) return
  const touch = window.matchMedia('(pointer: coarse)')
  let height = 0
  const observer = new ResizeObserver(([entry]) => {
    const shrinking = entry.contentRect.height < height
    height = entry.contentRect.height
    if (!shrinking || !touch.matches) return
    const field = document.activeElement
    if (!field?.matches(':read-write') || field.closest('[data-ime-dock]')) return
    field.scrollIntoView({ block: 'nearest', inline: 'nearest', behavior: 'instant' })
  })
  observer.observe(root)
  return () => observer.disconnect()
}

export function installMobileViewport(): () => void {
  const style = document.documentElement.style
  const disposeFields = observeFieldVisibility()
  const disposeViewport = observeVisibleViewport(style)

  return () => {
    disposeFields?.()
    disposeViewport?.()
    style.removeProperty(HEIGHT)
    style.removeProperty(TOP)
  }
}
