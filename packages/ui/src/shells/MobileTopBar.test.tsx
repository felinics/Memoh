import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { UiLabelsProvider } from '../primitives/ui-labels';
import { MobileTopBar, MobileTopBarButton } from './MobileTopBar';

describe('MobileTopBar', () => {
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it('renders a sticky bar with back button using UiLabelsProvider default label and scroll-reactive hairline', () => {
    const onBack = vi.fn<() => void>();
    const { container, rerender } = render(
      <UiLabelsProvider labels={{ back: 'Return' }}>
        <MobileTopBar title="History" surface="modal" onBack={onBack} />
      </UiLabelsProvider>,
    );

    const header = container.querySelector('[data-slot="mobile-top-bar"]');
    expect(header?.className).toContain('bg-modal');
    expect(header?.className).toContain('border-transparent');
    expect(screen.getByRole('heading', { name: 'History' })).toBeTruthy();

    const backButton = screen.getByRole('button', { name: 'Return' });
    expect(backButton.className).toContain('size-11');
    fireEvent.click(backButton);
    expect(onBack).toHaveBeenCalledTimes(1);

    rerender(
      <UiLabelsProvider labels={{ back: 'Return' }}>
        <MobileTopBar title="History" surface="page" scrolled backLabel="Back to list" onBack={onBack} />
      </UiLabelsProvider>,
    );

    expect(header?.className).toContain('bg-page');
    expect(header?.className).toContain('border-line');
    expect(screen.getByRole('button', { name: 'Back to list' })).toBeTruthy();
  });

  it('supports custom leading/trailing MobileTopBarButton slots and renderTitle callback', () => {
    const onClose = vi.fn<() => void>();
    render(
      <MobileTopBar
        titleAlign="start"
        leading={
          <MobileTopBarButton label="Close" onClick={onClose}>
            <span>x</span>
          </MobileTopBarButton>
        }
        trailing={
          <MobileTopBarButton label="More">
            <span>...</span>
          </MobileTopBarButton>
        }
        renderTitle={(titleClass) => <span className={titleClass}>Custom heading</span>}
      />,
    );

    expect(screen.getByText('Custom heading').className).toContain('font-semibold');
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    expect(onClose).toHaveBeenCalledTimes(1);
    expect(screen.getByRole('button', { name: 'More' })).toBeTruthy();
  });
});
