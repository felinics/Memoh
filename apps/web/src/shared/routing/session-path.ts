/** The `default` segment is part of saved links. It no longer selects anything. */
export function buildSessionPath(sessionId: string): string {
  return `/@default/${encodeURIComponent(sessionId)}`
}
