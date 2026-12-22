import { useRef, useState } from 'react'

// Enter and blur can submit the same edit. Clear only the version accepted
// by the server, even when the next draft happens to contain identical text.
export function useAgentDraft<T>() {
  const [drafts, setDrafts] = useState<Record<string, { value: T }>>({})
  const pending = useRef(new WeakSet<{ value: T }>())

  function edit(id: string, value: T) {
    setDrafts((prev) => ({ ...prev, [id]: { value } }))
  }

  async function commit(id: string, save: (value: T) => Promise<boolean>) {
    const draft = drafts[id]
    if (!draft || pending.current.has(draft)) return
    pending.current.add(draft)
    try {
      if (!await save(draft.value)) return
      setDrafts((prev) => {
        if (prev[id] !== draft) return prev
        const next = { ...prev }
        delete next[id]
        return next
      })
    } finally {
      pending.current.delete(draft)
    }
  }

  return { drafts, edit, commit }
}
