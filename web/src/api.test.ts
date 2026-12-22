import { readFileSync, readdirSync, statSync } from 'node:fs';
import { join, relative } from 'node:path';
import { fileURLToPath } from 'node:url';
import ts from 'typescript';
import { parse } from 'yaml';
import { afterEach, beforeEach, describe, expect, test, vi } from 'vitest';

const SRC = fileURLToPath(new URL('.', import.meta.url));
const OPENAPI = fileURLToPath(new URL('../../api/openapi.yaml', import.meta.url));

/** The design system's files under web/src, which the scan leaves out. */
const DESIGN_SYSTEM = new Set([
  'theme.css',
  'motion.css',
  'styles.css',
  'components/BarChart.tsx',
  'components/AppShell.tsx',
  'components/Icon.tsx',
  'confirm.tsx',
  'router.tsx',
  'lib/utils.ts',
  'hooks/use-animate-on-change.ts',
  'hooks/use-loaded.ts',
]);

const WINDOW_NAMES = new Set([
  'location',
  'localStorage',
  'sessionStorage',
  'crypto',
  'addEventListener',
  'removeEventListener',
  'open',
  'history',
  'matchMedia',
  'scrollTo',
  'dispatchEvent',
]);

const METHODS = ['GET', 'POST', 'PUT', 'PATCH', 'DELETE'];

function walk(dir: string, base = dir): string[] {
  return readdirSync(dir).flatMap((name) => {
    const path = join(dir, name);
    return statSync(path).isDirectory() ? walk(path, base) : [relative(base, path)];
  });
}

/** The application's .ts and .tsx files, by their path under web/src. */
function applicationFiles(): string[] {
  return walk(SRC).filter(
    (rel) =>
      /\.tsx?$/.test(rel) &&
      !/\.test\.tsx?$/.test(rel) &&
      !DESIGN_SYSTEM.has(rel) &&
      !rel.startsWith('components/ui/'),
  );
}

/** The operations of api/openapi.yaml, each a method and a path pattern. */
function operations(): { method: string; pattern: RegExp; path: string }[] {
  const doc = parse(readFileSync(OPENAPI, 'utf8')) as { paths: Record<string, object> };
  return Object.entries(doc.paths).flatMap(([path, item]) =>
    Object.keys(item)
      .filter((m) => METHODS.includes(m.toUpperCase()))
      .map((m) => ({
        method: m.toUpperCase(),
        path,
        pattern: new RegExp(
          `^${path.replace(/[.*+?^$()|[\]\\]/g, '\\$&').replace(/\{[^}]+\}/g, '[^/]+')}$`,
        ),
      })),
  );
}

type Finding = { file: string; line: number; what: string };
type Call = { file: string; line: number; method: string; path: string };

