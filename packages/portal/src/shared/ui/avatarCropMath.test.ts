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

describe('avatarCanvas sniffing and MIME normalization', () => {
  it('normalizes legacy image/jpg and rejects unsupported declared types', () => {
    expect(normalizeDeclaredAvatarType('image/jpg')).toBe('image/jpeg');
    expect(normalizeDeclaredAvatarType(' IMAGE/PNG ')).toBe('image/png');
    expect(normalizeDeclaredAvatarType('image/svg+xml')).toBeNull();
    expect(normalizeDeclaredAvatarType('text/plain')).toBeNull();
  });

  it('sniffs PNG, JPEG, GIF, and WebP magic bytes and rejects SVG/text/truncated inputs', () => {
    expect(sniffAvatarImageType(new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]))).toBe('image/png');
    expect(sniffAvatarImageType(new Uint8Array([0xff, 0xd8, 0xff, 0xe0]))).toBe('image/jpeg');
    expect(sniffAvatarImageType(new Uint8Array([0x47, 0x49, 0x46, 0x38, 0x39, 0x61]))).toBe('image/gif');
    expect(
      sniffAvatarImageType(new Uint8Array([0x52, 0x49, 0x46, 0x46, 0x00, 0x00, 0x00, 0x00, 0x57, 0x45, 0x42, 0x50])),
    ).toBe('image/webp');
    expect(sniffAvatarImageType(new TextEncoder().encode('<svg xmlns="http://www.w3.org/2000/svg"/>'))).toBeNull();
    expect(sniffAvatarImageType(new Uint8Array([0x89, 0x50, 0x4e]))).toBeNull();
  });
});
