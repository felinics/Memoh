import assert from 'node:assert/strict';
import { createHash, createPublicKey } from 'node:crypto';
import {
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  readlinkSync,
  rmSync,
  symlinkSync,
  writeFileSync,
} from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';

import { workspaceState } from '../../.mise/lib/workspace-state.mjs';

function fixture(t) {
  const home = mkdtempSync(join(tmpdir(), 'workspace-state-'));
  t.after(() => rmSync(home, { recursive: true, force: true }));
  const checkout = join(home, 'checkout');
  mkdirSync(checkout);
  const id = createHash('sha256').update(checkout).digest('hex');
  return { home, checkout, id };
}

const publicID = (key) => createPublicKey(key).export({ format: 'jwk' }).x;

test('use one signing identity per checkout and ignore relative state roots', (t) => {
  const { home, checkout, id } = fixture(t);
  const first = workspaceState(home, undefined, checkout);
  assert.equal(first.state, join(home, '.local', 'state', 'memoh', 'dev', 'workspace', id));
  assert.equal(publicID(workspaceState(home, 'relative', checkout).key), publicID(first.key));
  mkdirSync(checkout + '-other');
  assert.notEqual(publicID(workspaceState(home, '', checkout + '-other').key), publicID(first.key));
});

test('reuse the signing key and platform release record under an absolute XDG state root', (t) => {
  const { home, checkout, id } = fixture(t);
  const base = join(home, 'custom-state');
  const { state, key } = workspaceState(home, base, checkout);
  assert.equal(state, join(base, 'memoh', 'dev', 'workspace', id));
  assert.equal(key.asymmetricKeyType, 'ed25519');
  assert.equal(publicID(readFileSync(join(state, 'client.pem'))), publicID(key));
  const record = JSON.stringify({ release: 42, fingerprint: 'synthetic' });
  writeFileSync(join(state, 'linux-arm64.json'), record, { mode: 0o600 });

  const next = workspaceState(home, base, checkout);
  assert.equal(publicID(next.key), publicID(key));
  assert.equal(readFileSync(join(next.state, 'linux-arm64.json'), 'utf8'), record);
  assert.equal(existsSync(join(home, '.local', 'state')), false);
});

test('reject a malformed key or symlink without replacing it', (t) => {
  const { home, checkout } = fixture(t);
  const base = join(home, 'custom-state');
  const { state } = workspaceState(home, base, checkout);
  const pem = join(state, 'client.pem');
  writeFileSync(pem, 'invalid');
  assert.throws(() => workspaceState(home, base, checkout));
  assert.equal(readFileSync(pem, 'utf8'), 'invalid');
  rmSync(pem);
  symlinkSync('missing', pem);
  assert.throws(() => workspaceState(home, base, checkout), /Unsafe development signing path/);
  assert.equal(readlinkSync(pem), 'missing');
  assert.equal(existsSync(join(state, 'missing')), false);
});

test('reject a symlinked state root and paths inside the checkout', (t) => {
  const { home, checkout } = fixture(t);
  const base = join(home, 'custom-state');
  mkdirSync(base);
  symlinkSync(base, join(home, 'alias'));
  assert.throws(() => workspaceState(home, join(home, 'alias'), checkout), /Unsafe state directory/);
  assert.throws(() => workspaceState(home, checkout, checkout), /outside the checkout/);
  const parent = join(home, 'alias-to-checkout');
  symlinkSync(checkout, parent);
  assert.throws(() => workspaceState(home, join(parent, 'tmp'), checkout), /outside the checkout/);
  assert.equal(existsSync(join(checkout, 'tmp')), false);
});

test('reject signing state below relocated downloads even before the first build', (t) => {
  const { home, checkout } = fixture(t);
  const external = join(home, 'external');
  mkdirSync(external);
  const tmp = join(checkout, 'tmp');
  symlinkSync(external, tmp);
  const downloads = join(external, 'workspace-client');
  assert.throws(() => workspaceState(home, join(downloads, 'state'), checkout), /download directory/);
  assert.equal(existsSync(downloads), false);
  rmSync(tmp);
  mkdirSync(tmp);
  symlinkSync(external, join(tmp, 'workspace-client'));
  assert.throws(() => workspaceState(home, join(external, 'state'), checkout), /download directory/);
  assert.equal(existsSync(join(external, 'state')), false);
});
