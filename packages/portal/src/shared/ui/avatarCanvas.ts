import type { SourceCropRect } from './avatarCropMath';

export const AVATAR_MAX_INPUT_BYTES = 12 * 1024 * 1024;
export const AVATAR_OUTPUT_SIZE = 256;
export const AVATAR_WORKING_MAX_EDGE = 2048;

export const AVATAR_ALLOWED_TYPES = ['image/png', 'image/jpeg', 'image/gif', 'image/webp', 'image/avif'] as const;
export type AvatarAllowedType = (typeof AVATAR_ALLOWED_TYPES)[number];

const MAGIC_HEADER_BYTES = 128;

export class AvatarAbortedError extends Error {
  constructor() {
    super('Avatar operation aborted');
    this.name = 'AvatarAbortedError';
  }
}

export class AvatarInvalidImageError extends Error {
  constructor(message = 'Invalid avatar image') {
    super(message);
    this.name = 'AvatarInvalidImageError';
  }
}

export class AvatarReadError extends Error {
  constructor(message = 'Failed to read or encode avatar image') {
    super(message);
    this.name = 'AvatarReadError';
  }
}

export interface DecodedAvatarSource {
  readonly width: number;
  readonly height: number;
  readonly previewUrl: string;
  readonly source: CanvasImageSource;
  readonly close: () => void;
}

/** Normalizes legacy browser MIME aliases (such as image/jpg) and validates against allowed avatar types. */
export function normalizeDeclaredAvatarType(rawType: string): AvatarAllowedType | null {
  switch (rawType.trim().toLowerCase()) {
    case 'image/png':
      return 'image/png';
    case 'image/jpeg':
    case 'image/jpg':
      return 'image/jpeg';
    case 'image/gif':
      return 'image/gif';
    case 'image/webp':
      return 'image/webp';
    case 'image/avif':
      return 'image/avif';
    default:
      return null;
  }
}

function isAvifBrand(bytes: Uint8Array, offset: number): boolean {
  // Matches ISO BMFF AVIF brands 'avif' (still image) and 'avis' (animated image sequence).
  return (
    bytes[offset] === 0x61 &&
    bytes[offset + 1] === 0x76 &&
    bytes[offset + 2] === 0x69 &&
    (bytes[offset + 3] === 0x66 || bytes[offset + 3] === 0x73)
  );
}

function isAvifMagic(bytes: Uint8Array): boolean {
  if (bytes.byteLength < 16) {
    return false;
  }
  // ISO BMFF File Type Box ('ftyp'): uint32 BE boxSize + 'ftyp' + 4-byte major brand + 4-byte minor version.
  if (bytes[4] !== 0x66 || bytes[5] !== 0x74 || bytes[6] !== 0x79 || bytes[7] !== 0x70) {
    return false;
  }
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const boxSize = view.getUint32(0, false);
  if (boxSize < 16 || boxSize % 4 !== 0) {
    return false;
  }
  if (isAvifBrand(bytes, 8)) {
    return true;
  }
  const boxEnd = Math.min(boxSize, bytes.byteLength);
  for (let offset = 16; offset + 4 <= boxEnd; offset += 4) {
    if (isAvifBrand(bytes, offset)) {
      return true;
    }
  }
  return false;
}

/** Sniffs PNG, JPEG, GIF, WebP, or AVIF from leading magic bytes; returns null for SVG, HTML, text, or corrupted headers. */
export function sniffAvatarImageType(bytes: Uint8Array): AvatarAllowedType | null {
  if (bytes.byteLength >= 8) {
    if (
      bytes[0] === 0x89 &&
      bytes[1] === 0x50 &&
      bytes[2] === 0x4e &&
      bytes[3] === 0x47 &&
      bytes[4] === 0x0d &&
      bytes[5] === 0x0a &&
      bytes[6] === 0x1a &&
      bytes[7] === 0x0a
    ) {
      return 'image/png';
    }
  }
  if (bytes.byteLength >= 3 && bytes[0] === 0xff && bytes[1] === 0xd8 && bytes[2] === 0xff) {
    return 'image/jpeg';
  }
  if (
    bytes.byteLength >= 6 &&
    bytes[0] === 0x47 &&
    bytes[1] === 0x49 &&
    bytes[2] === 0x46 &&
    bytes[3] === 0x38 &&
    (bytes[4] === 0x37 || bytes[4] === 0x39) &&
    bytes[5] === 0x61
  ) {
    return 'image/gif';
  }
  if (
    bytes.byteLength >= 12 &&
    bytes[0] === 0x52 &&
    bytes[1] === 0x49 &&
    bytes[2] === 0x46 &&
    bytes[3] === 0x46 &&
    bytes[8] === 0x57 &&
    bytes[9] === 0x45 &&
    bytes[10] === 0x42 &&
    bytes[11] === 0x50
  ) {
    return 'image/webp';
  }
  if (isAvifMagic(bytes)) {
    return 'image/avif';
  }
  return null;
}

