import type { CSSProperties, HTMLAttributes } from 'react';
import { cardFrame } from './card-frame';
import { cn } from './cn';

export interface GroupedCardProps extends HTMLAttributes<HTMLElement> {
  readonly as?: 'div' | 'ul';
  readonly bordered?: boolean;
  readonly mobile?: boolean;
  readonly tone?: 'surface' | 'rail' | 'inset';
  /** CSS inset-inline for automatic dividers between direct children. Omit for SettingsRow's own dividers. */
  readonly dividerInset?: string;
}

/** Full-width rows share a single clipped surface. Only the content inside each row needs padding. */
export function GroupedCard({
  as: Tag = 'div',
  bordered = false,
  mobile = false,
  tone = 'surface',
  dividerInset,
  className,
  style,
  ...props
}: GroupedCardProps) {
  return (
    <Tag
      data-slot="grouped-card"
      className={cn(
        cardFrame(bordered),
        'overflow-hidden',
        tone === 'rail' && 'bg-rail [--row-base:var(--rail)]',
        tone === 'inset' && 'bg-inset inset-ring-inset-border [--row-base:var(--inset)]',
        mobile && 'rounded-[var(--phone-card-radius,16px)]',
        dividerInset && 'grouped-card-rows',
        className,
      )}
      style={dividerInset ? ({ ...style, '--divider-inset': dividerInset } as CSSProperties) : style}
      {...props}
    />
  );
}
