/**
 * 标题栏 4 个入口平铺 + 主题同步的 jsdom 行为回归（本地可选测试，CI 不跑）。
 *
 * 覆盖 gateway/assets/inject.js.tmpl 的关键行为：
 *   1. 4 个入口（选择下载目录 / 打开下载目录 / 新标签页打开 / MCP 设置）直接平铺在
 *      标题栏右侧，保留原按钮 id，不再有 ⋮ 下拉菜单；
 *   2. 选择下载目录使用文件夹图标（不是「+」），选择下载目录与 MCP 入口带文字标签与 tooltip；
 *   3. MutationObserver 重挂载、代次去重（更新的 data-qb-inc 不被旧上下文抢回）、
 *      取不到宿主 header 时降级挂到 body；
 *   4. 兜底选目录成功后跨文档更新 #qb-openfolder-btn.title（window.parent.document）；
 *   5. 宿主主题同步：data-theme + Pinia vuetorrent.theme.mode + Vuetify theme.change + localStorage。
 *
 * 依赖 jsdom（不在仓库依赖里，按需安装）：
 *
 *   mkdir -p /tmp/qb-jsdom && cd /tmp/qb-jsdom && npm i jsdom
 *   NODE_PATH=/tmp/qb-jsdom/node_modules node scripts/test_inject_titlebar_js.mjs
 *
 * 未安装 jsdom 时打印 skip 并返回 0。
 */

import fs from 'node:fs';
import path from 'node:path';
import { createRequire } from 'node:module';
import { fileURLToPath } from 'node:url';

const here = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(here, '..');
const PREFIX = '/app/qBittorrent-VueTorrent';

let JSDOM = null;
async function loadJsdom() {
  try { return (await import('jsdom')).JSDOM; } catch (e) {}
  const require = createRequire(import.meta.url);
  const candidates = [];
  if (process.env.NODE_PATH) {
    for (const p of process.env.NODE_PATH.split(path.delimiter)) {
      if (p) candidates.push(path.join(p, 'jsdom'));
    }
  }
  candidates.push(path.join(repoRoot, 'node_modules', 'jsdom'));
  for (const c of candidates) {
    try { return require(c).JSDOM; } catch (e) {}
  }
  return null;
}
JSDOM = await loadJsdom();
if (!JSDOM) {
  console.log('[skip] 未找到 jsdom；安装方式见脚本头部注释');
  process.exit(0);
}

function renderInject(s) {
  let out = '';
  for (let i = 0; i < s.length; i++) {
    const ch = s[i];
    if (ch !== '%' || i + 1 >= s.length) { out += ch; continue; }
    const nx = s[i + 1];
    if (nx === '%') { out += '%'; i++; }
    else if (nx === 's') { out += PREFIX; i++; }
    else out += ch;
  }
  return out.split('{{PREFIX}}').join(PREFIX);
}
const injectHtml = renderInject(fs.readFileSync(path.join(repoRoot, 'gateway', 'assets', 'inject.js.tmpl'), 'utf8'));
function injectScripts() {
  const out = [];
  const re = /<script[^>]*>([\s\S]*?)<\/script>/g;
  let m;
  while ((m = re.exec(injectHtml))) out.push(m[1]);
  return out;
}
const SCRIPTS = injectScripts();
const tick = (ms = 40) => new Promise((r) => setTimeout(r, ms));
let failures = 0;
function check(name, cond, detail) {
  if (cond) console.log('  ok   ' + name);
  else { failures++; console.error('  FAIL ' + name + (detail ? ' :: ' + detail : '')); }
}

function makeFrame(parentHtml) {
  const parentDom = new JSDOM(parentHtml, {
    url: 'http://host.local/',
    runScripts: 'outside-only',
    pretendToBeVisual: true,
  });
  const pwin = parentDom.window;
  const fr = pwin.document.getElementById('fr');
  const cwin = fr.contentWindow;
  const cdoc = cwin.document;
  cdoc.body.innerHTML = '<div id="app"></div>';
  cwin.__qbtToken = 't';
  cwin.fetch = function () { return Promise.resolve({ json: () => Promise.resolve({ success: false }) }); };
  return { parentDom, pwin, pdoc: pwin.document, cwin, cdoc };
}
const HEADER_HTML = '<!doctype html><html><body>' +
  '<div class="trim-ui__app-layout--window">' +
  '  <div class="trim-ui__app-layout--header"><div>title</div><div class="hdr-right"></div></div>' +
  '  <iframe id="fr"></iframe>' +
  '</div></body></html>';

