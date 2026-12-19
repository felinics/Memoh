import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { createRef } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AlertDialog } from './AlertDialog';
import { CursorPagination } from './CursorPagination';
import { Dialog, DialogBody, DialogClose, DialogFooter } from './Dialog';
import { IconButton } from './IconButton';
import { Spinner } from './Spinner';
import { UiLabelsProvider } from './ui-labels';

describe('Loading and mutation-lock primitives', () => {
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  describe('Spinner', () => {
    it('renders decorative ui-spinner icon with aria-hidden by default', () => {
      const { container } = render(<Spinner size="sm" />);

      expect(screen.queryByRole('status')).toBeNull();
      const svg = container.querySelector('[data-slot="spinner"]');
      expect(svg).toBeTruthy();
      expect(svg?.getAttribute('aria-hidden')).toBe('true');
      expect(svg?.getAttribute('class')).toContain('ui-spinner');
      expect(svg?.getAttribute('class')).not.toContain('animate-spin');
    });

    it('renders accessible status landmark with sr-only label when label is provided', () => {
      const { container } = render(<Spinner size="md" label="Loading records" className="text-accent" />);

      const status = screen.getByRole('status', { name: 'Loading records' });
      expect(status.getAttribute('data-slot')).toBe('spinner');
      expect(status.textContent).toBe('Loading records');
      expect(status.className).toContain('text-accent');

      const svg = container.querySelector('svg');
      expect(svg?.getAttribute('aria-hidden')).toBe('true');
      expect(svg?.getAttribute('class')).toContain('ui-spinner');
      expect(svg?.getAttribute('class')).not.toContain('animate-spin');
    });

    it('treats whitespace-only label as decorative', () => {
      const { container } = render(<Spinner label="   " />);

      expect(screen.queryByRole('status')).toBeNull();
      const svg = container.querySelector('[data-slot="spinner"]');
      expect(svg?.getAttribute('aria-hidden')).toBe('true');
    });
  });

  describe('IconButton', () => {
    it('renders child icon when idle and replaces it with Spinner while loading', () => {
      const onClick = vi.fn<() => void>();
      const buttonRef = createRef<HTMLButtonElement>();

      const { rerender } = render(
        <IconButton ref={buttonRef} label="Refresh" onClick={onClick}>
          <span data-testid="custom-icon">icon</span>
        </IconButton>,
      );

      const idleButton = screen.getByRole('button', { name: 'Refresh' });
      expect(buttonRef.current).toBeInstanceOf(HTMLButtonElement);
      expect(idleButton.hasAttribute('disabled')).toBe(false);
      expect(idleButton.getAttribute('aria-busy')).toBeNull();
      expect(idleButton.getAttribute('data-loading')).toBeNull();
      expect(screen.getByTestId('custom-icon')).toBeTruthy();

      fireEvent.click(idleButton);
      expect(onClick).toHaveBeenCalledTimes(1);

      rerender(
        <IconButton ref={buttonRef} label="Refresh" loading onClick={onClick}>
          <span data-testid="custom-icon">icon</span>
        </IconButton>,
      );

      const loadingButton = screen.getByRole('button', { name: 'Refresh' });
      expect(loadingButton.hasAttribute('disabled')).toBe(true);
      expect(loadingButton.getAttribute('aria-busy')).toBe('true');
      expect(loadingButton.getAttribute('data-loading')).toBe('true');
      expect(screen.queryByTestId('custom-icon')).toBeNull();
      expect(loadingButton.querySelector('[data-slot="spinner"]')).toBeTruthy();

      fireEvent.click(loadingButton);
      expect(onClick).toHaveBeenCalledTimes(1);
    });

    it('keeps press and open-popup feedback alongside the disabled affordances', () => {
      render(
        <IconButton label="More" disabled>
          <span>icon</span>
        </IconButton>,
      );

      const button = screen.getByRole('button', { name: 'More' });
      expect(button.hasAttribute('disabled')).toBe(true);
      for (const token of [
        'enabled:active:bg-press',
        'data-[popup-open]:bg-hover',
        'data-[popup-open]:text-ink',
        'disabled:pointer-events-none',
        'disabled:opacity-45',
        'data-[disabled]:pointer-events-none',
        'data-[disabled]:opacity-45',
      ]) {
        expect(button.className.split(/\s+/)).toContain(token);
      }
    });
  });

  describe('CursorPagination', () => {
    it('sets aria-busy, disables Prev/Next, and renders localized status spinner while loading', () => {
      const onNavigate = vi.fn<(pageToken: string) => void>();

      const { rerender } = render(
        <UiLabelsProvider labels={{ loading: 'Fetching page', previousPage: 'Prev', nextPage: 'Next' }}>
          <CursorPagination prevPageToken="prev-1" nextPageToken="next-1" onNavigate={onNavigate} />
        </UiLabelsProvider>,
      );

      const idleNav = screen.getByRole('navigation');
      expect(idleNav.getAttribute('aria-busy')).toBeNull();
      expect(idleNav.getAttribute('data-loading')).toBeNull();
      expect(screen.queryByRole('status')).toBeNull();

      rerender(
        <UiLabelsProvider labels={{ loading: 'Fetching page', previousPage: 'Prev', nextPage: 'Next' }}>
          <CursorPagination prevPageToken="prev-1" nextPageToken="next-1" loading onNavigate={onNavigate} />
        </UiLabelsProvider>,
      );

      const busyNav = screen.getByRole('navigation');
      expect(busyNav.getAttribute('aria-busy')).toBe('true');
      expect(busyNav.getAttribute('data-loading')).toBe('true');

      const status = screen.getByRole('status', { name: 'Fetching page' });
      expect(status.textContent).toBe('Fetching page');

      const prevButton = screen.getByRole('button', { name: 'Prev' });
      const nextButton = screen.getByRole('button', { name: 'Next' });
      expect(prevButton.hasAttribute('disabled')).toBe(true);
      expect(nextButton.hasAttribute('disabled')).toBe(true);

      fireEvent.click(prevButton);
      fireEvent.click(nextButton);
      expect(onNavigate).not.toHaveBeenCalled();
    });
  });

  describe('AlertDialog', () => {
    it('allows Escape and Cancel dismissal when idle and applies 1.5 dialog framing & ghost cancel button', async () => {
      const user = userEvent.setup();
      const onOpenChange = vi.fn<(open: boolean) => void>();
      const onConfirm = vi.fn<() => void>();

      render(
        <AlertDialog
          open
          onOpenChange={onOpenChange}
          title="Delete API key"
          description="This action cannot be undone."
          detail="key_live_123"
          onConfirm={onConfirm}
        />,
      );

      const popup = screen.getByRole('alertdialog');
      expect(popup.className).toContain('max-w-[440px]');
      expect(popup.className).toContain('border-menu-border');
      expect(popup.className).toContain('shadow-[var(--dialog-shadow)]');
      expect(screen.getByText('key_live_123')).toBeTruthy();

      const cancelButton = screen.getByRole('button', { name: 'Cancel' });
      expect(cancelButton.className).toContain('bg-transparent');
      expect(cancelButton.parentElement?.className).toContain('max-md:[&>button]:flex-1');
      expect(cancelButton.parentElement?.className).toContain('max-md:[&>button]:h-10');

      await user.keyboard('{Escape}');
      expect(onOpenChange).toHaveBeenCalledWith(false);

      onOpenChange.mockClear();
      await user.click(cancelButton);
      expect(onOpenChange).toHaveBeenCalledWith(false);
    });

    it('blocks Escape, backdrop interaction, Cancel, and duplicate Confirm while loading', async () => {
      const user = userEvent.setup();
      const onOpenChange = vi.fn<(open: boolean) => void>();
      const onConfirm = vi.fn<() => void>();

      render(
        <AlertDialog
          open
          loading
          onOpenChange={onOpenChange}
          title="Delete API key"
          description="Deleting key..."
          onConfirm={onConfirm}
        />,
      );

      const cancelButton = screen.getByRole('button', { name: 'Cancel' });
      const confirmButton = screen.getByRole('button', { name: 'Confirm' });
      expect(cancelButton.hasAttribute('disabled')).toBe(true);
      expect(confirmButton.hasAttribute('disabled')).toBe(true);
      expect(confirmButton.getAttribute('aria-busy')).toBe('true');
      expect(confirmButton.querySelector('[data-slot="spinner"]')).toBeTruthy();

      await user.keyboard('{Escape}');
      expect(onOpenChange).not.toHaveBeenCalled();
      expect(screen.getByRole('alertdialog')).toBeTruthy();

      const backdrop = document.querySelector('[role="presentation"]');
      expect(backdrop).toBeTruthy();
      if (backdrop) {
        await user.click(backdrop);
      }
      expect(onOpenChange).not.toHaveBeenCalled();

      fireEvent.click(cancelButton);
      fireEvent.click(confirmButton);
      expect(onOpenChange).not.toHaveBeenCalled();
      expect(onConfirm).not.toHaveBeenCalled();
    });
  });

  describe('Dialog', () => {
    it('allows Escape, backdrop click, and header close button when idle', async () => {
      const user = userEvent.setup();
      const onOpenChange = vi.fn<(open: boolean) => void>();

      render(
        <Dialog open onOpenChange={onOpenChange} title="Create token">
          <div>Form body</div>
        </Dialog>,
      );

      const closeButton = screen.getByRole('button', { name: 'Close' });
      expect(closeButton.hasAttribute('disabled')).toBe(false);

      await user.click(closeButton);
      expect(onOpenChange).toHaveBeenCalledWith(false);

      onOpenChange.mockClear();
      await user.keyboard('{Escape}');
      expect(onOpenChange).toHaveBeenCalledWith(false);

      onOpenChange.mockClear();
      const backdrop = document.querySelector('[role="presentation"]');
      expect(backdrop).toBeTruthy();
      if (backdrop) {
        await user.click(backdrop);
      }
      expect(onOpenChange).toHaveBeenCalledWith(false);
    });

    it('disables header close button and blocks Escape, DialogClose, and backdrop dismissal while loading', async () => {
      const user = userEvent.setup();
      const onOpenChange = vi.fn<(open: boolean) => void>();

      render(
        <Dialog open loading onOpenChange={onOpenChange} title="Create token">
          <div>Saving...</div>
          <DialogClose>Dismiss</DialogClose>
        </Dialog>,
      );

      const closeButton = screen.getByRole('button', { name: 'Close' });
      expect(closeButton.hasAttribute('disabled')).toBe(true);

      fireEvent.click(closeButton);
      expect(onOpenChange).not.toHaveBeenCalled();

      await user.click(screen.getByRole('button', { name: 'Dismiss' }));
      expect(onOpenChange).not.toHaveBeenCalled();

      await user.keyboard('{Escape}');
      expect(onOpenChange).not.toHaveBeenCalled();
      expect(screen.getByRole('dialog')).toBeTruthy();

      const backdrop = document.querySelector('[role="presentation"]');
      expect(backdrop).toBeTruthy();
      if (backdrop) {
        await user.click(backdrop);
      }
      expect(onOpenChange).not.toHaveBeenCalled();
      expect(screen.getByRole('dialog')).toBeTruthy();
    });

    it('hides corner close button and blocks Escape, DialogClose, and backdrop dismissal when dismissible is false', async () => {
      const user = userEvent.setup();
      const onOpenChange = vi.fn<(open: boolean) => void>();

      render(
        <Dialog open dismissible={false} onOpenChange={onOpenChange} title="Save recovery codes">
          <div>Mandatory acknowledgement body</div>
          <DialogClose>Dismiss</DialogClose>
        </Dialog>,
      );

      expect(screen.queryByRole('button', { name: 'Close' })).toBeNull();
      const header = document.querySelector('[data-slot="dialog-header"]');
      expect(header?.className).not.toContain('pr-7');

      await user.click(screen.getByRole('button', { name: 'Dismiss' }));
      expect(onOpenChange).not.toHaveBeenCalled();

      await user.keyboard('{Escape}');
      expect(onOpenChange).not.toHaveBeenCalled();
      expect(screen.getByRole('dialog')).toBeTruthy();

      const backdrop = document.querySelector('[role="presentation"]');
      expect(backdrop).toBeTruthy();
      if (backdrop) {
        await user.click(backdrop);
      }
      expect(onOpenChange).not.toHaveBeenCalled();
      expect(screen.getByRole('dialog')).toBeTruthy();
    });

    it('wraps popup in scrollable Dialog.Viewport with short-viewport fallback and top-4 close alignment', () => {
      render(
        <Dialog open onOpenChange={() => {}} title="Long form dialog" description="Details">
          <div>Scrollable form body</div>
        </Dialog>,
      );

      const viewport = document.querySelector('[data-slot="dialog-viewport"]');
      expect(viewport).toBeTruthy();
      expect(viewport?.className).toContain('overflow-y-auto');
      expect(viewport?.className).toContain('[@media(max-height:511px)]:items-start');
      expect(viewport?.className).toContain('[@media(max-height:511px)]:py-3');

      const popup = screen.getByRole('dialog');
      expect(viewport?.contains(popup)).toBe(true);
      expect(popup.className).toContain('ui-dialog-popup');
      expect(popup.className).toContain('overflow-y-auto');
      expect(popup.className).toContain('max-h-[calc(100dvh-2rem)]');
      expect(popup.className).toContain('[@media(max-height:511px)]:my-auto');
      expect(popup.className).toContain('[@media(max-height:511px)]:max-h-none');
      expect(popup.className).toContain('[@media(max-height:511px)]:overflow-visible');

      const closeButton = screen.getByRole('button', { name: 'Close' });
      expect(closeButton.className).toContain('absolute');
      expect(closeButton.className).toContain('top-4');
      expect(closeButton.className).toContain('right-3.5');

      const heading = screen.getByRole('heading', { name: 'Long form dialog' });
      expect(heading.className).toContain('text-[15.5px]');
      expect(heading.className).toContain('font-medium');
    });

    it('supports DialogBody, DialogFooter, and mobile bottom-sheet presentation', () => {
      render(
        <Dialog open onOpenChange={() => {}} title="Manage keys" mobilePresentation="sheet" size="lg">
          <DialogBody divided>
            <div>Scrollable middle body</div>
          </DialogBody>
          <DialogFooter>
            <button type="button">Cancel</button>
            <button type="button">Save</button>
          </DialogFooter>
        </Dialog>,
      );

      const viewport = document.querySelector('[data-slot="dialog-viewport"]');
      expect(viewport?.className).toContain('max-md:items-end');
      expect(viewport?.className).toContain('max-md:p-0');

      const popup = screen.getByRole('dialog');
      expect(popup.getAttribute('data-mobile-presentation')).toBe('sheet');
      expect(popup.className).toContain('max-w-[560px]');
      expect(popup.className).toContain('has-[[data-slot=dialog-body]]:overflow-hidden');
      expect(popup.className).toContain('max-md:rounded-t-[var(--phone-sheet-radius,22px)]');

      const body = document.querySelector('[data-slot="dialog-body"]');
      expect(body?.className).toContain('overflow-y-auto');
      expect(body?.className).toContain('border-y');
      expect(body?.className).toContain('border-line');

      const footer = document.querySelector('[data-slot="dialog-footer"]');
      expect(footer?.className).toContain('shrink-0');
      expect(footer?.className).toContain('max-md:[&>button]:flex-1');
      expect(footer?.className).toContain('max-md:[&>button]:h-10');
    });
  });
});
