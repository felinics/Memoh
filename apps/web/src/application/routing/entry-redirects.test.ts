import { describe, expect, it } from 'vitest'
import { resolveEntryRedirect } from './entry-redirects'

describe('entry redirects', () => {
  it.each([
    ['/teams/invites/a%2Bb', '/invite?token=a%2Bb'],
    ['/notifications?team_id=a&token=x&team_id=b', '/?team_id=a&team_id=b'],
    ['/settings', '/#settings'],
    ['/settings/account#account.security.sessions', '/#settings'],
    ['/settings/account?focus=account.security&team_id=a', '/?team_id=a#settings'],
    ['/settings/workspaces', '/#settings/workspaces'],
    ['/settings/workspaces?team_id=a&team_id=b', '/?team_id=a&team_id=b#settings/workspaces'],
    ['/settings/providers/models/id', '/#settings/providers/models/id'],
    ['/settings/appearance/advanced', '/#settings/appearance/advanced'],
    ['/settings/about', '/#settings/about'],
    ['/#settings/account', '/#settings'],
    ['/?team_id=a&team_id=b#settings/unknown?x=y', '/?team_id=a&team_id=b#settings'],
    ['/@default/s#settings/unknown', '/@default/s#settings'],
    ['/settings/unknown?team_id=a&focus=x&team_id=b', '/?team_id=a&team_id=b#settings'],
  ])('replaces %s with %s', (from, href) => {
    expect(resolveEntryRedirect(new URL(from, 'https://memoh.invalid'))).toEqual({ href, replace: true })
  })

  it.each([
    '/#settings/workspaces',
    '/@default/s#settings/providers/models/id',
    '/settings/email-change',
    '/@assistant/x',
    '/@assistant?target=settings.about',
    '/login/magic',
    '/device',
    '/signup/complete',
    '/connect/provider',
  ])('leaves %s to the router', (from) => {
    expect(resolveEntryRedirect(new URL(from, 'https://memoh.invalid'))).toBeNull()
  })
})