// ---------------------------------------------------------------------------
console.log('\n[1] 4 个入口直接平铺在标题栏右侧');
{
  const f = makeFrame(HEADER_HTML);
  for (const s of SCRIPTS) f.cwin.eval(s);
  await tick(260);
  const right = f.pdoc.querySelector('.hdr-right');
  const ids = [...right.children].filter((e) => /^qb-/.test(e.id)).map((e) => e.id);
  check('4 个入口直接作为标题栏右侧容器的子元素（无多余包装、不被挤压）',
    JSON.stringify(ids) === JSON.stringify(['qb-pickfolder-btn', 'qb-openfolder-btn', 'qb-newwindow-btn', 'qb-mcp-btn']) &&
    right.children.length === 4 && !f.pdoc.getElementById('qb-toolbar-group'),
    JSON.stringify(ids));
  check('没有 ⋮ 按钮与下拉菜单', !f.pdoc.getElementById('qb-more-btn') && !f.pdoc.getElementById('qb-more-menu'));
  const pick = f.pdoc.getElementById('qb-pickfolder-btn');
  const pickSvg = pick && pick.querySelector('svg');
  check('选择下载目录用文件夹图标（不是 +）',
    !!pickSvg && pickSvg.innerHTML.indexOf('M12 5v14') < 0 && pickSvg.innerHTML.indexOf('m13 4v6') < 0 && pickSvg.innerHTML.indexOf('h6') < 0,
    pickSvg ? pickSvg.innerHTML : 'no svg');
  const open = f.pdoc.getElementById('qb-openfolder-btn');
  const nw = f.pdoc.getElementById('qb-newwindow-btn');
  const mcp = f.pdoc.getElementById('qb-mcp-btn');
  const btns = [pick, open, nw, mcp];
  check('4 个入口均为纯图标：仅有 1 个 svg，无文字标签与文本节点',
    btns.every((b) => b.children.length === 1 && !!b.firstElementChild && b.firstElementChild.tagName.toLowerCase() === 'svg') &&
    btns.every((b) => b.textContent.trim() === '' && !b.querySelector('.qb-tbtn-label')) &&
    !!open.querySelector('svg') && !!nw.querySelector('svg') && !!mcp.querySelector('svg'),
    JSON.stringify(btns.map((b) => [b.children.length, b.textContent.trim()])));
  check('4 个入口的 tooltip(title) 与 aria-label 齐全且一致',
    pick.title === '选择下载目录（立即生效）' && open.title === '打开下载目录' &&
    nw.title === '在新标签页打开' && mcp.title.indexOf('MCP') >= 0 &&
    btns.every((b) => !!b.title && b.getAttribute('aria-label') === b.title),
    JSON.stringify(btns.map((b) => [b.title, b.getAttribute('aria-label')])));
  const ORIG_CLASS = 'qb-tbtn flex h-full w-base shrink-0 cursor-pointer items-center justify-center px-[15px] text-[var(--semi-color-text-0)] hover:bg-[var(--semi-color-fill-0)]';
  check('4 个按钮统一复用原始 Tailwind 工具类（固定 w-base 宽度/h-full/px-[15px]/居中/hover），无逐按钮特例与内联样式',
    btns.every((b) => b.className === ORIG_CLASS && !b.getAttribute('style')),
    JSON.stringify(btns.map((b) => [b.className, b.getAttribute('style')])));
  check('按钮带键盘可达属性（role=button/tabindex=0）',
    btns.every((b) => b.getAttribute('role') === 'button' && b.getAttribute('tabindex') === '0'));
  check('图标沿用原始 16×16 viewBox=0 0 24 24 尺寸',
    btns.every((b) => b.querySelector('svg').getAttribute('width') === '16' && b.querySelector('svg').getAttribute('height') === '16' && b.querySelector('svg').getAttribute('viewBox') === '0 0 24 24'));
  const css = f.pdoc.getElementById('qb-toolbar-style').textContent;
  check('注入样式只补充降级容器与 focus-visible，不再用自定义 .qb-tbtn 布局规则覆盖宿主类',
    css.indexOf('#qb-toolbar-group[data-qb-fallback=\'1\']{position:fixed;') >= 0 &&
    css.indexOf('.qb-tbtn:focus-visible{') >= 0 &&
    css.indexOf('.qb-tbtn{display') < 0 && css.indexOf('inline-flex') < 0 && css.indexOf('padding') < 0 &&
    css.indexOf('#qb-toolbar-group .qb-tbtn svg') < 0,
    css);
  check('已移除 .qb-tbtn-label 标签样式与窄屏隐藏标签媒体查询',
    css.indexOf('qb-tbtn-label') < 0 && css.indexOf('@media') < 0 && injectHtml.indexOf('qb-tbtn-label') < 0,
    css.slice(-260));
  check('渲染串中不再拼接文字标签', injectHtml.indexOf('qb-tbtn-label') < 0 && injectHtml.indexOf('el.innerHTML=svg;') >= 0);
  check('渲染结果不含原生 alert', injectHtml.indexOf('alert(') < 0);

  // MutationObserver：宿主标题栏重渲染把 4 个按钮冲掉后能自动补回
  btns.forEach((b) => b.parentNode.removeChild(b));
  right.appendChild(f.pdoc.createElement('span'));
  await tick(220);
  const again = [...right.children].filter((e) => /^qb-/.test(e.id)).map((e) => e.id);
  check('MutationObserver 重挂载补回 4 个按钮（顺序不变）',
    JSON.stringify(again) === JSON.stringify(['qb-pickfolder-btn', 'qb-openfolder-btn', 'qb-newwindow-btn', 'qb-mcp-btn']) &&
    !f.pdoc.getElementById('qb-toolbar-group'),
    JSON.stringify(again));
  f.parentDom.window.close();
}

