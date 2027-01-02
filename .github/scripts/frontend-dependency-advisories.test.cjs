const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const fs = require('node:fs');
const http = require('node:http');
const { createRequire } = require('node:module');
const path = require('node:path');
const { test } = require('node:test');

// Dependency regressions for known advisories. Each test checks the installed copy that
// its real consumer resolves in the selected theme, so a lockfile or resolution change
// that reintroduces a vulnerable copy fails even if the registry audit is incomplete.
const theme = process.env.FRONTEND_THEME || path.basename(process.cwd());
assert.ok(['air', 'berry', 'modern'].includes(theme), 'Run from a frontend or set FRONTEND_THEME');
const themeRequire = createRequire(path.resolve(__dirname, '../../web', theme, 'package.json'));

// consumerRequire resolves modules exactly as the installed consumer package does.
function consumerRequire(...chain) {
  let current = themeRequire;
  for (const name of chain) current = createRequire(current.resolve(name));
  return current;
}

// zodCopies returns every installed zod the theme's consumers load, labelled by consumer.
function zodCopies() {
  const copies = [['eslint-plugin-react-hooks', consumerRequire('eslint-plugin-react-hooks')('zod')]];
  if (theme === 'modern') copies.push(['modern', themeRequire('zod')]);
  return copies;
}

// minimatchConsumerChain maps each lint-time minimatch consumer to its resolution path.
const minimatchConsumerChain = {
  eslint: ['eslint'],
  '@eslint/config-array': ['eslint', '@eslint/config-array'],
  ...(theme === 'modern' ? { '@typescript-eslint/typescript-estree': ['typescript-eslint', '@typescript-eslint/typescript-estree'] } : {}),
};

// minimatchCopies returns every installed minimatch the theme's lint toolchain loads.
function minimatchCopies() {
  return Object.entries(minimatchConsumerChain).map(([consumer, chain]) => [consumer, consumerRequire(...chain)('minimatch')]);
}

test(`${theme}: zod rejects oversized bounded collections before parsing their elements (GHSA-mrhx-c7xc-m3w5)`, () => {
  for (const [consumer, { z }] of zodCopies()) {
    const failing = Array.from({ length: 20000 }, (_, index) => index);
    const collections = [
      ['array', z.array(z.string()).max(10), failing],
      ['set', z.set(z.string()).max(10), new Set(failing)],
      ['map', z.map(z.string(), z.string()).max(10), new Map(failing.map(value => [value, value]))],
    ];
    for (const [kind, schema, oversized] of collections) {
      const result = schema.safeParse(oversized);
      assert.equal(result.success, false, `${consumer}: an oversized ${kind} must fail`);
      assert.deepEqual(result.error.issues.map(issue => issue.code), ['too_big'],
        `${consumer}: an oversized ${kind} must fail on its bound without one issue per element ` +
        `(kept ${result.error.issues.length})`);
    }

    // Collections within their bound are still parsed element by element.
    const bounded = z.array(z.string()).max(10);
    assert.deepEqual(bounded.parse(['a', 'b']), ['a', 'b'], `${consumer}: valid arrays still parse`);
    assert.deepEqual(bounded.safeParse(['a', 1]).error.issues.map(issue => issue.path), [[1]],
      `${consumer}: an invalid element within the bound is still reported`);
    assert.equal(z.set(z.string()).min(3).safeParse(new Set(['a'])).error.issues[0].code, 'too_small',
      `${consumer}: lower bounds still apply`);
  }
});

// reviewedMinimatchConsumers are the packages whose minimatch use was checked against the
// v11 API, and which package.json therefore resolves to minimatch 11. Any other consumer
// must be reviewed before it may share the override.
const reviewedMinimatchConsumers = theme === 'modern'
  ? ['@eslint/config-array', '@typescript-eslint/typescript-estree', 'eslint']
  : ['@eslint/config-array', 'eslint'];

// minimatchV11RemovedApi matches the minimatch 10 APIs that 11.0 removed.
const minimatchV11RemovedApi = /\bmakeRe\b|\bmatchOne\b|\bslashSplit\b|\blevelTwoFileOptimize\b|\bmaxExtglobRecursion\b|\.regexp\b|minimatch\.AST\b/;

