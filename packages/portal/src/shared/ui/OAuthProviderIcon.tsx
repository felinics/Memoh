import { cn } from '@memoh/ui';
import { KeyRound } from 'lucide-react';

export interface OAuthProviderIconProps {
  readonly provider: string;
  readonly className?: string;
}

/**
 * Renders an inline brand mark for known external identity providers,
 * falling back to a neutral key icon for generic OIDC or custom providers.
 */
export function OAuthProviderIcon({ provider, className }: OAuthProviderIconProps) {
  const normalized = provider.trim().toLowerCase();
  const baseClass = cn('size-[18px] shrink-0', className);

  switch (normalized) {
    case 'google':
      return (
        <svg viewBox="0 0 24 24" aria-hidden="true" className={baseClass}>
          <path
            fill="#4285F4"
            d="M23.49 12.27c0-.79-.07-1.54-.2-2.27H12v4.3h6.45a5.52 5.52 0 0 1-2.39 3.62v3h3.87c2.26-2.08 3.56-5.15 3.56-8.65z"
          />
          <path
            fill="#34A853"
            d="M12 24c3.24 0 5.95-1.07 7.93-2.9l-3.87-3c-1.07.72-2.45 1.15-4.06 1.15-3.12 0-5.77-2.11-6.71-4.95H1.29v3.09A12 12 0 0 0 12 24z"
          />
          <path fill="#FBBC05" d="M5.29 14.3a7.21 7.21 0 0 1 0-4.6V6.61H1.29a12 12 0 0 0 0 10.78l4-3.09z" />
          <path
            fill="#EA4335"
            d="M12 4.75c1.76 0 3.34.61 4.59 1.8l3.44-3.44C17.95 1.19 15.24 0 12 0A12 12 0 0 0 1.29 6.61l4 3.09c.94-2.84 3.59-4.95 6.71-4.95z"
          />
        </svg>
      );
    case 'github':
      return (
        <svg viewBox="0 0 24 24" fill="currentColor" aria-hidden="true" className={baseClass}>
          <path
            fillRule="evenodd"
            clipRule="evenodd"
            d="M12 1.5C6.2 1.5 1.5 6.2 1.5 12c0 4.64 3.01 8.57 7.18 9.96.52.1.72-.23.72-.5 0-.25-.01-1.07-.01-1.95-2.92.63-3.54-1.24-3.54-1.24-.48-1.21-1.17-1.53-1.17-1.53-.95-.65.07-.64.07-.64 1.05.07 1.61 1.08 1.61 1.08.94 1.6 2.46 1.14 3.06.87.09-.68.37-1.14.67-1.4-2.33-.26-4.78-1.17-4.78-5.19 0-1.15.41-2.08 1.08-2.82-.11-.26-.47-1.33.1-2.78 0 0 .88-.28 2.89 1.08a10.1 10.1 0 0 1 5.26 0c2-1.36 2.88-1.08 2.88-1.08.58 1.45.22 2.52.11 2.78.67.74 1.08 1.67 1.08 2.82 0 4.03-2.46 4.92-4.8 5.18.38.33.71.97.71 1.95 0 1.41-.01 2.55-.01 2.9 0 .28.19.61.72.5A10.51 10.51 0 0 0 22.5 12c0-5.8-4.7-10.5-10.5-10.5z"
          />
        </svg>
      );
    case 'microsoft':
      return (
        <svg viewBox="0 0 24 24" aria-hidden="true" className={baseClass}>
          <rect x="2" y="2" width="9.2" height="9.2" fill="#F25022" />
          <rect x="12.8" y="2" width="9.2" height="9.2" fill="#7FBA00" />
          <rect x="2" y="12.8" width="9.2" height="9.2" fill="#00A4EF" />
          <rect x="12.8" y="12.8" width="9.2" height="9.2" fill="#FFB900" />
        </svg>
      );
    case 'apple':
      return (
        <svg viewBox="3.45 3.3 17.5 17.5" fill="currentColor" aria-hidden="true" className={baseClass}>
          <path d="M16.36 12.71c.02 2.24 1.97 2.99 1.99 3-.02.06-.31 1.07-1.03 2.12-.62.91-1.27 1.82-2.29 1.84-1 .02-1.32-.59-2.46-.59-1.14 0-1.5.57-2.44.61-.98.04-1.73-.98-2.36-1.89-1.28-1.85-2.26-5.23-.95-7.51.65-1.13 1.82-1.85 3.09-1.87.96-.02 1.87.65 2.46.65.59 0 1.7-.8 2.86-.68.49.02 1.86.2 2.74 1.49-.07.04-1.64.96-1.61 2.83zM14.48 6.84c.52-.63.87-1.51.78-2.39-.75.03-1.66.5-2.2 1.13-.48.55-.9 1.45-.79 2.31.84.07 1.69-.42 2.21-1.05z" />
        </svg>
      );
    default:
      return <KeyRound size={16} aria-hidden="true" className={cn('shrink-0', className)} />;
  }
}
