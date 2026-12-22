import { createHash } from 'node:crypto';
import { cpSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import ts from 'typescript';
import { afterAll, describe, expect, test } from 'vitest';

/** The UI's directory, web/. */
const WEB = fileURLToPath(new URL('..', import.meta.url));

/** The design system's files, copied unchanged, by their path under web/, with their upstream sha256. */
const COPIED: Record<string, string> = {
  'src/theme.css': '72891d92890f4f48f38e6c440d469900589d5d53bc2b14abdc26d17e3dae020e',
  'src/motion.css': '2f2e3c055da032e47b5f0a919ba67bea412f5df9071fb9ba5c2c1c89a229e23d',
  'src/styles.css': 'd5672058ba96630d4f353a84472512ff19767183775aece9263dd48e2376f9c9',
  'src/components/ui/alert-dialog.tsx':
    'fc3279f25c2995318ccfb9bdeffa2803f1ba7b014166a3da5d84e39540f5a786',
  'src/components/ui/alert.tsx': 'ee4ca42ff901206252dd1157275378d43109a6ccb69b617366e62569382b1462',
  'src/components/ui/badge.tsx': '5edf0e5e66d7e43e74417676e082cb2749a0a79fe1a89076ba2bc025a6a6b0ba',
  'src/components/ui/button.tsx':
    '19c49b6a20529193cfd48647e8296012cc25f5e614f1fdbd52da57cf1f4f6814',
  'src/components/ui/card.tsx': 'c1ccfea7c072eb3a2a801b728bb6c205e693a967a7aeb26c7a2401c924a7a939',
  'src/components/ui/dropdown-menu.tsx':
    '7e236ea8c8b004327ce65c06855ea320f6b2c19abe805b78352ee0956ea6e592',
  'src/components/ui/input.tsx': '7e516e6c201390f383afdf08fde75bdaa0542eb8891b4207b26f1b150340530b',
  'src/components/ui/label.tsx': '67e99cc1d75c116b853188a79bdde3823946acccc228d16013157f1353b49022',
  'src/components/ui/native-select.tsx':
    'f44c07f9dd0d61135ab94c231e0df6f585c78e657b8dc044a657dd59feadc7a1',
  'src/components/ui/sonner.tsx':
    'fd35875c99de90ffac6aeff3b8a7c4af8f0410c4fdefd83bc149e4e1bf21826a',
  'src/components/ui/spinner.tsx':
    '4458ea392b32f439cd4c64b9593846f339370fa1295c04f9003f05c1f3386689',
  'src/components/ui/textarea.tsx':
    'b5e9106a51bcbf010bff2d60db47023f7813fd2b0eb92f22584f55050a9f2999',
  'src/components/BarChart.tsx': '727883880669fd09edc722011471e4e16bbb750d72c349857341a951b095e1af',
  'src/confirm.tsx': '3d3ec222cdac04c5ff975eb623bb64ed64bc2b61575caa28dc5f153b0ba40c47',
  'src/router.tsx': '6f8d1f1daf280b2bb3b4ef1aa2d68ddda02d05c3c1a1fa449e323e7f377f6522',
  'src/lib/utils.ts': 'f5da7c26b10efa3bc7e350030a7ee1e3776ec61ed14e25ade6ff2f2bd3332248',
  'src/hooks/use-animate-on-change.ts':
    '2104f96ddd2e60a02695f23354ff4e6e6aeca0339bf34ea8b715923af25e5585',
  'src/hooks/use-loaded.ts': '7b3fe995c08440c94b10b86ef97c6a5fe4577f00a2989ba0e5b9272b00c2cd20',
  'LICENSE.design-system': '8b0b12ddf78d17d219b78610d19b934ef7578c0868cb1e2b140811c0337931f9',
};

/** The upstream originals of the patched files, under web/design-system/upstream/. */
const ORIGINALS: Record<string, string> = {
  'AppShell.tsx': '58df452cbb8d1456df5218d4784e4c746cc8c09f9fb4baeec31a57b200734368',
  'Icon.tsx': '8a4b94f70035b4810d5ba9d0c4fdd4694db005fbccec6ceadb817082b09586ee',
  'components.json': 'a7d51034119ffcfad8ef5c9dfc8b6f6ac907249bb25c962a81af21fe1ca4d43f',
};

/** The patched files, by their path under web/, each from its original. */
const PATCHED = ['src/components/AppShell.tsx', 'src/components/Icon.tsx', 'components.json'];

/** The twelve components of upstream's components/ui. */
const UI = [
  'alert-dialog.tsx',
  'alert.tsx',
  'badge.tsx',
  'button.tsx',
  'card.tsx',
  'dropdown-menu.tsx',
  'input.tsx',
  'label.tsx',
  'native-select.tsx',
  'sonner.tsx',
  'spinner.tsx',
  'textarea.tsx',
];

const SIGN_OUT_COMMENT = 'Signing out is a POST';

/** AppShell's patches, the comment and form pair given apart: its text is read from the original. */
const APP_SHELL: [string, string][] = [
  ["import { useRef, type ReactNode } from 'react';", "import type { ReactNode } from 'react';"],
  ["import { getMe } from '../api';", "import { getMe, signOut } from '../api';"],
  ['  const signOut = useRef<HTMLFormElement>(null);\n', ''],
  ["navigate('/settings')", "navigate('/ui/settings')"],
  ['onSelect={() => signOut.current?.requestSubmit()}', 'onSelect={() => signOut()}'],
];

type Patch = { upstream: string; outpost: string };
type Lock = { repo: string; commit: string; patches: Record<string, Patch[]> };

const sha256 = (data: Buffer | string) => createHash('sha256').update(data).digest('hex');

function read(root: string, path: string): string | undefined {
  try {
    return readFileSync(join(root, path), 'utf8');
  } catch {
    return undefined;
  }
}

/** The custom properties theme.css defines. */
function tokens(theme: string): Set<string> {
  return new Set([...theme.matchAll(/(--[a-z0-9-]+)\s*:/g)].map((m) => m[1] as string));
}

/** The full text of the function `name`, its doc comment included, in a TypeScript source. */
function functionText(source: string, name: string): string | undefined {
  const file = ts.createSourceFile(
    'x.tsx',
    source,
    ts.ScriptTarget.Latest,
    true,
    ts.ScriptKind.TSX,
  );
  for (const s of file.statements) {
    if (ts.isFunctionDeclaration(s) && s.name?.text === name) {
      const doc = ts.getJSDocCommentsAndTags(s)[0];
      return source.slice(doc ? doc.getStart(file) : s.getStart(file), s.getEnd());
    }
  }
  return undefined;
}

/** The initializers of PATHS's entries, by key. */
function pathsEntries(source: string): Map<string, string> {
  const file = ts.createSourceFile(
    'x.tsx',
    source,
    ts.ScriptTarget.Latest,
    true,
    ts.ScriptKind.TSX,
  );
  const out = new Map<string, string>();
  const visit = (node: ts.Node) => {
    if (ts.isVariableDeclaration(node) && node.name.getText(file) === 'PATHS' && node.initializer) {
      let init = node.initializer;
      while (ts.isAsExpression(init) || ts.isParenthesizedExpression(init)) init = init.expression;
      if (ts.isObjectLiteralExpression(init)) {
        for (const p of init.properties) {
          if (ts.isPropertyAssignment(p))
            out.set(p.name.getText(file), p.initializer.getText(file));
        }
      }
    }
    ts.forEachChild(node, visit);
  };
  visit(file);
  return out;
}

/** Problems with Outpost's Mark: one doc comment and one statement drawing only allowed shapes and colours. */
function markProblems(text: string, theme: Set<string>): string[] {
  const file = ts.createSourceFile('m.tsx', text, ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);
  const problems: string[] = [];
  const [fn, ...rest] = file.statements;
  if (!fn || rest.length > 0 || !ts.isFunctionDeclaration(fn) || fn.name?.text !== 'Mark') {
    return ['the Mark patch is not one statement, the function Mark'];
  }
  if (!fn.modifiers?.some((m) => m.kind === ts.SyntaxKind.ExportKeyword)) {
    problems.push('Mark is not exported');
  }
  if (ts.getJSDocCommentsAndTags(fn).length !== 1) problems.push('Mark has not one doc comment');
  const comments = ts.getLeadingCommentRanges(text, 0) ?? [];
  if (comments.length !== 1) problems.push('the Mark patch has not one comment');
  if (fn.parameters.map((p) => p.getText(file)).join(', ') !== '{ size = 32 }: { size?: number }') {
    problems.push('Mark does not take { size = 32 }: { size?: number }');
  }
  const body = fn.body?.statements ?? ts.factory.createNodeArray();
  const ret = body.length === 1 && ts.isReturnStatement(body[0]!) ? body[0].expression : undefined;
  let root = ret;
  while (root && ts.isParenthesizedExpression(root)) root = root.expression;
  if (!root || !(ts.isJsxElement(root) || ts.isJsxSelfClosingElement(root))) {
    return [...problems, 'Mark does not return one element'];
  }
  const tag = (n: ts.JsxElement | ts.JsxSelfClosingElement) =>
    (ts.isJsxElement(n) ? n.openingElement : n).tagName.getText(file);
  if (tag(root) !== 'svg') problems.push('Mark does not return an svg element');
  const allowed = new Set(['svg', 'g', 'circle', 'rect', 'path']);
  const colour = (v: string) => {
    const m = /^var\((--[a-z0-9-]+)\)$/.exec(v);
    return v === 'none' || v === 'currentColor' || (m !== null && theme.has(m[1] as string));
  };
  const visit = (n: ts.Node) => {
    if (ts.isJsxElement(n) || ts.isJsxSelfClosingElement(n)) {
      if (!allowed.has(tag(n))) problems.push(`Mark draws a ${tag(n)}`);
      const attrs = (ts.isJsxElement(n) ? n.openingElement : n).attributes.properties;
      for (const a of attrs) {
        if (!ts.isJsxAttribute(a)) continue;
        const name = a.name.getText(file);
        if (name !== 'fill' && name !== 'stroke') continue;
        const v = a.initializer && ts.isStringLiteral(a.initializer) ? a.initializer.text : '';
        if (!colour(v)) problems.push(`Mark's ${name} ${v || a.getText(file)} is not a token`);
      }
    }
    if (ts.isJsxText(n) && n.getText(file).trim() !== '') problems.push('Mark holds text');
    ts.forEachChild(n, visit);
  };
  visit(root);
  return problems;
}

/** The problems of the design system's copy under root (a web/ directory), each naming its file. */
function check(root: string): string[] {
  const problems: string[] = [];
  for (const [path, want] of Object.entries(COPIED)) {
    const data = (() => {
      try {
        return readFileSync(join(root, path));
      } catch {
        return undefined;
      }
    })();
    if (!data) problems.push(`web/${path} is missing`);
    else if (sha256(data) !== want) problems.push(`web/${path} differs from upstream`);
  }
  const originals: Record<string, string> = {};
  for (const [base, want] of Object.entries(ORIGINALS)) {
    const text = read(root, `design-system/upstream/${base}`);
    if (text === undefined) problems.push(`web/design-system/upstream/${base} is missing`);
    else if (sha256(text) !== want) problems.push(`web/design-system/upstream/${base} differs`);
    else originals[base] = text;
  }
  const ui = (() => {
    try {
      return readdirSync(join(root, 'src/components/ui')).sort();
    } catch {
      return [];
    }
  })();
  for (const f of ui) if (!UI.includes(f)) problems.push(`web/src/components/ui/${f} is extra`);
  for (const f of UI) if (!ui.includes(f)) problems.push(`web/src/components/ui/${f} is missing`);

  const lockText = read(root, 'design-system.lock.json');
  if (lockText === undefined) return [...problems, 'web/design-system.lock.json is missing'];
  const lock = JSON.parse(lockText) as Lock;
  if (lock.commit !== '56ff781b194d452141641f6f25c73f8298d27331' || !lock.repo) {
    problems.push('web/design-system.lock.json names another commit');
  }
  const keys = Object.keys(lock.patches ?? {}).sort();
  if (keys.join() !== [...PATCHED].sort().join()) {
    problems.push(`web/design-system.lock.json patches ${keys.join(', ')}`);
  }
  for (const path of PATCHED) {
    const base = path.split('/').at(-1) as string;
    const patches = lock.patches?.[path] ?? [];
    let text = originals[base];
    if (text === undefined) continue;
    for (const [i, p] of patches.entries()) {
      const count = p.upstream ? text.split(p.upstream).length - 1 : 0;
      if (count !== 1) {
        problems.push(`web/${path} patch ${i + 1}'s upstream text occurs ${count} times`);
        break;
      }
      text = text.replace(p.upstream, () => p.outpost);
    }
    if (read(root, path) !== text)
      problems.push(`web/${path} is not its original with its patches`);
  }

  const original = originals['AppShell.tsx'];
  const shell = lock.patches?.['src/components/AppShell.tsx'] ?? [];
  if (original !== undefined) {
    const lines = original.split('\n');
    const at = lines.findIndex((l) => l.includes(SIGN_OUT_COMMENT));
    const pair = at >= 0 ? `${lines[at]}\n${lines[at + 1]}\n` : '';
    if (!pair.includes('action="/auth/signout"'))
      problems.push('AppShell.tsx has no sign-out form');
    const want = [...APP_SHELL, [pair, '']];
    const got = shell.map((p) => [p.upstream, p.outpost]);
    if (JSON.stringify(got) !== JSON.stringify(want)) {
      problems.push('web/src/components/AppShell.tsx has other patches than the six');
    }
  }
  const json = lock.patches?.['components.json'] ?? [];
  if (
    JSON.stringify(json) !==
    JSON.stringify([{ upstream: '"css": "src/web/theme.css"', outpost: '"css": "src/theme.css"' }])
  ) {
    problems.push('web/components.json has other patches than its css path');
  }
  const icon = lock.patches?.['src/components/Icon.tsx'] ?? [];
  const upstreamIcon = originals['Icon.tsx'];
  const theme = tokens(read(root, 'src/theme.css') ?? '');
  if (icon.length !== 2) problems.push(`web/src/components/Icon.tsx has ${icon.length} patches`);
  else if (upstreamIcon !== undefined) {
    const [mark, paths] = icon as [Patch, Patch];
    if (mark.upstream.trimEnd() !== functionText(upstreamIcon, 'Mark')) {
      problems.push("Icon.tsx's first patch is not upstream's whole Mark");
    }
    problems.push(...markProblems(mark.outpost, theme).map((p) => `Icon.tsx: ${p}`));
    if (paths.upstream !== 'const PATHS = {\n' || !paths.outpost.startsWith(paths.upstream)) {
      problems.push("Icon.tsx's second patch does not open PATHS");
    } else {
      const added = paths.outpost.slice(paths.upstream.length).split('\n').slice(0, -1);
      for (const line of added) {
        if (!/^ {2}[a-zA-Z]+: \[.*\],$/.test(line)) problems.push(`Icon.tsx adds ${line}`);
      }
      const before = pathsEntries(upstreamIcon);
      const after = pathsEntries(read(root, 'src/components/Icon.tsx') ?? '');
      for (const [k, v] of before) {
        if (after.get(k) !== v) problems.push(`Icon.tsx changes the icon ${k}`);
      }
    }
  }
  return problems;
}

/** A copy of web/'s design system files to change, removed after the tests. */
const copies: string[] = [];
function copy(): string {
  const dir = mkdtempSync(join(tmpdir(), 'outpost-ds-'));
  copies.push(dir);
  for (const path of [...Object.keys(COPIED), ...PATCHED, 'design-system.lock.json']) {
    cpSync(join(WEB, path), join(dir, path), { recursive: true });
  }
  cpSync(join(WEB, 'design-system'), join(dir, 'design-system'), { recursive: true });
  return dir;
}
afterAll(() => copies.forEach((d) => rmSync(d, { recursive: true, force: true })));

describe('TestDesignSystemUnchanged', () => {
  test('the copy is upstream at its commit with the recorded patches', () => {
    expect(check(WEB)).toEqual([]);
  });

  test('a changed byte in theme.css fails naming it', () => {
    const dir = copy();
    const theme = readFileSync(join(dir, 'src/theme.css'));
    theme[10] = theme[10] === 0x20 ? 0x21 : 0x20;
    writeFileSync(join(dir, 'src/theme.css'), theme);
    expect(check(dir)).toContain('web/src/theme.css differs from upstream');
  });

  test('an extra file in components/ui fails naming it', () => {
    const dir = copy();
    writeFileSync(join(dir, 'src/components/ui/switch.tsx'), 'export {};\n');
    expect(check(dir)).toContain('web/src/components/ui/switch.tsx is extra');
  });

  test('an extra patch fails naming its file', () => {
    const dir = copy();
    const lock = JSON.parse(readFileSync(join(dir, 'design-system.lock.json'), 'utf8')) as Lock;
    lock.patches['components.json']!.push({ upstream: '"rsc": false', outpost: '"rsc": true' });
    writeFileSync(join(dir, 'design-system.lock.json'), JSON.stringify(lock));
    expect(check(dir)).toContain('web/components.json has other patches than its css path');
  });

  test('a patch whose upstream text occurs twice fails naming it', () => {
    const dir = copy();
    const lock = JSON.parse(readFileSync(join(dir, 'design-system.lock.json'), 'utf8')) as Lock;
    lock.patches['src/components/AppShell.tsx']!.unshift({
      upstream: 'DropdownMenu',
      outpost: 'X',
    });
    writeFileSync(join(dir, 'design-system.lock.json'), JSON.stringify(lock));
    expect(check(dir).some((p) => p.startsWith('web/src/components/AppShell.tsx patch 1'))).toBe(
      true,
    );
  });
});
