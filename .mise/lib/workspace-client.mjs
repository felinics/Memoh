// Local development only. Use the same offline packager and verification step as a release.
import { execFileSync } from 'node:child_process';
import { createHash, createPrivateKey, createPublicKey, generateKeyPairSync, sign } from 'node:crypto';
import { lstatSync, mkdirSync, mkdtempSync, readFileSync, renameSync, rmSync, writeFileSync } from 'node:fs';
import { homedir } from 'node:os';
import { join, resolve } from 'node:path';

process.umask(0o077);
const moduleDir = resolve(import.meta.dirname, '../..');
const assets = resolve('tmp/workspace-client');
const hash = (data) => createHash('sha256').update(data).digest('hex');
const state = join(homedir(), '.memoh-dev', hash(process.cwd()));
const port = process.env.DEV_PUBLIC_PORT || '18080';
if (!/^[1-9]\d{0,4}$/.test(port) || Number(port) > 65535) throw new Error('Invalid DEV_PUBLIC_PORT');
const tunnel = process.env.DEV_WEB_TUNNEL_HOST;
if (tunnel && !/^[a-z0-9.-]+$/i.test(tunnel)) throw new Error('Invalid DEV_WEB_TUNNEL_HOST');
const origin = tunnel ? `https://${tunnel}` : `http://localhost:${port}`;
const host = execFileSync('go', ['env', 'GOHOSTOS', 'GOHOSTARCH'], { encoding: 'utf8' }).trim().split(/\s+/).join('-');
const targets = new Set((process.env.DEV_WORKSPACE_TARGETS || host).split(','));
for (const target of targets) {
  if (!/^(darwin|linux|windows)-(amd64|arm64)$/.test(target)) throw new Error(`Unsupported client target: ${target}`);
}

function checkPrivate(path, directory) {
  const info = lstatSync(path);
  const valid = directory ? info.isDirectory() : info.isFile() && info.nlink === 1;
  if (!valid || (process.getuid && (info.uid !== process.getuid() || (info.mode & 0o077) !== 0))) {
    throw new Error(`Unsafe development signing path: ${path}`);
  }
}

// Keep one trust anchor per checkout across Air restarts. Never import a release signing key.
function signingKey() {
  for (const dir of [join(homedir(), '.memoh-dev'), state]) {
    mkdirSync(dir, { recursive: true, mode: 0o700 });
    checkPrivate(dir, true);
  }
  const file = join(state, 'client.pem');
  if (!lstatSync(file, { throwIfNoEntry: false })) {
    const { privateKey } = generateKeyPairSync('ed25519');
    writeFileSync(file, privateKey.export({ format: 'pem', type: 'pkcs8' }), { flag: 'wx', mode: 0o600 });
  }
  checkPrivate(file, false);
  const key = createPrivateKey(readFileSync(file));
  if (key.asymmetricKeyType !== 'ed25519') throw new Error('Expected an Ed25519 development key');
  return key;
}

const key = signingKey();
const pub = Buffer.from(createPublicKey(key).export({ format: 'jwk' }).x, 'base64url').toString('base64');
const dist = (...args) =>
  execFileSync('bash', ['.mise/tasks/workspace/dist.sh', ...args], { cwd: moduleDir, stdio: 'inherit' });

function build(target, stage) {
  const [os, arch] = target.split('-');
  const source = `${origin}/downloads/${target}/manifest.json`;
  // Resolve client-only dependencies before the offline build. Include transitive Go inputs,
  // not the repository commit: editing a local source file must produce a new release.
  const env = {
    ...process.env,
    GOWORK: 'off',
    GOENV: 'off',
    GOFLAGS: '',
    GOTOOLCHAIN: 'local',
    CGO_ENABLED: '0',
    GOOS: os,
    GOARCH: arch,
  };
  for (const name of ['GOAMD64', 'GOARM64', 'GOEXPERIMENT']) delete env[name];
  const ids = execFileSync(
    'go',
    [
      'list',
      '-deps',
      '-export',
      '-mod=readonly',
      '-trimpath',
      '-buildvcs=false',
      '-f',
      '{{.BuildID}}',
      './daemon/launcher',
      './cli/memoh',
    ],
    {
      cwd: moduleDir,
      env,
    },
  );
  const fingerprint = hash(`${pub}:${source}:${ids}`);
  const record = join(state, `${target}.json`);
  let last = {};
  if (lstatSync(record, { throwIfNoEntry: false })) {
    checkPrivate(record, false);
    last = JSON.parse(readFileSync(record, 'utf8'));
  }
  const release = last.fingerprint === fingerprint ? last.release : Math.max(Date.now(), (last.release || 0) + 1);
  const dir = join(stage, target);
  console.error(`Building signed development client ${target} (${release})`);
  dist('prepare', String(release), os, arch, source, pub, dir);
  const signature = join(dir, 'signature');
  writeFileSync(signature, sign(null, readFileSync(join(dir, 'payload.json')), key), { flag: 'wx' });
  dist('seal', dir, signature);

  // Publish only verified artifacts. A manifest must never point at a missing program.
  const archive = `memoh-${release}-${target}.tar.gz`;
  const core = join('versions', String(release), os === 'windows' ? 'memoh-core.exe' : 'memoh-core');
  mkdirSync(join(assets, target, 'versions', String(release)), { recursive: true });
  renameSync(join(dir, core), join(assets, target, core));
  renameSync(join(dir, archive), join(assets, archive));
  renameSync(join(dir, 'manifest.json'), join(assets, target, 'manifest.json'));
  const pending = `${record}.${process.pid}`;
  writeFileSync(pending, JSON.stringify({ fingerprint, release }), { flag: 'wx', mode: 0o600 });
  renameSync(pending, record);
  return `${hash(readFileSync(join(assets, archive)))}  ${archive}\n`;
}

mkdirSync(assets, { recursive: true });
const stage = mkdtempSync(resolve('tmp/.workspace-build-'));
try {
  const sums = [...targets].map((target) => build(target, stage)).join('');
  writeFileSync(join(stage, 'SHA256SUMS.txt'), sums);
  renameSync(join(stage, 'SHA256SUMS.txt'), join(assets, 'SHA256SUMS.txt'));
} finally {
  rmSync(stage, { recursive: true, force: true });
}
