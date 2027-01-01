import { useState } from 'react'

type Fields = Record<string, unknown>

interface Values<T extends Fields> {
  name: string
  config: T
}

function same(a: unknown, b: unknown) {
  return a === b || JSON.stringify(a) === JSON.stringify(b)
}

// Detail and schema requests may finish after editing starts. A refreshed
// snapshot owns only the fields that still match the previous baseline.
function reconcile<T extends Fields>(draft: Values<T>, baseline: Values<T>, server: Values<T>): Values<T> {
  const config = { ...server.config }
  for (const key in { ...baseline.config, ...draft.config }) {
    if (same(draft.config[key], baseline.config[key])) continue
    if (Object.hasOwn(draft.config, key)) config[key] = draft.config[key]
    else delete config[key]
  }
  return { name: draft.name === baseline.name ? server.name : draft.name, config }
}

export function useProviderDraft<T extends Fields>(identity: string, server: Values<T>) {
  const [editor, setEditor] = useState({ identity, server, baseline: server, draft: server })
  const { draft, baseline } = editor
  if (identity !== editor.identity) {
    setEditor({ identity, server, baseline: server, draft: server })
  } else if (!same(editor.server, server)) {
    setEditor({ identity, server, baseline: server, draft: reconcile(draft, baseline, server) })
  }

  function setName(name: string) {
    setEditor(prev => ({ ...prev, draft: { ...prev.draft, name } }))
  }

  function setField<K extends keyof T>(key: K, value: T[K]) {
    setEditor(prev => {
      const config = { ...prev.draft.config }
      if (value === undefined) delete config[key]
      else config[key] = value
      return { ...prev, draft: { ...prev.draft, config } }
    })
  }

  // A new provider may acquire an ID before its detail query catches up.
  function accept(saved: Values<T>, nextIdentity?: string) {
    setEditor(prev => ({ ...prev, identity: nextIdentity ?? prev.identity, baseline: saved, draft: saved }))
  }

  return { ...draft, baseline, setName, setField, accept }
}