function throwIfAborted(signal?: AbortSignal): void {
  if (signal?.aborted) {
    throw new AvatarAbortedError();
  }
}

/** Reads the leading bytes of file and validates its image magic signature. */
export async function sniffAvatarFile(file: File, signal?: AbortSignal): Promise<AvatarAllowedType> {
  throwIfAborted(signal);
  let headerBuffer: ArrayBuffer;
  try {
    headerBuffer = await file.slice(0, MAGIC_HEADER_BYTES).arrayBuffer();
  } catch {
    throw new AvatarReadError();
  }
  throwIfAborted(signal);
  const detected = sniffAvatarImageType(new Uint8Array(headerBuffer));
  if (!detected) {
    throw new AvatarInvalidImageError('Unsupported or corrupted image signature');
  }
  return detected;
}

function isPotentiallyAnimatedAvatarType(type: AvatarAllowedType): boolean {
  return type === 'image/gif' || type === 'image/webp' || type === 'image/avif';
}

function drawToCanvas(source: CanvasImageSource, targetWidth: number, targetHeight: number): HTMLCanvasElement | null {
  const canvas = document.createElement('canvas');
  canvas.width = targetWidth;
  canvas.height = targetHeight;
  const ctx = canvas.getContext('2d');
  if (!ctx) {
    canvas.width = 0;
    canvas.height = 0;
    return null;
  }
  ctx.imageSmoothingEnabled = true;
  ctx.imageSmoothingQuality = 'high';
  try {
    ctx.drawImage(source, 0, 0, targetWidth, targetHeight);
  } catch {
    canvas.width = 0;
    canvas.height = 0;
    return null;
  }
  return canvas;
}

function downscaleToWorkingCanvas(
  source: CanvasImageSource,
  width: number,
  height: number,
): { readonly canvas: HTMLCanvasElement; readonly width: number; readonly height: number } | null {
  const maxEdge = Math.max(width, height);
  if (maxEdge <= AVATAR_WORKING_MAX_EDGE) return null;
  const scale = AVATAR_WORKING_MAX_EDGE / maxEdge;
  const targetWidth = Math.max(1, Math.round(width * scale));
  const targetHeight = Math.max(1, Math.round(height * scale));
  const canvas = drawToCanvas(source, targetWidth, targetHeight);
  if (!canvas) return null;
  return { canvas, width: targetWidth, height: targetHeight };
}

function canvasToPngBlob(canvas: HTMLCanvasElement, signal?: AbortSignal): Promise<Blob | null> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) {
      reject(new AvatarAbortedError());
      return;
    }
    if (typeof canvas.toBlob !== 'function') {
      resolve(null);
      return;
    }
    let settled = false;
    const onAbort = () => {
      if (settled) return;
      settled = true;
      reject(new AvatarAbortedError());
    };
    signal?.addEventListener('abort', onAbort, { once: true });
    try {
      canvas.toBlob((blob) => {
        signal?.removeEventListener('abort', onAbort);
        if (settled) return;
        settled = true;
        if (signal?.aborted) {
          reject(new AvatarAbortedError());
          return;
        }
        resolve(blob && blob.size > 0 ? blob : null);
      }, 'image/png');
    } catch {
      signal?.removeEventListener('abort', onAbort);
      if (settled) return;
      settled = true;
      resolve(null);
    }
  });
}

