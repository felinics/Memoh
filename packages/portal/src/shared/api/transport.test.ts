import type { UnaryRequest } from '@connectrpc/connect';
import { createClient, createConnectTransport, ProcessControlService } from '@memoh/api-sdk';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import {
  ACCEPT_LANGUAGE_HEADER,
  localeHeaderInterceptor,
  portalHeadersInterceptor,
  TENANT_ID_HEADER,
} from './transport';

function makeUnaryRequest(initialHeaders?: HeadersInit): UnaryRequest {
  return {
    stream: false,
    header: new Headers(initialHeaders),
  } as unknown as UnaryRequest;
}

describe('localeHeaderInterceptor', () => {
  beforeEach(() => {
    setActiveLocale('en-US');
  });

  it('attaches the active portal UI locale as Accept-Language on outgoing RPC requests', async () => {
    setActiveLocale('zh-CN');
    const seenHeaders: string[] = [];
    const next = vi.fn<(req: UnaryRequest) => Promise<never>>(async (req) => {
      seenHeaders.push(req.header.get(ACCEPT_LANGUAGE_HEADER) ?? '');
      return {} as never;
    });

    const invoke = localeHeaderInterceptor(next as never);
    await invoke(makeUnaryRequest());

    setActiveLocale('ja-JP');
    await invoke(makeUnaryRequest());

    expect(seenHeaders).toEqual(['zh-CN', 'ja-JP']);
  });

  it('preserves an explicit caller-provided Accept-Language header', async () => {
    setActiveLocale('zh-CN');
    let captured = '';
    const next = vi.fn<(req: UnaryRequest) => Promise<never>>(async (req) => {
      captured = req.header.get(ACCEPT_LANGUAGE_HEADER) ?? '';
      return {} as never;
    });

    const invoke = localeHeaderInterceptor(next as never);
    await invoke(makeUnaryRequest({ [ACCEPT_LANGUAGE_HEADER]: 'en-US' }));

    expect(captured).toBe('en-US');
  });
});

const execution = {
  workspaceId: 'wks_01h455vb4pex5vsknk084sn02r',
  executionId: 'exec_01h455vb4pex5vsknk084sn02q',
};

describe('portal request headers', () => {
  const seen: UnaryRequest[] = [];
  const transport = createConnectTransport({
    baseUrl: 'https://portal.example',
    interceptors: [
      portalHeadersInterceptor,
      () => async (req) => {
        if (!req.stream) seen.push(req);
        else throw new Error('Unexpected stream request');
        throw new Error('Intercepted before dispatch');
      },
    ],
  });
  const processes = createClient(ProcessControlService, transport);

  beforeEach(() => {
    seen.length = 0;
    setActiveTenantId('tnt_active', { userId: 'active-user' });
    setActiveLocale('ja-JP');
  });

  afterEach(() => {
    setActiveTenantId(null);
    setActiveLocale('en-US');
  });

  it('keeps tenant and locale headers on unary process calls and leaves the URL alone', async () => {
    await expect(processes.getProcess(execution)).rejects.toThrow('Intercepted before dispatch');
    expect(seen[0].message).toMatchObject(execution);
    expect(seen[0].url).toBe('https://portal.example/memoh.workspace.v1.ProcessControlService/GetProcess');
    expect(seen[0].header.get(TENANT_ID_HEADER)).toBe('tnt_active');
    expect(seen[0].header.get(ACCEPT_LANGUAGE_HEADER)).toBe('ja-JP');
  });

  it('preserves an explicit tenant header on unary terminal reads and writes', async () => {
    await expect(
      processes.readOutput(
        { ...execution, byteOffset: 0n, maxBytes: 1024 },
        { headers: { [TENANT_ID_HEADER]: 'tnt_selected' } },
      ),
    ).rejects.toThrow('Intercepted before dispatch');
    await expect(
      processes.sendInput(
        { ...execution, data: new TextEncoder().encode('echo hi') },
        { headers: { [TENANT_ID_HEADER]: 'tnt_selected' } },
      ),
    ).rejects.toThrow('Intercepted before dispatch');
    expect(seen).toHaveLength(2);
    expect(seen[0].url).toBe('https://portal.example/memoh.workspace.v1.ProcessControlService/ReadOutput');
    expect(seen[1].url).toBe('https://portal.example/memoh.workspace.v1.ProcessControlService/SendInput');
    for (const req of seen) {
      expect(req.header.get(TENANT_ID_HEADER)).toBe('tnt_selected');
      expect(req.header.get(ACCEPT_LANGUAGE_HEADER)).toBe('ja-JP');
    }
  });
});
