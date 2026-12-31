// @ts-check
import { execFileSync } from 'node:child_process'
import { resolve } from 'node:path'
import { pathToFileURL } from 'node:url'
import { compile, paraglideVitePlugin } from '@inlang/paraglide-js'

/**
 * @param {string} webRoot
 * @param {'serve' | 'build'} command
 */
export function webBuildPlugins(webRoot, command) {
  const outdir = resolve(webRoot, 'src/paraglide')
  const translations = {
    project: resolve(webRoot, 'project.inlang'),
    outdir,
    outputStructure: /** @type {const} */ ('locale-modules'),
  }
  return [
    {
      name: 'memoh:verify-patched-deps',
      configResolved() {
        execFileSync(process.execPath, [resolve(webRoot, '../../scripts/check-patched-deps.mjs')], { stdio: 'inherit' })
      },
    },
    // Production builds must not persist absolute checkout paths in the project.
    command === 'build'
      ? { name: 'memoh:compile-translations', async buildStart() { await compile(translations) } }
      : paraglideVitePlugin(translations),
    {
      name: 'memoh:verify-translations',
      // Paraglide can emit empty modules after a plugin import warning.
      async generateBundle() {
        const { locales } = await import(pathToFileURL(resolve(outdir, 'runtime.js')).href)
        for (const locale of locales) {
          const messages = await import(pathToFileURL(resolve(outdir, 'messages', locale + '.js')).href)
          if (!Object.values(messages).some(value => typeof value === 'function')) {
            throw new Error('Paraglide generated no translations for ' + locale + '. Check the inlang plugins.')
          }
        }
      },
    },
  ]
}
