import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { createRef } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AlertDialog } from './AlertDialog';
import { CursorPagination } from './CursorPagination';
import { Dialog, DialogClose } from './Dialog';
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
    it('allows Escape and Cancel dismissal when idle', async () => {
      const user = userEvent.setup();
      const onOpenChange = vi.fn<(open: boolean) => void>();
      const onConfirm = vi.fn<() => void>();

      render(
        <AlertDialog
          open
          onOpenChange={onOpenChange}
          title="Delete API key"
          description="This action cannot be undone."
          onConfirm={onConfirm}
        />,
      );

      await user.keyboard('{Escape}');
      expect(onOpenChange).toHaveBeenCalledWith(false);

      onOpenChange.mockClear();
      await user.click(screen.getByRole('button', { name: 'Cancel' }));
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
  });
});
