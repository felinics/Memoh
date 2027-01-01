const AUTO_BOT_UUID_PATTERN = /^bot-([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$/i
const UUID_PATTERN = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i

export interface ParsedHandleParam {
  handle: string
  isUuid: boolean
  canonicalBotName: string
}

export function formatBotHandle(rawName: string): string {
  const trimmed = rawName.trim().replace(/^@+/, '')
  const autoMatch = AUTO_BOT_UUID_PATTERN.exec(trimmed)
  return autoMatch ? autoMatch[1]! : trimmed
}

export function normalizeRouteHandle(rawParam: string | undefined): string {
  if (!rawParam) return ''
  const stripped = rawParam.trim().replace(/^@+/, '')
  try {
    return decodeURIComponent(stripped)
  } catch {
    return stripped
  }
}

export function parseHandleParam(rawParam: string): ParsedHandleParam {
  const decoded = normalizeRouteHandle(rawParam)

  const autoMatch = AUTO_BOT_UUID_PATTERN.exec(decoded)
  if (autoMatch) {
    const uuid = autoMatch[1]!
    return {
      handle: uuid,
      isUuid: true,
      canonicalBotName: `bot-${uuid}`,
    }
  }

  if (UUID_PATTERN.test(decoded)) {
    return {
      handle: decoded,
      isUuid: true,
      canonicalBotName: `bot-${decoded}`,
    }
  }

  return {
    handle: decoded,
    isUuid: false,
    canonicalBotName: decoded,
  }
}

export function buildSessionPath(handle: string, sessionId?: string | null): string {
  const formatted = formatBotHandle(handle)
  if (!formatted) return '/'
  const encodedHandle = encodeURIComponent(formatted)
  const sid = sessionId?.trim()
  return sid ? `/@${encodedHandle}/${encodeURIComponent(sid)}` : `/@${encodedHandle}`
}
