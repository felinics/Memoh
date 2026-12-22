import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { Slider } from './Slider';

afterEach(() => {
  cleanup();
});

describe('Slider', () => {
  it('renders an accessible range input and reports value updates', () => {
    const onValueChange = vi.fn<(value: number) => void>();
    render(
      <Slider
        value={1.5}
        min={1}
        max={3}
        step={0.1}
        aria-label="Zoom"
        aria-valuetext="150%"
        onValueChange={onValueChange}
      />,
    );

    const slider = screen.getByRole<HTMLInputElement>('slider', { name: 'Zoom' });
    expect(slider.value).toBe('1.5');
    expect(slider.getAttribute('aria-valuetext')).toBe('150%');

    fireEvent.change(slider, { target: { value: '2' } });
    expect(onValueChange).toHaveBeenCalledWith(2);
  });

  it('marks the nested input disabled when disabled=true', () => {
    render(<Slider value={1} min={1} max={3} disabled aria-label="Zoom" onValueChange={vi.fn<() => void>()} />);
    expect(screen.getByRole<HTMLInputElement>('slider', { name: 'Zoom' }).disabled).toBe(true);
  });
});
