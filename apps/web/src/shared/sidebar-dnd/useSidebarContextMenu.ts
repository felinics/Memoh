import { createReturnFocusOnKeyboard } from '@memohai/ui'
import { useRef, useState } from 'react'

export type SidebarMenuAnchor = HTMLElement | { readonly getBoundingClientRect: () => DOMRect }

export interface SidebarContextMenuState<TPayload = undefined> {
  readonly mode: 'button' | 'context'
  readonly id: string
  readonly payload: TPayload
  readonly anchor: SidebarMenuAnchor
}

export function useSidebarContextMenu<TPayload = undefined>() {
  const [state, setState] = useState<SidebarContextMenuState<TPayload> | null>(null)
  const returnFocusElRef = useRef<HTMLElement | null>(null)
  const skipFinalFocusRef = useRef(false)

  function openButtonMenu(
    id: string,
    anchorEl: HTMLButtonElement,
    ...rest: [TPayload] extends [undefined] ? [] : [payload: TPayload]
  ) {
    if (state?.mode === 'button' && state.id === id) {
      setState(null)
      return
    }
    returnFocusElRef.current = anchorEl
    skipFinalFocusRef.current = false
    setState({
      mode: 'button',
      id,
      payload: rest[0] as TPayload,
      anchor: anchorEl,
    })
  }

  function openContextMenu(
    id: string,
    clientX: number,
    clientY: number,
    returnFocusEl: HTMLButtonElement | null,
    ...rest: [TPayload] extends [undefined] ? [] : [payload: TPayload]
  ) {
    returnFocusElRef.current = returnFocusEl
    skipFinalFocusRef.current = false
    setState({
      mode: 'context',
      id,
      payload: rest[0] as TPayload,
      anchor: {
        getBoundingClientRect: () =>
          DOMRect.fromRect({ x: clientX, y: clientY, width: 0, height: 0 }),
      },
    })
  }

  function close(options?: { readonly skipFocusRestore?: boolean }) {
    if (options?.skipFocusRestore) {
      skipFinalFocusRef.current = true
    }
    setState(null)
  }

  function handleFinalFocus(closeType: string): boolean | HTMLElement {
    return createReturnFocusOnKeyboard(returnFocusElRef, {
      skipRef: skipFinalFocusRef,
    })(closeType)
  }

  return {
    state,
    isOpen: state !== null,
    isButtonOpen: (id: string) => state?.mode === 'button' && state.id === id,
    openButtonMenu,
    openContextMenu,
    close,
    handleFinalFocus,
  }
}
