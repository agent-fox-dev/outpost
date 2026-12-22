import { readFileSync, readdirSync, statSync } from 'node:fs';
import { join, relative } from 'node:path';
import { fileURLToPath } from 'node:url';
import postcss from 'postcss';
import ts from 'typescript';
import { describe, expect, test } from 'vitest';

/** The UI's directory, web/. */
const WEB = fileURLToPath(new URL('..', import.meta.url));
const SRC = join(WEB, 'src');
const FIXTURES = join(WEB, 'test-fixtures/design-rules');

/** The design system's files under web/src, copied or patched: the scan leaves them out. */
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
const isDesignSystem = (rel: string) => DESIGN_SYSTEM.has(rel) || rel.startsWith('components/ui/');

/** web/package.json's dependencies, exactly. */
const DEPENDENCIES = [
  '@xterm/addon-fit',
  '@xterm/xterm',
  'class-variance-authority',
  'clsx',
  'lucide-react',
  'radix-ui',
  'react',
  'react-dom',
  'sonner',
  'tailwind-merge',
  'tw-animate-css',
];

/** Packages only the design system's files import. */
const DESIGN_SYSTEM_ONLY = [
  'radix-ui',
  'lucide-react',
  'class-variance-authority',
  'tailwind-merge',
];

const PALETTE = [
  'slate',
  'gray',
  'zinc',
  'neutral',
  'stone',
  'red',
  'orange',
  'amber',
  'yellow',
  'lime',
  'green',
  'emerald',
  'teal',
  'cyan',
  'sky',
  'blue',
  'indigo',
  'violet',
  'purple',
  'fuchsia',
  'pink',
  'rose',
  'black',
  'white',
];

/** CSS's 148 named colours. */
const NAMED = `aliceblue antiquewhite aqua aquamarine azure beige bisque black blanchedalmond blue
blueviolet brown burlywood cadetblue chartreuse chocolate coral cornflowerblue cornsilk crimson cyan
darkblue darkcyan darkgoldenrod darkgray darkgreen darkgrey darkkhaki darkmagenta darkolivegreen
darkorange darkorchid darkred darksalmon darkseagreen darkslateblue darkslategray darkslategrey
darkturquoise darkviolet deeppink deepskyblue dimgray dimgrey dodgerblue firebrick floralwhite
forestgreen fuchsia gainsboro ghostwhite gold goldenrod gray green greenyellow grey honeydew hotpink
indianred indigo ivory khaki lavender lavenderblush lawngreen lemonchiffon lightblue lightcoral
lightcyan lightgoldenrodyellow lightgray lightgreen lightgrey lightpink lightsalmon lightseagreen
lightskyblue lightslategray lightslategrey lightsteelblue lightyellow lime limegreen linen magenta
maroon mediumaquamarine mediumblue mediumorchid mediumpurple mediumseagreen mediumslateblue
mediumspringgreen mediumturquoise mediumvioletred midnightblue mintcream mistyrose moccasin
navajowhite navy oldlace olive olivedrab orange orangered orchid palegoldenrod palegreen
paleturquoise palevioletred papayawhip peachpuff peru pink plum powderblue purple rebeccapurple red
rosybrown royalblue saddlebrown salmon sandybrown seagreen seashell sienna silver skyblue slateblue
slategray slategrey snow springgreen steelblue tan teal thistle tomato turquoise violet wheat white
whitesmoke yellow yellowgreen`.split(/\s+/);

const COLOURS = new Set([...PALETTE, ...NAMED]);
const isColour = (s: string) => COLOURS.has(s.toLowerCase());

/** A Tailwind utility whose value may name a colour. */
const COLOUR_UTILITY =
  /^(bg|text|border-[trblxyse]|border|ring-offset|ring|outline|fill|stroke|from|via|to|divide|decoration|accent|caret|placeholder|shadow)-(.+)$/;

const COLOUR_PROPERTIES = new Set([
  'color',
  'background',
  'background-color',
  'border',
  'border-color',
  'border-top',
  'border-right',
  'border-bottom',
  'border-left',
  'border-top-color',
  'border-right-color',
  'border-bottom-color',
  'border-left-color',
  'border-block-color',
  'border-inline-color',
  'outline-color',
  'fill',
  'stroke',
  'box-shadow',
  'text-decoration-color',
  'caret-color',
  'accent-color',
]);