// ---------------------------------------------------------------------------
console.log('\n[2] 代次去重：更新的 data-qb-inc 不被旧上下文抢回');
{
  const f = makeFrame(HEADER_HTML);
  const future = 'qb' + (Date.now() + 600000);
  const existing = f.pdoc.createElement('div');
  existing.id = 'qb-pickfolder-btn';
  existing.className = 'qb-tbtn flex h-full w-base shrink-0';
  existing.setAttribute('data-qb-inc', future);
  f.pdoc.querySelector('.hdr-right').appendChild(existing);
  for (const s of SCRIPTS) f.cwin.eval(s);
  await tick(260);
  const qbEls = [...f.pdoc.querySelectorAll('#qb-pickfolder-btn,#qb-openfolder-btn,#qb-newwindow-btn,#qb-mcp-btn')];
  check('已有更新代次时旧上下文不覆盖、不补建其它按钮',
    qbEls.length === 1 && qbEls[0] === existing && existing.children.length === 0,
    JSON.stringify(qbEls.map((e) => e.id)));
  f.parentDom.window.close();
}

// ---------------------------------------------------------------------------
console.log('\n[3] 取不到宿主 header 时降级挂到 body');
{
  const f = makeFrame('<!doctype html><html><body><iframe id="fr"></iframe></body></html>');
  for (const s of SCRIPTS) f.cwin.eval(s);
  await tick(260);
  const grp = f.pdoc.getElementById('qb-toolbar-group');
  check('按钮组降级挂到父文档 body', !!grp && grp.parentNode === f.pdoc.body);
  check('降级模式带 data-qb-fallback 与 4 个入口', !!grp && grp.getAttribute('data-qb-fallback') === '1' && grp.children.length === 4);
  f.parentDom.window.close();
}

// ---------------------------------------------------------------------------
console.log('\n[4] 兜底选目录：跨文档更新 #qb-openfolder-btn.title，不弹 alert');
{
  const f = makeFrame(HEADER_HTML);
  f.cwin.fetch = function (input, init) {
    const url = String(input);
    if (url.indexOf('/api/set-save-path') >= 0) {
      return Promise.resolve({ json: () => Promise.resolve({ success: true, applied: true }) });
    }
    return Promise.resolve({ json: () => Promise.resolve({ success: false }) });
  };
  f.cwin.alert = function () { f.cwin.__alerted = true; };
  for (const s of SCRIPTS) f.cwin.eval(s);
  await tick(260);
  f.cwin.__qbSdk.pickUserFile = function () { return Promise.resolve(['/vol1/picked']); };
  f.pdoc.getElementById('qb-pickfolder-btn').click();
  await tick(1000);
  const open = f.pdoc.getElementById('qb-openfolder-btn');
  check('跨文档（父文档）更新 #qb-openfolder-btn.title',
    open.title === '打开下载目录: /vol1/picked', open.title);
  check('未调用原生 alert', !f.cwin.__alerted);
  f.parentDom.window.close();
}

// ---------------------------------------------------------------------------
console.log('\n[5] 宿主主题同步到 Vuetify / Pinia / localStorage');
{
  const f = makeFrame(HEADER_HTML);
  const theme = { mode: 'system', dark: 'dark-legacy', light: 'light-legacy' };
  f.cwin.__themeUpdateCalls = 0;
  f.cdoc.getElementById('app').__vue_app__ = {
    config: { globalProperties: {
      $pinia: { _s: new Map([['vuetorrent', { theme, updateTheme() { f.cwin.__themeUpdateCalls++; } }]]) },
      $vuetify: { theme: { change(id) { f.cwin.__vuetifyChanged = id; } } },
    } },
  };
  f.pwin.localStorage.setItem('vuetorrent_webuiSettings', JSON.stringify({ theme: { mode: 'system' }, language: 'zh-Hans' }));
  for (const s of SCRIPTS) f.cwin.eval(s);
  await tick(200);
  f.cwin.__qbApplyHostTheme('dark');
  await tick(20);
  check('data-theme=dark', f.cdoc.documentElement.getAttribute('data-theme') === 'dark');
  check('Pinia vuetorrent.theme.mode=dark', theme.mode === 'dark', theme.mode);
  check('Vuetify theme.change → dark-legacy', f.cwin.__vuetifyChanged === 'dark-legacy', f.cwin.__vuetifyChanged);
  const saved = JSON.parse(f.pwin.localStorage.getItem('vuetorrent_webuiSettings'));
  check('localStorage 保留其它字段且 theme.mode=dark', saved.language === 'zh-Hans' && saved.theme.mode === 'dark', JSON.stringify(saved));
  f.cwin.__qbApplyHostTheme('light');
  await tick(10);
  check('切浅色：data-theme=light / light-legacy',
    f.cdoc.documentElement.getAttribute('data-theme') === 'light' && f.cwin.__vuetifyChanged === 'light-legacy');
  f.parentDom.window.close();
}

console.log(failures ? `\nFAILED: ${failures}` : '\nALL PASSED');
process.exit(failures ? 1 : 0);