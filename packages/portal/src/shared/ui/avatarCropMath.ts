export const AVATAR_MIN_ZOOM = 1;
export const AVATAR_MAX_ZOOM = 3;
export const AVATAR_ZOOM_STEP = 0.01;
export const AVATAR_KEYBOARD_PAN_PX = 10;
export const AVATAR_KEYBOARD_PAN_FINE_PX = 1;
export const AVATAR_KEYBOARD_ZOOM_STEP = 0.1;

export interface CropDimensions {
  readonly width: number;
  readonly height: number;
}

export interface CropOffset {
  readonly x: number;
  readonly y: number;
}

export interface SourceCropRect {
  readonly sx: number;
  readonly sy: number;
  readonly sw: number;
  readonly sh: number;
}

function clampNumber(value: number, min: number, max: number): number {
  if (!Number.isFinite(value)) return min === 0 ? 0 : min;
  if (value < min) return min === 0 ? 0 : min;
  if (value > max) return max === 0 ? 0 : max;
  return value === 0 ? 0 : value;
}

/** Clamps a zoom multiplier to the valid [1, 3] avatar crop range. */
export function clampZoom(zoom: number): number {
  if (!Number.isFinite(zoom)) return AVATAR_MIN_ZOOM;
  return clampNumber(zoom, AVATAR_MIN_ZOOM, AVATAR_MAX_ZOOM);
}

/** Computes the base cover dimensions so the shorter edge matches stageSize at zoom = 1. */
export function computeCoverSize(naturalWidth: number, naturalHeight: number, stageSize: number): CropDimensions {
  if (naturalWidth <= 0 || naturalHeight <= 0 || stageSize <= 0) {
    const fallback = Math.max(0, stageSize);
    return { width: fallback, height: fallback };
  }
  const scale = Math.max(stageSize / naturalWidth, stageSize / naturalHeight);
  return {
    width: naturalWidth * scale,
    height: naturalHeight * scale,
  };
}

/** Clamps pan offset so the scaled image always covers the entire square crop stage with zero blank border. */
export function clampOffset(
  offset: CropOffset,
  naturalWidth: number,
  naturalHeight: number,
  stageSize: number,
  zoom: number,
): CropOffset {
  const safeZoom = clampZoom(zoom);
  const base = computeCoverSize(naturalWidth, naturalHeight, stageSize);
  const maxX = Math.max(0, (base.width * safeZoom - stageSize) / 2);
  const maxY = Math.max(0, (base.height * safeZoom - stageSize) / 2);
  return {
    x: clampNumber(offset.x, -maxX, maxX),
    y: clampNumber(offset.y, -maxY, maxY),
  };
}

/** Adjusts pan offset when zooming so the point at focalOffsetFromCenter stays anchored under the pointer/pinch center. */
export function zoomAroundPoint(
  offset: CropOffset,
  oldZoom: number,
  nextZoom: number,
  focalOffsetFromCenter: CropOffset,
  naturalWidth: number,
  naturalHeight: number,
  stageSize: number,
): CropOffset {
  const prevZ = clampZoom(oldZoom);
  const nextZ = clampZoom(nextZoom);
  const ratio = nextZ / prevZ;
  const nextX = focalOffsetFromCenter.x - (focalOffsetFromCenter.x - offset.x) * ratio;
  const nextY = focalOffsetFromCenter.y - (focalOffsetFromCenter.y - offset.y) * ratio;
  return clampOffset({ x: nextX, y: nextY }, naturalWidth, naturalHeight, stageSize, nextZ);
}

/** Projects the visible square crop stage back into clamped source image coordinates for Canvas drawImage. */
export function computeSourceCropRect(
  naturalWidth: number,
  naturalHeight: number,
  stageSize: number,
  zoom: number,
  offset: CropOffset,
): SourceCropRect {
  if (naturalWidth <= 0 || naturalHeight <= 0 || stageSize <= 0) {
    return { sx: 0, sy: 0, sw: Math.max(1, naturalWidth), sh: Math.max(1, naturalHeight) };
  }
  const safeZoom = clampZoom(zoom);
  const base = computeCoverSize(naturalWidth, naturalHeight, stageSize);
  const renderedWidth = base.width * safeZoom;
  const renderedHeight = base.height * safeZoom;
  const clamped = clampOffset(offset, naturalWidth, naturalHeight, stageSize, safeZoom);

  const imgLeft = (stageSize - renderedWidth) / 2 + clamped.x;
  const imgTop = (stageSize - renderedHeight) / 2 + clamped.y;

  const scaleX = naturalWidth / renderedWidth;
  const scaleY = naturalHeight / renderedHeight;

  const sx = clampNumber(-imgLeft * scaleX, 0, Math.max(0, naturalWidth - 1));
  const sy = clampNumber(-imgTop * scaleY, 0, Math.max(0, naturalHeight - 1));
  const sw = clampNumber(stageSize * scaleX, 1, naturalWidth - sx);
  const sh = clampNumber(stageSize * scaleY, 1, naturalHeight - sy);

  return { sx, sy, sw, sh };
}
