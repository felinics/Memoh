export interface BotsBot {
  readonly id: string
  readonly name?: string
  readonly display_name?: string
  readonly avatar_url?: string
  readonly metadata?: Record<string, unknown>
  readonly status?: string
  readonly is_active?: boolean
  readonly current_user_permissions?: readonly string[]
}

export interface BotSummary {
  readonly id: string
  readonly name: string
  readonly handle?: string
  readonly avatarUrl?: string
  readonly metadata?: Record<string, unknown>
  readonly status?: string
  readonly isActive?: boolean
  readonly current_user_permissions?: readonly string[]
}

export function toBotSummary(bot: BotsBot): BotSummary {
  const id = bot.id?.trim() ?? ''
  const handle = bot.name?.trim() || undefined
  const name = bot.display_name?.trim() || handle || id
  const avatarUrl = bot.avatar_url?.trim() || undefined
  const status = bot.status?.trim() || undefined

  return {
    id,
    name,
    ...(handle ? { handle } : {}),
    ...(avatarUrl ? { avatarUrl } : {}),
    ...(bot.metadata ? { metadata: bot.metadata } : {}),
    ...(status ? { status } : {}),
    ...(typeof bot.is_active === 'boolean' ? { isActive: bot.is_active } : {}),
    ...(bot.current_user_permissions !== undefined
      ? { current_user_permissions: bot.current_user_permissions }
      : {}),
  }
}

export function toBotSummaries(bots?: readonly BotsBot[]): BotSummary[] {
  if (!bots || bots.length === 0) return []
  const seen = new Set<string>()
  const result: BotSummary[] = []
  for (const bot of bots) {
    const id = bot.id?.trim()
    // A 202 response precedes asynchronous cleanup. Never offer a retiring
    // Bot as a new destination or reconnect to it through an old link.
    if (!id || seen.has(id) || bot.status === 'deleting') continue
    seen.add(id)
    result.push(toBotSummary(bot))
  }
  return result
}