const COLOUR_FUNCTION = /\b(rgba?|hsla?|hwb|lab|lch|oklab|oklch|color|color-mix)\(/i;
const COLOUR_LITERAL =
  /#(?:[0-9a-fA-F]{8}|[0-9a-fA-F]{6}|[0-9a-fA-F]{3})(?![0-9a-zA-Z_-])|\b(?:rgba?|hsl|oklch)\(/;

/** The words a colour property may hold besides the theme's tokens. */
const NOT_COLOURS = new Set([
  'currentcolor',
  'transparent',
  'inherit',
  'initial',
  'unset',
  'revert',
  'revert-layer',
  'none',
  'solid',
  'dashed',
  'dotted',
  'double',
  'groove',
  'ridge',
  'inset',
  'outset',
  'hidden',
  'auto',
  'thin',
  'medium',
  'thick',
  'calc',
  'min',
  'max',
  'clamp',
  '+',
  '-',
  '*',
  '/',
]);
/** A number, or a length or percentage. */
const LENGTH = /^-?(\d+|\d*\.\d+)(px|r?em|%|vh|vw|vmin|vmax|svh|dvh|ch|ex|lh|pt)?$/;

const FORBIDDEN_TAGS = new Set(['button', 'input', 'select', 'textarea', 'dialog']);
const CLICKABLE_ROLES = new Set(['button', 'checkbox', 'switch', 'tab', 'menuitem']);
const FRAME_CLASSES = new Set(['shell', 'site-header', 'site-nav', 'dark']);

type Problem = { file: string; line: number; rule: string };

/** Where a literal sits: inside a Link, and where it gives classes. */
type Ctx = { onLink: boolean; inClass: boolean };

/** The custom properties theme.css defines. */
const THEME = new Set(
  [...readFileSync(join(SRC, 'theme.css'), 'utf8').matchAll(/(--[a-z0-9-]+)\s*:/g)].map(
    (m) => m[1] as string,
  ),
);

/** Every file under dir, as paths relative to it. */
function walk(dir: string, base = dir): string[] {
  return readdirSync(dir).flatMap((name) => {
    const path = join(dir, name);
    return statSync(path).isDirectory() ? walk(path, base) : [relative(base, path)];
  });
}

/** The problems of one class token, as a Tailwind class. */
function classProblem(token: string): string | undefined {
  const cls = token
    .split(':')
    .at(-1)!
    .replace(/^[!-]+/, '');
  if (cls.includes('-[')) return `arbitrary value ${token}`;
  for (const m of cls.matchAll(/-\(([^)]*)\)/g)) {
    const inner = m[1] as string;
    if (!(inner.startsWith('--') && THEME.has(inner))) return `arbitrary value ${token}`;
  }
  for (let rest = cls; ;) {
    const m = COLOUR_UTILITY.exec(rest);
    if (!m) break;
    const value = m[2] as string;
    const name = value.split(/[-/]/)[0] as string;
    if (isColour(name)) return `colour class ${token}`;
    rest = value;
  }
  return undefined;
}

