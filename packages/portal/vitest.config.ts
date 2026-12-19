import { availableParallelism } from 'node:os';
import react from '@vitejs/plugin-react';
import { defineConfig } from 'vitest/config';
import { createDirectLucideIconsPlugin } from './vitestPlugins.ts';

export default defineConfig({
  plugins: [createDirectLucideIconsPlugin(import.meta.url), react()],
  test: {
    passWithNoTests: false,
    setupFiles: ['./vitest.setup.ts'],
    maxWorkers: process.env.CI ? Math.max(2, availableParallelism() - 1) : undefined,
    projects: [
      {
        extends: true,
        test: {
          name: 'node',
          environment: 'node',
          include: ['src/**/*.test.ts'],
        },
      },
      {
        extends: true,
        test: {
          name: 'dom',
          environment: 'happy-dom',
          globals: true,
          include: ['src/**/*.test.tsx'],
        },
      },
    ],
  },
});
