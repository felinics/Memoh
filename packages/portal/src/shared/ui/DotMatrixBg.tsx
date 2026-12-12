import { useEffect, useRef } from 'react';
import { cn } from '#shared/lib/cn';
import { STAGE_DUR, STAGE_FR, STAGE_OP, THEMES, type KeyframeTrack, type ShapeDef } from './dotMatrixKeyframes';

const GAP = 13.5;
const DOT_RADIUS = 1;
const LEVELS = 4;
const MOTION_RATE = 1;
const VIEW_INSET = 0.08;
const FRAME_MS = 1000 / 30;

const AMBIENT = 0.105;
const GAIN_LIGHT = 0.32;
const GAIN_DARK = 0.44;

function prefersReducedMotion(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return false;
  }
  return window.matchMedia('(prefers-reduced-motion: reduce)').matches;
}

function normToPx(nx: number, ny: number, w: number, h: number): [number, number] {
  const span = 1 - 2 * VIEW_INSET;
  return [(VIEW_INSET + nx * span) * w, (VIEW_INSET + ny * span) * h];
}

function sampleTrack(track: KeyframeTrack, frame: number, comp = 0): number {
  if (track.static !== undefined) {
    const v = track.static;
    return typeof v === 'number' ? v : (v[comp] ?? 0);
  }
  const frames = track.frames;
  if (!frames?.length) return 0;
  let i = 0;
  while (i < frames.length - 1 && (frames[i + 1]?.t ?? Infinity) <= frame) i += 1;
  const a = frames[i];
  const b = frames[Math.min(i + 1, frames.length - 1)];
  if (!a || !b) return 0;
  if (a.t === b.t) {
    const v = a.v;
    return typeof v === 'number' ? v : (v[comp] ?? 0);
  }
  const t = (frame - a.t) / (b.t - a.t);
  const na = typeof a.v === 'number' ? a.v : (a.v[comp] ?? 0);
  const nb = typeof b.v === 'number' ? b.v : (b.v[comp] ?? 0);
  return na + (nb - na) * t;
}

function createLayer(width: number, height: number): HTMLCanvasElement {
  const layer = document.createElement('canvas');
  layer.width = width;
  layer.height = height;
  return layer;
}

function drawStar(fieldCtx: CanvasRenderingContext2D, r: number, points = 8): void {
  const inner = r * 0.42;
  fieldCtx.beginPath();
  for (let i = 0; i < points * 2; i += 1) {
    const rad = (i * Math.PI) / points - Math.PI / 2;
    const dist = i % 2 === 0 ? r : inner;
    const x = Math.cos(rad) * dist;
    const y = Math.sin(rad) * dist;
    if (i === 0) fieldCtx.moveTo(x, y);
    else fieldCtx.lineTo(x, y);
  }
  fieldCtx.closePath();
}

function drawTri(fieldCtx: CanvasRenderingContext2D, r: number): void {
  fieldCtx.beginPath();
  fieldCtx.moveTo(0, -r);
  fieldCtx.lineTo(r * 0.92, r * 0.78);
  fieldCtx.lineTo(-r * 0.92, r * 0.78);
  fieldCtx.closePath();
}

function shapeFillGradient(
  fieldCtx: CanvasRenderingContext2D,
  s: ShapeDef,
  alpha: number,
  unit: number,
  dotColor: string,
): CanvasGradient {
  const r = s.radius * s.scale * unit;
  const dx = Math.cos(s.gradAngle) * r;
  const dy = Math.sin(s.gradAngle) * r;
  const hiPct = Math.round(Math.min(1, alpha) * 1000) / 10;
  const loPct = Math.round(Math.min(1, alpha * 0.4) * 1000) / 10;
  const grad = fieldCtx.createLinearGradient(-dx, -dy, dx, dy);
  grad.addColorStop(0, `color-mix(in srgb, ${dotColor} ${hiPct}%, transparent)`);
  grad.addColorStop(1, `color-mix(in srgb, ${dotColor} ${loPct}%, transparent)`);
  return grad;
}