/** The problems of one application .ts or .tsx file. */
function scanScript(rel: string, text: string, opts: { app: boolean }): Problem[] {
  const problems: Problem[] = [];
  const file = ts.createSourceFile(rel, text, ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);
  const at = (node: ts.Node, rule: string) =>
    problems.push({
      file: rel,
      line: file.getLineAndCharacterOfPosition(node.getStart(file)).line + 1,
      rule,
    });
  const signInPage = rel === 'pages/SignIn.tsx';

  /** Checks a literal's class tokens; the frame's classes only where it gives classes. */
  const literalClasses = (node: ts.Node, value: string, ctx: Ctx) => {
    for (const token of value.split(/\s+/).filter(Boolean)) {
      const p = classProblem(token);
      if (p) at(node, p);
      if (!ctx.inClass) continue;
      if (FRAME_CLASSES.has(token)) at(node, `frame class ${token}`);
      if (token === 'brand' && !(signInPage && ctx.onLink)) at(node, 'class brand');
    }
  };

  const element = (node: ts.JsxOpeningElement | ts.JsxSelfClosingElement) => {
    const tag = node.tagName.getText(file);
    const intrinsic = /^[a-z]/.test(tag);
    const attrs = new Map<string, ts.JsxAttribute>();
    for (const a of node.attributes.properties) {
      if (ts.isJsxAttribute(a)) attrs.set(a.name.getText(file), a);
    }
    const value = (name: string) => {
      const init = attrs.get(name)?.initializer;
      return init && ts.isStringLiteral(init) ? init.text : undefined;
    };
    if (attrs.has('style')) at(node, 'style prop');
    if (attrs.has('data-theme')) at(node, 'data-theme');
    if (intrinsic && FORBIDDEN_TAGS.has(tag)) at(node, `raw ${tag}`);
    if (
      intrinsic &&
      tag === 'table' &&
      !(value('className') ?? '').split(/\s+/).includes('data-table')
    ) {
      at(node, 'table without data-table');
    }
    const role = value('role');
    if (
      intrinsic &&
      tag !== 'a' &&
      (attrs.has('onClick') || attrs.has('onKeyDown') || (role && CLICKABLE_ROLES.has(role)))
    ) {
      at(node, `clickable ${tag}`);
    }
    return tag === 'Link';
  };

  /** Checks a module taken in by import, export … from, import() or require. */
  const imported = (node: ts.Node, from: string, names: string[]) => {
    const pkg = from.startsWith('@') ? from.split('/').slice(0, 2).join('/') : from.split('/')[0]!;
    if (DESIGN_SYSTEM_ONLY.includes(pkg)) at(node, `import from ${pkg}`);
    if (pkg === 'sonner' && names.some((n) => n !== 'toast')) at(node, 'sonner beyond toast');
    const local = from.startsWith('.') || from.startsWith('@/');
    if (!local && !DEPENDENCIES.includes(pkg)) at(node, `import of ${from}`);
  };

  const visit = (node: ts.Node, ctx: Ctx = { onLink: false, inClass: false }) => {
    if (ts.isJsxOpeningElement(node) || ts.isJsxSelfClosingElement(node)) {
      const link = element(node);
      ts.forEachChild(node, (c) => visit(c, { ...ctx, onLink: link }));
      return;
    }
    if (ts.isJsxAttribute(node) && node.name.getText(file) === 'className') {
      ts.forEachChild(node, (c) => visit(c, { ...ctx, inClass: true }));
      return;
    }
    if (
      ts.isCallExpression(node) &&
      ts.isIdentifier(node.expression) &&
      node.expression.text === 'cn'
    ) {
      ts.forEachChild(node, (c) => visit(c, { ...ctx, inClass: true }));
      return;
    }
    if (ts.isStringLiteral(node) || ts.isNoSubstitutionTemplateLiteral(node)) {
      if (!ts.isImportDeclaration(node.parent)) {
        literalClasses(node, node.text, ctx);
        if (isColour(node.text)) at(node, `colour name ${node.text}`);
      }
    }
    if (ts.isTemplateExpression(node)) {
      const text = [node.head.text, ...node.templateSpans.map((s) => s.literal.text)].join(' ');
      literalClasses(node, text, ctx);
    }
    if (ts.isIdentifier(node) && node.text === 'colorScheme') at(node, 'colorScheme');
    if (ts.isStringLiteral(node) || ts.isNoSubstitutionTemplateLiteral(node)) {
      // The theme is the system's: nothing sets it by attribute or property.
      if (node.text === 'data-theme') at(node, 'data-theme');
      if (node.text.toLowerCase() === 'color-scheme') at(node, 'color-scheme');
    }
    if (
      ts.isCallExpression(node) &&
      ts.isPropertyAccessExpression(node.expression) &&
      ['add', 'toggle', 'replace'].includes(node.expression.name.text) &&
      ts.isPropertyAccessExpression(node.expression.expression) &&
      node.expression.expression.name.text === 'classList'
    ) {
      for (const arg of node.arguments) {
        if (ts.isStringLiteral(arg) && arg.text === 'dark') at(arg, 'class dark');
      }
    }
    if (ts.isImportDeclaration(node) && ts.isStringLiteral(node.moduleSpecifier)) {
      const named = node.importClause?.namedBindings;
      const names =
        named && ts.isNamedImports(named) ? named.elements.map((e) => e.name.text) : ['*'];
      imported(node, node.moduleSpecifier.text, node.importClause?.name ? ['default'] : names);
    }
    if (
      ts.isExportDeclaration(node) &&
      node.moduleSpecifier &&
      ts.isStringLiteral(node.moduleSpecifier)
    ) {
      const clause = node.exportClause;
      const names =
        clause && ts.isNamedExports(clause)
          ? clause.elements.map((e) => (e.propertyName ?? e.name).text)
          : ['*'];
      imported(node, node.moduleSpecifier.text, names);
    }
    if (
      ts.isCallExpression(node) &&
      (node.expression.kind === ts.SyntaxKind.ImportKeyword ||
        (ts.isIdentifier(node.expression) && node.expression.text === 'require'))
    ) {
      const [from] = node.arguments;
      if (from && ts.isStringLiteral(from)) imported(node, from.text, ['*']);
      else at(node, 'import of a computed module');
    }
    ts.forEachChild(node, (c) => visit(c, ctx));
  };
  visit(file);

  const lines = text.split('\n');
  lines.forEach((line, i) => {
    if (COLOUR_LITERAL.test(line))
      problems.push({ file: rel, line: i + 1, rule: 'colour literal' });
  });

  if (opts.app && rel === 'App.tsx') {
    const imported = file.statements.some(
      (s) =>
        ts.isImportDeclaration(s) &&
        ts.isStringLiteral(s.moduleSpecifier) &&
        s.moduleSpecifier.text === './components/AppShell' &&
        s.importClause?.namedBindings &&
        ts.isNamedImports(s.importClause.namedBindings) &&
        s.importClause.namedBindings.elements.some((e) => e.name.text === 'AppShell'),
    );
    if (!imported || !/<AppShell[\s>]/.test(text)) {
      problems.push({ file: rel, line: 1, rule: 'App.tsx does not render AppShell' });
    }
  }
  return problems;
}

