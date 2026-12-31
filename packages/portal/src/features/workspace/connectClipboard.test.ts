import { afterEach, describe, expect, it, vi } from 'vitest';
import { writePrivateClipboard } from './connectClipboard';

describe('writePrivateClipboard invariants', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('starts navigator.clipboard.write synchronously inside the click handler before produce resolves', async () => {
    let resolveSecret: ((value: string) => void) | null = null;
    const writeSpy = vi.fn<(items: ClipboardItem[]) => Promise<void>>(async (items) => {
      const blob = await items[0]!.getType('text/plain');
      expect(await blob.text()).toBe('secret-command');
    });
    class MockClipboardItem {
      private readonly data: Record<string, Promise<Blob> | Blob>;
      constructor(data: Record<string, Promise<Blob> | Blob>) {
        this.data = data;
      }
      async getType(type: string): Promise<Blob> {
        return await this.data[type]!;
      }
    }
    vi.stubGlobal('navigator', { clipboard: { write: writeSpy } });
    vi.stubGlobal('ClipboardItem', MockClipboardItem);

    const controller = new AbortController();
    const pending = writePrivateClipboard(
      () =>
        new Promise<string>((resolve) => {
          resolveSecret = resolve;
        }),
      controller.signal,
    );
    expect(writeSpy).toHaveBeenCalledTimes(1);
    resolveSecret!('secret-command');
    await expect(pending).resolves.toBe('copied');
  });

  it('aborts pending clipboard delivery without leaking the secret or producing unhandled rejections', async () => {
    let resolveSecret: ((value: string) => void) | null = null;
    const writeSpy = vi.fn<(items: ClipboardItem[]) => Promise<void>>(async (items) => {
      await items[0]!.getType('text/plain');
    });
    class MockClipboardItem {
      private readonly data: Record<string, Promise<Blob> | Blob>;
      constructor(data: Record<string, Promise<Blob> | Blob>) {
        this.data = data;
      }
      async getType(type: string): Promise<Blob> {
        return await this.data[type]!;
      }
    }
    vi.stubGlobal('navigator', { clipboard: { write: writeSpy } });
    vi.stubGlobal('ClipboardItem', MockClipboardItem);

    const controller = new AbortController();
    const pending = writePrivateClipboard(
      () =>
        new Promise<string>((resolve) => {
          resolveSecret = resolve;
        }),
      controller.signal,
    );
    controller.abort();
    resolveSecret!('late-secret');
    await expect(pending).resolves.toBe('aborted');
  });

  it('returns unavailable when no Clipboard API exists and fails safely without rethrowing raw errors', async () => {
    vi.stubGlobal('navigator', {});
    const produce = vi.fn<() => Promise<string>>(async () => 'never-called');
    await expect(writePrivateClipboard(produce, new AbortController().signal)).resolves.toBe('unavailable');
    expect(produce).not.toHaveBeenCalled();

    vi.stubGlobal('navigator', {
      clipboard: {
        writeText: vi.fn<() => Promise<void>>(async () => {
          throw new Error('raw clipboard permission error');
        }),
      },
    });
    vi.stubGlobal('ClipboardItem', undefined);
    await expect(writePrivateClipboard(async () => 'secret-value', new AbortController().signal)).resolves.toBe(
      'failed',
    );
  });
});
