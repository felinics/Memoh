// Local development only. Keep one signing identity and release history per checkout.
import { createHash, createPrivateKey, generateKeyPairSync } from 'node:crypto';
import {
  lstatSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  realpathSync,
  renameSync,
  rmSync,
  writeFileSync,
} from 'node:fs';
import { basename, dirname, isAbsolute, join, relative, resolve, sep } from 'node:path';

export function checkPrivate(path, directory) {
  const info = lstatSync(path);
  const valid = directory ? info.isDirectory() : info.isFile() && info.nlink === 1;
  if (!valid || (process.getuid && (info.uid !== process.getuid() || (info.mode & 0o077) !== 0))) {
    throw new Error(`Unsafe development signing path: ${path}`);
  }
}

function readSigningKey(state) {
  const file = join(state, 'client.pem');
  checkPrivate(file, false);
  const key = createPrivateKey(readFileSync(file));
  if (key.asymmetricKeyType !== 'ed25519') throw new Error('Expected an Ed25519 development key');
  return key;
}

function initialize(parent, state) {
  const stage = mkdtempSync(join(parent, '.init-'));
  try {
    const { privateKey } = generateKeyPairSync('ed25519');
    writeFileSync(join(stage, 'client.pem'), privateKey.export({ format: 'pem', type: 'pkcs8' }), {
      flag: 'wx',
      mode: 0o600,
    });
    try {
      renameSync(stage, state);
    } catch (err) {
      // A concurrent build published its key first. Both builds read that key.
      if (err.code !== 'EEXIST' && err.code !== 'ENOTEMPTY') throw err;
    }
  } finally {
    rmSync(stage, { recursive: true, force: true });
  }
}

// Resolve existing ancestors before creating the state directory, including
// aliases that point back into the checkout or its public downloads.
function physicalPath(path) {
  let dir = resolve(path);
  const suffix = [];
  while (!lstatSync(dir, { throwIfNoEntry: false })) {
    if (dirname(dir) === dir) throw new Error('Cannot resolve state directory');
    suffix.unshift(basename(dir));
    dir = dirname(dir);
  }
  return join(realpathSync(dir), ...suffix);
}

export function workspaceState(home, xdgStateHome, checkout, assets = join(checkout, 'tmp', 'workspace-client')) {
  if (!isAbsolute(home)) throw new Error('Expected an absolute home directory');
  const base = isAbsolute(xdgStateHome || '') ? resolve(xdgStateHome) : join(home, '.local', 'state');
  const product = join(base, 'memoh');
  const dev = join(product, 'dev');
  const parent = join(dev, 'workspace');
  const id = createHash('sha256').update(checkout).digest('hex');
  const state = join(parent, id);
  const target = physicalPath(state);
  for (const boundary of [checkout, assets]) {
    const rel = relative(physicalPath(boundary), target);
    if (!isAbsolute(rel) && rel !== '..' && !rel.startsWith('..' + sep)) {
      throw new Error('Keep signing state outside the checkout and its download directory');
    }
  }
  for (const dir of [base, product]) {
    mkdirSync(dir, { recursive: true, mode: 0o700 });
    const info = lstatSync(dir);
    if (!info.isDirectory() || (process.getuid && (info.uid !== process.getuid() || (info.mode & 0o022) !== 0))) {
      throw new Error(`Unsafe state directory: ${dir}`);
    }
  }
  for (const dir of [dev, parent]) {
    mkdirSync(dir, { recursive: true, mode: 0o700 });
    checkPrivate(dir, true);
  }
  if (!lstatSync(state, { throwIfNoEntry: false })) initialize(parent, state);
  checkPrivate(state, true);
  return { state, key: readSigningKey(state) };
}
