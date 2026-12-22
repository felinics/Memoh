import {
  Avatar,
  Button,
  Dialog,
  DialogBody,
  DialogFooter,
  FieldError,
  IconButton,
  Slider,
  cn,
  type AvatarProps,
} from '@memoh/ui';
import { Pencil, Upload, ZoomIn, ZoomOut } from 'lucide-react';
import {
  useEffect,
  useId,
  useRef,
  useState,
  type ChangeEvent,
  type DragEvent,
  type KeyboardEvent,
  type PointerEvent,
} from 'react';
import { useMessages } from '#shared/i18n';
import {
  AVATAR_ALLOWED_TYPES,
  AVATAR_MAX_INPUT_BYTES,
  AvatarAbortedError,
  AvatarInvalidImageError,
  AvatarReadError,
  decodeAvatarImage,
  exportCroppedAvatarPng,
  normalizeDeclaredAvatarType,
  sniffAvatarFile,
  type DecodedAvatarSource,
} from './avatarCanvas';
import {
  AVATAR_KEYBOARD_PAN_FINE_PX,
  AVATAR_KEYBOARD_PAN_PX,
  AVATAR_KEYBOARD_ZOOM_STEP,
  AVATAR_MAX_ZOOM,
  AVATAR_MIN_ZOOM,
  AVATAR_ZOOM_STEP,
  clampOffset,
  clampZoom,
  computeCoverSize,
  computeSourceCropRect,
  zoomAroundPoint,
  type CropOffset,
} from './avatarCropMath';

export { AVATAR_ALLOWED_TYPES, AVATAR_MAX_INPUT_BYTES };
export const AVATAR_MAX_BYTES = AVATAR_MAX_INPUT_BYTES;

const AVATAR_ACCEPT = AVATAR_ALLOWED_TYPES.join(',');
const DEFAULT_STAGE_SIZE = 280;
const WHEEL_ZOOM_SENSITIVITY = 0.0025;

export interface AvatarUploadPayload {
  readonly imageData: Uint8Array;
  readonly contentType: string;
}

export interface AvatarEditorProps {
  readonly src?: string | null;
  readonly name?: string | null;
  readonly size?: AvatarProps['size'];
  readonly shape?: AvatarProps['shape'];
  readonly editable?: boolean;
  readonly disabled?: boolean;
  readonly uploading?: boolean;
  readonly deleting?: boolean;
  readonly dialogTitle?: string;
  readonly triggerLabel?: string;
  readonly onUpload: (payload: AvatarUploadPayload) => Promise<unknown> | void;
  readonly onDelete?: () => Promise<unknown> | void;
  readonly className?: string;
}

type InteractiveAvatarEditorProps = Omit<AvatarEditorProps, 'editable' | 'disabled'> & {
  readonly savedSrc: string | null;
};

interface PointerPoint {
  readonly x: number;
  readonly y: number;
}

function hasDraggedFiles(dataTransfer: DataTransfer | null | undefined): boolean {
  if (!dataTransfer) return false;
  if (dataTransfer.files && dataTransfer.files.length > 0) {
    return true;
  }
  return Array.from(dataTransfer.types ?? []).includes('Files');
}

function getTriggerRadiusClass(size: AvatarProps['size'], shape: AvatarProps['shape']): string {
  if (shape !== 'square') return 'rounded-full';
  if (size === 'xs') return 'rounded-[4px]';
  if (size === 'sm') return 'rounded-md';
  return 'rounded-xl';
}

function pointerDistance(a: PointerPoint, b: PointerPoint): number {
  return Math.hypot(b.x - a.x, b.y - a.y);
}

function pointerMidpoint(a: PointerPoint, b: PointerPoint): PointerPoint {
  return { x: (a.x + b.x) / 2, y: (a.y + b.y) / 2 };
}

