import { defineConfig } from 'vitest/config'
import dotenv from 'dotenv'
import { fileURLToPath } from 'node:url'

dotenv.config()

const runtimeRoot = fileURLToPath(new URL('./packages/runtime', import.meta.url))
const repoRoot = fileURLToPath(new URL('.', import.meta.url))

export default defineConfig({
  test: {
    globals: true,
    env: process.env,
    testTimeout: 30_000,
    projects: [
      {
        root: runtimeRoot,
        test: {
          name: 'runtime',
          environment: 'node',
          include: ['test/**/*.test.ts'],
          env: process.env,
          // Windows filesystem integration tests launch native PowerShell ACL checks.
          testTimeout: process.platform === 'win32' ? 120_000 : 5_000,
          hookTimeout: process.platform === 'win32' ? 120_000 : 10_000,
        },
      },
      {
        root: repoRoot,
        test: {
          name: 'docker',
          include: ['docker/**/*.test.ts'],
          env: process.env,
          testTimeout: 15_000,
        },
      },
    ],
  },
})
