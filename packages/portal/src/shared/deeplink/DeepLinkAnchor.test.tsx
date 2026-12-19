import {
  Outlet,
  RouterProvider,
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
} from '@tanstack/react-router';
import { cleanup, fireEvent, render, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { DeepLinkAnchor } from './DeepLinkAnchor';

function renderWithRouter(initialEntry: string, reducedMotion = false) {
  vi.spyOn(window, 'matchMedia').mockImplementation(
    (query: string) =>
      ({
        matches: reducedMotion && query === '(prefers-reduced-motion: reduce)',
        media: query,
        onchange: null,
        addListener: () => undefined,
        removeListener: () => undefined,
        addEventListener: () => undefined,
        removeEventListener: () => undefined,
        dispatchEvent: () => false,
      }) as MediaQueryList,
  );

  const rootRoute = createRootRoute({ component: () => <Outlet /> });
  const settingsRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/settings/account',
    component: () => (
      <div>
        <DeepLinkAnchor id="account.profile">
          <h2>Profile Card</h2>
        </DeepLinkAnchor>
        <DeepLinkAnchor id="account.security.mfa">
          <h2>MFA Card</h2>
        </DeepLinkAnchor>
      </div>
    ),
  });

  const router = createRouter({
    routeTree: rootRoute.addChildren([settingsRoute]),
    history: createMemoryHistory({ initialEntries: [initialEntry] }),
  });

  const view = render(<RouterProvider router={router} />);
  return { ...view, router };
}

describe('DeepLinkAnchor', () => {
  beforeEach(() => {
    vi.restoreAllMocks();
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it('scrolls smoothly, moves focus with temporary tabIndex=-1, applies highlight surviving ?focus= scrub, and cancels highlight on keydown', async () => {
    const scrollIntoViewMock = vi.fn<(arg?: boolean | ScrollIntoViewOptions) => void>();
    Element.prototype.scrollIntoView = scrollIntoViewMock;

    const { container, router } = renderWithRouter('/settings/account?tab=security&focus=account.security.mfa', false);

    const anchor = await waitFor(() => {
      const node = container.querySelector<HTMLElement>('[data-deeplink-anchor="account.security.mfa"]');
      expect(node).toBeTruthy();
      return node!;
    });

    await waitFor(() => {
      expect(scrollIntoViewMock).toHaveBeenCalledWith({
        behavior: 'smooth',
        block: 'start',
        inline: 'nearest',
      });
      expect(document.activeElement).toBe(anchor);
      expect(anchor.getAttribute('tabindex')).toBe('-1');
      expect(anchor.getAttribute('data-deeplink-highlight')).toBe('true');
      // ?focus= is scrubbed while preserving other query parameters.
      expect(router.state.location.searchStr).toBe('?tab=security');
    });

    // Temporary tabIndex=-1 is removed on blur.
    fireEvent.blur(anchor);
    expect(anchor.hasAttribute('tabindex')).toBe(false);

    // Highlight cancels early on user keydown.
    fireEvent.keyDown(window, { key: 'Tab' });
    expect(anchor.hasAttribute('data-deeplink-highlight')).toBe(false);
  });

  it('uses auto scroll behavior under prefers-reduced-motion and supports #hash anchors', async () => {
    const scrollIntoViewMock = vi.fn<(arg?: boolean | ScrollIntoViewOptions) => void>();
    Element.prototype.scrollIntoView = scrollIntoViewMock;

    const { container } = renderWithRouter('/settings/account#account.profile', true);

    await waitFor(() => {
      expect(scrollIntoViewMock).toHaveBeenCalledWith({
        behavior: 'auto',
        block: 'start',
        inline: 'nearest',
      });
    });

    const anchor = container.querySelector<HTMLElement>('[data-deeplink-anchor="account.profile"]');
    expect(anchor?.getAttribute('data-deeplink-highlight')).toBe('true');

    // Pointer interaction cancels highlight early.
    fireEvent.pointerDown(window);
    expect(anchor?.hasAttribute('data-deeplink-highlight')).toBe(false);
  });

  it('renders zero extra chrome or button elements inside DeepLinkAnchor', async () => {
    const { container } = renderWithRouter('/settings/account', false);

    const anchor = await waitFor(() => {
      const node = container.querySelector<HTMLElement>('[data-deeplink-anchor="account.profile"]');
      expect(node).toBeTruthy();
      return node!;
    });

    expect(anchor.querySelectorAll('button')).toHaveLength(0);
    expect(anchor.children).toHaveLength(1);
    expect(anchor.firstElementChild?.tagName).toBe('H2');
  });
});
