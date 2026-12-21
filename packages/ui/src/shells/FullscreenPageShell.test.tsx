import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { UiLabelsProvider } from '../primitives/ui-labels';
import { FullscreenPageShell } from './FullscreenPageShell';

function mockMobileViewport(isMobile: boolean) {
  vi.spyOn(window, 'matchMedia').mockImplementation((query): MediaQueryList => ({
    matches: isMobile && query.includes('48rem'),
    media: query,
    onchange: null,
    addListener: vi.fn<() => void>(),
    removeListener: vi.fn<() => void>(),
    addEventListener: vi.fn<() => void>(),
    removeEventListener: vi.fn<() => void>(),
    dispatchEvent: vi.fn<() => boolean>(() => false),
  }));
}

describe('FullscreenPageShell', () => {
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it('renders centered desktop layout with viewport-pinned back button and trailing slot', () => {
    mockMobileViewport(false);
    const onBack = vi.fn<() => void>();

    const { container, rerender } = render(
      <UiLabelsProvider labels={{ back: 'Return' }}>
        <FullscreenPageShell
          data-custom-shell=""
          onBack={onBack}
          trailing={<button type="button">Help</button>}
          contentClassName="items-center gap-6"
        >
          <h1>Overview</h1>
        </FullscreenPageShell>
      </UiLabelsProvider>,
    );

    const main = container.querySelector('main[data-slot="fullscreen-page-shell"]');
    expect(main?.hasAttribute('data-custom-shell')).toBe(true);
    expect(main?.className).toContain('justify-center');
    expect(main?.className).toContain('py-16');
    expect(container.querySelector('[data-slot="mobile-top-bar"]')).toBeNull();

    const backButton = screen.getByRole('button', { name: 'Return' });
    expect(backButton.hasAttribute('data-fullscreen-back')).toBe(true);
    expect(backButton.parentElement?.className).toContain('absolute');
    expect(backButton.parentElement?.className).toContain('top-6');
    expect(backButton.parentElement?.className).toContain('left-6');
    fireEvent.click(backButton);
    expect(onBack).toHaveBeenCalledTimes(1);

    const trailing = container.querySelector('[data-slot="fullscreen-page-trailing"]');
    expect(trailing?.className).toContain('top-6');
    expect(trailing?.className).toContain('right-6');
    expect(screen.getByRole('button', { name: 'Help' })).toBeTruthy();

    const content = container.querySelector('[data-slot="fullscreen-page-content"]');
    expect(content?.className).toContain('max-w-[1120px]');
    expect(content?.className).toContain('items-center');

    rerender(
      <UiLabelsProvider labels={{ back: 'Return' }}>
        <FullscreenPageShell align="top" backLabel="Go back" maxWidthClassName="max-w-3xl" onBack={onBack}>
          <h1>Overview</h1>
        </FullscreenPageShell>
      </UiLabelsProvider>,
    );

    expect(main?.className).not.toContain('justify-center');
    expect(main?.className).toContain('pt-16');
    expect(main?.className).toContain('pb-12');
    expect(screen.getByRole('button', { name: 'Go back' })).toBeTruthy();
    expect(container.querySelector('[data-slot="fullscreen-page-content"]')?.className).toContain('max-w-3xl');
    expect(container.querySelector('[data-slot="fullscreen-page-trailing"]')).toBeNull();
  });

  it('renders sticky MobileTopBar with page surface and back callback on mobile viewports', () => {
    mockMobileViewport(true);
    const onBack = vi.fn<() => void>();

    const { container } = render(
      <FullscreenPageShell
        mobileTitle="Standalone View"
        backLabel="Back"
        onBack={onBack}
        trailing={<button type="button">Action</button>}
        contentClassName="items-center gap-5"
      >
        <div>Body content</div>
      </FullscreenPageShell>,
    );

    const header = container.querySelector('main > header[data-slot="mobile-top-bar"]');
    expect(header).toBeTruthy();
    expect(header?.className).toContain('sticky');
    expect(header?.className).toContain('bg-page');
    expect(screen.getByRole('heading', { level: 1, name: 'Standalone View' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Action' })).toBeTruthy();

    const backButton = screen.getByRole('button', { name: 'Back' });
    fireEvent.click(backButton);
    expect(onBack).toHaveBeenCalledTimes(1);

    const content = container.querySelector('[data-slot="fullscreen-page-content"]');
    expect(content?.className).toContain('px-4');
    expect(content?.className).toContain('pt-4');
    expect(content?.className).toContain('items-center');
  });
});
