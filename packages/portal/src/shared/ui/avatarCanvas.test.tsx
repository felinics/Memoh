import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  AVATAR_OUTPUT_SIZE,
  AVATAR_WORKING_MAX_EDGE,
  AvatarAbortedError,
  decodeAvatarImage,
  exportCroppedAvatarPng,
  type AvatarAllowedType,
} from './avatarCanvas';

const PNG_MAGIC = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d]);
const JPEG_MAGIC = new Uint8Array([0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 0x4a, 0x46, 0x49, 0x46, 0x00, 0x01]);
const GIF_MAGIC = new Uint8Array([0x47, 0x49, 0x46, 0x38, 0x39, 0x61, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00]);
const WEBP_MAGIC = new Uint8Array([0x52, 0x49, 0x46, 0x46, 0x24, 0x00, 0x00, 0x00, 0x57, 0x45, 0x42, 0x50]);
const AVIF_COMPAT_MAGIC = new Uint8Array([
  0x00,
  0x00,
  0x00,
  0x18, // boxSize = 24
  0x66,
  0x74,
  0x79,
  0x70, // 'ftyp'
  0x6d,
  0x69,
  0x66,
  0x31, // major brand 'mif1'
  0x00,
  0x00,
  0x00,
  0x00, // minor version
  0x6d,
  0x69,
  0x61,
  0x66, // compatible 'miaf'
  0x61,
  0x76,
  0x69,
  0x66, // compatible 'avif'
]);
const AVIS_MAGIC = new Uint8Array([
  0x00,
  0x00,
  0x00,
  0x10, // boxSize = 16
  0x66,
  0x74,
  0x79,
  0x70, // 'ftyp'
  0x61,
  0x76,
  0x69,
  0x73, // major brand 'avis'
  0x00,
  0x00,
  0x00,
  0x00, // minor version
]);
const SNAPSHOT_PNG = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0xca, 0xfe, 0xba, 0xbe]);

function makeFile(name: string, type: string, bytes: Uint8Array<ArrayBuffer>): File {
  return new File([bytes], name, { type });
}

function assertBlob(value: unknown): Blob {
  if (!(value instanceof Blob)) {
    throw new Error('Expected Blob argument');
  }
  return value;
}

function assertCanvas(value: unknown): HTMLCanvasElement {
  if (!(value instanceof HTMLCanvasElement)) {
    throw new Error('Expected HTMLCanvasElement source');
  }
  return value;
}