async function renderStaticPreviewBlob(
  source: CanvasImageSource,
  width: number,
  height: number,
  signal?: AbortSignal,
): Promise<Blob | null> {
  throwIfAborted(signal);
  if (typeof HTMLCanvasElement !== 'undefined' && source instanceof HTMLCanvasElement) {
    return canvasToPngBlob(source, signal);
  }
  const canvas = drawToCanvas(source, width, height);
  if (!canvas) {
    return null;
  }
  try {
    return await canvasToPngBlob(canvas, signal);
  } finally {
    canvas.width = 0;
    canvas.height = 0;
  }
}

async function tryCreateImageBitmap(file: File): Promise<ImageBitmap | null> {
  if (typeof globalThis.createImageBitmap !== 'function') {
    return null;
  }
  try {
    return await globalThis.createImageBitmap(file, { imageOrientation: 'from-image' });
  } catch (err) {
    if (err instanceof TypeError) {
      try {
        return await globalThis.createImageBitmap(file);
      } catch {
        return null;
      }
    }
    return null;
  }
}

function loadHtmlImage(url: string, signal?: AbortSignal): Promise<HTMLImageElement> {
  return new Promise((resolve, reject) => {
    throwIfAborted(signal);
    const img = new Image();
    img.decoding = 'async';

    const cleanup = () => {
      img.removeEventListener('load', onLoad);
      img.removeEventListener('error', onError);
      signal?.removeEventListener('abort', onAbort);
    };
    const onAbort = () => {
      cleanup();
      reject(new AvatarAbortedError());
    };
    const onLoad = () => {
      cleanup();
      if (img.naturalWidth <= 0 || img.naturalHeight <= 0) {
        reject(new AvatarInvalidImageError('Decoded image has zero dimensions'));
        return;
      }
      resolve(img);
    };
    const onError = () => {
      cleanup();
      reject(new AvatarInvalidImageError('Browser failed to decode image'));
    };

    signal?.addEventListener('abort', onAbort, { once: true });
    img.addEventListener('load', onLoad, { once: true });
    img.addEventListener('error', onError, { once: true });
    img.src = url;
  });
}

/**
 * Decodes an avatar file into an EXIF-oriented, memory-bounded working source paired with a preview URL.
 * For potentially animated formats (GIF, WebP, and AVIF), renders the decoded first frame to a static PNG blob URL
 * so the crop preview matches the static PNG output uploaded on save.
 * Callers MUST invoke returned `close()` when replacing, closing, or unmounting.
 */