function InteractiveAvatarEditor({
  savedSrc,
  name,
  size = 'lg',
  shape = 'circle',
  uploading = false,
  deleting = false,
  dialogTitle,
  triggerLabel,
  onUpload,
  onDelete,
  className,
}: InteractiveAvatarEditorProps) {
  const m = useMessages();
  const errorId = useId();
  const formatHintId = useId();
  const cropHintId = useId();

  const fileInputRef = useRef<HTMLInputElement>(null);
  const stageRef = useRef<HTMLButtonElement>(null);
  const decodedRef = useRef<DecodedAvatarSource | null>(null);
  const mountedRef = useRef(true);
  const abortControllerRef = useRef<AbortController | null>(null);
  const inFlightRef = useRef(false);
  const activePointersRef = useRef<Map<number, PointerPoint>>(new Map());
  const pinchDistanceRef = useRef<number | null>(null);
  const zoomRef = useRef(AVATAR_MIN_ZOOM);

  const [open, setOpen] = useState(false);
  const [decoded, setDecoded] = useState<DecodedAvatarSource | null>(null);
  const [zoom, setZoom] = useState(AVATAR_MIN_ZOOM);
  const [offset, setOffset] = useState<CropOffset>({ x: 0, y: 0 });
  const [stageSize, setStageSize] = useState(DEFAULT_STAGE_SIZE);
  const [validationError, setValidationError] = useState<string | null>(null);
  const [draggingFile, setDraggingFile] = useState(false);
  const [decoding, setDecoding] = useState(false);
  const [pendingAction, setPendingAction] = useState<'upload' | 'delete' | null>(null);

  const isUploading = uploading || pendingAction === 'upload';
  const isDeleting = deleting || pendingAction === 'delete';
  const busy = isUploading || isDeleting || decoding;
  const showRemove = Boolean(savedSrc && onDelete);

  function abortPendingWork() {
    if (abortControllerRef.current) {
      abortControllerRef.current.abort();
      abortControllerRef.current = null;
    }
  }

  function releaseDecoded() {
    if (decodedRef.current) {
      decodedRef.current.close();
      decodedRef.current = null;
    }
  }

  function clearSelection() {
    abortPendingWork();
    releaseDecoded();
    activePointersRef.current.clear();
    pinchDistanceRef.current = null;
    setDecoded(null);
    zoomRef.current = AVATAR_MIN_ZOOM;
    setZoom(AVATAR_MIN_ZOOM);
    setOffset({ x: 0, y: 0 });
    setValidationError(null);
    setDraggingFile(false);
    setDecoding(false);
  }

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (abortControllerRef.current) {
        abortControllerRef.current.abort();
        abortControllerRef.current = null;
      }
      if (decodedRef.current) {
        decodedRef.current.close();
        decodedRef.current = null;
      }
    };
  }, []);

  useEffect(() => {
    if (!decoded) return undefined;
    const node = stageRef.current;
    if (!node) return undefined;
    const updateMeasuredSize = () => {
      const measured = node.getBoundingClientRect().width;
      if (measured > 0) {
        setStageSize(measured);
      }
    };
    updateMeasuredSize();
    if (typeof ResizeObserver === 'undefined') return undefined;
    const observer = new ResizeObserver(updateMeasuredSize);
    observer.observe(node);
    return () => observer.disconnect();
  }, [decoded]);

  useEffect(() => {
    if (!decoded) return undefined;
    const node = stageRef.current;
    if (!node) return undefined;
    const onWheel = (event: globalThis.WheelEvent) => {
      if (busy) return;
      event.preventDefault();
      const rect = node.getBoundingClientRect();
      const focal: CropOffset = {
        x: event.clientX - (rect.left + rect.width / 2),
        y: event.clientY - (rect.top + rect.height / 2),
      };
      const prevZoom = zoomRef.current;
      const clampedNext = clampZoom(prevZoom - event.deltaY * WHEEL_ZOOM_SENSITIVITY);
      const currentStage = rect.width > 0 ? rect.width : stageSize;
      zoomRef.current = clampedNext;
      setOffset((prevOffset) =>
        zoomAroundPoint(prevOffset, prevZoom, clampedNext, focal, decoded.width, decoded.height, currentStage),
      );
      setZoom(clampedNext);
    };
    node.addEventListener('wheel', onWheel, { passive: false });
    return () => node.removeEventListener('wheel', onWheel);
  }, [busy, decoded, stageSize]);

  function getMeasuredStageSize(): number {
    const measured = stageRef.current?.getBoundingClientRect().width ?? 0;
    return measured > 0 ? measured : stageSize;
  }

  async function selectFile(file: File | null | undefined) {
    if (!file || isUploading || isDeleting || inFlightRef.current) return;

    if (file.size <= 0) {
      clearSelection();
      setValidationError(m.avatar_emptyFileError());
      return;
    }

    if (file.size > AVATAR_MAX_INPUT_BYTES) {
      clearSelection();
      setValidationError(m.avatar_fileTooLargeError());
      return;
    }

    if (file.type.trim() !== '' && !normalizeDeclaredAvatarType(file.type)) {
      clearSelection();
      setValidationError(m.avatar_invalidTypeError());
      return;
    }

    abortPendingWork();
    const controller = new AbortController();
    abortControllerRef.current = controller;
    setValidationError(null);
    setDecoding(true);

    try {
      const sniffedType = await sniffAvatarFile(file, controller.signal);
      const nextDecoded = await decodeAvatarImage(file, controller.signal, sniffedType);
      if (controller.signal.aborted || !mountedRef.current) {
        nextDecoded.close();
        return;
      }
      releaseDecoded();
      decodedRef.current = nextDecoded;
      activePointersRef.current.clear();
      pinchDistanceRef.current = null;
      setDecoded(nextDecoded);
      zoomRef.current = AVATAR_MIN_ZOOM;
      setZoom(AVATAR_MIN_ZOOM);
      setOffset({ x: 0, y: 0 });
      setValidationError(null);
    } catch (err) {
      if (err instanceof AvatarAbortedError || controller.signal.aborted || !mountedRef.current) {
        return;
      }
      clearSelection();
      if (err instanceof AvatarReadError) {
        setValidationError(m.avatar_readFileError());
      } else if (err instanceof AvatarInvalidImageError) {
        setValidationError(m.avatar_invalidTypeError());
      } else {
        setValidationError(m.avatar_invalidTypeError());
      }
    } finally {
      if (abortControllerRef.current === controller) {
        abortControllerRef.current = null;
      }
      if (mountedRef.current) {
        setDecoding(false);
      }
    }
  }

  function handleInputChange(event: ChangeEvent<HTMLInputElement>) {
    const file = event.currentTarget.files?.[0];
    event.currentTarget.value = '';
    void selectFile(file);
  }

  function handleDragEnter(event: DragEvent<HTMLElement>) {
    if (!hasDraggedFiles(event.dataTransfer)) return;
    event.preventDefault();
    if (!busy && !inFlightRef.current) {
      setDraggingFile(true);
    }
  }

  function handleDragOver(event: DragEvent<HTMLElement>) {
    if (!hasDraggedFiles(event.dataTransfer)) return;
    event.preventDefault();
    if (!busy && !inFlightRef.current && !draggingFile) {
      setDraggingFile(true);
    }
  }

  function handleDragLeave(event: DragEvent<HTMLElement>) {
    const nextTarget = event.relatedTarget;
    if (!(nextTarget instanceof Node) || !event.currentTarget.contains(nextTarget)) {
      setDraggingFile(false);
    }
  }

  function handleDrop(event: DragEvent<HTMLElement>) {
    event.preventDefault();
    setDraggingFile(false);
    if (busy || inFlightRef.current) return;
    const droppedFile = event.dataTransfer?.files?.[0];
    if (!droppedFile) return;
    void selectFile(droppedFile);
  }

  function applyZoom(nextZoomValue: number, focalOffsetFromCenter: CropOffset = { x: 0, y: 0 }) {
    if (!decoded) return;
    const prevZoom = zoomRef.current;
    const clampedNext = clampZoom(nextZoomValue);
    const currentStage = getMeasuredStageSize();
    zoomRef.current = clampedNext;
    setOffset((prevOffset) =>
      zoomAroundPoint(
        prevOffset,
        prevZoom,
        clampedNext,
        focalOffsetFromCenter,
        decoded.width,
        decoded.height,
        currentStage,
      ),
    );
    setZoom(clampedNext);
  }

  function applyPanDelta(dx: number, dy: number) {
    if (!decoded) return;
    const currentStage = getMeasuredStageSize();
    const activeZoom = zoomRef.current;
    setOffset((prev) =>
      clampOffset({ x: prev.x + dx, y: prev.y + dy }, decoded.width, decoded.height, currentStage, activeZoom),
    );
  }

  function handleStagePointerDown(event: PointerEvent<HTMLButtonElement>) {
    if (busy || !decoded) return;
    if (event.pointerType === 'mouse' && event.button !== 0) return;
    event.currentTarget.focus?.({ preventScroll: true });
    event.currentTarget.setPointerCapture?.(event.pointerId);
    activePointersRef.current.set(event.pointerId, { x: event.clientX, y: event.clientY });
    if (activePointersRef.current.size === 2) {
      const [first, second] = Array.from(activePointersRef.current.values());
      if (first && second) {
        pinchDistanceRef.current = pointerDistance(first, second);
      }
    }
  }

  function handleStagePointerMove(event: PointerEvent<HTMLButtonElement>) {
    if (busy || !decoded) return;
    const prevPoint = activePointersRef.current.get(event.pointerId);
    if (!prevPoint) return;

    const nextPoint: PointerPoint = { x: event.clientX, y: event.clientY };

    if (activePointersRef.current.size === 1) {
      activePointersRef.current.set(event.pointerId, nextPoint);
      applyPanDelta(nextPoint.x - prevPoint.x, nextPoint.y - prevPoint.y);
      return;
    }

    if (activePointersRef.current.size === 2) {
      const prevPointers = Array.from(activePointersRef.current.values());
      activePointersRef.current.set(event.pointerId, nextPoint);
      const nextPointers = Array.from(activePointersRef.current.values());
      const [p1, p2] = prevPointers;
      const [n1, n2] = nextPointers;
      if (!p1 || !p2 || !n1 || !n2) return;

      const prevDist = pinchDistanceRef.current ?? pointerDistance(p1, p2);
      const nextDist = pointerDistance(n1, n2);
      pinchDistanceRef.current = nextDist;

      const prevMid = pointerMidpoint(p1, p2);
      const nextMid = pointerMidpoint(n1, n2);
      const currentStage = getMeasuredStageSize();
      const rect = stageRef.current?.getBoundingClientRect();
      const focal: CropOffset = rect
        ? { x: nextMid.x - (rect.left + rect.width / 2), y: nextMid.y - (rect.top + rect.height / 2) }
        : { x: 0, y: 0 };

      const prevZoom = zoomRef.current;
      const nextZoomValue = prevDist > 0 ? clampZoom(prevZoom * (nextDist / prevDist)) : prevZoom;
      zoomRef.current = nextZoomValue;
      setOffset((prevOffset) => {
        const panned = { x: prevOffset.x + (nextMid.x - prevMid.x), y: prevOffset.y + (nextMid.y - prevMid.y) };
        return zoomAroundPoint(panned, prevZoom, nextZoomValue, focal, decoded.width, decoded.height, currentStage);
      });
      setZoom(nextZoomValue);
    }
  }

  function handleStagePointerUp(event: PointerEvent<HTMLButtonElement>) {
    activePointersRef.current.delete(event.pointerId);
    if (activePointersRef.current.size < 2) {
      pinchDistanceRef.current = null;
    }
  }

  function handleStageKeyDown(event: KeyboardEvent<HTMLButtonElement>) {
    if (busy || !decoded) return;
    const step = event.shiftKey ? AVATAR_KEYBOARD_PAN_FINE_PX : AVATAR_KEYBOARD_PAN_PX;
    switch (event.key) {
      case 'ArrowLeft':
        event.preventDefault();
        applyPanDelta(-step, 0);
        break;
      case 'ArrowRight':
        event.preventDefault();
        applyPanDelta(step, 0);
        break;
      case 'ArrowUp':
        event.preventDefault();
        applyPanDelta(0, -step);
        break;
      case 'ArrowDown':
        event.preventDefault();
        applyPanDelta(0, step);
        break;
      case '+':
      case '=':
        event.preventDefault();
        applyZoom(zoomRef.current + AVATAR_KEYBOARD_ZOOM_STEP);
        break;
      case '-':
      case '_':
        event.preventDefault();
        applyZoom(zoomRef.current - AVATAR_KEYBOARD_ZOOM_STEP);
        break;
      case '0':
        event.preventDefault();
        zoomRef.current = AVATAR_MIN_ZOOM;
        setZoom(AVATAR_MIN_ZOOM);
        setOffset({ x: 0, y: 0 });
        break;
      default:
        break;
    }
  }

  function handleOpenChange(next: boolean) {
    if (!next && (isUploading || isDeleting || inFlightRef.current)) return;
    if (!next) {
      clearSelection();
    }
    setOpen(next);
  }

  async function handleSave() {
    const activeDecoded = decodedRef.current;
    if (!activeDecoded || busy || inFlightRef.current) return;
    inFlightRef.current = true;
    abortPendingWork();
    const controller = new AbortController();
    abortControllerRef.current = controller;
    setValidationError(null);
    setPendingAction('upload');

    const currentStage = getMeasuredStageSize();
    const cropRect = computeSourceCropRect(activeDecoded.width, activeDecoded.height, currentStage, zoom, offset);

    let imageData: Uint8Array;
    try {
      imageData = await exportCroppedAvatarPng(activeDecoded, cropRect, controller.signal);
    } catch (err) {
      if (abortControllerRef.current === controller) {
        abortControllerRef.current = null;
      }
      inFlightRef.current = false;
      if (!mountedRef.current || err instanceof AvatarAbortedError || controller.signal.aborted) {
        return;
      }
      setPendingAction(null);
      if (err instanceof AvatarInvalidImageError) {
        clearSelection();
        setValidationError(m.avatar_invalidTypeError());
      } else {
        setValidationError(m.avatar_readFileError());
      }
      return;
    }

    if (controller.signal.aborted || !mountedRef.current) {
      if (abortControllerRef.current === controller) {
        abortControllerRef.current = null;
      }
      inFlightRef.current = false;
      return;
    }

    try {
      await onUpload({
        imageData,
        contentType: 'image/png',
      });
      if (!mountedRef.current) return;
      clearSelection();
      setOpen(false);
    } catch {
      // Keep the dialog open so the caller's error feedback is visible and the user can retry or choose another image.
    } finally {
      if (abortControllerRef.current === controller) {
        abortControllerRef.current = null;
      }
      inFlightRef.current = false;
      if (mountedRef.current) {
        setPendingAction(null);
      }
    }
  }

  async function handleDelete() {
    if (!onDelete || !savedSrc || busy || inFlightRef.current) return;
    inFlightRef.current = true;
    setValidationError(null);
    setPendingAction('delete');
    try {
      await onDelete();
      if (!mountedRef.current) return;
      clearSelection();
      setOpen(false);
    } catch {
      // Keep the dialog open on delete failure so the user can retry or cancel.
    } finally {
      inFlightRef.current = false;
      if (mountedRef.current) {
        setPendingAction(null);
      }
    }
  }

  const effectiveTitle = dialogTitle ?? m.avatar_change();
  const effectiveTriggerLabel = triggerLabel ?? effectiveTitle;
  const shapeRadiusClass = getTriggerRadiusClass(size, shape);
  const editIconSize = size === 'xs' || size === 'sm' ? 12 : 14;
  const cropBaseSize = decoded ? computeCoverSize(decoded.width, decoded.height, stageSize) : null;
  const cutoutRadiusClass = shape === 'square' ? 'rounded-2xl' : 'rounded-full';

  return (
    <>
      <button
        type="button"
        aria-label={effectiveTriggerLabel}
        data-shape={shape ?? 'circle'}
        onClick={() => setOpen(true)}
        className={cn(
          'group relative inline-flex shrink-0 cursor-pointer outline-none focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-offset-2 focus-visible:ring-offset-page',
          shapeRadiusClass,
          className,
        )}
      >
        <span className={cn('relative inline-flex overflow-hidden', shapeRadiusClass)}>
          <Avatar size={size} shape={shape} src={savedSrc} name={name} alt="" />
          <span
            aria-hidden="true"
            className="pointer-events-none absolute inset-0 flex items-center justify-center bg-[color:color-mix(in_srgb,var(--black-base)_48%,transparent)] opacity-0 transition-opacity duration-150 motion-reduce:transition-none group-hover:opacity-100 group-focus-visible:opacity-100"
          >
            <Pencil size={editIconSize} strokeWidth={1.75} className="text-scrim-ink" />
          </span>
        </span>
        <span
          aria-hidden="true"
          className="pointer-events-none absolute -right-0.5 -bottom-0.5 hidden size-4.5 items-center justify-center rounded-full border border-line-strong bg-raised text-ink [@media(hover:none)]:flex"
        >
          <Pencil size={10} strokeWidth={2} />
        </span>
      </button>

      <Dialog
        open={open}
        onOpenChange={handleOpenChange}
        size="sm"
        title={<span data-sentry-unmask="">{effectiveTitle}</span>}
        mobilePresentation="sheet"
        closeLabel={m.common_close()}
        loading={isUploading || isDeleting}
      >
        <DialogBody className="flex flex-col items-center gap-4">
          <input
            ref={fileInputRef}
            type="file"
            data-slot="avatar-file-input"
            tabIndex={-1}
            accept={AVATAR_ACCEPT}
            disabled={busy}
            onChange={handleInputChange}
            className="hidden"
          />

          {decoded && cropBaseSize ? (
            <div className="flex w-full flex-col items-center gap-3">
              <button
                ref={stageRef}
                type="button"
                disabled={busy}
                data-slot="avatar-crop-stage"
                data-shape={shape ?? 'circle'}
                data-dragging-file={draggingFile ? 'true' : undefined}
                aria-label={m.avatar_cropStageLabel()}
                aria-describedby={cropHintId}
                onPointerDown={handleStagePointerDown}
                onPointerMove={handleStagePointerMove}
                onPointerUp={handleStagePointerUp}
                onPointerCancel={handleStagePointerUp}
                onKeyDown={handleStageKeyDown}
                onDragEnter={handleDragEnter}
                onDragOver={handleDragOver}
                onDragLeave={handleDragLeave}
                onDrop={handleDrop}
                className={cn(
                  'relative block aspect-square w-full max-w-[280px] touch-none overflow-hidden rounded-inset border-0 bg-inset p-0 select-none outline-none cursor-grab active:cursor-grabbing focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-offset-2 focus-visible:ring-offset-page',
                  draggingFile && 'ring-2 ring-accent',
                  busy && 'pointer-events-none opacity-65',
                )}
              >
                <img
                  src={decoded.previewUrl}
                  alt=""
                  draggable={false}
                  onError={() => {
                    clearSelection();
                    setValidationError(m.avatar_invalidTypeError());
                  }}
                  style={{
                    width: `${cropBaseSize.width}px`,
                    height: `${cropBaseSize.height}px`,
                    transform: `translate(-50%, -50%) translate3d(${offset.x}px, ${offset.y}px, 0) scale(${zoom})`,
                  }}
                  className="pointer-events-none absolute top-1/2 left-1/2 max-w-none origin-center select-none"
                />
                <span
                  aria-hidden="true"
                  data-slot="avatar-crop-mask"
                  className="pointer-events-none absolute inset-0 flex items-center justify-center"
                >
                  <span
                    className={cn(
                      'block size-full shadow-[0_0_0_9999px_color-mix(in_srgb,var(--black-base)_48%,transparent)] ring-1 ring-inset ring-white/75',
                      cutoutRadiusClass,
                    )}
                  />
                </span>
              </button>

              <div className="flex w-full max-w-[280px] items-center gap-2">
                <IconButton
                  size="sm"
                  quiet
                  label={m.avatar_zoomOut()}
                  disabled={busy || zoom <= AVATAR_MIN_ZOOM}
                  onClick={() => applyZoom(zoom - AVATAR_KEYBOARD_ZOOM_STEP)}
                >
                  <ZoomOut size={15} strokeWidth={1.75} aria-hidden="true" />
                </IconButton>
                <Slider
                  value={zoom}
                  min={AVATAR_MIN_ZOOM}
                  max={AVATAR_MAX_ZOOM}
                  step={AVATAR_ZOOM_STEP}
                  disabled={busy}
                  aria-label={m.avatar_zoomLabel()}
                  aria-valuetext={`${Math.round(zoom * 100)}%`}
                  onValueChange={(nextValue) => applyZoom(nextValue)}
                  className="flex-1"
                />
                <IconButton
                  size="sm"
                  quiet
                  label={m.avatar_zoomIn()}
                  disabled={busy || zoom >= AVATAR_MAX_ZOOM}
                  onClick={() => applyZoom(zoom + AVATAR_KEYBOARD_ZOOM_STEP)}
                >
                  <ZoomIn size={15} strokeWidth={1.75} aria-hidden="true" />
                </IconButton>
              </div>

              <p id={cropHintId} data-sentry-unmask="" className="text-center text-[12px] text-ink-3">
                {m.avatar_cropHint()}
              </p>
            </div>
          ) : (
            <>
              <Avatar size="xl" shape={shape} src={savedSrc} name={name} className="size-20 text-[22px]" />

              <div
                data-slot="avatar-dropzone"
                data-dragging={draggingFile ? 'true' : undefined}
                data-invalid={validationError ? 'true' : undefined}
                onDragEnter={handleDragEnter}
                onDragOver={handleDragOver}
                onDragLeave={handleDragLeave}
                onDrop={handleDrop}
                className={cn(
                  'flex w-full flex-col items-center gap-2.5 rounded-inset border border-dashed px-4 py-5 text-center transition-colors motion-reduce:transition-none',
                  draggingFile
                    ? 'border-accent bg-selected'
                    : validationError
                      ? 'border-danger bg-inset/60'
                      : 'border-line-strong bg-inset/60',
                  busy && 'pointer-events-none opacity-60',
                )}
              >
                <span className="flex size-9 items-center justify-center rounded-full bg-raised text-ink-2">
                  <Upload size={16} strokeWidth={1.75} aria-hidden="true" />
                </span>
                <div className="space-y-0.5">
                  <p data-sentry-unmask="" className="text-[13.5px] font-medium text-ink">
                    {m.avatar_dropHint()}
                  </p>
                  <p id={formatHintId} data-sentry-unmask="" className="text-[12px] text-ink-3">
                    {m.avatar_formatHint()}
                  </p>
                </div>
                <Button
                  variant="secondary"
                  size="sm"
                  data-sentry-unmask=""
                  loading={decoding}
                  disabled={isUploading || isDeleting}
                  aria-invalid={validationError ? true : undefined}
                  aria-describedby={validationError ? `${formatHintId} ${errorId}` : formatHintId}
                  onClick={() => fileInputRef.current?.click()}
                >
                  {m.avatar_chooseFile()}
                </Button>
              </div>
            </>
          )}

          <FieldError id={errorId} message={validationError} className="mt-0 w-full text-center" />
        </DialogBody>

        <DialogFooter
          className={cn(
            decoded || showRemove ? 'justify-between max-md:flex-col-reverse max-md:items-stretch' : 'justify-end',
          )}
        >
          {decoded ? (
            <Button
              variant="secondary"
              size="sm"
              data-sentry-unmask=""
              disabled={busy}
              className="max-md:h-10 max-md:w-full"
              onClick={() => fileInputRef.current?.click()}
            >
              {m.avatar_changeFile()}
            </Button>
          ) : showRemove ? (
            <Button
              variant="dangerGhost"
              size="sm"
              data-sentry-unmask=""
              loading={isDeleting}
              disabled={isUploading || decoding}
              className="max-md:h-10 max-md:w-full"
              onClick={() => void handleDelete()}
            >
              {m.avatar_remove()}
            </Button>
          ) : null}
          <div className="flex items-center justify-end gap-2 max-md:w-full max-md:[&>button]:h-10 max-md:[&>button]:flex-1">
            <Button
              variant="secondary"
              size="sm"
              data-sentry-unmask=""
              disabled={isUploading || isDeleting}
              onClick={() => handleOpenChange(false)}
            >
              {m.common_cancel()}
            </Button>
            <Button
              variant="primary"
              size="sm"
              data-sentry-unmask=""
              loading={isUploading}
              disabled={!decoded || isDeleting || decoding}
              onClick={() => void handleSave()}
            >
              {m.common_save()}
            </Button>
          </div>
        </DialogFooter>
      </Dialog>
    </>
  );
}

export function AvatarEditor({
  src,
  name,
  size = 'lg',
  shape = 'circle',
  editable = true,
  disabled = false,
  uploading = false,
  deleting = false,
  dialogTitle,
  triggerLabel,
  onUpload,
  onDelete,
  className,
}: AvatarEditorProps) {
  const savedSrc = src?.trim() ? src.trim() : null;

  if (!editable || disabled) {
    return <Avatar src={savedSrc} name={name} size={size} shape={shape} className={className} />;
  }

  return (
    <InteractiveAvatarEditor
      savedSrc={savedSrc}
      name={name}
      size={size}
      shape={shape}
      uploading={uploading}
      deleting={deleting}
      dialogTitle={dialogTitle}
      triggerLabel={triggerLabel}
      onUpload={onUpload}
      onDelete={onDelete}
      className={className}
    />
  );
}
