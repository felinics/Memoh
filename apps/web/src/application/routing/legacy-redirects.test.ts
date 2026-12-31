import { describe, expect, it } from 'vitest'
import { resolveLegacyRedirect } from './legacy-redirects'

describe('legacy workspace settings redirects', () => {
  it('redirects /settings/workspaces to /#settings/workspaces and preserves #settings/workspaces', () => {
    expect(
      resolveLegacyRedirect({ pathname: '/settings/workspaces', search: '', hash: '' }),
    ).toMatchObject({ to: '/#settings/workspaces', replace: true })
    expect(
      resolveLegacyRedirect({ pathname: '/settings/workspace', search: '?team_id=tnt_1', hash: '' }),
    ).toMatchObject({ to: '/?team_id=tnt_1#settings/workspaces', replace: true })
    expect(
      resolveLegacyRedirect({ pathname: '/', search: '', hash: '#settings/workspaces' }),
    ).toBeNull()
  })
})