/** Reads every file once: its api calls and what it must not do. */
function scan(): { calls: Call[]; findings: Finding[] } {
  const calls: Call[] = [];
  const findings: Finding[] = [];
  for (const rel of applicationFiles()) {
    const text = readFileSync(join(SRC, rel), 'utf8');
    const file = ts.createSourceFile(rel, text, ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);
    const line = (n: ts.Node) => file.getLineAndCharacterOfPosition(n.getStart(file)).line + 1;
    const found = (n: ts.Node, what: string) => findings.push({ file: rel, line: line(n), what });
    const transport = rel === 'api.ts' || rel === 'stream.ts';
    const visit = (node: ts.Node) => {
      if (ts.isIdentifier(node)) {
        const name = node.text;
        const parent = node.parent;
        const declared =
          (ts.isFunctionDeclaration(parent) && parent.name === node) ||
          ts.isImportSpecifier(parent) ||
          ts.isExportSpecifier(parent);
        const member = ts.isPropertyAccessExpression(parent) && parent.name === node;
        const key = ts.isPropertyAssignment(parent) && parent.name === node;
        if (!declared && !member && !key) {
          if (['fetch', 'XMLHttpRequest', 'EventSource'].includes(name) && !transport) {
            found(node, name);
          }
          if (['globalThis', 'self', 'Reflect', 'Function', 'eval'].includes(name))
            found(node, name);
          if (name === 'WebSocket' && rel !== 'pages/Terminal.tsx') found(node, 'WebSocket');
          if (name === 'window') {
            const access = ts.isPropertyAccessExpression(parent) && parent.expression === node;
            if (!access || !WINDOW_NAMES.has(parent.name.text)) found(node, 'window');
          }
          if (name === 'api' && !(ts.isCallExpression(parent) && parent.expression === node)) {
            found(node, 'api not called');
          }
        }
        if (member && name === 'sendBeacon') found(node, 'sendBeacon');
      }
      if (ts.isJsxAttribute(node) && node.name.getText(file) === 'action')
        found(node, 'form action');
      if (
        ts.isImportDeclaration(node) &&
        ts.isStringLiteral(node.moduleSpecifier) &&
        /^([a-z]+:|\/\/)/i.test(node.moduleSpecifier.text)
      ) {
        found(node, `import from ${node.moduleSpecifier.text}`);
      }
      if (
        rel === 'stream.ts' &&
        ts.isCallExpression(node) &&
        ts.isIdentifier(node.expression) &&
        node.expression.text === 'fetch'
      ) {
        const [url] = node.arguments;
        if (!url || !ts.isStringLiteral(url) || url.text !== '/api/v1/events')
          found(node, 'stream fetch of another URL');
      }
      if (
        ts.isCallExpression(node) &&
        ts.isIdentifier(node.expression) &&
        node.expression.text === 'api'
      ) {
        const [method, path] = node.arguments;
        const m = method && ts.isStringLiteral(method) ? method.text : undefined;
        let p: string | undefined;
        if (path && (ts.isStringLiteral(path) || ts.isNoSubstitutionTemplateLiteral(path))) {
          p = path.text;
        } else if (path && ts.isTemplateExpression(path)) {
          p = path.head.text + path.templateSpans.map((s) => `{p}${s.literal.text}`).join('');
        }
        if (
          !m ||
          !METHODS.includes(m) ||
          p === undefined ||
          !p.startsWith('/') ||
          p.includes('?')
        ) {
          found(node, 'api call without a literal method and path');
        } else {
          calls.push({ file: rel, line: line(node), method: m, path: p });
        }
      }
      ts.forEachChild(node, visit);
    };
    visit(file);
  }
  return { calls, findings };
}

/** The names a module exports, its types included. */
function exportsOf(rel: string): string[] {
  const text = readFileSync(join(SRC, rel), 'utf8');
  const file = ts.createSourceFile(rel, text, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS);
  const names: string[] = [];
  for (const s of file.statements) {
    const exported =
      ts.canHaveModifiers(s) &&
      ts.getModifiers(s)?.some((m) => m.kind === ts.SyntaxKind.ExportKeyword);
    if (!exported) continue;
    if (ts.isVariableStatement(s)) {
      for (const d of s.declarationList.declarations) names.push(d.name.getText(file));
    } else if (
      (ts.isFunctionDeclaration(s) ||
        ts.isClassDeclaration(s) ||
        ts.isInterfaceDeclaration(s) ||
        ts.isTypeAliasDeclaration(s)) &&
      s.name
    ) {
      names.push(s.name.text);
    }
  }
  return names.sort();
}

/** The calls of `fetch` in api.ts outside the body of api. */
function fetchOutsideApi(): number {
  const text = readFileSync(join(SRC, 'api.ts'), 'utf8');
  const file = ts.createSourceFile('api.ts', text, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS);
  let outside = 0;
  const visit = (node: ts.Node, inApi: boolean) => {
    if (ts.isFunctionDeclaration(node) && node.name?.text === 'api') {
      ts.forEachChild(node, (c) => visit(c, true));
      return;
    }
    if (
      ts.isCallExpression(node) &&
      ts.isIdentifier(node.expression) &&
      node.expression.text === 'fetch' &&
      !inApi
    ) {
      outside++;
    }
    ts.forEachChild(node, (c) => visit(c, inApi));
  };
  visit(file, false);
  return outside;
}

