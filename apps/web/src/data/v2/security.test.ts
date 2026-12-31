import {
  MemohApiError,
  ProcessControlService,
  WorkspacePairingService,
  WorkspaceService,
  scrubBreadcrumb,
  scrubErrorEvent,
} from '@memoh/api-sdk'
import { describe, expect, it, vi } from 'vitest'
import {
  WEB_PATH_REDACTORS,
  containsWorkspaceSecretMarker,
  redactWorkspaceSecrets,
} from '@/infra/sentry'
import { resolveApiErrorMessage, UserFacingError } from '@/data/transport/errors'
import {
  CREATE_CONNECT_TOKEN_PROCEDURE,
  createCaptchaReplayGuardInterceptor,
  isNonReplayableProcedure,
  workspaceClient,
  workspacePairingClient,
} from './index'

const SAMPLE_SECRETS = [
  'mc_enr_dev_0123456789ABCDEFGHIJKL',
  'mc_wk_prod_9876543210ZYXWVUTSRQPO',
  'mc_pat_dev_ABCDEFGHIJ0123456789ab',
  'mc_tk_prod_KLMNOPQRST0123456789cd',
] as const

describe('v2 workspace security redaction & CAPTCHA non-replay invariants', () => {
  it('mounts workspaceClient and workspacePairingClient', () => {
    expect(typeof workspaceClient.listWorkspaces).toBe('function')
    expect(typeof workspaceClient.getWorkspace).toBe('function')
    expect(typeof workspacePairingClient.createConnectToken).toBe('function')
    expect(typeof workspacePairingClient.getConnectStatus).toBe('function')
  })

  it('scrubs mc_enr_, mc_wk_, mc_pat_, and mc_tk_ tokens from error-tracking events and breadcrumbs', () => {
    for (const secret of SAMPLE_SECRETS) {
      expect(containsWorkspaceSecretMarker(secret)).toBe(true)
      const redacted = redactWorkspaceSecrets(`token=${secret}`)
      expect(redacted).not.toContain(secret)
      expect(redacted).toContain('[REDACTED]')

      const event = scrubErrorEvent(
        {
          message: `failed with ${secret}`,
          request: { url: `https://app.example.invalid/connect/${secret}` },
          exception: { values: [{ type: 'Error', value: `leaked ${secret}` }] },
        },
        { pathRedactors: WEB_PATH_REDACTORS },
      )
      expect(JSON.stringify(event)).not.toContain(secret)

      const crumb = scrubBreadcrumb(
        {
          category: 'rpc',
          message: `call ${secret}`,
          data: { detail: `secret=${secret}` },
        },
        { pathRedactors: WEB_PATH_REDACTORS },
      )
      expect(JSON.stringify(crumb)).not.toContain(secret)
    }
  })

  it('never leaks raw MemohApiError messages or workspace secrets through error/toast formatters', () => {
    const secret = SAMPLE_SECRETS[0]
    const apiError = new MemohApiError({
      code: 'workspace.invalid_input',
      kind: 'invalid_input',
      status: 400,
      message: `invalid token ${secret}`,
      retryable: false,
      retryAfterMs: null,
      requestId: 'req_1',
      traceId: null,
      fieldViolations: [],
      metadata: {},
      cause: null,
    })

    expect(resolveApiErrorMessage(apiError, 'Request failed')).toBe('Request failed')

    const userError = new UserFacingError(`raw ${secret}`)
    expect(resolveApiErrorMessage(userError, 'Safe fallback')).toBe('Safe fallback')
  })

  it('blocks CAPTCHA automatic replay for CreateConnectToken and ProcessControlService while permitting replayable RPCs', async () => {
    expect(isNonReplayableProcedure(CREATE_CONNECT_TOKEN_PROCEDURE)).toBe(true)
    expect(isNonReplayableProcedure(`/${ProcessControlService.typeName}/SpawnProcess`)).toBe(true)
    expect(isNonReplayableProcedure(`/${WorkspaceService.typeName}/ListWorkspaces`)).toBe(false)

    const replaySpy = vi.fn<(procedure: string, code: string) => void>()
    const interceptor = createCaptchaReplayGuardInterceptor({
      replay: <T,>(procedure: string, code: string, retry: () => Promise<T>): Promise<T> => {
        replaySpy(procedure, code)
        return retry()
      },
    })
    const captchaErr = new MemohApiError({
      code: 'captcha.challenge_required',
      kind: 'failed_precondition',
      status: 403,
      message: 'challenge required',
      retryable: false,
      retryAfterMs: null,
      requestId: null,
      traceId: null,
      fieldViolations: [],
      metadata: { action: 'connect' },
      cause: null,
    })

    const nextCreate = vi.fn<() => Promise<never>>(async () => {
      throw captchaErr
    })
    const invokeCreate = interceptor(nextCreate)
    await expect(
      invokeCreate({
        stream: false,
        service: WorkspacePairingService,
        method: { name: 'CreateConnectToken' },
      } as unknown as Parameters<typeof invokeCreate>[0]),
    ).rejects.toBe(captchaErr)
    expect(nextCreate).toHaveBeenCalledTimes(1)
    expect(replaySpy).not.toHaveBeenCalled()

    let attempts = 0
    const nextList = vi.fn<() => Promise<{ ok: boolean }>>(async () => {
      attempts += 1
      if (attempts === 1) throw captchaErr
      return { ok: true }
    })
    const invokeList = interceptor(nextList as unknown as Parameters<typeof interceptor>[0])
    const result = await invokeList({
      stream: false,
      service: WorkspaceService,
      method: { name: 'ListWorkspaces' },
    } as unknown as Parameters<typeof invokeList>[0])
    expect(result).toEqual({ ok: true })
    expect(replaySpy).toHaveBeenCalledTimes(1)
    expect(nextList).toHaveBeenCalledTimes(2)
  })
})
