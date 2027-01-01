import { create } from '@bufbuild/protobuf'
import {
  GetPortalEnrollmentResponseSchema, PortalEnrollmentState, PortalSessionMode, WorkspaceOwnerScope,
} from '@memoh/api-sdk'

export const handle = { enrollmentId: 'wen_live', tenantId: 'tnt_1', actorId: 'usr_1' }
export const workdir = `/private/${'path'.repeat(90)}/project`

export function timestamp(offset = 600_000) {
  const ms = Date.now() + offset
  return { seconds: BigInt(Math.floor(ms / 1000)), nanos: (ms % 1000) * 1_000_000 }
}

export function snapshot(state: PortalEnrollmentState, ownerScope = WorkspaceOwnerScope.USER) {
  return create(GetPortalEnrollmentResponseSchema, {
    projection: {
      enrollmentId: handle.enrollmentId, tenantId: handle.tenantId, state, ownerScope, revision: BigInt(state),
      exchangeExpiresAt: timestamp(), approvalExpiresAt: timestamp(), initiatorDisplay: 'Alice',
      tenantName: 'Acme', deviceName: 'Local device', hostname: 'real.host', platform: 'linux',
      arch: 'arm64', clientVersion: '1.2.3', workdir, workspaceDisplayName: 'Lab Studio',
      attemptId: 'bd34978c-238b-4ba5-9944-b91f27dfca20', reservedWorkspaceId: 'wks_new',
      verificationFingerprint: 'ABCD-EFGH', sessionMode: PortalSessionMode.REUSE_SESSION,
      expectedOldWorkspaceId: 'wks_old',
      workspaceId: state === PortalEnrollmentState.COMPLETE || state === PortalEnrollmentState.CLAIMED_BOUND
        ? 'wks_new' : '',
    },
  })
}
