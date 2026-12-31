import { useRef, useState } from 'react'

// A second submit (or Back) can arrive in the same frame, before the UI disables
// the controls. Keep the guard on the editor, not on its platform buttons.
export function useFormAction<Action extends string>() {
  const running = useRef(false)
  const [pending, setPending] = useState<Action | null>(null)

  async function run(action: Action, perform: () => Promise<void>) {
    if (running.current) return false
    running.current = true
    setPending(action)
    try {
      await perform()
      return true
    } finally {
      running.current = false
      setPending(null)
    }
  }

  return { pending, run, isRunning: () => running.current }
}
