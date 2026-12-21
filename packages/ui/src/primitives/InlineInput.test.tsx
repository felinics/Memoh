import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { createRef } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { InlineInput } from './InlineInput';

describe('InlineInput', () => {
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it('focuses and selects text on mount by default, forwards object refs, and supports inline vs field variants', () => {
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
    expect(input.className).toContain('bg-transparent');

    rerender(
      <InlineInput
        ref={ref}
        variant="field"
        aria-invalid
        defaultValue="Alice"
        aria-label="Display name"
        onCommit={onCommit}
      />,
    );
    expect(input.className).toContain('border-danger');
    expect(input.className).toContain('h-8');
  });

  it('commits trimmed value on Enter once and ignores subsequent blur', async () => {
    const user = userEvent.setup();
    const onCommit = vi.fn<(nextValue: string) => void>();
    const onCancel = vi.fn<() => void>();

    render(<InlineInput defaultValue="Alice" aria-label="Display name" onCommit={onCommit} onCancel={onCancel} />);

    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Display name' });
    await user.clear(input);
    await user.type(input, '  Bob  ');

    const enterEvent = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true });
    input.dispatchEvent(enterEvent);
    expect(enterEvent.defaultPrevented).toBe(true);
    expect(onCommit).toHaveBeenCalledTimes(1);
    expect(onCommit).toHaveBeenCalledWith('Bob');

    fireEvent.blur(input);
    expect(onCommit).toHaveBeenCalledTimes(1);
    expect(onCancel).not.toHaveBeenCalled();
  });

  it('cancels on Escape with preventDefault and settles once even if blur follows', () => {
    const onCommit = vi.fn<(nextValue: string) => void>();
    const onCancel = vi.fn<() => void>();

    render(<InlineInput defaultValue="Alice" aria-label="Display name" onCommit={onCommit} onCancel={onCancel} />);

    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Display name' });
    const escapeEvent = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true });
    input.dispatchEvent(escapeEvent);

    expect(escapeEvent.defaultPrevented).toBe(true);
    expect(onCancel).toHaveBeenCalledTimes(1);
    expect(onCommit).not.toHaveBeenCalled();

    fireEvent.blur(input);
    expect(onCommit).not.toHaveBeenCalled();
    expect(onCancel).toHaveBeenCalledTimes(1);
  });

  it('respects allowEmpty and trim options on blur', async () => {
    const user = userEvent.setup();
    const onCommit = vi.fn<(nextValue: string) => void>();
    const onCancel = vi.fn<() => void>();

    const { unmount } = render(
      <InlineInput defaultValue="Alice" aria-label="Name" onCommit={onCommit} onCancel={onCancel} />,
    );
    const input = screen.getByRole<HTMLInputElement>('textbox', { name: 'Name' });
    await user.clear(input);
    await user.type(input, '   ');
    fireEvent.blur(input);

    expect(onCancel).toHaveBeenCalledTimes(1);
    expect(onCommit).not.toHaveBeenCalled();
    unmount();

    onCommit.mockClear();
    onCancel.mockClear();
    render(
      <InlineInput
        defaultValue="Alice"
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

  it('renders an auto-sizing mirror span and supports callback ref cleanup', () => {
    const captured: (HTMLInputElement | null)[] = [];
    const cleanupSpy = vi.fn<() => void>();

    const { container, unmount } = render(
      <InlineInput
        defaultValue="Heading"
        autoSize
        wrapperClassName="custom-wrapper"
        aria-label="Heading"
        onCommit={() => {}}
        ref={(node) => {
          captured.push(node);
          return cleanupSpy;
        }}
      />,
    );

    const wrapper = container.querySelector('.custom-wrapper');
    expect(wrapper?.className).toContain('inline-grid');
    expect(wrapper?.querySelector('[aria-hidden="true"]')?.textContent).toBe('Heading');
    expect(captured).toHaveLength(1);
    expect(captured[0]).toBeInstanceOf(HTMLInputElement);

    unmount();
    expect(cleanupSpy).toHaveBeenCalledTimes(1);
  });
});
