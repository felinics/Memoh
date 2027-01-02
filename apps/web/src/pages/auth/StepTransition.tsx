import { prefersReducedMotion } from '@memohai/ui'
import { Component, createRef, type ReactNode } from 'react'

interface Props {
  /** Changes whenever a part is added, replaced or removed. */
  readonly step: string
  readonly busy: boolean
  readonly className?: string
  readonly children: ReactNode
}

interface Snapshot {
  readonly top: number
  readonly parts: { element: HTMLElement; copy: HTMLElement; left: number; top: number; width: number }[]
}

/** Freezes running transitions, so a copy does not jump to the state they were heading for. */
function copyAsShown(element: HTMLElement): HTMLElement {
  const copy = element.cloneNode(true) as HTMLElement
  const originals = [element, ...element.querySelectorAll<HTMLElement>('*')]
  const copies = [copy, ...copy.querySelectorAll<HTMLElement>('*')]
  originals.forEach((original, index) => {
    const { display, opacity, color, backgroundColor, borderColor } = getComputedStyle(original)
    Object.assign(copies[index]!.style, { display, opacity, color, backgroundColor, borderColor, transition: 'none', animation: 'none' })
  })
  return copy
}

/**
 * Moves the whole block to its new position while the replaced parts cross-fade into the new ones.
 * Parts are marked with `data-step-part`; login.css owns their entrance.
 * A class, because only getSnapshotBeforeUpdate can copy the outgoing DOM before React removes it.
 */
export class StepTransition extends Component<Props> {
  private readonly section = createRef<HTMLElement>()
  private motion: Animation | null = null

  override getSnapshotBeforeUpdate(previous: Props): Snapshot | null {
    const section = this.section.current
    if (!section || previous.step === this.props.step || prefersReducedMotion()) return null
    const parts = Array.from(section.querySelectorAll<HTMLElement>('[data-step-part]'), element => ({
      element,
      copy: copyAsShown(element),
      left: element.offsetLeft,
      top: element.offsetTop,
      width: element.offsetWidth,
    }))
    return { top: section.getBoundingClientRect().top, parts }
  }

  override componentDidUpdate(_props: Props, _state: unknown, snapshot: Snapshot | null) {
    const section = this.section.current
    if (!section || !snapshot) return

    this.motion?.cancel()
    const distance = snapshot.top - section.getBoundingClientRect().top
    if (distance) {
      this.motion = section.animate(
        [{ transform: `translateY(${distance}px)` }, { transform: 'none' }],
        { duration: 300, easing: 'cubic-bezier(0.32, 0.72, 0, 1)' },
      )
    }

    for (const { element, copy, left, top, width } of snapshot.parts) {
      // A part inside another removed part is already in that part's copy.
      if (element.isConnected || element.parentElement?.closest('[data-step-part]')?.isConnected === false) continue
      copy.inert = true
      copy.setAttribute('aria-hidden', 'true')
      for (const node of [copy, ...copy.querySelectorAll('[id], [data-step-part]')]) {
        node.removeAttribute('id')
        node.removeAttribute('data-step-part')
      }
      Object.assign(copy.style, { position: 'absolute', margin: '0', left: `${left}px`, top: `${top}px`, width: `${width}px` })
      section.append(copy)
      const fade = copy.animate([{ opacity: 0 }], { duration: 80, easing: 'ease', fill: 'forwards' })
      fade.onfinish = () => copy.remove()
    }
  }

  override render() {
    return (
      <section ref={this.section} data-busy={this.props.busy || undefined} className={this.props.className}>
        {this.props.children}
      </section>
    )
  }
}
