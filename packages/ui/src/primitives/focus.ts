import type { RefObject } from 'react';

export interface ReturnFocusOnKeyboardOptions {
  /**
   * When `true` at dismissal time, suppresses focus restoration once and resets to `false`
   * (for example when a menu item opens an auto-focused inline input or dialog).
   */
  readonly skipRef?: RefObject<boolean>;
}

/**
 * Restore focus to the trigger or previous element only on keyboard dismissal.
 * Prevents browsers from lighting up `:focus-visible` rings on triggers when
 * menus, popovers, selects, or dialogs are closed via mouse, touch, or pen.
 */
export function returnFocusOnKeyboard(closeType: string): boolean {
  return closeType === 'keyboard';
}

/**
 * Creates a Base UI `finalFocus` callback that restores focus to `ref.current`
 * (falling back to the default trigger when `ref?.current` is null) only on keyboard dismissal.
 */
export function createReturnFocusOnKeyboard(
  ref?: RefObject<HTMLElement | null>,
  options?: ReturnFocusOnKeyboardOptions,
): (closeType: string) => boolean | HTMLElement {
  return (closeType: string) => {
    if (options?.skipRef?.current) {
      options.skipRef.current = false;
      return false;
    }
    if (closeType !== 'keyboard') {
      return false;
    }
    return ref?.current ?? true;
  };
}
