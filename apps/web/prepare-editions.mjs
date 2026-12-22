import { existsSync, mkdirSync, readFileSync, readdirSync, writeFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { execFileSync } from 'node:child_process'
import { fileURLToPath } from 'node:url'

function editionDirs(root) {
  const editions = resolve(root, 'src/editions')
  return readdirSync(editions, { withFileTypes: true })
    .filter(entry => entry.isDirectory())
    .map(entry => resolve(editions, entry.name))
}

// Compile one catalog per locale so an edition can override shared copy without
// leaving references to an optional directory in the inlang project.
export function prepareMessages(root) {
  const output = resolve(root, '.edition-messages')
  mkdirSync(output, { recursive: true })
  const dirs = [root, ...editionDirs(root)]
  for (const locale of readdirSync(resolve(root, 'messages'))) {
    if (!locale.endsWith('.json')) continue
    const merged = {}
    for (const dir of dirs) {
      const source = resolve(dir, 'messages', locale)
      if (existsSync(source)) Object.assign(merged, JSON.parse(readFileSync(source, 'utf8')))
    }
    const path = resolve(output, locale)
    const content = JSON.stringify(merged)
    if (!existsSync(path) || readFileSync(path, 'utf8') !== content) writeFileSync(path, content)
  }
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const root = fileURLToPath(new URL('.', import.meta.url))
  if (process.argv[2] === 'install') {
    // Edition dependencies have independent lockfiles and disappear with their source.
    for (const dir of editionDirs(root)) {
      if (!existsSync(resolve(dir, 'package.json'))) continue
      execFileSync(process.execPath, [process.env.npm_execpath, 'install', '--ignore-workspace', '--frozen-lockfile', '--ignore-scripts'], { cwd: dir, stdio: 'inherit' })
    }
  } else {
    prepareMessages(root)
  }
}
