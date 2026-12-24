import { describe, expect, it } from 'vitest';
import { normalizeDeclaredAvatarType, sniffAvatarImageType } from './avatarCanvas';
import {
  AVATAR_MAX_ZOOM,
  AVATAR_MIN_ZOOM,
  clampOffset,
  clampZoom,
  computeCoverSize,
  computeSourceCropRect,
  zoomAroundPoint,
} from './avatarCropMath';

describe('avatarCropMath', () => {
  it('clamps zoom safely to [1, 3] and recovers from non-finite values', () => {
    expect(clampZoom(0.2)).toBe(AVATAR_MIN_ZOOM);
    expect(clampZoom(5)).toBe(AVATAR_MAX_ZOOM);
    expect(clampZoom(1.75)).toBe(1.75);
    expect(clampZoom(Number.NaN)).toBe(AVATAR_MIN_ZOOM);
    expect(clampZoom(Number.POSITIVE_INFINITY)).toBe(AVATAR_MIN_ZOOM);
  });

  it('computes cover dimensions matching shorter edge to stage size', () => {
    expect(computeCoverSize(800, 400, 280)).toEqual({ width: 560, height: 280 });
    expect(computeCoverSize(400, 800, 280)).toEqual({ width: 280, height: 560 });
    expect(computeCoverSize(500, 500, 280)).toEqual({ width: 280, height: 280 });
  });

  it('clamps pan offsets so the image always covers the entire crop square', () => {
    // Landscape 800x400 on 280 stage -> base 560x280 -> maxX = 140, maxY = 0 at zoom 1.
    expect(clampOffset({ x: 500, y: 100 }, 800, 400, 280, 1)).toEqual({ x: 140, y: 0 });
    expect(clampOffset({ x: -500, y: -100 }, 800, 400, 280, 1)).toEqual({ x: -140, y: 0 });

    // At zoom 2 -> rendered 1120x560 -> maxX = 420, maxY = 140.
    expect(clampOffset({ x: 999, y: -999 }, 800, 400, 280, 2)).toEqual({ x: 420, y: -140 });
  });

  it('anchors the focal point when zooming and clamps resulting offset', () => {
    const anchored = zoomAroundPoint({ x: 0, y: 0 }, 1, 2, { x: 50, y: -25 }, 600, 600, 280);
    expect(anchored).toEqual({ x: -50, y: 25 });

    // Extreme focal point still clamps cleanly within bounds.
    const clamped = zoomAroundPoint({ x: 140, y: 0 }, 1, 1.5, { x: -140, y: 0 }, 800, 400, 280);
    expect(clamped.x).toBeGreaterThanOrEqual(-280);
    expect(clamped.x).toBeLessThanOrEqual(280);
    expect(clamped.y).toBeGreaterThanOrEqual(-70);
    expect(clamped.y).toBeLessThanOrEqual(70);
  });

  it('projects centered, zoomed, and edge-panned crop rectangles accurately into source pixel bounds', () => {
    // Centered landscape 800x400 at zoom=1 -> centered 400x400 square [200..600, 0..400].
    expect(computeSourceCropRect(800, 400, 280, 1, { x: 0, y: 0 })).toEqual({
      sx: 200,
      sy: 0,
      sw: 400,
      sh: 400,
    });

    // Centered landscape 800x400 at zoom=2 -> centered 200x200 square [300..500, 100..300].
    expect(computeSourceCropRect(800, 400, 280, 2, { x: 0, y: 0 })).toEqual({
      sx: 300,
      sy: 100,
      sw: 200,
      sh: 200,
    });

    // Panned all the way right (+140 at zoom=1) -> left edge [0..400, 0..400].
    expect(computeSourceCropRect(800, 400, 280, 1, { x: 140, y: 0 })).toEqual({
      sx: 0,
      sy: 0,
      sw: 400,
      sh: 400,
    });

    // Panned all the way left (-140 at zoom=1) -> right edge [400..800, 0..400].
    expect(computeSourceCropRect(800, 400, 280, 1, { x: -140, y: 0 })).toEqual({
      sx: 400,
      sy: 0,
      sw: 400,
      sh: 400,
    });

    // Portrait 400x800 panned to bottom edge (-140 at zoom=1) -> [0..400, 400..800].
    const portraitRect = computeSourceCropRect(400, 800, 280, 1, { x: 0, y: -140 });
    expect(portraitRect).toEqual({ sx: 0, sy: 400, sw: 400, sh: 400 });
    expect(portraitRect.sx + portraitRect.sw).toBeLessThanOrEqual(400);
    expect(portraitRect.sy + portraitRect.sh).toBeLessThanOrEqual(800);
  });
});

function buildFtypBox(
  majorBrand: string,
  compatibleBrands: readonly string[] = [],
  declaredBoxSize?: number,
  trailingBytes: readonly number[] = [],
): Uint8Array<ArrayBuffer> {
  const actualBoxSize = 16 + compatibleBrands.length * 4;
  const totalSize = actualBoxSize + trailingBytes.length;
  const bytes = new Uint8Array(totalSize);
  const view = new DataView(bytes.buffer);
  view.setUint32(0, declaredBoxSize ?? actualBoxSize, false);
  const encoder = new TextEncoder();
  bytes.set(encoder.encode('ftyp'), 4);
  bytes.set(encoder.encode(majorBrand), 8);
  for (let i = 0; i < compatibleBrands.length; i++) {
    const brand = compatibleBrands[i];
    if (brand) {
      bytes.set(encoder.encode(brand), 16 + i * 4);
    }
  }
  if (trailingBytes.length > 0) {
    bytes.set(trailingBytes, actualBoxSize);
  }
  return bytes;
}

