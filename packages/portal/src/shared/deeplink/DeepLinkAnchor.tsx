import { cn } from '@memoh/ui';
import { useRef, type CSSProperties, type ReactNode } from 'react';
import { useDeepLinkFocus } from './useDeepLinkFocus';

export interface DeepLinkAnchorProps {
  /** Stable semantic anchor identifier (e.g. 'account.security.mfa'). */
  readonly id: string;
  /** Optional scroll-margin-top override (number in px or CSS length string). */
  readonly scrollMarginTop?: string | number;
  readonly className?: string;
  readonly children: ReactNode;
}

/**
 * Shared semantic anchor wrapper that receives ?focus=<id> (and #<id>) deep links with
 * accessible focus transfer, reduced-motion-safe smooth scrolling, and transient arrival highlight.
 */
export function DeepLinkAnchor({ id, scrollMarginTop, className, children }: DeepLinkAnchorProps) {
  const anchorRef = useRef<HTMLDivElement>(null);
  useDeepLinkFocus(id, anchorRef);

  const style: CSSProperties | undefined =
    scrollMarginTop !== undefined
      ? { scrollMarginTop: typeof scrollMarginTop === 'number' ? `${scrollMarginTop}px` : scrollMarginTop }
      : undefined;

  return (
    <div ref={anchorRef} id={id} data-deeplink-anchor={id} style={style} className={cn('deeplink-anchor', className)}>
      {children}
    </div>
  );
}
