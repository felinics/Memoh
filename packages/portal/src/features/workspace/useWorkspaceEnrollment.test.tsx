import { create } from '@bufbuild/protobuf';
import {
  ConnectTokenStatus,
  CreateConnectTokenResponseSchema,
  GetConnectStatusResponseSchema,
  WorkspaceOwnerScope,
} from '@memoh/api-sdk';
import { act, cleanup, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { pairingClient } from './pty';
import { useWorkspaceEnrollment } from './useWorkspaceEnrollment';

const VALID_SHA = 'a'.repeat(64);
const VALID_TOKEN = 'mc_enr_live_ABCDEFGHIJKLMNOPQRSTUVWXYZ234567AbCdEf';
const SECOND_TOKEN = 'mc_enr_live_234567ABCDEFGHIJKLMNOPQRSTUVWXYZGhIjKl';
const ENROLLMENT_ID = 'wen_01h455vb4pex5vsknk084sn02q';
const IDENTITY = { tenantId: 'tnt_01h455vb4pex5vsknk084sn02q', userId: 'user-a' };
const TEST_ORIGIN = 'https://memoh.example.com';

function canonicalPosix(origin = TEST_ORIGIN, tenantScope = false): string {
  return `(set -eu; umask 077; d=$(mktemp -d); trap 'rm -rf "$d"' EXIT; curl -q -fsS --proto '=https' --max-redirs 0 'https://releases.example.test/cli/install-0.0.2-SNAPSHOT.2.sh' -o "$d/install.sh"; got=$( (command -v sha256sum >/dev/null 2>&1 && sha256sum "$d/install.sh" || shasum -a 256 "$d/install.sh") | awk '{print $1}' ); [ "$got" = '${VALID_SHA}' ] || { echo 'installer verification failed' >&2; exit 1; }; sh "$d/install.sh" --server '${origin}'${tenantScope ? ' --scope tenant' : ''})`;
}

function futureTimestamp(offsetSec = 900) {
  return { seconds: BigInt(Math.floor(Date.now() / 1000) + offsetSec), nanos: 0 };
}

describe('useWorkspaceEnrollment invariants', () => {
  let writtenTexts: string[];

  beforeEach(() => {
    writtenTexts = [];
    setActiveTenantId(IDENTITY.tenantId, { userId: IDENTITY.userId });
    vi.stubGlobal('location', { origin: TEST_ORIGIN });
    vi.stubGlobal('ClipboardItem', undefined);
    vi.stubGlobal('navigator', {
      clipboard: {
        writeText: vi.fn<(text: string) => Promise<void>>(async (text) => {
          writtenTexts.push(text);
        }),
      },
    });
  });

  afterEach(async () => {
    await act(async () => cleanup());
    setActiveTenantId(null);
    vi.unstubAllGlobals();
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('delivers the composed POSIX command at most once per issuance and never exposes the token in hook state', async () => {
    vi.spyOn(pairingClient, 'createConnectToken').mockResolvedValue(
      create(CreateConnectTokenResponseSchema, {
        enrollmentId: ENROLLMENT_ID,
        token: VALID_TOKEN,
        serverOrigin: TEST_ORIGIN,
        command: canonicalPosix(TEST_ORIGIN),
        ownerScope: WorkspaceOwnerScope.USER,
        expiresAt: futureTimestamp(),
      }),
    );
    vi.spyOn(pairingClient, 'getConnectStatus').mockResolvedValue(
      create(GetConnectStatusResponseSchema, {
        enrollmentId: ENROLLMENT_ID,
        status: ConnectTokenStatus.PENDING,
        expiresAt: futureTimestamp(),
      }),
    );

    const { result } = renderHook(() =>
      useWorkspaceEnrollment({
        identity: IDENTITY,
        canManageTenant: false,
        formatError: () => 'err',
        onRegistered: vi.fn<() => void>(),
        onAccessLost: vi.fn<() => void>(),
      }),
    );

    await act(async () => {
      await result.current.generateCode('', '', 'user');
    });
    expect(result.current.secretAvailable).toBe(true);
    const serializedIssued = JSON.stringify(result.current.issued, (_key, value: unknown) =>
      typeof value === 'bigint' ? value.toString() : value,
    );
    expect(serializedIssued).not.toContain(VALID_TOKEN);

    await act(async () => {
      await Promise.all([
        result.current.copyEnrollment('setup-command', 'posix'),
        result.current.copyEnrollment('setup-command', 'posix'),
      ]);
    });
    expect(writtenTexts).toHaveLength(1);
    expect(writtenTexts[0]).toContain(`\\printf '%s\\n' '${VALID_TOKEN}' | sh "$d/install.sh"`);
    expect(result.current.secretAvailable).toBe(false);
    expect(result.current.issued?.enrollmentId).toBe(ENROLLMENT_ID);

    await act(async () => {
      await result.current.copyEnrollment('code-only', 'posix');
    });
    expect(writtenTexts).toHaveLength(1);
  });

  it('fails closed on local clock expiry and non-pending preflight status without writing to clipboard', async () => {
    vi.useFakeTimers();
    vi.spyOn(pairingClient, 'createConnectToken')
      .mockResolvedValueOnce(
        create(CreateConnectTokenResponseSchema, {
          enrollmentId: ENROLLMENT_ID,
          token: VALID_TOKEN,
          serverOrigin: TEST_ORIGIN,
          command: canonicalPosix(TEST_ORIGIN),
          ownerScope: WorkspaceOwnerScope.USER,
          expiresAt: futureTimestamp(5),
        }),
      )
      .mockResolvedValueOnce(
        create(CreateConnectTokenResponseSchema, {
          enrollmentId: 'wen_01h455vb4pex5vsknk084sn02r',
          token: SECOND_TOKEN,
          serverOrigin: TEST_ORIGIN,
          command: canonicalPosix(TEST_ORIGIN),
          ownerScope: WorkspaceOwnerScope.USER,
          expiresAt: futureTimestamp(900),
        }),
      );
    const getStatusSpy = vi.spyOn(pairingClient, 'getConnectStatus').mockResolvedValueOnce(
      create(GetConnectStatusResponseSchema, {
        enrollmentId: 'wen_01h455vb4pex5vsknk084sn02r',
        status: ConnectTokenStatus.EXPIRED,
        expiresAt: futureTimestamp(900),
      }),
    );

    const { result } = renderHook(() =>
      useWorkspaceEnrollment({
        identity: IDENTITY,
        canManageTenant: false,
        formatError: () => 'err',
        onRegistered: vi.fn<() => void>(),
        onAccessLost: vi.fn<() => void>(),
      }),
    );

    await act(async () => {
      await result.current.generateCode('', '', 'user');
    });
    // Advance past local expiry before any poll confirms expiry.
    vi.setSystemTime(Date.now() + 6_000);
    await act(async () => {
      await result.current.copyEnrollment('setup-command', 'posix');
    });
    expect(writtenTexts).toHaveLength(0);
    expect(getStatusSpy).not.toHaveBeenCalled();
    expect(result.current.secretAvailable).toBe(false);
    expect(result.current.currentStatus).toBe(ConnectTokenStatus.EXPIRED);

    await act(async () => {
      await result.current.generateCode('', '', 'user');
    });
    await act(async () => {
      await result.current.copyEnrollment('setup-command', 'posix');
    });
    expect(writtenTexts).toHaveLength(0);
    expect(result.current.secretAvailable).toBe(false);
    expect(result.current.issueError).toBe('code_unavailable');
  });

  it('fences out A->B->A identity switches, stale async responses, and tenant permission loss', async () => {
    let resolveFirstIssue:
      | ((value: ReturnType<typeof create<typeof CreateConnectTokenResponseSchema>>) => void)
      | null = null;
    vi.spyOn(pairingClient, 'createConnectToken')
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveFirstIssue = resolve;
          }),
      )
      .mockResolvedValueOnce(
        create(CreateConnectTokenResponseSchema, {
          enrollmentId: ENROLLMENT_ID,
          token: SECOND_TOKEN,
          serverOrigin: TEST_ORIGIN,
          command: canonicalPosix(TEST_ORIGIN, true),
          ownerScope: WorkspaceOwnerScope.TENANT,
          expiresAt: futureTimestamp(),
        }),
      );

    const { result } = renderHook(
      ({ canManageTenant }: { canManageTenant: boolean }) =>
        useWorkspaceEnrollment({
          identity: IDENTITY,
          canManageTenant,
          formatError: () => 'err',
          onRegistered: vi.fn<() => void>(),
          onAccessLost: vi.fn<() => void>(),
        }),
      { initialProps: { canManageTenant: true } },
    );

    let firstPromise: Promise<void> = Promise.resolve();
    act(() => {
      firstPromise = result.current.generateCode('', '', 'user');
    });
    // Switch tenant A -> B -> A synchronously before React re-renders.
    act(() => {
      setActiveTenantId('tnt_01h455vb4pex5vsknk084sn02z', { userId: IDENTITY.userId });
      setActiveTenantId(IDENTITY.tenantId, { userId: IDENTITY.userId });
    });
    await act(async () => {
      resolveFirstIssue!(
        create(CreateConnectTokenResponseSchema, {
          enrollmentId: ENROLLMENT_ID,
          token: VALID_TOKEN,
          serverOrigin: TEST_ORIGIN,
          command: canonicalPosix(TEST_ORIGIN),
          ownerScope: WorkspaceOwnerScope.USER,
          expiresAt: futureTimestamp(),
        }),
      );
      await firstPromise;
    });
    expect(result.current.issued).toBeNull();
    expect(result.current.secretAvailable).toBe(false);

    // Fresh instance for permission-downgrade check on tenant-scoped enrollment.
    const { result: tenantHook, rerender: rerenderTenant } = renderHook(
      ({ canManageTenant }: { canManageTenant: boolean }) =>
        useWorkspaceEnrollment({
          identity: IDENTITY,
          canManageTenant,
          formatError: () => 'err',
          onRegistered: vi.fn<() => void>(),
          onAccessLost: vi.fn<() => void>(),
        }),
      { initialProps: { canManageTenant: true } },
    );
    await act(async () => {
      await tenantHook.current.generateCode('', '', 'tenant');
    });
    expect(tenantHook.current.secretAvailable).toBe(true);

    await act(async () => {
      rerenderTenant({ canManageTenant: false });
      await Promise.resolve();
    });
    expect(tenantHook.current.issued).toBeNull();
    expect(tenantHook.current.secretAvailable).toBe(false);
  });
});