export async function decodeAvatarImage(
  file: File,
  signal?: AbortSignal,
  sniffedType?: AvatarAllowedType,
): Promise<DecodedAvatarSource> {
  throwIfAborted(signal);
  const resolvedType = sniffedType ?? (await sniffAvatarFile(file, signal));
  throwIfAborted(signal);
  const needsStaticPreview = isPotentiallyAnimatedAvatarType(resolvedType);

  let closed = false;
  let rawObjectUrl: string | null = null;
  let staticPreviewUrl: string | null = null;
  let bitmap: ImageBitmap | null = null;
  let workingCanvas: HTMLCanvasElement | null = null;

  const ensureRawObjectUrl = (): string => {
    if (!rawObjectUrl) {
      rawObjectUrl = URL.createObjectURL(file);
    }
    return rawObjectUrl;
  };

  const revokeRawObjectUrl = () => {
    if (rawObjectUrl) {
      URL.revokeObjectURL(rawObjectUrl);
      rawObjectUrl = null;
    }
  };

  const releaseAll = () => {
    if (closed) return;
    closed = true;
    revokeRawObjectUrl();
    if (staticPreviewUrl) {
      URL.revokeObjectURL(staticPreviewUrl);
      staticPreviewUrl = null;
    }
    if (bitmap) {
      try {
        bitmap.close();
      } catch {
        // Ignore already-closed bitmap errors.
      }
      bitmap = null;
    }
    if (workingCanvas) {
      workingCanvas.width = 0;
      workingCanvas.height = 0;
      workingCanvas = null;
    }
  };

  try {
    if (!needsStaticPreview) {
      ensureRawObjectUrl();
    }

    let source: CanvasImageSource;
    let width: number;
    let height: number;
    let sourceUsesRawUrl = false;

    bitmap = await tryCreateImageBitmap(file);
    throwIfAborted(signal);

    if (bitmap && bitmap.width > 0 && bitmap.height > 0) {
      const downscaled = downscaleToWorkingCanvas(bitmap, bitmap.width, bitmap.height);
      if (downscaled) {
        bitmap.close();
        bitmap = null;
        workingCanvas = downscaled.canvas;
        source = workingCanvas;
        width = downscaled.width;
        height = downscaled.height;
      } else {
        source = bitmap;
        width = bitmap.width;
        height = bitmap.height;
      }
    } else {
      if (bitmap) {
        bitmap.close();
        bitmap = null;
      }

      const img = await loadHtmlImage(ensureRawObjectUrl(), signal);
      throwIfAborted(signal);

      const downscaled = downscaleToWorkingCanvas(img, img.naturalWidth, img.naturalHeight);
      if (downscaled) {
        workingCanvas = downscaled.canvas;
        source = workingCanvas;
        width = downscaled.width;
        height = downscaled.height;
      } else if (needsStaticPreview) {
        const snapshotCanvas = drawToCanvas(img, img.naturalWidth, img.naturalHeight);
        if (snapshotCanvas) {
          workingCanvas = snapshotCanvas;
          source = workingCanvas;
        } else {
          source = img;
          sourceUsesRawUrl = true;
        }
        width = img.naturalWidth;
        height = img.naturalHeight;
      } else {
        source = img;
        sourceUsesRawUrl = true;
        width = img.naturalWidth;
        height = img.naturalHeight;
      }
    }

    let previewUrl: string;
    if (needsStaticPreview) {
      const staticBlob = await renderStaticPreviewBlob(source, width, height, signal);
      throwIfAborted(signal);
      if (staticBlob) {
        staticPreviewUrl = URL.createObjectURL(staticBlob);
        previewUrl = staticPreviewUrl;
        if (!sourceUsesRawUrl) {
          revokeRawObjectUrl();
        }
      } else {
        previewUrl = ensureRawObjectUrl();
      }
    } else {
      previewUrl = ensureRawObjectUrl();
    }

    return {
      width,
      height,
      previewUrl,
      source,
      close: releaseAll,
    };
  } catch (err) {
    releaseAll();
    throw err;
  }
}

function renderCanvasToPngBytes(
  source: CanvasImageSource,
  crop: SourceCropRect,
  outputSize: number,
): Promise<Uint8Array> {
  return new Promise((resolve, reject) => {
    const canvas = document.createElement('canvas');
    canvas.width = outputSize;
    canvas.height = outputSize;
    const ctx = canvas.getContext('2d');
    if (!ctx) {
      canvas.width = 0;
      canvas.height = 0;
      reject(new AvatarReadError('Canvas 2D context is unavailable'));
      return;
    }
    ctx.imageSmoothingEnabled = true;
    ctx.imageSmoothingQuality = 'high';
    try {
      ctx.drawImage(source, crop.sx, crop.sy, crop.sw, crop.sh, 0, 0, outputSize, outputSize);
    } catch {
      canvas.width = 0;
      canvas.height = 0;
      reject(new AvatarInvalidImageError('Failed to draw avatar image'));
      return;
    }
    canvas.toBlob((blob) => {
      canvas.width = 0;
      canvas.height = 0;
      if (!blob || blob.size <= 0) {
        reject(new AvatarReadError('Canvas failed to encode PNG blob'));
        return;
      }
      blob
        .arrayBuffer()
        .then((buf) => resolve(new Uint8Array(buf)))
        .catch(() => reject(new AvatarReadError('Failed to read encoded PNG bytes')));
    }, 'image/png');
  });
}

/**
 * Exports the cropped square region as a 256x256 PNG matching the server's normalized avatar dimensions.
 */
export async function exportCroppedAvatarPng(
  decoded: DecodedAvatarSource,
  crop: SourceCropRect,
  signal?: AbortSignal,
): Promise<Uint8Array> {
  throwIfAborted(signal);
  const pngBytes = await renderCanvasToPngBytes(decoded.source, crop, AVATAR_OUTPUT_SIZE);
  throwIfAborted(signal);
  return pngBytes;
}
