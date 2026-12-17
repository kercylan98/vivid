// 不构建站点：检查实际 Fumadocs 目录、双语覆盖和站内页面链接。
import assert from 'node:assert/strict';
import { readFile, readdir } from 'node:fs/promises';
import path from 'node:path';
import { createRequire } from 'node:module';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { loader } from 'fumadocs-core/source';
import { remarkHeading, remarkMdxMermaid } from 'fumadocs-core/mdx-plugins';
import { localeConfig as i18n, localePath } from '../src/lib/locales.mjs';

const root = fileURLToPath(new URL('../content/docs/', import.meta.url));
const files = [];
const texts = new Map();
const anchors = new Map();
async function scan(directory) {
  for (const entry of await readdir(directory, { withFileTypes: true })) {
    const target = path.join(directory, entry.name);
    if (entry.isDirectory()) { await scan(target); continue; }
    const relative = path.relative(root, target).replaceAll('\\', '/');
    const text = await readFile(target, 'utf8');
    if (entry.name.endsWith('.mdx')) {
      const title = /^title:\s*(.+)$/m.exec(text)?.[1];
      assert.ok(title, `Missing title: ${relative}`);
      files.push({ type: 'page', path: relative, data: { title } });
      texts.set(relative, text);
    } else if (/^meta(?:\.zh)?\.json$/.test(entry.name)) {
      files.push({ type: 'meta', path: relative, data: JSON.parse(text) });
    }
  }
}
await scan(root);
// 使用 Fumadocs 已安装的编译器验证 JSX/MDX 正文，不生成站点。
const require = createRequire(import.meta.resolve('fumadocs-mdx'));
const { compile } = await import(pathToFileURL(require.resolve('@mdx-js/mdx')));
for (const [file, text] of texts) {
  const body = text.replace(/^---\r?\n[^]*?\r?\n---\r?\n/, '');
  try {
    const compiled = await compile(body, { remarkPlugins: [remarkMdxMermaid, remarkHeading] });
    anchors.set(file, new Set((compiled.data.toc ?? []).map((item) => item.url.slice(1))));
  }
  catch (error) { throw new Error(`Invalid MDX: ${file}`, { cause: error }); }
}
for (const file of texts.keys()) {
  const counterpart = file.endsWith('.zh.mdx') ? file.replace(/\.zh\.mdx$/, '.mdx') : file.replace(/\.mdx$/, '.zh.mdx');
  assert.ok(texts.has(counterpart), `Missing counterpart: ${counterpart}`);
}
const source = loader({ baseUrl: '/docs', i18n, source: { files } });
function pageUrls(nodes) {
  return nodes.flatMap((node) => node.type === 'page' ? [node.url] : node.type === 'folder'
    ? [...(node.index ? [node.index.url] : []), ...pageUrls(node.children)] : []);
}
for (const locale of ['zh', 'en']) {
  const pages = source.getPages(locale);
  const tree = source.getPageTree(locale);
  assert.equal(tree.children.length, 7, `${locale}: expected seven topic groups`);
  assert.ok(tree.children.every((node) => node.type === 'folder'), `${locale}: navigation must use folders`);
  const urls = pageUrls(tree.children);
  assert.equal(new Set(urls).size, urls.length, `${locale}: duplicate sidebar pages`);
  const expected = pages.map((page) => page.url);
  assert.deepEqual([...urls].sort(), expected.sort(), `${locale}: missing or unexpected sidebar pages`);
  for (const url of urls) {
    assert.equal(localePath(localePath(url, locale === 'en' ? 'zh' : 'en'), locale), url);
    assert.equal(url.startsWith('/zh/'), locale === 'zh');
  }
  console.log(`${locale}: ${pages.length} pages; ${urls.length} unique sidebar entries across seven groups`);
}
const routes = new Set(source.getLanguages().flatMap(({ pages }) => pages.map((page) => page.url)));
const routeAnchors = new Map(source.getLanguages().flatMap(({ pages }) => pages.map((page) => [page.url, anchors.get(page.path)])));
const broken = [];
for (const [file, text] of texts) {
  // 排除代码块中的演示路径，链接必须指向实际内容页面。
  const prose = text.replace(/```[^]*?```/g, '');
  const links = [...prose.matchAll(/\]\((\/[^\s)]+)\)|\bhref=["'](\/[^"']+)["']/g)].map((match) => match[1] ?? match[2]);
  for (const link of links) {
    const url = link.split(/[?#]/)[0].replace(/\/$/, '');
    if (!/^\/(zh\/)?docs(?:\/|$)/.test(url)) continue;
    assert.ok(routes.has(url), `Broken page link in ${file}: ${link}`);
    assert.equal(url.startsWith('/zh/'), file.endsWith('.zh.mdx'), `Cross-language link in ${file}: ${link}`);
    const fragment = link.split('#')[1];
    if (fragment && !routeAnchors.get(url)?.has(decodeURIComponent(fragment))) broken.push(`${file}: ${link}`);
  }
}
assert.deepEqual(broken, [], 'Broken heading links');
assert.equal(localePath('/', 'zh'), '/zh');
assert.equal(localePath('/zh', 'en'), '/');
assert.equal(localePath('/docs/cluster/store', 'zh'), '/zh/docs/cluster/store');
console.log('Bilingual coverage, actual Fumadocs trees, language round trips, page and heading links passed.');
console.log(`${texts.size} MDX bodies parsed successfully.`);