describe('avatarCanvas decodeAvatarImage static preview behavior', () => {
  let urlCounter = 0;
  let createObjectURLSpy: ReturnType<typeof vi.spyOn>;
  let revokeObjectURLSpy: ReturnType<typeof vi.spyOn>;
  let bitmapCloseSpy: ReturnType<typeof vi.fn<() => void>>;
  let drawImageSpy: ReturnType<typeof vi.fn<(...args: unknown[]) => void>>;
  let getContextSpy: ReturnType<typeof vi.spyOn>;
  let toBlobSpy: ReturnType<typeof vi.spyOn>;
  let createImageBitmapMock: ReturnType<typeof vi.fn<(source: unknown, opts?: unknown) => Promise<ImageBitmap>>>;
  const originalCreateImageBitmap = globalThis.createImageBitmap;
  const originalImage = globalThis.Image;

  beforeEach(() => {
    urlCounter = 0;
    createObjectURLSpy = vi.spyOn(URL, 'createObjectURL').mockImplementation(() => {
      urlCounter += 1;
      return `blob:https://memoh.local/preview-${urlCounter}`;
    });
    revokeObjectURLSpy = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => undefined);

    bitmapCloseSpy = vi.fn<() => void>();
    createImageBitmapMock = vi.fn<(source: unknown, opts?: unknown) => Promise<ImageBitmap>>().mockResolvedValue({
      width: 640,
      height: 480,
      close: bitmapCloseSpy,
    });
    Object.defineProperty(globalThis, 'createImageBitmap', {
      configurable: true,
      writable: true,
      value: createImageBitmapMock,
    });

    drawImageSpy = vi.fn<(...args: unknown[]) => void>();
    getContextSpy = vi.spyOn(HTMLCanvasElement.prototype, 'getContext').mockReturnValue({
      imageSmoothingEnabled: true,
      imageSmoothingQuality: 'high',
      drawImage: drawImageSpy,
    } as unknown as CanvasRenderingContext2D);
    toBlobSpy = vi.spyOn(HTMLCanvasElement.prototype, 'toBlob').mockImplementation((callback, type) => {
      callback(new Blob([SNAPSHOT_PNG], { type: type ?? 'image/png' }));
    });
  });

  afterEach(() => {
    vi.restoreAllMocks();
    Object.defineProperty(globalThis, 'createImageBitmap', {
      configurable: true,
      writable: true,
      value: originalCreateImageBitmap,
    });
    Object.defineProperty(globalThis, 'Image', {
      configurable: true,
      writable: true,
      value: originalImage,
    });
  });

  it.each<{
    readonly label: string;
    readonly name: string;
    readonly type: AvatarAllowedType;
    readonly bytes: Uint8Array<ArrayBuffer>;
  }>([
    { label: 'PNG', name: 'avatar.png', type: 'image/png', bytes: PNG_MAGIC },
    { label: 'JPEG', name: 'avatar.jpg', type: 'image/jpeg', bytes: JPEG_MAGIC },
  ])('keeps zero-copy direct File previewUrl for single-frame $label images', async ({ name, type, bytes }) => {
    const file = makeFile(name, type, bytes);
    const decoded = await decodeAvatarImage(file, undefined, type);

    expect(decoded.width).toBe(640);
    expect(decoded.height).toBe(480);
    expect(decoded.previewUrl).toBe('blob:https://memoh.local/preview-1');
    expect(createObjectURLSpy).toHaveBeenCalledTimes(1);
    expect(createObjectURLSpy).toHaveBeenCalledWith(file);
    expect(drawImageSpy).not.toHaveBeenCalled();
    expect(toBlobSpy).not.toHaveBeenCalled();

    decoded.close();
    decoded.close();
    expect(revokeObjectURLSpy).toHaveBeenCalledTimes(1);
    expect(revokeObjectURLSpy).toHaveBeenCalledWith('blob:https://memoh.local/preview-1');
    expect(bitmapCloseSpy).toHaveBeenCalledTimes(1);
  });

  it.each<{
    readonly label: string;
    readonly name: string;
    readonly type: AvatarAllowedType;
    readonly bytes: Uint8Array<ArrayBuffer>;
  }>([
    { label: 'GIF', name: 'animated.gif', type: 'image/gif', bytes: GIF_MAGIC },
    { label: 'WebP', name: 'animated.webp', type: 'image/webp', bytes: WEBP_MAGIC },
    { label: 'AVIF (still/compat)', name: 'photo.avif', type: 'image/avif', bytes: AVIF_COMPAT_MAGIC },
    { label: 'AVIF (animated avis)', name: 'animated.avif', type: 'image/avif', bytes: AVIS_MAGIC },
  ])(
    'renders static PNG first-frame snapshot previewUrl for $label instead of raw File',
    async ({ name, type, bytes }) => {
      const file = makeFile(name, type, bytes);
      const decoded = await decodeAvatarImage(file, undefined, type);

      expect(decoded.width).toBe(640);
      expect(decoded.height).toBe(480);
      expect(decoded.previewUrl).toBe('blob:https://memoh.local/preview-1');
      expect(drawImageSpy).toHaveBeenCalledTimes(1);
      expect(drawImageSpy).toHaveBeenCalledWith(decoded.source, 0, 0, 640, 480);
      expect(toBlobSpy).toHaveBeenCalledWith(expect.any(Function), 'image/png');
      expect(createObjectURLSpy).toHaveBeenCalledTimes(1);
      const previewArg = assertBlob(createObjectURLSpy.mock.calls[0]?.[0]);
      expect(previewArg).not.toBe(file);
      expect(previewArg.type).toBe('image/png');

      decoded.close();
      expect(revokeObjectURLSpy).toHaveBeenCalledTimes(1);
      expect(revokeObjectURLSpy).toHaveBeenCalledWith('blob:https://memoh.local/preview-1');
      expect(bitmapCloseSpy).toHaveBeenCalledTimes(1);
    },
  );

  it('auto-sniffs GIF and AVIF magic bytes when sniffedType is omitted and still produces a static PNG previewUrl', async () => {
    const gifFile = makeFile('unknown.bin', '', GIF_MAGIC);
    const decodedGif = await decodeAvatarImage(gifFile);

    expect(createObjectURLSpy).toHaveBeenCalledTimes(1);
    const gifPreviewArg = assertBlob(createObjectURLSpy.mock.calls[0]?.[0]);
    expect(gifPreviewArg).not.toBe(gifFile);
    expect(gifPreviewArg.type).toBe('image/png');

    decodedGif.close();
    expect(revokeObjectURLSpy).toHaveBeenCalledWith(decodedGif.previewUrl);

    const avifFile = makeFile('unknown-avif.bin', '', AVIF_COMPAT_MAGIC);
    const decodedAvif = await decodeAvatarImage(avifFile);

    expect(createObjectURLSpy).toHaveBeenCalledTimes(2);
    const avifPreviewArg = assertBlob(createObjectURLSpy.mock.calls[1]?.[0]);
    expect(avifPreviewArg).not.toBe(avifFile);
    expect(avifPreviewArg.type).toBe('image/png');

    decodedAvif.close();
    expect(revokeObjectURLSpy).toHaveBeenCalledWith(decodedAvif.previewUrl);
  });

  it('reuses the downscaled working canvas for oversized GIFs without clearing it before close', async () => {
    createImageBitmapMock.mockResolvedValueOnce({
      width: 4096,
      height: 2048,
      close: bitmapCloseSpy,
    });

    const file = makeFile('huge.gif', 'image/gif', GIF_MAGIC);
    const decoded = await decodeAvatarImage(file, undefined, 'image/gif');

    expect(decoded.width).toBe(AVATAR_WORKING_MAX_EDGE);
    expect(decoded.height).toBe(AVATAR_WORKING_MAX_EDGE / 2);
    const canvasSource = assertCanvas(decoded.source);
    expect(canvasSource.width).toBe(AVATAR_WORKING_MAX_EDGE);
    expect(canvasSource.height).toBe(AVATAR_WORKING_MAX_EDGE / 2);
    // Original oversized bitmap is closed immediately after downscaling.
    expect(bitmapCloseSpy).toHaveBeenCalledTimes(1);
    // Only the downscale drawImage ran; snapshot encoded directly from workingCanvas.
    expect(drawImageSpy).toHaveBeenCalledTimes(1);
    expect(createObjectURLSpy).toHaveBeenCalledTimes(1);
    expect(createObjectURLSpy.mock.calls[0]?.[0]).not.toBe(file);

    decoded.close();
    expect(revokeObjectURLSpy).toHaveBeenCalledWith(decoded.previewUrl);
    expect(canvasSource.width).toBe(0);
    expect(canvasSource.height).toBe(0);
  });

  it('revokes temporary File URL immediately when GIF falls back to HTMLImageElement decoding', async () => {
    createImageBitmapMock.mockResolvedValueOnce(null as unknown as ImageBitmap);

    class FakeImage {
      decoding = '';
      naturalWidth = 320;
      naturalHeight = 240;
      private readonly listeners = new Map<string, Set<() => void>>();

      addEventListener(type: string, listener: () => void) {
        const set = this.listeners.get(type) ?? new Set<() => void>();
        set.add(listener);
        this.listeners.set(type, set);
      }

      removeEventListener(type: string, listener: () => void) {
        this.listeners.get(type)?.delete(listener);
      }

      set src(_value: string) {
        queueMicrotask(() => {
          for (const listener of this.listeners.get('load') ?? []) {
            listener();
          }
        });
      }
    }

    Object.defineProperty(globalThis, 'Image', {
      configurable: true,
      writable: true,
      value: FakeImage,
    });

    const file = makeFile('legacy.gif', 'image/gif', GIF_MAGIC);
    const decoded = await decodeAvatarImage(file, undefined, 'image/gif');

    // First URL was temporary File URL for HTMLImageElement; second is static PNG snapshot Blob URL.
    expect(createObjectURLSpy).toHaveBeenCalledTimes(2);
    expect(createObjectURLSpy.mock.calls[0]?.[0]).toBe(file);
    const snapshotArg = assertBlob(createObjectURLSpy.mock.calls[1]?.[0]);
    expect(snapshotArg).not.toBe(file);
    expect(snapshotArg.type).toBe('image/png');
    expect(decoded.previewUrl).toBe('blob:https://memoh.local/preview-2');
    expect(decoded.source).toBeInstanceOf(HTMLCanvasElement);
    // Temporary File URL is already revoked once frozen into workingCanvas and static preview.
    expect(revokeObjectURLSpy).toHaveBeenCalledTimes(1);
    expect(revokeObjectURLSpy).toHaveBeenCalledWith('blob:https://memoh.local/preview-1');

    decoded.close();
    expect(revokeObjectURLSpy).toHaveBeenCalledTimes(2);
    expect(revokeObjectURLSpy).toHaveBeenCalledWith('blob:https://memoh.local/preview-2');
  });

  it('falls back cleanly to File object URL when static canvas snapshot encoding fails and still revokes on close', async () => {
    getContextSpy.mockReturnValueOnce(null);

    const gifFile = makeFile('no-ctx.gif', 'image/gif', GIF_MAGIC);
    const decodedNoCtx = await decodeAvatarImage(gifFile, undefined, 'image/gif');
    expect(decodedNoCtx.previewUrl).toBe('blob:https://memoh.local/preview-1');
    expect(createObjectURLSpy).toHaveBeenCalledWith(gifFile);
    decodedNoCtx.close();
    expect(revokeObjectURLSpy).toHaveBeenCalledWith('blob:https://memoh.local/preview-1');

    toBlobSpy.mockImplementationOnce((callback: BlobCallback) => {
      callback(null);
    });

    const webpFile = makeFile('null-blob.webp', 'image/webp', WEBP_MAGIC);
    const decodedNullBlob = await decodeAvatarImage(webpFile, undefined, 'image/webp');
    expect(decodedNullBlob.previewUrl).toBe('blob:https://memoh.local/preview-2');
    expect(createObjectURLSpy).toHaveBeenLastCalledWith(webpFile);
    decodedNullBlob.close();
    expect(revokeObjectURLSpy).toHaveBeenCalledWith('blob:https://memoh.local/preview-2');
    expect(bitmapCloseSpy).toHaveBeenCalledTimes(2);
  });

  it('aborts cleanly during async static preview encoding without leaking bitmap or object URLs', async () => {
    let flushBlob!: (blob: Blob | null) => void;
    toBlobSpy.mockImplementationOnce((callback: BlobCallback) => {
      flushBlob = callback;
    });

    const controller = new AbortController();
    const file = makeFile('slow.gif', 'image/gif', GIF_MAGIC);
    const decodePromise = decodeAvatarImage(file, controller.signal, 'image/gif');

    await vi.waitFor(() => {
      expect(typeof flushBlob).toBe('function');
    });

    controller.abort();
    await expect(decodePromise).rejects.toBeInstanceOf(AvatarAbortedError);

    // Late toBlob callback after abort must not create or leak any object URL.
    flushBlob(new Blob([SNAPSHOT_PNG], { type: 'image/png' }));
    expect(createObjectURLSpy).not.toHaveBeenCalled();
    expect(bitmapCloseSpy).toHaveBeenCalledTimes(1);
  });

  it('revokes temporary File URL when aborted during HTMLImageElement fallback decoding for GIF', async () => {
    createImageBitmapMock.mockResolvedValueOnce(null as unknown as ImageBitmap);

    class PendingImage {
      decoding = '';
      naturalWidth = 0;
      naturalHeight = 0;
      addEventListener() {}
      removeEventListener() {}
      set src(_value: string) {}
    }

    Object.defineProperty(globalThis, 'Image', {
      configurable: true,
      writable: true,
      value: PendingImage,
    });

    const controller = new AbortController();
    const file = makeFile('pending-legacy.gif', 'image/gif', GIF_MAGIC);
    const decodePromise = decodeAvatarImage(file, controller.signal, 'image/gif');

    await vi.waitFor(() => {
      expect(createObjectURLSpy).toHaveBeenCalledTimes(1);
    });

    controller.abort();
    await expect(decodePromise).rejects.toBeInstanceOf(AvatarAbortedError);
    expect(revokeObjectURLSpy).toHaveBeenCalledTimes(1);
    expect(revokeObjectURLSpy).toHaveBeenCalledWith('blob:https://memoh.local/preview-1');
  });

  it('exports cropped PNG directly at 256x256 in a single canvas pass without step-down retries', async () => {
    expect(AVATAR_OUTPUT_SIZE).toBe(256);
    const file = makeFile('photo.png', 'image/png', PNG_MAGIC);
    const decoded = await decodeAvatarImage(file, undefined, 'image/png');

    const exported = await exportCroppedAvatarPng(decoded, { sx: 80, sy: 0, sw: 480, sh: 480 });

    expect(drawImageSpy).toHaveBeenCalledTimes(1);
    expect(drawImageSpy).toHaveBeenCalledWith(decoded.source, 80, 0, 480, 480, 0, 0, 256, 256);
    expect(toBlobSpy).toHaveBeenCalledTimes(1);
    expect(toBlobSpy).toHaveBeenCalledWith(expect.any(Function), 'image/png');
    expect(Array.from(exported)).toEqual(Array.from(SNAPSHOT_PNG));

    const controller = new AbortController();
    controller.abort();
    await expect(
      exportCroppedAvatarPng(decoded, { sx: 0, sy: 0, sw: 480, sh: 480 }, controller.signal),
    ).rejects.toBeInstanceOf(AvatarAbortedError);

    decoded.close();
  });
});