/** A browser of the shape api.ts reaches: storage, history and fetch, recorded. */
function fakeBrowser() {
  const store = new Map<string, string>();
  const storage = {
    getItem: (k: string) => store.get(k) ?? null,
    setItem: (k: string, v: string) => void store.set(k, v),
    removeItem: (k: string) => void store.delete(k),
  };
  const pushed: string[] = [];
  const requests: { url: string; init: RequestInit }[] = [];
  let answer = new Response('{}', { status: 200 });
  vi.stubGlobal('localStorage', storage);
  vi.stubGlobal('sessionStorage', storage);
  vi.stubGlobal('PopStateEvent', class extends Event {});
  vi.stubGlobal('window', {
    localStorage: storage,
    sessionStorage: storage,
    location: { origin: 'http://outpost.test', pathname: '/ui/tasks', search: '' },
    history: {
      pushState: (_: unknown, __: string, url: string) => pushed.push(url),
      replaceState: (_: unknown, __: string, url: string) => pushed.push(url),
    },
    dispatchEvent: () => true,
    scrollTo: () => undefined,
    addEventListener: () => undefined,
    removeEventListener: () => undefined,
  });
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init: RequestInit = {}) => {
      requests.push({ url, init });
      return answer.clone();
    }),
  );
  return {
    store,
    pushed,
    requests,
    answer: (r: Response) => {
      answer = r;
    },
  };
}

