import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { Avatar, normalizeAvatarSrc } from './Avatar';

afterEach(() => {
  cleanup();
});

describe('normalizeAvatarSrc', () => {
  it('allows http(s), blob, and root-relative paths while rejecting unsafe schemes', () => {
    expect(normalizeAvatarSrc('https://api.memoh.example/auth/v1/avatars/users/u1/a.png')).toBe(
      'https://api.memoh.example/auth/v1/avatars/users/u1/a.png',
    );
    expect(normalizeAvatarSrc('http://localhost:18080/auth/v1/avatars/u1/a.png')).toBe(
      'http://localhost:18080/auth/v1/avatars/u1/a.png',
    );
    expect(normalizeAvatarSrc('blob:https://app.memoh.example/1234')).toBe('blob:https://app.memoh.example/1234');
    expect(normalizeAvatarSrc(' /auth/v1/avatars/u1/a.png ')).toBe('/auth/v1/avatars/u1/a.png');
    expect(normalizeAvatarSrc('//evil.example/a.png')).toBe('');
    expect(normalizeAvatarSrc('/\\evil.example/a.png')).toBe('');
    expect(normalizeAvatarSrc('javascript:alert(1)')).toBe('');
    expect(normalizeAvatarSrc('data:image/svg+xml,<svg/>')).toBe('');
    expect(normalizeAvatarSrc('')).toBe('');
  });
});

describe('Avatar', () => {
  it('renders hardened image attributes, notifies onImageError, and recovers across A -> B -> A src transitions', () => {
    const onImageError = vi.fn<(src: string) => void>();
    const srcA = '/auth/v1/avatars/users/u1/a.png';
    const srcB = '/auth/v1/avatars/users/u1/b.png';

    const { rerender } = render(<Avatar src={srcA} name="Alice Smith" onImageError={onImageError} />);
    const imgA = screen.getByRole('img', { name: 'Alice Smith' });
    expect(imgA.getAttribute('src')).toBe(srcA);
    expect(imgA.getAttribute('loading')).toBe('lazy');
    expect(imgA.getAttribute('decoding')).toBe('async');
    expect(imgA.getAttribute('referrerpolicy')).toBe('no-referrer');

    // Error on A falls back to initials and reports srcA.
    fireEvent.error(imgA);
    expect(onImageError).toHaveBeenCalledWith(srcA);
    expect(screen.getByText('AS')).toBeTruthy();

    // Switching to B renders B, then returning to A recovers and attempts A again.
    rerender(<Avatar src={srcB} name="Alice Smith" loading="eager" onImageError={onImageError} />);
    const imgB = screen.getByRole('img', { name: 'Alice Smith' });
    expect(imgB.getAttribute('src')).toBe(srcB);
    expect(imgB.getAttribute('loading')).toBe('eager');

    rerender(<Avatar src={srcA} name="Alice Smith" onImageError={onImageError} />);
    expect(screen.getByRole('img', { name: 'Alice Smith' }).getAttribute('src')).toBe(srcA);
  });

  it('rejects unsafe src protocols and renders initials fallback immediately', () => {
    const { container } = render(<Avatar src="javascript:alert(1)" name="Bob Lin" />);
    expect(container.querySelector('img')).toBeNull();
    expect(screen.getByText('BL')).toBeTruthy();
  });

  it('applies size-proportional square radii and decorative empty alt cleanly', () => {
    const { container, rerender } = render(<Avatar size="xs" shape="square" name="Acme" alt="" />);
    const slot = container.querySelector('[data-slot="avatar"]');
    expect(slot?.getAttribute('data-shape')).toBe('square');
    expect(slot?.getAttribute('aria-hidden')).toBe('true');
    expect(slot?.className).toContain('rounded-[4px]');

    rerender(<Avatar size="sm" shape="square" name="Acme" alt="" />);
    expect(container.querySelector('[data-slot="avatar"]')?.className).toContain('rounded-md');

    rerender(<Avatar size="xl" shape="square" name="Acme" alt="" />);
    expect(container.querySelector('[data-slot="avatar"]')?.className).toContain('rounded-xl');
  });
});
