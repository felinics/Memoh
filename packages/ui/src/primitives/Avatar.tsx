import { cva, type VariantProps } from 'class-variance-authority';
import { useState, type ReactNode, type Ref } from 'react';
import { getAvatarInitials } from './avatarInitials';
import { cn } from './cn';

const SAFE_AVATAR_SRC_RE = /^(?:https?:\/\/|blob:|\/(?![/\\]))/i;

export function normalizeAvatarSrc(src?: string | null): string {
  const trimmed = src?.trim() ?? '';
  if (!trimmed) return '';
  return SAFE_AVATAR_SRC_RE.test(trimmed) ? trimmed : '';
}

export const avatarVariants = cva(
  'relative inline-flex shrink-0 items-center justify-center overflow-hidden bg-avatar-bg font-medium text-ink-2 select-none',
  {
    variants: {
      size: {
        xs: 'size-6 text-[10px]',
        sm: 'size-8 text-[12px]',
        md: 'size-9 text-[13px]',
        lg: 'size-11 text-[14.5px]',
        xl: 'size-14 text-[17px]',
      },
      shape: {
        circle: 'rounded-full',
        square: 'rounded-xl',
      },
    },
    compoundVariants: [
      { size: 'xs', shape: 'square', className: 'rounded-[4px]' },
      { size: 'sm', shape: 'square', className: 'rounded-md' },
    ],
    defaultVariants: {
      size: 'md',
      shape: 'circle',
    },
  },
);

export interface AvatarProps extends VariantProps<typeof avatarVariants> {
  readonly src?: string | null;
  readonly name?: string | null;
  readonly alt?: string;
  readonly loading?: 'eager' | 'lazy';
  readonly fallback?: ReactNode;
  readonly onImageError?: (src: string) => void;
  readonly className?: string;
  readonly ref?: Ref<HTMLSpanElement>;
}

export function Avatar({
  src,
  name,
  alt,
  size = 'md',
  shape = 'circle',
  loading = 'lazy',
  fallback,
  onImageError,
  className,
  ref,
}: AvatarProps) {
  const safeSrc = normalizeAvatarSrc(src);
  const [prevSafeSrc, setPrevSafeSrc] = useState(safeSrc);
  const [failedSrc, setFailedSrc] = useState<string | null>(null);
  if (safeSrc !== prevSafeSrc) {
    setPrevSafeSrc(safeSrc);
    setFailedSrc(null);
  }

  const showImage = Boolean(safeSrc) && failedSrc !== safeSrc;
  const accessibleName = alt !== undefined ? alt : (name ?? undefined);
  const isDecorative = accessibleName === '';

  return (
    <span
      ref={ref}
      role={showImage || isDecorative ? undefined : 'img'}
      aria-label={showImage || isDecorative ? undefined : accessibleName}
      aria-hidden={isDecorative && !showImage ? true : undefined}
      data-slot="avatar"
      data-shape={shape ?? 'circle'}
      className={cn(avatarVariants({ size, shape }), className)}
    >
      {showImage ? (
        <img
          src={safeSrc}
          alt={accessibleName ?? ''}
          loading={loading}
          decoding="async"
          referrerPolicy="no-referrer"
          onLoad={() => {
            if (failedSrc !== null) {
              setFailedSrc(null);
            }
          }}
          onError={() => {
            setFailedSrc(safeSrc);
            onImageError?.(safeSrc);
          }}
          className="size-full object-cover"
        />
      ) : (
        <span aria-hidden="true" className="leading-none">
          {fallback ?? (getAvatarInitials(name) || '?')}
        </span>
      )}
    </span>
  );
}
