// Checks that internal/web/dist is the build of web/ as it stands: builds
// the UI with Vite into a temporary directory and compares the two byte for
// byte. `node web/scripts/ui-check.mjs [--dist <dir>]`; a relative --dist is
// resolved against the current directory. Exits 1 naming the first path that
// differs.
import { mkdtempSync, readFileSync, readdirSync, rmSync, statSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, relative, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const WEB = fileURLToPath(new URL('..', import.meta.url));
const DIST = fileURLToPath(new URL('../../internal/web/dist', import.meta.url));

/**
 * The paths of the files under dir, relative to it, with / as separator.
 * @param {string} dir
 * @returns {string[]}
 */
function files(dir) {
  /** @type {string[]} */
  const out = [];
  /** @param {string} d */
  const walk = (d) => {
    for (const name of readdirSync(d)) {
      const path = join(d, name);
      if (statSync(path).isDirectory()) walk(path);
      else out.push(relative(dir, path).split('\\').join('/'));
    }
  };
  walk(dir);
  return out.sort();
}

/**
 * The first path, in sorted order, that is in only one of the two trees or
 * whose bytes differ between them; null when the trees are the same.
 * @param {string} a
 * @param {string} b
 * @returns {string | null}
 */
export function compareDirs(a, b) {
  const left = new Set(files(a));
  const right = new Set(files(b));
  for (const path of [...new Set([...left, ...right])].sort()) {
    if (!left.has(path) || !right.has(path)) return path;
    if (!readFileSync(join(a, path)).equals(readFileSync(join(b, path)))) return path;
  }
  return null;
}

/** The --dist argument, or the repository's internal/web/dist. */
function distArg() {
  const at = process.argv.indexOf('--dist');
  if (at < 0) return DIST;
  const value = process.argv[at + 1];
  if (!value) {
    console.error('ui-check: --dist needs a directory');
    process.exit(2);
  }
  return resolve(process.cwd(), value);
}

async function main() {
  const dist = distArg();
  const out = mkdtempSync(join(tmpdir(), 'outpost-ui-'));
  try {
    // Built as `vite build` builds it, whatever NODE_ENV the caller has (a
    // test runner sets it to test, which would build React for development).
    process.env.NODE_ENV = 'production';
    const { build } = await import('vite');
    await build({
      root: WEB,
      mode: 'production',
      logLevel: 'error',
      build: { outDir: out, emptyOutDir: true },
    });
    const differs = compareDirs(out, dist);
    if (differs !== null) {
      console.error(`ui-check: ${dist} is not the build of web/: ${differs} differs; run make ui`);
      process.exit(1);
    }
  } finally {
    rmSync(out, { recursive: true, force: true });
  }
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  await main();
}
