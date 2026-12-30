#!/usr/bin/env node

import { execFileSync } from 'node:child_process'
import { lstatSync, mkdtempSync, readdirSync, readFileSync, renameSync } from 'node:fs'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

const root = resolve(dirname(fileURLToPath(import.meta.url)), '..')
const ui = 'packages/ui'
const checkOnly = process.argv.includes('--check')
const stat = path => lstatSync(resolve(root, path), { throwIfNoEntry: false })
const git = (...args) => execFileSync('git', args, { cwd: root, encoding: 'utf8', stdio: ['ignore', 'pipe', 'inherit'] }).trim()

function initialize() {
  if (checkOnly)
    throw new Error('Missing packages/ui checkout. Run `mise run submodule-init` or `mise run setup`.')

  if (!stat('.gitmodules')?.isFile() || git('config', '--file', '.gitmodules', '--get', 'submodule.packages/ui.path') !== ui)
    throw new Error('Check the packages/ui entry in .gitmodules before initializing.')
  if (stat(git('rev-parse', '--git-path', 'modules/packages/ui')))
    throw new Error('Found existing packages/ui Git data. Inspect and save it before running `git submodule update --init --checkout -- packages/ui`.')

  // An inline workspace can leave ignored files behind after the gitlink lands.
  const path = join(root, ui)
  const entries = stat(ui) ? readdirSync(path) : []
  for (const name of entries) {
    const entry = stat(join(ui, name))
    if ((name === 'node_modules' && entry.isDirectory()) || (name === '.DS_Store' && entry.isFile()))
      continue
    throw new Error(`Inspect and move ${ui}/${name} aside, then run \`mise run submodule-init\`.`)
  }
  if (entries.length) {
    const backup = join(mkdtempSync(join(git('rev-parse', '--absolute-git-dir'), 'ui-backup-')), 'ui')
    renameSync(path, backup)
    console.warn(`Moved leftover files to ${backup}. To recover, move them back only after setting aside any new packages/ui checkout.`)
  }
  git('submodule', 'update', '--init', '--', ui)
  return entries.length > 0
}

function ensureUI() {
  for (const path of ['packages', ui]) {
    const entry = stat(path)
    if (entry && !entry.isDirectory())
      throw new Error(`Expected a directory at ${path}. Inspect it before continuing.`)
  }
  // Dev containers mount the sources but not necessarily the enclosing Git directory.
  const sourceOnly = checkOnly && process.env.MEMOH_UI_SOURCE_ONLY === '1'
  let migrated = false
  const repository = stat('.git')
  if (repository && !sourceOnly) {
    if (repository.isSymbolicLink())
      throw new Error('Inspect the unexpected .git symlink before continuing.')
    const link = /^160000 ([0-9a-f]+) 0\tpackages\/ui$/.exec(git('ls-files', '--stage', '--', ui))
    if (!link)
      throw new Error('Expected a single, resolved packages/ui gitlink in the index. Check `git status`.')
    if (!stat(`${ui}/.git`))
      migrated = initialize()
    const metadata = stat(`${ui}/.git`)
    if (!metadata?.isFile() && !metadata?.isDirectory())
      throw new Error('Inspect the missing or invalid packages/ui/.git before continuing.')
    // An explicit gitdir prevents Git from falling back to the parent checkout.
    const head = git(`--git-dir=${ui}/.git`, 'rev-parse', '--verify', 'HEAD')
    if (head !== link[1])
      throw new Error(`packages/ui is at ${head}; expected ${link[1]}. Inspect \`git -C packages/ui status\` and save local work before running \`git submodule update --init --checkout -- packages/ui\`.`)
  }
  const manifest = `${ui}/package.json`
  if (!stat(manifest)?.isFile() || JSON.parse(readFileSync(join(root, manifest), 'utf8')).name !== '@memohai/ui')
    throw new Error('Expected @memohai/ui in packages/ui/package.json. Check the checkout or use a complete release source archive.')
  if (migrated)
    console.log('UI checkout restored. Run `pnpm install` to restore dependencies.')
}

try {
  ensureUI()
} catch (error) {
  console.error(`Error: ${error.message}`)
  process.exitCode = 1
}
