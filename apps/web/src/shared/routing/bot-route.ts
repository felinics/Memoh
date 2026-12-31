const AUTO_BOT_UUID_PATTERN = /^bot-([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$/i
const UUID_PATTERN = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i

export interface BotRouteSummary {
  id?: string
  name?: string
  handle?: string
  display_name?: string
}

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

export function findBotByRouteHandle<T extends BotRouteSummary>(
  bots: readonly T[],
  routeHandle: string,
): T | null {
  if (!routeHandle || bots.length === 0) return null
  const parsed = parseHandleParam(routeHandle)
  const lower = parsed.handle.toLowerCase()
  const canonical = parsed.canonicalBotName.toLowerCase()
  // A UUID deep link keeps identifying the same Bot after a rename.
  // Summary.name is a display label when a handle is present.
  if (parsed.isUuid) {
    const byId = bots.find((bot) => bot.id?.toLowerCase() === lower)
    if (byId) return byId
  }
  return (
    bots.find((bot) => (bot.handle ?? bot.name ?? '').toLowerCase() === lower)
    ?? bots.find((bot) => (bot.handle ?? bot.name ?? '').toLowerCase() === canonical)
    ?? (!parsed.isUuid ? bots.find((bot) => bot.id?.toLowerCase() === lower) : null)
    ?? null
  )
}

export function resolveActiveBot<T extends BotRouteSummary>(
  bots: readonly T[],
  routeHandle: string,
): T | null {
  // Never apply an explicit route's settings or actions to a different Bot.
  return routeHandle ? findBotByRouteHandle(bots, routeHandle) : (bots[0] ?? null)
}
