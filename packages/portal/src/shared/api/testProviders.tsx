import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, type RenderOptions, type RenderResult } from '@testing-library/react';
import type { ReactNode } from 'react';
import { PortalErrorProvider } from './errorContext';

export function createTestQueryClient(): QueryClient {
  return new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  });
}

export interface RenderWithPortalProvidersResult extends RenderResult {
  readonly queryClient: QueryClient;
}

export function renderWithPortalProviders(
  ui: ReactNode,
  queryClient: QueryClient = createTestQueryClient(),
  options?: Omit<RenderOptions, 'wrapper'>,
): RenderWithPortalProvidersResult {
  return {
    queryClient,
    ...render(
      <PortalErrorProvider>
        <QueryClientProvider client={queryClient}>{ui}</QueryClientProvider>
      </PortalErrorProvider>,
      options,
    ),
  };
}
