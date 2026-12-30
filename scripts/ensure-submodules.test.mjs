import assert from 'node:assert/strict'
import { execFileSync, spawnSync } from 'node:child_process'
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, symlinkSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'
import { fileURLToPath } from 'node:url'

const source = fileURLToPath(new URL('../packages/ui', import.meta.url))
const env = { ...process.env, GIT_ALLOW_PROTOCOL: 'file' }
for (const name of execFileSync('git', ['rev-parse', '--local-env-vars'], { encoding: 'utf8' }).trim().split('\n'))
  delete env[name]
delete env.MEMOH_UI_SOURCE_ONLY

function fixture(t, archive = false) {
  const cwd = mkdtempSync(join(tmpdir(), 'ui-check-'))
  t.after(() => rmSync(cwd, { recursive: true, force: true }))
  const ui = join(cwd, 'packages/ui')
  const script = 'scripts/ensure-submodules.mjs'
  mkdirSync(ui, { recursive: true })
  mkdirSync(join(cwd, 'scripts'))
  copyFileSync(new URL('./ensure-submodules.mjs', import.meta.url), join(cwd, script))
  const options = { cwd, env, encoding: 'utf8' }
  const git = (...args) => execFileSync('git', args, options).trim()
  const run = (...args) => spawnSync(process.execPath, [script, ...args], options)
  if (!archive) {
    git('init', '-q')
    const pin = git('-C', source, 'rev-parse', 'HEAD')
    git('update-index', '--add', '--cacheinfo', `160000,${pin},packages/ui`)
    writeFileSync(join(cwd, '.gitmodules'), '[submodule "packages/ui"]\npath = packages/ui\nurl = unused\n')
    git('config', 'submodule.packages/ui.url', source)
    git('config', 'submodule.recurse', 'false')
  }
  return { cwd, ui, git, run }
}

test('check is read-only; init preserves ignored leftovers, mirror and recursion preferences', t => {
  const { cwd, ui, git, run } = fixture(t)
  mkdirSync(join(ui, 'node_modules'))
  writeFileSync(join(ui, '.DS_Store'), 'original')
  assert.equal(run('--check').status, 1)
  assert.equal(existsSync(join(ui, '.git')), false)
  assert.ok(existsSync(join(ui, 'node_modules')))
  assert.equal(readFileSync(join(ui, '.DS_Store'), 'utf8'), 'original')
  const result = run()
  assert.equal(result.status, 0, result.stderr)
  assert.match(result.stdout, /pnpm install/)
  const backups = readdirSync(join(cwd, '.git')).filter(name => name.startsWith('ui-backup-'))
  assert.equal(backups.length, 1)
  const saved = join(cwd, '.git', backups[0], 'ui')
  assert.equal(readFileSync(join(saved, '.DS_Store'), 'utf8'), 'original')
  assert.ok(existsSync(join(saved, 'node_modules')))
  assert.ok(result.stderr.includes(backups[0]))
  assert.equal(run('--check').status, 0)
  assert.equal(git('config', 'submodule.packages/ui.url'), source)
  assert.equal(git('config', 'submodule.recurse'), 'false')
})

test('a changed index pin blocks both commands without disturbing the UI branch or local edits', t => {
  const { ui, git, run } = fixture(t)
  const result = run()
  assert.equal(result.status, 0, result.stderr)
  git('-C', ui, 'switch', '-q', '-c', 'local-ui')
  writeFileSync(join(ui, 'notes'), 'work')
  const other = git('-C', join(source, '../..'), 'rev-parse', 'HEAD')
  git('update-index', '--cacheinfo', `160000,${other},packages/ui`)
  for (const args of [['--check'], []]) {
    const stale = run(...args)
    assert.equal(stale.status, 1)
    assert.ok(stale.stderr.includes(other))
  }
  assert.equal(git('-C', ui, 'branch', '--show-current'), 'local-ui')
  assert.equal(readFileSync(join(ui, 'notes'), 'utf8'), 'work')
})

test('unknown files and symlinks are never relocated', t => {
  const { ui, run } = fixture(t)
  writeFileSync(join(ui, 'local.txt'), 'work')
  assert.equal(run().status, 1)
  assert.equal(readFileSync(join(ui, 'local.txt'), 'utf8'), 'work')
  const linked = fixture(t)
  symlinkSync(ui, join(linked.ui, 'node_modules'), 'junction')
  assert.equal(linked.run().status, 1)
  assert.deepEqual(readdirSync(linked.ui), ['node_modules'])
})

test('source archives require the UI package, not just a manifest', t => {
  const { ui, run } = fixture(t, true)
  assert.equal(run('--check').status, 1)
  writeFileSync(join(ui, 'package.json'), '{"name":"unrelated"}')
  assert.equal(run('--check').status, 1)
  writeFileSync(join(ui, 'package.json'), '{"name":"@memohai/ui"}')
  assert.equal(run('--check').status, 0)
  assert.equal(run().status, 0)
})
