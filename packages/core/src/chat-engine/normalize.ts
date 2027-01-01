export function createInvocationId(): string {
  const randomUuid = (globalThis as { crypto?: { randomUUID?: () => string } }).crypto?.randomUUID
  if (typeof randomUuid === 'function') return randomUuid.call(globalThis.crypto)
  return 'xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx'.replace(/[xy]/g, (char) => {
    const rand = Math.floor(Math.random() * 16)
    const nibble = char === 'x' ? rand : (rand & 0x3) | 0x8
    return nibble.toString(16)
  })
}

export function asRecord(value: unknown): Record<string, unknown> {
  return value && typeof value === 'object' ? value as Record<string, unknown> : {}
}

export function structuredToolResult(result: unknown): Record<string, unknown> {
  const record = asRecord(result)
  const camel = asRecord(record.structuredContent)
  if (Object.keys(camel).length > 0) return camel
  const snake = asRecord(record.structured_content)
  return Object.keys(snake).length > 0 ? snake : record
}
