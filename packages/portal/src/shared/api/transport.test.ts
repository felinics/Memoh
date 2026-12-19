import type { UnaryRequest } from '@connectrpc/connect';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveLocale } from '#shared/i18n';
import { ACCEPT_LANGUAGE_HEADER, localeHeaderInterceptor } from './transport';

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
