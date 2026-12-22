import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { createRef } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AlertDialog } from './AlertDialog';
import { Button } from './Button';
import { CopyButton } from './CopyButton';
import { CursorPagination } from './CursorPagination';
import { Dialog } from './Dialog';
import { FieldError } from './FieldError';
import { Input, Textarea } from './Input';
import { Select } from './Select';
import { DEFAULT_UI_LABELS, UiLabelsProvider, useUiLabels } from './ui-labels';

function LabelsProbe() {
  const labels = useUiLabels();
  return <output data-testid="labels-probe">{JSON.stringify(labels)}</output>;
}

describe('UiLabelsProvider and @memoh/ui primitives', () => {
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  describe('UiLabelsProvider override hierarchy', () => {
    it('falls back to DEFAULT_UI_LABELS when no provider is mounted', () => {
      render(<LabelsProbe />);
      expect(JSON.parse(screen.getByTestId('labels-probe').textContent ?? '{}')).toEqual(DEFAULT_UI_LABELS);
    });

    it('merges nested partial overrides while inheriting unspecified parent labels', () => {
      render(
        <UiLabelsProvider labels={{ locale: 'fr-FR', copy: 'Copier', close: 'Fermer', cancel: 'Annuler' }}>
          <UiLabelsProvider labels={{ copy: 'Copy secret', confirm: 'Proceed' }}>
            <LabelsProbe />
          </UiLabelsProvider>
        </UiLabelsProvider>,
      );

      expect(JSON.parse(screen.getByTestId('labels-probe').textContent ?? '{}')).toEqual({
        ...DEFAULT_UI_LABELS,
        locale: 'fr-FR',
        copy: 'Copy secret',
        close: 'Fermer',
        cancel: 'Annuler',
        confirm: 'Proceed',
      });
    });
  });

  describe('Button', () => {
    it('renders Base UI button with loading, disabled, and aria-busy attributes', () => {
      const onClick = vi.fn<() => void>();
      render(
        <Button loading onClick={onClick}>
          Save changes
        </Button>,
      );

      const btn = screen.getByRole('button', { name: 'Save changes' });
      expect(btn.getAttribute('aria-busy')).toBe('true');
      expect(btn.getAttribute('data-loading')).toBe('true');
      expect(btn).toBeInstanceOf(HTMLButtonElement);
      expect(btn.hasAttribute('disabled')).toBe(true);

      fireEvent.click(btn);
      expect(onClick).not.toHaveBeenCalled();
    });

    it('invokes onClick when interactive and omits aria-busy when idle', () => {
      const onClick = vi.fn<() => void>();
      render(
        <Button variant="primary" onClick={onClick}>
          Submit
        </Button>,
      );

      const btn = screen.getByRole('button', { name: 'Submit' });
      expect(btn.getAttribute('aria-busy')).toBeNull();
      expect(btn.getAttribute('data-loading')).toBeNull();

      fireEvent.click(btn);
      expect(onClick).toHaveBeenCalledTimes(1);
    });
  });

  describe('CopyButton', () => {
    it('uses localized default copy and copied labels from UiLabelsProvider', async () => {
      const writeText = vi.fn<(text: string) => Promise<void>>().mockResolvedValue(undefined);
      Object.defineProperty(navigator, 'clipboard', {
        configurable: true,
        value: { writeText },
      });

      render(
        <UiLabelsProvider labels={{ copy: 'Copy token', copied: 'Token copied' }}>
          <CopyButton value="secret-123" />
        </UiLabelsProvider>,
      );

      const btn = screen.getByRole('button', { name: 'Copy token' });
      fireEvent.click(btn);

      await waitFor(() => {
        expect(writeText).toHaveBeenCalledWith('secret-123');
      });
      expect(screen.getByRole('button', { name: 'Token copied' }).textContent).toContain('Token copied');
    });

    it('lets explicit copyLabel and copiedLabel props override UiLabelsProvider', async () => {
      const writeText = vi.fn<(text: string) => Promise<void>>().mockResolvedValue(undefined);
      Object.defineProperty(navigator, 'clipboard', {
        configurable: true,
        value: { writeText },
      });

      render(
        <UiLabelsProvider labels={{ copy: 'Provider copy', copied: 'Provider copied' }}>
          <CopyButton value="abc" copyLabel="Explicit copy" copiedLabel="Explicit copied" />
        </UiLabelsProvider>,
      );

      const btn = screen.getByRole('button', { name: 'Explicit copy' });
      fireEvent.click(btn);

      await waitFor(() => {
        expect(screen.getByRole('button', { name: 'Explicit copied' })).toBeTruthy();
      });
    });
  });

  describe('CursorPagination', () => {
    it('wraps buttons in a localized navigation landmark and uses UiLabelsProvider defaults', () => {
      const onNavigate = vi.fn<(pageToken: string) => void>();
      render(
        <UiLabelsProvider labels={{ pagination: 'Records pagination', previousPage: 'Back', nextPage: 'Forward' }}>
          <CursorPagination prevPageToken="tok-prev" nextPageToken="tok-next" onNavigate={onNavigate} />
        </UiLabelsProvider>,
      );

      const nav = screen.getByRole('navigation', { name: 'Records pagination' });
      expect(nav).toBeTruthy();

      fireEvent.click(screen.getByRole('button', { name: 'Back' }));
      fireEvent.click(screen.getByRole('button', { name: 'Forward' }));
      expect(onNavigate).toHaveBeenNthCalledWith(1, 'tok-prev');
      expect(onNavigate).toHaveBeenNthCalledWith(2, 'tok-next');
    });

    it('lets explicit prevLabel and nextLabel override provider labels and hides when both tokens are empty', () => {
      const onNavigate = vi.fn<(pageToken: string) => void>();
      const { rerender } = render(
        <UiLabelsProvider labels={{ previousPage: 'Provider prev', nextPage: 'Provider next' }}>
          <CursorPagination
            prevPageToken="p1"
            nextPageToken="p2"
            prevLabel="Older"
            nextLabel="Newer"
            onNavigate={onNavigate}
          />
        </UiLabelsProvider>,
      );

      expect(screen.getByRole('button', { name: 'Older' })).toBeTruthy();
      expect(screen.getByRole('button', { name: 'Newer' })).toBeTruthy();

      rerender(<CursorPagination onNavigate={onNavigate} />);
      expect(screen.queryByRole('navigation')).toBeNull();
    });
  });

  describe('FieldError', () => {
    it('renders nothing when message and children are absent or empty', () => {
      const { container } = render(
        <>
          <FieldError />
          <FieldError message="" />
          <FieldError message={undefined} />
        </>,
      );
      expect(container.querySelector('[role="alert"]')).toBeNull();
    });

    it('renders alert text from message prop or children with optional id', () => {
      render(
        <>
          <FieldError id="email-error" message="Enter a valid email address." />
          <FieldError>Password is required.</FieldError>
        </>,
      );

      const alerts = screen.getAllByRole('alert');
      expect(alerts).toHaveLength(2);
      expect(alerts[0]?.id).toBe('email-error');
      expect(alerts[0]?.textContent).toBe('Enter a valid email address.');
      expect(alerts[1]?.textContent).toBe('Password is required.');
    });
  });

  describe('Dialog and AlertDialog label defaults', () => {
    it('uses provider cancel and confirm labels in AlertDialog unless overridden', () => {
      render(
        <UiLabelsProvider labels={{ cancel: 'Dismiss', confirm: 'Delete item' }}>
          <AlertDialog open onOpenChange={() => {}} title="Remove token" onConfirm={() => {}} />
        </UiLabelsProvider>,
      );

      expect(screen.getByRole('button', { name: 'Dismiss' })).toBeTruthy();
      expect(screen.getByRole('button', { name: 'Delete item' })).toBeTruthy();
    });

    it('uses provider close label in Dialog unless overridden', () => {
      render(
        <UiLabelsProvider labels={{ close: 'Dismiss dialog' }}>
          <Dialog open onOpenChange={() => {}} title="Create key">
            <div>Body</div>
          </Dialog>
        </UiLabelsProvider>,
      );

      expect(screen.getByRole('button', { name: 'Dismiss dialog' })).toBeTruthy();
    });
  });

  describe('Form control refs', () => {
    it('forwards React 19 refs for Input, Textarea, and Select', () => {
      const inputRef = createRef<HTMLInputElement>();
      const textareaRef = createRef<HTMLTextAreaElement>();
      const selectRef = createRef<HTMLButtonElement>();

      render(
        <>
          <Input ref={inputRef} aria-label="Name" />
          <Textarea ref={textareaRef} aria-label="Notes" />
          <Select
            variant="field"
            ref={selectRef}
            aria-label="Role"
            value="member"
            onValueChange={() => {}}
            options={[{ value: 'member', label: 'Member' }]}
          />
        </>,
      );

      expect(inputRef.current).toBeInstanceOf(HTMLInputElement);
      expect(textareaRef.current).toBeInstanceOf(HTMLTextAreaElement);
      expect(selectRef.current).toBeInstanceOf(HTMLButtonElement);
    });
  });
});
