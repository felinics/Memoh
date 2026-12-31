export interface LruCache<V> {
  /** Pure read (no mutation) — safe to call inside React render. */
  peek(key: string): V | undefined
  /** Mutating write/refresh — call from effects or callbacks only. */
  set(key: string, value: V): void
}

export function createLruCache<V>(maxEntries: number): LruCache<V> {
  const store = new Map<string, V>()
  return {
    peek(key) {
      return store.get(key)
    },
    set(key, value) {
      if (store.has(key)) {
        store.delete(key)
      }
      store.set(key, value)
      while (store.size > maxEntries) {
        const oldest = store.keys().next().value
        if (oldest === undefined) break
        store.delete(oldest)
      }
    },
  }
}
