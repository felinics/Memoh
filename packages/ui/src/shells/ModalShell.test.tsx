import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { UiLabelsProvider } from '../primitives/ui-labels';
import { ModalShell } from './ModalShell';

describe('ModalShell', () => {
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  describe('Desktop layout', () => {
    it('renders 960x760 popup, 620px inner content, scrolling 19px pl-3.5 title, and fixed top-right close button', () => {
      render(
        <UiLabelsProvider labels={{ close: 'Dismiss panel', settings: 'Preferences' }}>
          <ModalShell
            open
            mobileLayout={false}
            onOpenChange={() => {}}
            title="Account"
            titleAction={<button type="button">Add key</button>}
            sidebar={<div>Sidebar items</div>}
          >
            <div>Panel content</div>
          </ModalShell>
        </UiLabelsProvider>,
      );

      const dialog = screen.getByRole('dialog');
      expect(dialog.getAttribute('data-mobile-layout')).toBe('false');
      expect(dialog.parentElement?.className).toContain('ui-modal-viewport');
      expect(dialog.parentElement?.className).toContain('overflow-clip');
      expect(dialog.parentElement?.className).not.toContain('overflow-hidden');
      expect(dialog.parentElement?.className).toContain('items-start');
      expect(dialog.parentElement?.className).not.toContain('items-center');
      expect(dialog.className).toContain('overflow-clip');
      expect(dialog.className).not.toContain('overflow-hidden');
      expect(dialog.className).toContain('md:w-[min(960px,calc(100vw-32px))]');
      expect(dialog.className).toContain(
        'sm:h-[min(var(--modal-shell-max-h),calc(100dvh_-_2_*_var(--modal-shell-edge-y)_-_2_*_var(--desktop-modal-inset-y,0px)))]',
      );

      const closeButton = screen.getByRole('button', { name: 'Dismiss panel' });
      expect(closeButton.className).toContain('absolute');
      expect(closeButton.className).toContain('top-3');
      expect(closeButton.className).toContain('right-3');

      const sidebarNav = screen.getByRole('navigation', { name: 'Account' });
      expect(sidebarNav.className).toContain('overflow-clip');
      expect(sidebarNav.className).not.toContain('overflow-hidden');

      const scrollArea = document.querySelector('[data-slot="modal-shell-scroll"]');
      const innerContent = document.querySelector('[data-slot="modal-shell-content"]');
      expect(scrollArea).toBeTruthy();
      expect(scrollArea?.className).toContain('relative');
      expect(innerContent?.className).toContain('max-w-[620px]');

      const heading = screen.getByRole('heading', { name: 'Account' });
      expect(innerContent?.contains(heading)).toBe(true);
      expect(heading.className).toContain('text-[19px]');
      expect(heading.parentElement?.className).toContain('pl-3.5');
      expect(screen.getByRole('button', { name: 'Add key' })).toBeTruthy();
    });

    it('supports visually hidden title with sr-only accessible dialog title fallback', () => {
      render(
        <UiLabelsProvider labels={{ settings: 'Settings' }}>
          <ModalShell
            open
            mobileLayout={false}
            onOpenChange={() => {}}
            ariaTitle="About Memoh"
            sidebar={<div>Sidebar</div>}
          >
            <div>Version info</div>
          </ModalShell>
        </UiLabelsProvider>,
      );

      const heading = screen.getByRole('heading', { name: 'About Memoh' });
      expect(heading.className).toContain('sr-only');
      expect(screen.getByRole('navigation', { name: 'About Memoh' })).toBeTruthy();
    });
  });

  describe('Mobile two-level drill-down stack', () => {
    it('switches between controlled index and detail screens and routes back button & Escape to onMobileBack', async () => {
      const user = userEvent.setup();
      const onOpenChange = vi.fn<(open: boolean) => void>();
      const onMobileBack = vi.fn<() => void>();

      const { rerender } = render(
        <UiLabelsProvider labels={{ close: 'Close settings', back: 'Return' }}>
          <ModalShell
            open
            mobileLayout
            mobileView="index"
            mobileIndexTitle="Settings"
            mobileIndexContent={<button type="button">Account row</button>}
            onMobileBack={onMobileBack}
            onOpenChange={onOpenChange}
            title="Account"
          >
            <div>Account detail body</div>
          </ModalShell>
        </UiLabelsProvider>,
      );

      const stack = document.querySelector('[data-slot="modal-shell-mobile-stack"]');
      const indexLayer = document.querySelector('[data-slot="modal-shell-mobile-index"]');
      const detailLayer = document.querySelector('[data-slot="modal-shell-mobile-detail"]');

      expect(stack?.getAttribute('data-mobile-view')).toBe('index');
      expect(indexLayer?.getAttribute('aria-hidden')).toBe('false');
      expect(detailLayer?.getAttribute('aria-hidden')).toBe('true');
      expect(screen.getByRole('heading', { name: 'Settings' })).toBeTruthy();
      expect(screen.getByRole('button', { name: 'Account row' })).toBeTruthy();

      fireEvent.click(screen.getByRole('button', { name: 'Close settings' }));
      expect(onOpenChange).toHaveBeenCalledWith(false);
      onOpenChange.mockClear();

      rerender(
        <UiLabelsProvider labels={{ close: 'Close settings', back: 'Return' }}>
          <ModalShell
            open
            mobileLayout
            mobileView="detail"
            mobileIndexTitle="Settings"
            mobileIndexContent={<button type="button">Account row</button>}
            onMobileBack={onMobileBack}
            onOpenChange={onOpenChange}
            title="Account"
          >
            <div>Account detail body</div>
          </ModalShell>
        </UiLabelsProvider>,
      );

      expect(stack?.getAttribute('data-mobile-view')).toBe('detail');
      expect(indexLayer?.getAttribute('aria-hidden')).toBe('true');
      expect(detailLayer?.getAttribute('aria-hidden')).toBe('false');
      expect(screen.getByRole('heading', { name: 'Account' })).toBeTruthy();
      expect(screen.getByText('Account detail body')).toBeTruthy();

      fireEvent.click(screen.getByRole('button', { name: 'Return' }));
      expect(onMobileBack).toHaveBeenCalledTimes(1);
      expect(onOpenChange).not.toHaveBeenCalled();

      onMobileBack.mockClear();
      await user.keyboard('{Escape}');
      expect(onMobileBack).toHaveBeenCalledTimes(1);
      expect(onOpenChange).not.toHaveBeenCalled();
    });

    it('falls back to sidebar as uncontrolled mobile index screen when mobileIndexContent is omitted', () => {
      const onSelect = vi.fn<() => void>();
      render(
        <ModalShell
          open
          mobileLayout
          onOpenChange={() => {}}
          title="Account"
          sidebar={
            <button type="button" onClick={onSelect}>
              Appearance
            </button>
          }
        >
          <div>Account panel</div>
        </ModalShell>,
      );

      const stack = document.querySelector('[data-slot="modal-shell-mobile-stack"]');
      expect(stack?.getAttribute('data-mobile-view')).toBe('detail');

      fireEvent.click(screen.getByRole('button', { name: 'Back' }));
      expect(stack?.getAttribute('data-mobile-view')).toBe('index');

      fireEvent.click(screen.getByRole('button', { name: 'Appearance' }));
      expect(onSelect).toHaveBeenCalledTimes(1);
      expect(stack?.getAttribute('data-mobile-view')).toBe('detail');
    });
  });
});