describe('TestUICallsOnlyDocumentedOperations', () => {
  test('every api call is an operation of api/openapi.yaml', () => {
    const { calls, findings } = scan();
    expect(findings.filter((f) => f.what.startsWith('api call'))).toEqual([]);
    const ops = operations();
    const undocumented = calls.filter(
      (c) => !ops.some((o) => o.method === c.method && o.pattern.test(c.path)),
    );
    expect(undocumented).toEqual([]);
    expect(calls.length).toBeGreaterThan(0);
  });

  test('no application file reaches the network or the page another way', () => {
    expect(scan().findings).toEqual([]);
  });

  test('api.ts exports api, ApiError, getMe, signOut and Me alone, and fetches only in api', () => {
    expect(exportsOf('api.ts')).toEqual(['ApiError', 'Me', 'api', 'getMe', 'signOut']);
    expect(fetchOutsideApi()).toBe(0);
    expect(exportsOf('stream.ts')).toEqual(['onGone', 'subscribe']);
  });

  describe('api.ts', () => {
    let browser: ReturnType<typeof fakeBrowser>;
    beforeEach(() => {
      vi.resetModules();
      browser = fakeBrowser();
    });
    afterEach(() => vi.unstubAllGlobals());

    test('sends the key as a bearer token to /api/v1, the query apart', async () => {
      const { api } = await import('./api');
      browser.store.set('outpost.key', 'k-1');
      await api('GET', '/tasks', undefined, { shared: 'true' });
      await api('POST', '/tasks/1/messages', { text: 'hi' });
      const [list, send] = browser.requests;
      expect(list?.url).toBe('/api/v1/tasks?shared=true');
      expect(new Headers(list?.init.headers).get('Authorization')).toBe('Bearer k-1');
      expect(send?.url).toBe('/api/v1/tasks/1/messages');
      expect(send?.init.method).toBe('POST');
      expect(send?.init.body).toBe('{"text":"hi"}');
      expect(browser.requests.every((r) => !r.url.includes('k-1'))).toBe(true);
    });

    test('signs in without the key', async () => {
      const { api } = await import('./api');
      browser.store.set('outpost.key', 'k-1');
      await api('GET', '/auth/providers');
      await api('POST', '/auth/callback', { provider: 'github' });
      for (const r of browser.requests) {
        expect(new Headers(r.init.headers).has('Authorization')).toBe(false);
      }
    });

    test('on 401 removes the key and goes to the sign-in page', async () => {
      const { api, ApiError } = await import('./api');
      browser.store.set('outpost.key', 'k-1');
      browser.answer(
        new Response('{"error":{"code":401,"message":"invalid API key"}}', { status: 401 }),
      );
      await expect(api('GET', '/tasks')).rejects.toBeInstanceOf(ApiError);
      expect(browser.store.has('outpost.key')).toBe(false);
      expect(browser.pushed).toContain('/ui/signin');
    });

    test("an error carries the status and the envelope's message", async () => {
      const { api } = await import('./api');
      browser.answer(
        new Response('{"error":{"code":409,"message":"decision already answered"}}', {
          status: 409,
        }),
      );
      await expect(api('POST', '/decisions/x/answer', {})).rejects.toMatchObject({
        status: 409,
        message: 'decision already answered',
      });
    });

    test('getMe reads GET /user; signOut removes the key and sends nothing', async () => {
      const { getMe, signOut } = await import('./api');
      browser.store.set('outpost.key', 'k-1');
      browser.answer(
        new Response('{"id":"u1","username":"ada","email":"ada@example.com"}', { status: 200 }),
      );
      expect(await getMe()).toEqual({ name: 'ada', email: 'ada@example.com' });
      expect(browser.requests.map((r) => r.url)).toEqual(['/api/v1/user']);
      signOut();
      expect(browser.store.has('outpost.key')).toBe(false);
      expect(browser.requests).toHaveLength(1);
      expect(browser.pushed).toContain('/ui/signin');
    });
  });

  describe('stream.ts', () => {
    type Sent = { at: number; lastEventId: string | null; authorization: string | null };
    let browser: ReturnType<typeof fakeBrowser>;
    let sent: Sent[];
    let bodies: string[];
    beforeEach(() => {
      vi.resetModules();
      vi.useFakeTimers();
      browser = fakeBrowser();
      browser.store.set('outpost.key', 'k-1');
      sent = [];
      bodies = [];
      // Each request is answered with the next body, which ends; once
      // they run out, with a stream that stays open.
      vi.stubGlobal(
        'fetch',
        vi.fn(async (_url: string, init: RequestInit = {}) => {
          const headers = new Headers(init.headers);
          sent.push({
            at: Date.now(),
            lastEventId: headers.get('Last-Event-ID'),
            authorization: headers.get('Authorization'),
          });
          const body = bodies.shift();
          if (body !== undefined) return new Response(body, { status: 200 });
          return new Response(new ReadableStream({ start: () => undefined }), { status: 200 });
        }),
      );
    });
    afterEach(() => {
      vi.useRealTimers();
      vi.unstubAllGlobals();
    });

    const event = (id: number) =>
      `id: ${id}\ndata: ${JSON.stringify({ id, at: '', type: 'task.state', data: {} })}\n\n`;

    test('resumes from the id a fresh stream opens with', async () => {
      const { subscribe } = await import('./stream');
      bodies.push('id: 7\n\n');
      const stop = subscribe({}, () => undefined);
      await vi.advanceTimersByTimeAsync(0);
      expect(sent.map((r) => r.lastEventId)).toEqual([null, '7']);
      stop();
    });

    test('waits before opening again a stream that ends having sent nothing', async () => {
      const { subscribe } = await import('./stream');
      bodies.push('', '');
      const stop = subscribe({}, () => undefined);
      await vi.advanceTimersByTimeAsync(999);
      expect(sent).toHaveLength(1);
      await vi.advanceTimersByTimeAsync(1);
      expect(sent).toHaveLength(2);
      await vi.advanceTimersByTimeAsync(1999);
      expect(sent).toHaveLength(2);
      await vi.advanceTimersByTimeAsync(1);
      expect(sent).toHaveLength(3);
      stop();
    });

    test('skips an event it cannot read and goes on from it', async () => {
      const { subscribe } = await import('./stream');
      bodies.push(`id: 1\ndata: {not json\n\n${event(2)}`);
      const got: number[] = [];
      const stop = subscribe({}, (e) => got.push(e.id));
      await vi.advanceTimersByTimeAsync(0);
      expect(got).toEqual([2]);
      expect(sent.map((r) => r.lastEventId)).toEqual([null, '2']);
      stop();
    });

    test('forgets the last event of the key signed out', async () => {
      const { subscribe } = await import('./stream');
      bodies.push(event(5));
      let stop = subscribe({}, () => undefined);
      await vi.advanceTimersByTimeAsync(0);
      expect(sent.map((r) => r.lastEventId)).toEqual([null, '5']);
      stop();
      browser.store.set('outpost.key', 'k-2');
      stop = subscribe({}, () => undefined);
      await vi.advanceTimersByTimeAsync(0);
      expect(sent[2]).toMatchObject({ lastEventId: null, authorization: 'Bearer k-2' });
      stop();
    });
  });
});
