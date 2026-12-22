import { createContext, useContext, useState, type ReactNode } from 'react'

interface SavedCard {
  edits: Record<string, unknown>
  panels: Map<string, string | string[]>
}

// The transcript unmounts rows outside the viewport. Keep only user edits in
// its own scope, without retaining renderers, callbacks, or chat history.
export const GenUiHistory = createContext<Map<string, SavedCard> | null>(null)

export function GenUiHistoryProvider({ children }: { children: ReactNode }) {
  const [cards] = useState(() => new Map<string, SavedCard>())
  return <GenUiHistory value={cards}>{children}</GenUiHistory>
}

// Tabs and accordions can have local state with no binding in the spec.
// Keep it out of the model state included in follow-up prompts.
export const PanelState = createContext<SavedCard['panels'] | null>(null)

export function usePanelValue<T extends string | string[]>(props: object) {
  const state = useContext(PanelState)
  const key = (props as { viewKey?: string }).viewKey
  const [value, setValue] = useState(() => key ? state?.get(key) as T | undefined : undefined)
  return [value, (next: T) => {
    if (key) state?.set(key, next)
    setValue(next)
  }] as const
}