function drawShape(
  fieldCtx: CanvasRenderingContext2D,
  s: ShapeDef,
  frame: number,
  cols: number,
  rows: number,
  isDark: boolean,
  dotColor: string,
): void {
  const unit = Math.min(cols, rows);
  const nx = sampleTrack(s.pos, frame, 0);
  const ny = sampleTrack(s.pos, frame, 1);
  const rotDeg = sampleTrack(s.rot, frame, 0) + s.localRot;
  const [cx, cy] = normToPx(nx, ny, cols, rows);
  const r = s.radius * s.scale * unit;
  const alpha = isDark ? Math.max(s.opacity, 0.88) : 1;

  fieldCtx.save();
  fieldCtx.translate(cx, cy);
  fieldCtx.rotate(rotDeg * (Math.PI / 180));
  const grad = shapeFillGradient(fieldCtx, s, alpha, unit, dotColor);
  fieldCtx.fillStyle = grad;
  fieldCtx.strokeStyle = grad;

  switch (s.kind) {
    case 'circle':
    case 'circle2':
      fieldCtx.beginPath();
      fieldCtx.arc(0, 0, r, 0, Math.PI * 2);
      fieldCtx.fill();
      break;
    case 'ring': {
      const sw = (s.strokeW ?? s.radius * 0.28) * unit;
      fieldCtx.lineWidth = sw;
      fieldCtx.beginPath();
      fieldCtx.arc(0, 0, r, 0, Math.PI * 2);
      fieldCtx.stroke();
      break;
    }
    case 'rect': {
      const w = r * (s.aspect ?? 1.5);
      fieldCtx.fillRect(-w / 2, -r / 2, w, r);
      break;
    }
    case 'star':
      drawStar(fieldCtx, r);
      fieldCtx.fill();
      break;
    case 'tri':
      drawTri(fieldCtx, r);
      fieldCtx.fill();
      break;
  }
  fieldCtx.restore();
}

export interface DotMatrixBgProps {
  readonly className?: string;
}

/**
 * Monochrome animated dot-matrix backdrop matching the Memoh 1.5 auth screen.
 * Pauses automatically when the tab is hidden or reduced-motion is requested.
 */
