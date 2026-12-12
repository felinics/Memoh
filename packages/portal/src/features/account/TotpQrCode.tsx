import { Spinner } from '@memoh/ui';
import { useEffect, useState } from 'react';

export interface TotpQrCodeProps {
  readonly value: string;
  readonly alt: string;
  readonly size?: number;
}

/**
 * Renders a scannable TOTP QR code via a dynamic import of `qrcode` so the QR encoder
 * stays out of initial portal bundles until a user opens authenticator enrollment.
 */
export function TotpQrCode({ value, alt, size = 192 }: TotpQrCodeProps) {
  const [state, setState] = useState<{ readonly source: string; readonly dataUrl: string | null }>({
    source: '',
    dataUrl: null,
  });

  useEffect(() => {
    const trimmed = value.trim();
    if (!trimmed) return undefined;

    let canceled = false;
    void import('qrcode')
      .then((mod) =>
        mod.toDataURL(trimmed, {
          width: size * 2,
          margin: 2,
          errorCorrectionLevel: 'M',
          color: {
            dark: '#000000',
            light: '#ffffff',
          },
        }),
      )
      .then((url) => {
        if (!canceled) {
          setState({ source: trimmed, dataUrl: url });
        }
      })
      .catch(() => {
        if (!canceled) {
          setState({ source: trimmed, dataUrl: null });
        }
      });

    return () => {
      canceled = true;
    };
  }, [size, value]);

  const trimmed = value.trim();
  if (!trimmed) return null;

  const loading = state.source !== trimmed;
  if (loading) {
    return (
      <div
        data-sentry-block=""
        className="grid place-items-center rounded-[var(--radius-card)] border border-line bg-inset text-ink-3"
        style={{ width: size + 20, height: size + 20 }}
      >
        <Spinner />
      </div>
    );
  }

  if (!state.dataUrl) {
    return null;
  }

  return (
    <div
      data-sentry-block=""
      className="inline-flex rounded-[var(--radius-card)] border border-line bg-white p-2.5 shadow-xs"
    >
      <img src={state.dataUrl} alt={alt} width={size} height={size} className="block rounded-sm" />
    </div>
  );
}
