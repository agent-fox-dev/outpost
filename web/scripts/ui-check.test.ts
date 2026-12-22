import { execFile } from 'node:child_process';
import {
  cpSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  readdirSync,
  rmSync,
  writeFileSync,
} from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';
import { afterAll, describe, expect, test } from 'vitest';
import { compareDirs } from './ui-check.mjs';

const SCRIPT = fileURLToPath(new URL('./ui-check.mjs', import.meta.url));
const DIST = fileURLToPath(new URL('../../internal/web/dist', import.meta.url));

const dirs: string[] = [];
function tempDir(): string {
  const dir = mkdtempSync(join(tmpdir(), 'outpost-ui-check-'));
  dirs.push(dir);
  return dir;
}
afterAll(() => dirs.forEach((d) => rmSync(d, { recursive: true, force: true })));

/** A small built UI: an index, two assets and a file whose name begins with _. */
function fixture(): string {
  const dir = tempDir();
  mkdirSync(join(dir, 'assets'));
  writeFileSync(join(dir, 'index.html'), '<!doctype html><script src="/ui/assets/a.js"></script>');
  writeFileSync(join(dir, 'assets/a.js'), 'console.log(1);\n');
  writeFileSync(join(dir, 'assets/b.css'), 'body{margin:0}\n');
  writeFileSync(join(dir, 'assets/_c.js'), 'export {};\n');
  return dir;
}

function copyOf(dir: string): string {
  const out = tempDir();
  cpSync(dir, out, { recursive: true });
  return out;
}

/** Flips one byte of a file. */
function flip(path: string) {
  const data = readFileSync(path);
  data[0] = data[0] === 0x20 ? 0x21 : 0x20;
  writeFileSync(path, data);
}

describe('ui-check', () => {
  test('two copies of one tree compare equal', () => {
    const a = fixture();
    expect(compareDirs(a, copyOf(a))).toBeNull();
  });

  test('a changed byte names its path', () => {
    const a = fixture();
    const b = copyOf(a);
    flip(join(b, 'assets/b.css'));
    expect(compareDirs(a, b)).toBe('assets/b.css');
  });

  test('a file on one side only names its path', () => {
    const a = fixture();
    const b = copyOf(a);
    rmSync(join(b, 'assets/_c.js'));
    expect(compareDirs(a, b)).toBe('assets/_c.js');
    writeFileSync(join(b, 'assets/_c.js'), 'export {};\n');
    writeFileSync(join(b, 'extra.txt'), 'x');
    expect(compareDirs(a, b)).toBe('extra.txt');
  });

  test('the script passes on the committed build and fails on a changed asset', async () => {
    const run = promisify(execFile);
    const good = copyOf(DIST);
    await expect(run('node', [SCRIPT, '--dist', good])).resolves.toBeDefined();

    const bad = copyOf(DIST);
    const asset = readdirSync(join(bad, 'assets')).find((f) => f.endsWith('.js')) as string;
    flip(join(bad, 'assets', asset));
    const failed = await run('node', [SCRIPT, '--dist', bad]).then(
      () => undefined,
      (e: { code: number; stdout: string; stderr: string }) => e,
    );
    expect(failed?.code).toBe(1);
    expect(`${failed?.stdout}${failed?.stderr}`).toContain(`assets/${asset}`);
  }, 120_000);
});