export function DotMatrixBg({ className }: DotMatrixBgProps) {
  const ambientRef = useRef<HTMLCanvasElement>(null);
  const canvasRef = useRef<HTMLCanvasElement>(null);

  useEffect(() => {
    const el = canvasRef.current;
    const ambientLayer = ambientRef.current;
    if (!el || !ambientLayer) return undefined;
    let ctx: CanvasRenderingContext2D | null = null;
    try {
      ctx = el.getContext('2d');
    } catch {
      return undefined;
    }
    if (!ctx) return undefined;

    let raf = 0;
    let field: HTMLCanvasElement | null = null;
    let fieldCtx: CanvasRenderingContext2D | null = null;
    let dotLayer: HTMLCanvasElement | null = null;
    let mask: HTMLCanvasElement | null = null;
    let maskCtx: CanvasRenderingContext2D | null = null;
    let maskImage: ImageData | null = null;

    let cols = 0;
    let rows = 0;
    let viewW = 0;
    let viewH = 0;
    let dpr = 1;
    let dotColor = 'currentColor';
    let isDark = false;
    let lastNow = 0;
    let lastFrameAt = 0;
    let animTime = 0;
    let reduceMotion = prefersReducedMotion();
    let pageVisible = !document.hidden;

    function readColor() {
      if (!el) return;
      const inkToken = getComputedStyle(document.documentElement).getPropertyValue('--ink').trim();
      dotColor = getComputedStyle(el).color || inkToken || 'CanvasText';
      isDark = document.documentElement.classList.contains('dark');
    }

    function rebuildDotLayers() {
      if (!ambientLayer) return;
      const width = Math.max(1, Math.round(viewW * dpr));
      const height = Math.max(1, Math.round(viewH * dpr));
      dotLayer = createLayer(width, height);
      ambientLayer.width = width;
      ambientLayer.height = height;

      const dotCtx = dotLayer.getContext('2d');
      const ambientCtx = ambientLayer.getContext('2d');
      if (!dotCtx || !ambientCtx) return;

      dotCtx.setTransform(dpr, 0, 0, dpr, 0, 0);
      dotCtx.fillStyle = dotColor;
      dotCtx.beginPath();
      const twoPi = Math.PI * 2;
      for (let y = 0; y < rows; y += 1) {
        const py = y * GAP;
        for (let x = 0; x < cols; x += 1) {
          const px = x * GAP;
          dotCtx.moveTo(px + DOT_RADIUS, py);
          dotCtx.arc(px, py, DOT_RADIUS, 0, twoPi);
        }
      }
      dotCtx.fill();

      ambientCtx.setTransform(1, 0, 0, 1, 0, 0);
      ambientCtx.globalAlpha = AMBIENT;
      ambientCtx.drawImage(dotLayer, 0, 0);
      ambientCtx.globalAlpha = 1;
    }

    function resize() {
      if (!el) return;
      const rect = el.getBoundingClientRect();
      viewW = Math.max(1, rect.width);
      viewH = Math.max(1, rect.height);
      dpr = Math.min(window.devicePixelRatio || 1, 2);
      el.width = Math.max(1, Math.round(viewW * dpr));
      el.height = Math.max(1, Math.round(viewH * dpr));

      cols = Math.max(1, Math.ceil(viewW / GAP) + 1);
      rows = Math.max(1, Math.ceil(viewH / GAP) + 1);

      if (!field) field = document.createElement('canvas');
      field.width = cols;
      field.height = rows;
      fieldCtx = field.getContext('2d', { willReadFrequently: true });

      readColor();
      mask = createLayer(cols, rows);
      maskCtx = mask.getContext('2d');
      maskImage = maskCtx?.createImageData(cols, rows) ?? null;
      rebuildDotLayers();
    }

    function scheduleFrame() {
      cancelAnimationFrame(raf);
      if (!pageVisible || reduceMotion) return;
      raf = requestAnimationFrame(render);
    }

    function render(now: number) {
      if (!ctx || !fieldCtx || !field || !el || !dotLayer || !mask || !maskCtx || !maskImage) {
        return;
      }
      if (!reduceMotion && now - lastFrameAt < FRAME_MS) {
        scheduleFrame();
        return;
      }
      lastFrameAt = now;
      if (!lastNow) lastNow = now;
      const dt = Math.min(0.05, (now - lastNow) / 1000);
      lastNow = now;
      if (!reduceMotion) animTime = (animTime + dt * MOTION_RATE) % STAGE_DUR;
      const frame = (animTime * STAGE_FR) % STAGE_OP;

      fieldCtx.clearRect(0, 0, cols, rows);
      const theme = isDark ? THEMES.dark : THEMES.light;
      for (const shape of theme.shapes) {
        drawShape(fieldCtx, shape, frame, cols, rows, isDark, dotColor);
      }

      const fieldData = fieldCtx.getImageData(0, 0, cols, rows).data;
      const maskData = maskImage.data;
      const gain = isDark ? GAIN_DARK : GAIN_LIGHT;
      for (let pixel = 0; pixel < cols * rows; pixel += 1) {
        const offset = pixel * 4;
        const raw = (fieldData[offset + 3] ?? 0) / 255;
        const level = raw <= 0.04 ? 0 : Math.min(LEVELS, Math.round(raw * LEVELS));
        maskData[offset + 3] = Math.round((level / LEVELS) * gain * 255);
      }
      maskCtx.putImageData(maskImage, 0, 0);

      ctx.setTransform(1, 0, 0, 1, 0, 0);
      ctx.globalCompositeOperation = 'source-over';
      ctx.clearRect(0, 0, el.width, el.height);
      ctx.drawImage(dotLayer, 0, 0);
      ctx.globalCompositeOperation = 'destination-in';
      ctx.imageSmoothingEnabled = false;
      ctx.drawImage(mask, 0, 0, cols, rows, (-GAP * dpr) / 2, (-GAP * dpr) / 2, cols * GAP * dpr, rows * GAP * dpr);
      ctx.globalCompositeOperation = 'source-over';
      scheduleFrame();
    }

    function renderOnce() {
      cancelAnimationFrame(raf);
      raf = requestAnimationFrame(render);
    }

    const handleVisibilityChange = () => {
      pageVisible = !document.hidden;
      lastNow = 0;
      lastFrameAt = 0;
      if (!pageVisible) {
        cancelAnimationFrame(raf);
      } else if (!reduceMotion) {
        scheduleFrame();
      }
    };

    const motionQuery =
      typeof window.matchMedia === 'function' ? window.matchMedia('(prefers-reduced-motion: reduce)') : null;
    const handleMotionChange = () => {
      reduceMotion = Boolean(motionQuery?.matches);
      lastNow = 0;
      lastFrameAt = 0;
      if (reduceMotion) renderOnce();
      else scheduleFrame();
    };

    resize();
    const resizeObserver =
      typeof ResizeObserver !== 'undefined'
        ? new ResizeObserver(() => {
            resize();
            if (reduceMotion) renderOnce();
          })
        : null;
    resizeObserver?.observe(el);

    const themeObserver = new MutationObserver(() => {
      readColor();
      rebuildDotLayers();
      if (reduceMotion) renderOnce();
    });
    themeObserver.observe(document.documentElement, {
      attributes: true,
      attributeFilter: ['class'],
    });

    document.addEventListener('visibilitychange', handleVisibilityChange);
    motionQuery?.addEventListener('change', handleMotionChange);
    raf = requestAnimationFrame(render);

    return () => {
      cancelAnimationFrame(raf);
      resizeObserver?.disconnect();
      themeObserver.disconnect();
      document.removeEventListener('visibilitychange', handleVisibilityChange);
      motionQuery?.removeEventListener('change', handleMotionChange);
    };
  }, []);

  return (
    <div className={cn('pointer-events-none size-full text-ink', className)} aria-hidden="true">
      <canvas ref={ambientRef} className="absolute inset-0 size-full" />
      <canvas ref={canvasRef} className="absolute inset-0 size-full" />
    </div>
  );
}