describe('avatarCanvas sniffing and MIME normalization', () => {
  it('normalizes legacy image/jpg and image/avif while rejecting unsupported declared types', () => {
    expect(normalizeDeclaredAvatarType('image/jpg')).toBe('image/jpeg');
    expect(normalizeDeclaredAvatarType(' IMAGE/PNG ')).toBe('image/png');
    expect(normalizeDeclaredAvatarType('image/avif')).toBe('image/avif');
    expect(normalizeDeclaredAvatarType(' IMAGE/AVIF ')).toBe('image/avif');
    expect(normalizeDeclaredAvatarType('image/heic')).toBeNull();
    expect(normalizeDeclaredAvatarType('image/svg+xml')).toBeNull();
    expect(normalizeDeclaredAvatarType('text/plain')).toBeNull();
  });

  it('sniffs PNG, JPEG, GIF, WebP, and AVIF magic bytes and rejects SVG/text/truncated inputs', () => {
    expect(sniffAvatarImageType(new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]))).toBe('image/png');
    expect(sniffAvatarImageType(new Uint8Array([0xff, 0xd8, 0xff, 0xe0]))).toBe('image/jpeg');
    expect(sniffAvatarImageType(new Uint8Array([0x47, 0x49, 0x46, 0x38, 0x39, 0x61]))).toBe('image/gif');
    expect(
      sniffAvatarImageType(new Uint8Array([0x52, 0x49, 0x46, 0x46, 0x00, 0x00, 0x00, 0x00, 0x57, 0x45, 0x42, 0x50])),
    ).toBe('image/webp');
    expect(sniffAvatarImageType(buildFtypBox('avif'))).toBe('image/avif');
    expect(sniffAvatarImageType(buildFtypBox('avis'))).toBe('image/avif');
    expect(sniffAvatarImageType(buildFtypBox('mif1', ['miaf', 'avif']))).toBe('image/avif');
    expect(sniffAvatarImageType(buildFtypBox('msf1', ['mif1', 'avis']))).toBe('image/avif');
    expect(
      sniffAvatarImageType(buildFtypBox('mif1', ['miaf', 'MA1B', 'iso8', 'isom', 'mp41', 'mp42', 'msf1', 'avif'])),
    ).toBe('image/avif');

    // Non-zero byteOffset subarrays must be decoded relative to their slice start.
    const rawAvif = buildFtypBox('mif1', ['avif']);
    const padded = new Uint8Array(4 + rawAvif.byteLength);
    padded.set(rawAvif, 4);
    expect(sniffAvatarImageType(padded.subarray(4))).toBe('image/avif');

    expect(sniffAvatarImageType(new TextEncoder().encode('<svg xmlns="http://www.w3.org/2000/svg"/>'))).toBeNull();
    expect(sniffAvatarImageType(new Uint8Array([0x89, 0x50, 0x4e]))).toBeNull();
  });

  it('rejects non-AVIF ISO BMFF brands and malformed or out-of-bounds ftyp box sizes', () => {
    expect(sniffAvatarImageType(buildFtypBox('heic', ['mif1', 'heic', 'heix']))).toBeNull();
    expect(sniffAvatarImageType(buildFtypBox('mif1', ['heic', 'miaf']))).toBeNull();
    expect(sniffAvatarImageType(buildFtypBox('mp42', ['isom', 'mp41']))).toBeNull();
    expect(sniffAvatarImageType(buildFtypBox('qt  ', ['qt  ']))).toBeNull();

    // Box sizes below 16 bytes (including 0 and 64-bit extended size sentinel 1) are rejected even if 'avif' sits at bytes 8..11.
    expect(sniffAvatarImageType(buildFtypBox('avif', [], 0))).toBeNull();
    expect(sniffAvatarImageType(buildFtypBox('avif', [], 1))).toBeNull();
    expect(sniffAvatarImageType(buildFtypBox('avif', [], 12))).toBeNull();
    expect(sniffAvatarImageType(buildFtypBox('avif', [], 15))).toBeNull();

    // Non-4-byte-aligned box sizes (including 0xffffffff) are rejected.
    expect(sniffAvatarImageType(buildFtypBox('avif', [], 17))).toBeNull();
    expect(sniffAvatarImageType(buildFtypBox('avif', [], 0xffffffff))).toBeNull();

    // Huge aligned box sizes are bounded safely to the slice length without hanging or reading out of bounds.
    expect(sniffAvatarImageType(buildFtypBox('mp42', ['isom', 'mp41'], 0xfffffffc))).toBeNull();

    // Trailing 'avif' bytes outside declared ftyp boxSize must not be scanned as compatible brands.
    const avifAscii = Array.from(new TextEncoder().encode('avif'));
    expect(sniffAvatarImageType(buildFtypBox('mif1', [], 16, avifAscii))).toBeNull();

    // Truncated ftyp headers (< 16 bytes) and truncated trailing compatible brands are handled safely.
    expect(sniffAvatarImageType(buildFtypBox('avif').subarray(0, 12))).toBeNull();
    expect(sniffAvatarImageType(buildFtypBox('mif1', ['miaf', 'avif']).subarray(0, 22))).toBeNull();
  });
});