// installedPackages yields the directory and manifest of every installed package.
function* installedPackages(dir) {
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    if (!entry.isDirectory() || entry.name.startsWith('.')) continue;
    const full = path.join(dir, entry.name);
    if (entry.name.startsWith('@')) {
      yield* installedPackages(full);
      continue;
    }
    const manifest = path.join(full, 'package.json');
    if (fs.existsSync(manifest)) yield [full, JSON.parse(fs.readFileSync(manifest, 'utf8'))];
    const nested = path.join(full, 'node_modules');
    if (fs.existsSync(nested)) yield* installedPackages(nested);
  }
}

// sourceFiles yields a package's own JavaScript files, excluding nested dependencies.
function* sourceFiles(dir) {
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory() && entry.name !== 'node_modules') yield* sourceFiles(full);
    else if (entry.isFile() && /\.(?:c|m)?js$/.test(entry.name)) yield full;
  }
}

test(`${theme}: only reviewed packages consume the minimatch 11 override, through APIs it keeps`, () => {
  const consumers = new Map();
  for (const [dir, manifest] of installedPackages(path.resolve(__dirname, '../../web', theme, 'node_modules'))) {
    if ({ ...manifest.dependencies, ...manifest.optionalDependencies }.minimatch) consumers.set(manifest.name, dir);
  }
  assert.deepEqual([...consumers.keys()].sort(), reviewedMinimatchConsumers,
    'A new minimatch consumer must be reviewed against the v11 API before sharing the resolution');
  for (const [name, dir] of consumers) {
    for (const file of sourceFiles(dir)) {
      const source = fs.readFileSync(file, 'utf8');
      if (!/require\(["']minimatch["']\)|from ["']minimatch["']/.test(source)) continue;
      assert.doesNotMatch(source, minimatchV11RemovedApi, `${name}: ${path.relative(dir, file)} uses a minimatch API removed in 11`);
    }
  }
});

test(`${theme}: lint-time minimatch resolves a patched v11 and keeps its consumer API`, () => {
  for (const [consumer, { Minimatch, minimatch }] of minimatchCopies()) {
    // Check the package the real consumer loads, not just the lockfile or hoisted copy.
    // The patched optimizer may reject over-budget inputs instead of returning a partial set.
    const load = consumerRequire(...minimatchConsumerChain[consumer]);
    const { version } = load('minimatch/package.json');
    const release = /^11\.(\d+)\.(\d+)$/.exec(version);
    assert.ok(release && (Number(release[1]) > 0 || Number(release[2]) >= 25),
      `${consumer}: expected stable minimatch 11.0.25 or newer v11, got ${version}`);
    // The patched minimatch now delegates to a newer nonrecursive dependency.
    // Check the actual nested resolution, not only the hoisted package or lock.
    const fromMinimatch = consumerRequire(...minimatchConsumerChain[consumer], 'minimatch');
    const globVersion = fromMinimatch('@isaacs/nonrecursive-glob-match/package.json').version;
    const globRelease = /^1\.(\d+)\.(\d+)$/.exec(globVersion);
    assert.ok(globRelease && (Number(globRelease[1]) > 1 || (Number(globRelease[1]) === 1 && Number(globRelease[2]) >= 13)),
      `${consumer}: expected stable nonrecursive-glob-match 1.1.13 or newer v1, got ${globVersion}`);

    const optimized = new Minimatch('src/**/pages/*.jsx', { optimizationLevel: 2 });
    assert.equal(optimized.match('src/features/pages/home.jsx'), true, `${consumer}: optimized glob matches`);
    assert.equal(optimized.match('src/features/pages/home.css'), false, `${consumer}: optimized glob filters extensions`);

    // The exact calls eslint, @eslint/config-array and typescript-estree make.
    const files = new Minimatch('src/**/*.{js,jsx}', { dot: true });
    assert.equal(files.match('src/pages/a/b.jsx'), true, `${consumer}: nested files match`);
    assert.equal(files.match('src/.hidden/c.js'), true, `${consumer}: dot directories match with dot`);
    assert.equal(files.match('test/a.js'), false, `${consumer}: unrelated files do not match`);
    assert.equal(files.match('src/pages', true), true, `${consumer}: partial matching admits parent directories`);
    assert.equal(files.match('test', true), false, `${consumer}: partial matching rejects unrelated directories`);
    assert.equal(new Minimatch('!dist/**', { dot: true }).negate, true, `${consumer}: negation is reported`);
    assert.equal(files.pattern, 'src/**/*.{js,jsx}', `${consumer}: the source pattern is retained`);
    assert.equal(minimatch('scripts/x.ts', 'scripts/*.ts', { dot: true }), true, `${consumer}: minimatch() matches`);
  }
});

// Keep the actual lint/build configuration parser and Berry device consumer
// on their patched major versions, with ordinary API compatibility controls.
if (theme !== 'modern') {
  test(`${theme}: cosmiconfig uses a patched js-yaml 4.x`, () => {
    const load = consumerRequire('vite-plugin-svgr', '@svgr/core', 'cosmiconfig');
    const {version} = load('js-yaml/package.json');
    const v = /^4\.(\d+)\.(\d+)$/.exec(version);
    assert.ok(v && (Number(v[1]) > 3 || (Number(v[1]) === 3 && Number(v[2]) >= 3)), `expected js-yaml >=4.3.3, got ${version}`);
    assert.deepEqual(load('js-yaml').load('items:\n  - alpha\n  - beta\n'), {items:['alpha','beta']});
  });
}
if (theme === 'berry') {
  test(`${theme}: react-device-detect uses a patched ua-parser-js 1.x`, () => {
    const load = consumerRequire('react-device-detect');
    const {version} = load('ua-parser-js/package.json');
    const v = /^1\.(\d+)\.(\d+)$/.exec(version);
    assert.ok(v && (Number(v[1]) > 0 || Number(v[2]) >= 42), `expected ua-parser-js >=1.0.42, got ${version}`);
    const parser = new (load('ua-parser-js'))('Mozilla/5.0 Chrome/120.0.0.0 Safari/537.36');
    assert.equal(parser.getBrowser().name, 'Chrome');
  });
}

// serveBody answers every request with body and runs fn against the loopback URL.
async function serveBody(body, fn) {
  const server = http.createServer((_, res) => {
    res.setHeader('Content-Type', 'text/plain');
    res.end(body);
  });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  try {
    await fn(`http://127.0.0.1:${server.address().port}/asset.js`);
  } finally {
    await new Promise(resolve => server.close(resolve));
  }
}

test(`${theme}: jsdom's undici rejects a tampered body pinned with an uppercase SRI token (GHSA-f72v-6w45-q472)`, async () => {
  const { fetch } = consumerRequire('jsdom')('undici');
  const digest = body => crypto.createHash('sha256').update(body).digest('base64');
  await serveBody('tampered', async url => {
    for (const token of ['sha256', 'SHA256', 'Sha256']) {
      await assert.rejects(fetch(url, { integrity: `${token}-${digest('expected')}` }),
        `a ${token} digest of different bytes must be rejected`);
      const accepted = await fetch(url, { integrity: `${token}-${digest('tampered')}` });
      assert.equal(await accepted.text(), 'tampered', `a matching ${token} digest is still accepted`);
    }
  });
});

// Check every installed copy, including nested versions hidden by Yarn's hoisting.
test(`${theme}: installed semver copies are patched and preserve normal range semantics (GHSA-rfgr-cjwv-66j6)`, () => {
  const install = path.resolve(__dirname, '../../web', theme, 'node_modules');
  const copies = [...installedPackages(install)].filter(([, manifest]) => manifest.name === 'semver');
  assert.ok(copies.length > 0, 'Expected semver in the frontend development toolchain');
  for (const [dir, { version }] of copies) {
    const semver = require(dir);
    const minimum = { 5: '5.7.3', 6: '6.3.2', 7: '7.8.6' }[semver.major(version)];
    assert.ok(minimum ? semver.gte(version, minimum) : semver.major(version) > 7,
      `Expected a patched semver release, found ${version}`);
    assert.equal(semver.satisfies('1.4.2', '^1.2.0'), true);
    assert.equal(semver.satisfies('2.0.0', '^1.2.0'), false);
    assert.equal(semver.satisfies('1.5.0-rc.1', '^1.2.0'), false);
    assert.equal(semver.maxSatisfying(['1.2.0', '1.4.2', '2.0.0'], '^1.2.0'), '1.4.2');
  }
});

// parse5Copies returns every installed parse5 the theme's consumers load, labelled by consumer.
function parse5Copies() {
  const copies = [['jsdom', consumerRequire('jsdom')('parse5')]];
  if (theme === 'modern') {
    // Both render untrusted Markdown in the shipped bundle.
    copies.push(['hast-util-raw', consumerRequire('rehype-raw', 'hast-util-raw')('parse5')]);
    copies.push(['hast-util-from-html', consumerRequire('rehype-katex', 'hast-util-from-html-isomorphic', 'hast-util-from-html')('parse5')]);
  }
  return copies;
}

test(`${theme}: parse5 replaces consecutive low surrogates instead of throwing (GHSA-wp8c-jm64-5g84)`, () => {
  for (const [consumer, { parseFragment, serialize }] of parse5Copies()) {
    for (const input of ['\uDC00\uDC00', '<p title="\uDC00\uDC00">\uDC00\uDC00</p>']) {
      assert.doesNotThrow(() => serialize(parseFragment(input)), `${consumer}: lone surrogates must not crash the parser`);
    }
    assert.equal(serialize(parseFragment('<p>\u{1F600}</p>')), '<p>\u{1F600}</p>', `${consumer}: valid pairs are preserved`);
  }
});

// The modern Markdown plugin paths previously resolved parse5 7 independently
// of jsdom's already-patched parser. Test what each real consumer loads.
if (theme === 'modern') {
  test('modern: Markdown parsers accept lone low surrogates without throwing (GHSA-wp8c-jm64-5g84)', async () => {
    const { pathToFileURL } = require('node:url');
    const parsers = [
      ['rehype-raw', consumerRequire('rehype-raw', 'hast-util-raw')],
      ['rehype-katex', consumerRequire('rehype-katex', 'hast-util-from-html-isomorphic', 'hast-util-from-html')],
    ];
    for (const [consumer, load] of parsers) {
      const { parse, parseFragment, serialize } = await import(pathToFileURL(load.resolve('parse5')).href);
      const isolated = '\uDC00\uDC00';
      const validPair = '\uD83D\uDE03';
      const markup = '<span title="' + isolated + '">before ' + validPair + ' after</span>';
      for (const parseHTML of [parse, parseFragment]) {
        const tree = parseHTML(markup);
        const output = serialize(tree);
        assert.ok(output.includes('before ' + validPair + ' after'), consumer + ': valid Unicode and HTML must survive parsing');
        assert.ok(output.includes('title="' + isolated + '"'), consumer + ': invalid standalone units must not crash or corrupt adjacent valid content');
      }
    }
  });
}

// recharts loads es-toolkit's compat functions. Three template options were compiled into
// the source of the generated function, so that text from them ran as code.
if (theme === 'modern') {
  test('modern: es-toolkit template options never become code (GHSA-mc5p-3gj7-h877)', () => {
    const { template } = consumerRequire('recharts')('es-toolkit/compat');
    const attack = 'globalThis.advisoryExecuted = true';
    const run = options => {
      delete globalThis.advisoryExecuted;
      try {
        template('ok', options)();
      } catch {
        // Refusing the option is as good as ignoring it.
      }
      const executed = globalThis.advisoryExecuted === true;
      delete globalThis.advisoryExecuted;
      return executed;
    };
    assert.equal(run({ variable: `a = (${attack})` }), false, 'the variable option ran as code');
    assert.equal(run({ imports: { [`a = (${attack})`]: undefined } }), false, 'an imports key ran as code');
    for (const lineEnd of ['\n', '\r', '\u2028', '\u2029']) {
      assert.equal(run({ sourceURL: `x${lineEnd}${attack};` }), false, 'the sourceURL option ran as code');
    }
    assert.equal(template('<%= data.user %>', { variable: 'data' })({ user: 'fred' }), 'fred');
  });
}
