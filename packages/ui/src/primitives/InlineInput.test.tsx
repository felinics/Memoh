import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { createRef } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { InlineEditField, InlineInput } from './InlineInput';

describe('InlineInput and InlineEditField', () => {
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it('focuses and selects text on mount by default, forwards object refs, and applies field styling and invalid state', () => {
    const ref = createRef<HTMLInputElement>();
    const onCommit = vi.fn<(nextValue: string) => void>();

    const { rerender } = render(
      <InlineInput ref={ref} defaultValue="Alice" aria-label="Display name" onCommit={onCommit} />,
    );

    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Display name' });
    expect(ref.current).toBe(input);
    expect(document.activeElement).toBe(input);
    expect(input.selectionStart).toBe(0);
    expect(input.selectionEnd).toBe(5);
    expect(input.className).toContain('h-8');
    expect(input.className).toContain('leading-4');

    rerender(<InlineInput ref={ref} aria-invalid defaultValue="Alice" aria-label="Display name" onCommit={onCommit} />);
    expect(input.className).toContain('border-danger');
  });

  it('does not commit on blur by default and supports retrying Enter without remounting', async () => {
    const user = userEvent.setup();
    const onCommit = vi.fn<(nextValue: string) => void>();
    const onCancel = vi.fn<() => void>();

    render(<InlineInput defaultValue="Alice" aria-label="Display name" onCommit={onCommit} onCancel={onCancel} />);

    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Display name' });
    await user.clear(input);
    await user.type(input, '  Bob  ');

    fireEvent.blur(input);
    expect(onCommit).not.toHaveBeenCalled();
    expect(onCancel).not.toHaveBeenCalled();

    const enterEvent = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true });
    input.dispatchEvent(enterEvent);
    expect(enterEvent.defaultPrevented).toBe(true);
    expect(onCommit).toHaveBeenCalledTimes(1);
    expect(onCommit).toHaveBeenCalledWith('Bob');

    // Staying mounted after a failed validation/save still permits another Enter submission.
    await user.type(input, '!');
    fireEvent.keyDown(input, { key: 'Enter' });
    expect(onCommit).toHaveBeenCalledTimes(2);
    expect(onCommit).toHaveBeenLastCalledWith('Bob  !');
  });

  it('commits on blur only when commitOnBlur is enabled, without double-firing after Enter or Escape', async () => {
    const user = userEvent.setup();
    const onCommit = vi.fn<(nextValue: string) => void>();
    const onCancel = vi.fn<() => void>();

    const { unmount } = render(
      <InlineInput
        defaultValue="Alice"
        commitOnBlur
        aria-label="Display name"
        onCommit={onCommit}
        onCancel={onCancel}
      />,
    );

    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Display name' });
    await user.clear(input);
    await user.type(input, '  Bob  ');
    fireEvent.keyDown(input, { key: 'Enter' });
    fireEvent.blur(input);
    expect(onCommit).toHaveBeenCalledTimes(1);
    expect(onCommit).toHaveBeenCalledWith('Bob');
    expect(onCancel).not.toHaveBeenCalled();
    unmount();

    onCommit.mockClear();
    onCancel.mockClear();
    const { unmount: unmountCancel } = render(
      <InlineInput defaultValue="Alice" commitOnBlur aria-label="Name" onCommit={onCommit} onCancel={onCancel} />,
    );
    const emptyInput = screen.getByRole<HTMLInputElement>('textbox', { name: 'Name' });
    await user.clear(emptyInput);
    await user.type(emptyInput, '   ');
    fireEvent.blur(emptyInput);

    expect(onCancel).toHaveBeenCalledTimes(1);
    expect(onCommit).not.toHaveBeenCalled();
    unmountCancel();

    onCommit.mockClear();
    onCancel.mockClear();
    render(
      <InlineInput
        defaultValue="Alice"
        commitOnBlur
        allowEmpty
        trim={false}
        autoFocus={false}
        aria-label="Raw name"
        onCommit={onCommit}
        onCancel={onCancel}
      />,
    );
    const rawInput = screen.getByRole<HTMLInputElement>('textbox', { name: 'Raw name' });
    expect(document.activeElement).not.toBe(rawInput);
    await user.clear(rawInput);
    await user.type(rawInput, '  ');
    fireEvent.blur(rawInput);

    expect(onCommit).toHaveBeenCalledWith('  ');
    expect(onCancel).not.toHaveBeenCalled();
  });

  it('cancels on Escape with preventDefault and stops propagation to ancestor dialogs', () => {
    const onCommit = vi.fn<(nextValue: string) => void>();
    const onCancel = vi.fn<() => void>();
    const ancestorKeyDown = vi.fn<() => void>();

    render(
      <div role="presentation" onKeyDown={ancestorKeyDown}>
        <InlineInput
          defaultValue="Alice"
          commitOnBlur
          aria-label="Display name"
          onCommit={onCommit}
          onCancel={onCancel}
        />
      </div>,
    );

    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Display name' });
    const escapeEvent = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true });
    input.dispatchEvent(escapeEvent);

    expect(escapeEvent.defaultPrevented).toBe(true);
    expect(ancestorKeyDown).not.toHaveBeenCalled();
    expect(onCancel).toHaveBeenCalledTimes(1);
    expect(onCommit).not.toHaveBeenCalled();

    fireEvent.blur(input);
    expect(onCommit).not.toHaveBeenCalled();
    expect(onCancel).toHaveBeenCalledTimes(1);
  });

  it('ignores Enter and Escape while an IME composition is active', () => {
    const onCommit = vi.fn<(nextValue: string) => void>();
    const onCancel = vi.fn<() => void>();

    render(<InlineInput defaultValue="Alice" aria-label="IME name" onCommit={onCommit} onCancel={onCancel} />);

    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'IME name' });
    fireEvent.keyDown(input, { key: 'Enter', isComposing: true });
    fireEvent.keyDown(input, { key: 'Escape', isComposing: true });
    fireEvent.keyDown(input, { key: 'Enter', keyCode: 229 });
    fireEvent.keyDown(input, { key: 'Escape', keyCode: 229 });

    expect(onCommit).not.toHaveBeenCalled();
    expect(onCancel).not.toHaveBeenCalled();

    fireEvent.keyDown(input, { key: 'Enter' });
    expect(onCommit).toHaveBeenCalledWith('Alice');
  });

  it('lets keyboard users Tab from InlineEditField to Cancel without committing and locks controls while pending', async () => {
    const user = userEvent.setup();
    const onCommit = vi.fn<(nextValue: string) => void>();
    const onCancel = vi.fn<() => void>();

    const { rerender } = render(
      <div>
        <InlineEditField defaultValue="Alice" aria-label="Display name" onCommit={onCommit} onCancel={onCancel} />
        <button type="button">Outside</button>
      </div>,
    );

    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Display name' });
    const confirmBtn = screen.getByRole('button', { name: 'Confirm' });
    const cancelBtn = screen.getByRole('button', { name: 'Cancel' });
    const outsideBtn = screen.getByRole('button', { name: 'Outside' });

    await user.clear(input);
    await user.type(input, 'Draft');
    await user.tab();
    expect(document.activeElement).toBe(confirmBtn);
    await user.tab();
    expect(document.activeElement).toBe(cancelBtn);
    expect(onCommit).not.toHaveBeenCalled();

    await user.keyboard('{Enter}');
    expect(onCancel).toHaveBeenCalledTimes(1);
    expect(onCommit).not.toHaveBeenCalled();

    await user.tab();
    expect(document.activeElement).toBe(outsideBtn);

    rerender(
      <div>
        <InlineEditField
          defaultValue="Alice"
          pending
          aria-label="Display name"
          onCommit={onCommit}
          onCancel={onCancel}
        />
        <button type="button">Outside</button>
      </div>,
    );
    expect(screen.getByRole<HTMLInputElement>('textbox', { name: 'Display name' }).disabled).toBe(true);
    expect(screen.getByRole('button', { name: 'Confirm' }).getAttribute('aria-busy')).toBe('true');
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Cancel' }).disabled).toBe(true);
  });

  it('supports callback ref cleanup', () => {
    const captured: (HTMLInputElement | null)[] = [];
    const cleanupSpy = vi.fn<() => void>();

    const { unmount } = render(
      <InlineInput
        defaultValue="Heading"
        aria-label="Heading"
        onCommit={() => {}}
        ref={(node) => {
          captured.push(node);
          return cleanupSpy;
        }}
      />,
    );

    expect(captured).toHaveLength(1);
    expect(captured[0]).toBeInstanceOf(HTMLInputElement);

    unmount();
    expect(cleanupSpy).toHaveBeenCalledTimes(1);
  });
});
