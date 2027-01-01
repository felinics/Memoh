import { currentWorkspaceSessionKey } from '../account/workspace-session'
import { PlatformApiError } from '../transport/errors'

export async function verifyWorkspaceFileAccess(_botId: string, _teamId: string, scope: string, _computerId: string) {
  if (scope !== currentWorkspaceSessionKey()) throw new PlatformApiError(403, 'Workspace identity changed')
}