/** The problems of one application .css file. */
function scanStyle(rel: string, text: string): Problem[] {
  const problems: Problem[] = [];
  const root = postcss.parse(text, { from: rel });
  root.walkDecls((decl) => {
    const line = decl.source?.start?.line ?? 1;
    const at = (rule: string) => problems.push({ file: rel, line, rule });
    if (decl.prop.startsWith('--') && THEME.has(decl.prop)) at(`redefines ${decl.prop}`);
    if (COLOUR_FUNCTION.test(decl.value)) at(`colour function in ${decl.prop}`);
    if (COLOUR_LITERAL.test(decl.value)) at(`colour literal in ${decl.prop}`);
    if (!COLOUR_PROPERTIES.has(decl.prop.toLowerCase())) return;
    // Only the theme's tokens and what is not a colour: any other word,
    // a named or a system colour alike, is refused.
    for (const part of decl.value.match(/var\([^)]*\)|[^\s,()]+/g) ?? []) {
      const v = /^var\((--[a-z0-9-]+)\)$/.exec(part);
      if (part.startsWith('var(')) {
        if (!v || !THEME.has(v[1] as string)) at(`${decl.prop} uses ${part}`);
      } else if (!NOT_COLOURS.has(part.toLowerCase()) && !LENGTH.test(part)) {
        at(`${decl.prop} is ${part}`);
      }
    }
  });
  return problems;
}

/** The problems of the files of dir that the rules cover. */
function scan(dir: string, opts: { app: boolean }): Problem[] {
  const files = walk(dir);
  const missing: Problem[] =
    opts.app && !files.includes('App.tsx')
      ? [{ file: 'App.tsx', line: 1, rule: 'App.tsx does not render AppShell' }]
      : [];
  return missing.concat(
    files
      .filter((rel) => !isDesignSystem(rel) && !/\.test\.tsx?$/.test(rel))
      .flatMap((rel) => {
        const text = readFileSync(join(dir, rel), 'utf8');
        if (/\.tsx?$/.test(rel)) return scanScript(rel, text, opts);
        if (rel.endsWith('.css')) return scanStyle(rel, text);
        return [];
      }),
  );
}

describe('TestDesignRules', () => {
  test("the application's files follow the design system", () => {
    expect(scan(SRC, { app: true })).toEqual([]);
  });

  test("web/package.json's dependencies are exactly the design system's and xterm's", () => {
    const pkg = JSON.parse(readFileSync(join(WEB, 'package.json'), 'utf8')) as {
      dependencies: Record<string, string>;
    };
    expect(Object.keys(pkg.dependencies).sort()).toEqual([...DEPENDENCIES].sort());
  });

  // Each fixture breaks one rule on its line 2.
  test.each([
    ['bg-palette.tsx', 'colour class bg-blue-600'],
    ['border-side.tsx', 'colour class border-t-red-500'],
    ['arbitrary.tsx', 'arbitrary value text-[tomato]'],
    ['div-onclick.tsx', 'clickable div'],
    ['green.css', 'color is green'],
    ['site-header.tsx', 'frame class site-header'],
    ['white.ts', 'colour name white'],
    ['radix.tsx', 'import from radix-ui'],
    ['redefine.css', 'redefines --background'],
    ['theme-attribute.ts', 'data-theme'],
    ['dark-class.ts', 'class dark'],
    ['color-scheme.ts', 'color-scheme'],
    ['dynamic-import.ts', 'import of left-pad'],
    ['export-from.ts', 'import from radix-ui'],
    ['system-colour.css', 'color is canvas'],
  ])('%s fails naming its file and line', (name, rule) => {
    const problems = scan(FIXTURES, { app: false }).filter((p) => p.file === name);
    expect(problems).toContainEqual({ file: name, line: 2, rule });
  });
});
