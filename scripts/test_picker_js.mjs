/**
 * Copyright (C) 2024-2026 yukihana
 * SPDX-License-Identifier: GPL-2.0
 */

/**
 * 目录选择器前端行为回归（CI 与本地均可运行）。
 *
 * 覆盖 gateway/assets/picker.js.tmpl 的核心行为：
 *   1. 应用内嵌原生 WebUI：.pathDirectory / 动态监视文件夹 / .pathFile 装饰，静态目录排除；
 *   2. 独立标签页：window.open('/app-auth/pick-user-file?...') + 回调 postMessage 回填；
 *   3. 取消 / 弹窗被拦 / 空页面 / 非网关页面 等降级路径；
 *   4. VueTorrent：组件树里的 ServerPathField 装饰、emit('update:modelValue') 回填、
 *      创建种子（.torrent 规则）走「选目录 + 补文件名」；
 *   5. iframe：Penpal 桥直调 pickUserFile，桥不可用回退授权路由；标题栏「选择下载目录」；
 *   6. 移动端无 opener：localStorage/storage 事件跨窗口回传、state 校验与重复结果防护。
 *
 * 依赖 jsdom（不在仓库依赖里，按需安装）：
 *
 *   mkdir -p /tmp/qb-picker && cd /tmp/qb-picker
 *   pnpm add jsdom            # 或 npm i jsdom
 *   NODE_PATH=/tmp/qb-picker/node_modules node scripts/test_picker_js.mjs
 *
 * 未安装 jsdom 时脚本打印 skip 并返回 0，不会影响其它测试。
 */

import fs from 'node:fs';
import path from 'node:path';
import { createRequire } from 'node:module';
import { fileURLToPath } from 'node:url';

const here = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(here, '..');
const PREFIX = '/app/qbittorrent';

// ---------------------------------------------------------------------------
// 加载 jsdom（找不到就跳过）
// ---------------------------------------------------------------------------
let JSDOM = null;
async function loadJsdom() {
  try {
    return (await import('jsdom')).JSDOM;
  } catch (e) {
    // 允许用 NODE_PATH 指定 jsdom 安装位置
  }
  const require = createRequire(import.meta.url);
  const candidates = [];
  if (process.env.NODE_PATH) {
    for (const p of process.env.NODE_PATH.split(path.delimiter)) {
      if (p) candidates.push(path.join(p, 'jsdom'));
    }
  }
  candidates.push(path.join(repoRoot, 'node_modules', 'jsdom'));
  for (const c of candidates) {
    try {
      return require(c).JSDOM;
    } catch (e) {
      // 继续尝试下一个
    }
  }
  return null;
}

JSDOM = await loadJsdom();
if (!JSDOM) {
  console.log('[skip] 未找到 jsdom；安装方式见脚本头部注释');
  process.exit(0);
}

// ---------------------------------------------------------------------------
// 被测试的脚本
// ---------------------------------------------------------------------------
const pickerTemplate = fs.readFileSync(path.join(repoRoot, 'gateway', 'assets', 'picker.js.tmpl'), 'utf8');
const pickerCode = pickerTemplate
  .replace(/^<script>/, '')
  .replace(/<\/script>\s*$/, '')
  .split('{{PREFIX}}').join(PREFIX);

// ---------------------------------------------------------------------------
// 断言与脚手架
// ---------------------------------------------------------------------------
let failures = 0;

function check(name, cond, detail) {
  if (cond) {
    console.log(`  ok   ${name}`);
  } else {
    failures++;
    console.error(`  FAIL ${name}${detail ? ' :: ' + detail : ''}`);
  }
}

function makeDom(html, opts = {}) {
  const url = opts.url || 'http://nas.local' + PREFIX + '/';
  const dom = new JSDOM(html, { url, runScripts: 'outside-only', pretendToBeVisual: true });
  const win = dom.window;
  // 默认模拟 qBittorrent 原生 WebUI 嵌在应用页面中的 iframe。
  // 独立标签页必须显式传入 standalone:true，避免把已禁用的场景误当成可用场景测试。
  if (!opts.standalone) {
    Object.defineProperty(win, 'self', { value: {}, configurable: true });
    Object.defineProperty(win, 'parent', {
      value: { location: { pathname: PREFIX + '/' } },
      configurable: true,
    });
  }
  win.__opened = [];
  win.__fetches = [];
  win.__probed = [];
  win.open = function (href, target, features) {
    win.__opened.push({ href, target, features });
    if (opts.blockPopup) return null;
    return { closed: false, focus() {}, close() { this.closed = true; } };
  };
  win.fetch = function (input, init) {
    const target = String(input);
    win.__fetches.push({ url: target, init });
    if (target.indexOf('/api/check-dir') >= 0) {
      // 默认：探针通过（老网关没有该端点时前端也按「放行」处理）
      let body = {};
      try { body = JSON.parse((init && init.body) || '{}'); } catch (e) {}
      win.__probed.push(body.path);
      const res = opts.checkDir ? opts.checkDir(body.path) : null;
      return Promise.resolve({ json: () => Promise.resolve(res || { success: true, ok: true, path: body.path }) });
    }
    if (target.indexOf('/api/convert-path') >= 0) {
      return Promise.resolve({ json: () => Promise.resolve({ success: true, displayPath: '/语义路径/下载' }) });
    }
    if (target.indexOf('/api/set-save-path') >= 0) {
      return Promise.resolve({ json: () => Promise.resolve({ success: true, applied: false }) });
    }
    return Promise.resolve({ json: () => Promise.resolve({ success: false }) });
  };
  win.__qbtToken = 'test-token';
  if (opts.beforeEval) opts.beforeEval(win);
  win.eval(pickerCode);
  return dom;
}

const tick = (ms = 30) => new Promise((r) => setTimeout(r, ms));

function buttonOf(input) {
  if (input.parentNode && input.parentNode.querySelector) {
    const wrapped = input.parentNode.querySelector('button.qb-pick-btn');
    if (wrapped) return wrapped;
  }
  const field = input.closest ? input.closest('[data-qb-pick="vue"]') : null;
  if (field) return field.querySelector('button.qb-pick-btn');
  return null;
}

function clickButton(input) {
  const btn = buttonOf(input);
  if (!btn) throw new Error('输入框没有对应的选择按钮');
  btn.click();
  return btn;
}

function authState(href) {
  return new URL(href).searchParams.get('state');
}

function deliver(win, state, paths, status = 'success') {
  win.dispatchEvent(new win.MessageEvent('message', {
    origin: 'http://nas.local',
    data: { type: 'qb:pick', state, status, paths: status === 'success' ? paths : [] },
  }));
}

// ---------------------------------------------------------------------------
// 1. 原生 WebUI：字段装饰 + 独立标签页授权回填
// ---------------------------------------------------------------------------
console.log('\n[1] 应用内嵌原生 WebUI 字段装饰 + 授权回填');
{
  const dom = makeDom(`<!doctype html><html><body>
    <div><label for="savepath_text">Default Save Path:</label>
      <input type="text" id="savepath_text" class="pathDirectory"></div>
    <div><input type="text" id="webui_files_location_textarea" class="pathDirectory"></div>
    <div><input type="text" id="text_watch_0"></div>
    <div><input type="text" id="cb_watch_txt_0"></div>
    <div><input type="text" id="ssl_cert_text" class="pathFile"></div>
  </body></html>`);
  const win = dom.window;
  const doc = win.document;
  await tick();

  check('默认保存路径被装饰', !!buttonOf(doc.querySelector('#savepath_text')));
  check('WebUI 静态目录被排除', !buttonOf(doc.querySelector('#webui_files_location_textarea')));
  check('监视文件夹动态行被装饰', !!buttonOf(doc.querySelector('#text_watch_0')));
  check('监视文件夹 other 行被装饰', !!buttonOf(doc.querySelector('#cb_watch_txt_0')));
  check('pathFile 字段被装饰', !!buttonOf(doc.querySelector('#ssl_cert_text')));

  let inputEvents = 0;
  doc.querySelector('#savepath_text').addEventListener('input', () => { inputEvents++; });

  clickButton(doc.querySelector('#savepath_text'));
  check('点击后打开 /app-auth 授权页',
    win.__opened.length === 1 && win.__opened[0].href.indexOf('/app-auth/pick-user-file?') > 0,
    JSON.stringify(win.__opened));
  const href = win.__opened[0].href;
  check('授权 URL 带 appName', href.indexOf('appName=qbittorrent') > 0, href);
  check('授权 URL 带 directory=true', href.indexOf('directory=true') > 0, href);
  check('授权 URL 指向网关回调页',
    decodeURIComponent(href).indexOf(PREFIX + '/__qb-pick-callback.html') > 0, href);

  deliver(win, authState(href), ['/vol1/1000/downloads']);
  await tick();
  check('回调结果回填输入框', doc.querySelector('#savepath_text').value === '/vol1/1000/downloads',
    doc.querySelector('#savepath_text').value);
  check('回填触发 input 事件（框架能同步 v-model）', inputEvents >= 1, String(inputEvents));
  const successToast = doc.querySelector('.qb-pick-toast.success');
  check('提示使用语义路径', !!successToast && successToast.textContent.indexOf('/语义路径/下载') >= 0,
    successToast ? successToast.textContent : '');

  // 页面重渲染丢掉按钮后要能补回来
  const wrap = doc.querySelector('#savepath_text').parentNode;
  wrap.querySelector('button.qb-pick-btn').remove();
  win.__qbPick.refresh();
  check('原生字段按钮丢失后能补回', !!buttonOf(doc.querySelector('#savepath_text')));

  const lp = win.__qbPick.diag().lastPick || {};
  check('diag 记录最近一次选择（authorization 通道完成）', lp.channel === 'auth' && lp.stage === 'done' && lp.path === '/vol1/1000/downloads',
    JSON.stringify(lp));
  const before = doc.querySelector('#savepath_text').value;
  clickButton(doc.querySelector('#savepath_text'));
  deliver(win, authState(win.__opened[win.__opened.length - 1].href), [], 'cancel');
  await tick();
  check('取消时不改值', doc.querySelector('#savepath_text').value === before);
}

// ---------------------------------------------------------------------------
// 1b. 原生 UI「自动从此处添加 torrent」：保存位置格子是绝对定位叠放的
// ---------------------------------------------------------------------------
console.log('\n[1b] 监视文件夹的保存位置格子');
{
  const dom = makeDom(`<!doctype html><html><body>
    <table id="watched_folders_tab"><tbody><tr>
      <td><input type="text" id="text_watch_0"></td>
      <td><div class="select-watched-folder-editable">
        <select id="cb_watch_0"><option>默认保存位置</option><option>其他…</option></select>
        <input type="text" id="cb_watch_txt_0" hidden>
        <img id="addFolderImg_0">
      </div></td>
    </tr></tbody></table>
  </body></html>`);
  const win = dom.window;
  const doc = win.document;
  await tick();

  const box = doc.querySelector('.select-watched-folder-editable');
  const other = doc.querySelector('#cb_watch_txt_0');
  const btn = box.querySelector('button.qb-pick-btn');
  check('保存位置输入框被装饰', !!btn);
  check('输入框没有被包进 flex 容器（不会挤到左边）', other.parentNode === box, other.parentNode && other.parentNode.className);
  check('按钮绝对定位在格子右端', !!btn && btn.style.position === 'absolute' && btn.style.right === '0px',
    btn ? btn.style.cssText : '');
  check('未选「其他」时按钮隐藏', !!btn && btn.style.display === 'none', btn ? btn.style.display : '');

  // 模拟用户选择「其他…」：qB 只是把 hidden 去掉
  other.hidden = false;
  box.dispatchEvent(new win.Event('change', { bubbles: true }));
  await tick();
  check('选「其他」后按钮显示', btn.style.display === '', btn.style.display);
  const sel = box.querySelector('#cb_watch_0');
  check('下拉框缩短，给按钮留出固定一格（不再压住箭头）',
    String(sel.style.width).indexOf('22px') >= 0, sel.style.width);
  check('输入框与下拉框同宽', String(other.style.width).indexOf('22px') >= 0, other.style.width);

  clickButton(other);
  const href = win.__opened[win.__opened.length - 1].href;
  deliver(win, authState(href), ['/vol1/1000/other']);
  await tick();
  check('保存位置格子回填正确', other.value === '/vol1/1000/other', other.value);
}
// ---------------------------------------------------------------------------
// 1c. 字段在隐藏页签里挂载、之后才显示：应重新量宽并升级为整行布局
// ---------------------------------------------------------------------------
console.log('\n[1c] 隐藏页签里的字段');
{
  const dom = makeDom('<!doctype html><html><body><div id="row"><input id="w" class="pathDirectory"></div></body></html>');
  const win = dom.window;
  const doc = win.document;
  await tick();

  const input = doc.querySelector('#w');
  const wrap = input.parentNode;
  check('隐藏时先按内联布局挂载',
    wrap.getAttribute('data-qb-pick-wrap') === '1' && wrap.getAttribute('data-qb-pick-full') !== '1',
    wrap.getAttribute('data-qb-pick-full'));

  // 模拟页签显示出来：元素可见且占满一行
  Object.defineProperty(input, 'offsetParent', { value: doc.body, configurable: true });
  input.getBoundingClientRect = () => ({ width: 300, height: 20 });
  wrap.parentNode.getBoundingClientRect = () => ({ width: 300, height: 20 });
  win.__qbPick.refresh();
  check('显示后升级为整行布局', wrap.getAttribute('data-qb-pick-full') === '1', wrap.style.cssText);
  check('升级后输入框可伸缩', input.style.flex === '1 1 auto', input.style.cssText);
}
// ---------------------------------------------------------------------------
// 2. 弹窗被拦截
// ---------------------------------------------------------------------------
console.log('\n[2] 弹窗被浏览器拦截');
{
  const dom = makeDom('<!doctype html><html><body><input id="p" class="pathDirectory"></body></html>',
    { blockPopup: true });
  const win = dom.window;
  await tick();
  clickButton(win.document.querySelector('#p'));
  await tick();
  const toast = win.document.querySelector('.qb-pick-toast');
  check('给出允许弹窗的提示', !!toast && /弹出窗口/.test(toast.textContent), toast ? toast.textContent : '');
  check('按钮恢复可点击', buttonOf(win.document.querySelector('#p')).disabled === false);
}

// ---------------------------------------------------------------------------
// 3. VueTorrent：组件树装饰 + emit 回填
// ---------------------------------------------------------------------------
console.log('\n[3] VueTorrent 组件树装饰与 emit 回填');
{
  const dom = makeDom('<!doctype html><html><body><div id="app"></div></body></html>');
  const win = dom.window;
  const doc = win.document;
  await tick();

  function makeField() {
    const field = doc.createElement('div');
    field.className = 'v-field';
    field.innerHTML = '<div class="v-field__input"><input role="combobox"></div>' +
      '<div class="v-field__append-inner"><button class="arrow">v</button></div>';
    doc.getElementById('app').appendChild(field);
    return field;
  }

  const dirField = makeField();
  const fileField = makeField();
  const dirVNode = {
    type: { __name: 'ServerPathField' },
    props: { 'history-key': 'TORRENT_PATH', title: '默认保存路径' },
    el: dirField,
    component: { vnode: { props: { 'onUpdate:modelValue': true } }, emit(ev, v) { win.__emitted = [ev, v]; } },
    children: null,
  };
  const fileVNode = {
    type: { __name: 'ServerPathField' },
    props: { 'history-key': 'TORRENT_PATH', rules: [(e) => !e || e.endsWith('.torrent')] },
    el: fileField,
    component: { vnode: { props: { 'onUpdate:modelValue': true } }, emit(ev, v) { win.__emittedFile = [ev, v]; } },
    children: null,
  };
  // 「移动种子」：MoveTorrentDialog 里是普通 HistoryField（带 history-key），必须靠祖先识别
  const moveField = makeField();
  const moveHistoryVNode = {
    type: { __name: 'HistoryField' },
    props: { 'history-key': 'TORRENT_PATH', label: '新路径' },
    el: moveField,
    component: { emit(ev, v) { win.__emittedMove = [ev, v]; } },
    children: null,
  };
  const moveDialogVNode = {
    type: { __name: 'MoveTorrentDialog' },
    props: { modelValue: true },
    el: doc.createElement('div'),
    children: [moveHistoryVNode],
    component: null,
  };
  // 反例：搜索框 / 批量重命名等也是 HistoryField，不能挂目录按钮
  const searchField = makeField();
  const searchVNode = {
    type: { __name: 'HistoryField' },
    props: { 'history-key': 'SEARCH_ENGINE_QUERY' },
    el: searchField,
    component: null,
    children: null,
  };
  // 模拟 Vue 3 生产版：app._instance 为 null，根 vnode 只挂在容器的 _vnode 上
  const appEl = doc.getElementById('app');
  appEl._vnode = {
    type: { name: 'Root' }, props: null, el: appEl,
    children: [dirVNode, fileVNode, moveDialogVNode, searchVNode], component: null,
  };
  appEl.__vue_app__ = { _instance: null, _container: appEl };
  win.__qbPick.refresh();
  await tick();

  check('ServerPathField 按钮进 append-inner',
    !!dirField.querySelector('.v-field__append-inner button.qb-pick-btn'));
  check('带 .torrent 规则的字段也被装饰',
    !!fileField.querySelector('.v-field__append-inner button.qb-pick-btn'));

  check('移动种子对话框的目标路径被装饰',
    !!moveField.querySelector('.v-field__append-inner button.qb-pick-btn'));
  check('搜索框等其它 history-key 字段不被装饰',
    !searchField.querySelector('button.qb-pick-btn'));

  dirField.querySelector('button.qb-pick-btn').remove();
  win.__qbPick.refresh();
  await tick();
  check('Vue 字段按钮丢失后能补回', !!dirField.querySelector('button.qb-pick-btn'));

  clickButton(dirField.querySelector('input'));
  deliver(win, authState(win.__opened[win.__opened.length - 1].href), ['/vol1/1000/movies']);
  await tick();
  check('回填走组件 emit(update:modelValue)',
    !!win.__emitted && win.__emitted[0] === 'update:modelValue' && win.__emitted[1] === '/vol1/1000/movies',
    JSON.stringify(win.__emitted));

  clickButton(fileField.querySelector('input'));
  deliver(win, authState(win.__opened[win.__opened.length - 1].href), ['/vol1/1000/torrents']);
  await tick();
  check('新建文件字段填「目录/」并提示补文件名',
    !!win.__emittedFile && win.__emittedFile[1] === '/vol1/1000/torrents/',
    JSON.stringify(win.__emittedFile));
}

// ---------------------------------------------------------------------------
// 3a2. VueTorrent 2.39：隐藏上游 ServerPathField 自带的文件夹浏览按钮
// ---------------------------------------------------------------------------
console.log('\n[3a2] VueTorrent 2.39 上游文件夹按钮隐藏');
{
  const dom = makeDom('<!doctype html><html><body><div id="app"></div></body></html>');
  const win = dom.window;
  const doc = win.document;
  await tick();

  function makeFieldWithExplorer() {
    const field = doc.createElement('div');
    field.className = 'v-field';
    field.innerHTML = '<div class="v-field__input"><input role="combobox"></div>' +
      '<div class="v-field__append-inner">' +
        '<button class="v-btn v-btn--icon" data-upstream="1">' +
          '<span class="v-btn__content"><i class="mdi-folder mdi v-icon"></i></span>' +
        '</button>' +
      '</div>';
    doc.getElementById('app').appendChild(field);
    return field;
  }

  const dirField = makeFieldWithExplorer();
  const searchField = makeFieldWithExplorer();
  const dirVNode = {
    type: { __name: 'ServerPathField' },
    props: { 'history-key': 'TORRENT_PATH', title: '默认保存路径（完成时）' },
    el: dirField,
    component: { emit() {} },
    children: null,
  };
  const searchVNode = {
    type: { __name: 'HistoryField' },
    props: { 'history-key': 'SEARCH_ENGINE_QUERY' },
    el: searchField,
    component: null,
    children: null,
  };
  const appEl = doc.getElementById('app');
  appEl._vnode = { type: { name: 'Root' }, props: null, el: appEl, children: [dirVNode, searchVNode], component: null };
  appEl.__vue_app__ = { _instance: null, _container: appEl };
  win.__qbPick.refresh();
  await tick();

  const box = dirField.querySelector('.v-field__append-inner');
  const upstream = dirField.querySelector('button[data-upstream]');
  check('fnOS 选择器按钮仍在 append-inner 左侧',
    !!box.querySelector('button.qb-pick-btn') && box.firstElementChild.classList.contains('qb-pick-btn'),
    box.innerHTML);
  check('上游自带的文件夹按钮被隐藏',
    upstream.style.display === 'none' && upstream.getAttribute('data-qb-pick-hidden') === '1',
    upstream.getAttribute('style') || '');
  check('非路径字段的上游按钮不受影响',
    searchField.querySelector('button[data-upstream]').style.display !== 'none');

  // 上游重渲染把按钮换成新节点：下一轮扫描要能再次藏掉
  const fresh = doc.createElement('button');
  fresh.className = 'v-btn v-btn--icon';
  fresh.setAttribute('data-upstream', '2');
  fresh.innerHTML = '<span class="v-btn__content"><i class="mdi-folder mdi v-icon"></i></span>';
  upstream.parentNode.replaceChild(fresh, upstream);
  win.__qbPick.refresh();
  await tick();
  check('重渲染后新建的上游按钮也会被隐藏', fresh.style.display === 'none', fresh.getAttribute('style') || '');

  // DOM 兜底路径（组件树没匹配到、按标签识别字段）同样隐藏上游按钮
  const fallbackField = doc.createElement('div');
  fallbackField.className = 'v-input';
  fallbackField.innerHTML = '<div class="v-field">' +
    '<div class="v-label">默认保存路径（完成时）</div>' +
    '<div class="v-field__input"><input role="combobox"></div>' +
    '<div class="v-field__append-inner">' +
      '<button class="v-btn v-btn--icon" data-upstream="3">' +
        '<span class="v-btn__content"><i class="mdi-folder mdi v-icon"></i></span>' +
      '</button>' +
    '</div>' +
  '</div>';
  appEl.appendChild(fallbackField);
  appEl._vnode = { type: { name: 'Root' }, children: [] };
  win.__qbPick.refresh();
  await tick();
  check('兜底路径也隐藏上游文件夹按钮',
    fallbackField.querySelector('button.qb-pick-btn') &&
    fallbackField.querySelector('button[data-upstream="3"]').style.display === 'none',
    fallbackField.innerHTML);
}

// ---------------------------------------------------------------------------
// 3b. 组件树匹配不到时的 DOM 兜底（按标签/值识别路径框）
// ---------------------------------------------------------------------------
console.log('\n[3b] VueTorrent DOM 兜底');
{
  const dom = makeDom(`<!doctype html><html><body><div id="app"></div>
    <div class="v-input"><div class="v-field">
      <div class="v-label">默认保存路径</div>
      <div class="v-field__input"><input role="combobox"></div>
      <div class="v-field__append-inner"></div>
    </div></div>
    <div class="v-input"><div class="v-field">
      <div class="v-label">搜索</div>
      <div class="v-field__input"><input value="abc"></div>
      <div class="v-field__append-inner"></div>
    </div></div>
  </body></html>`);
  const win = dom.window;
  const doc = win.document;
  await tick();

  // 有根 vnode，但里面没有任何 ServerPathField，模拟上游组件改名/重构
  const appEl = doc.getElementById('app');
  appEl._vnode = { type: { name: 'Root' }, children: [] };
  appEl.__vue_app__ = { _instance: null, _container: appEl };
  win.__qbPick.refresh();
  await tick();

  const fields = doc.querySelectorAll('.v-field');
  check('兜底：按标签给路径框挂按钮', !!fields[0].querySelector('button.qb-pick-btn'));
  check('兜底：非路径字段不挂按钮', !fields[1].querySelector('button.qb-pick-btn'));
  check('diag 能看出兜底命中的字段数', win.__qbPick.diag().labelMatches >= 1, JSON.stringify(win.__qbPick.diag().labelMatches));

  clickButton(fields[0].querySelector('input'));
  deliver(win, authState(win.__opened[win.__opened.length - 1].href), ['/vol1/1000/fallback']);
  await tick();
  fields[0].querySelector('button.qb-pick-btn').remove();
  win.__qbPick.refresh();
  await tick();
  check('兜底按钮被重渲染丢掉后能补回', !!fields[0].querySelector('button.qb-pick-btn'));

  check('兜底字段也能回填', fields[0].querySelector('input').value === '/vol1/1000/fallback',
    fields[0].querySelector('input').value);
}
// ---------------------------------------------------------------------------
// 3c. 真实 zh-Hans 标签（VueTorrent 2.37 设置页用的是普通 VTextField）
// ---------------------------------------------------------------------------
console.log('\n[3c] 真实中文标签识别');
{
  const labels = [
    '默认保存路径（完成时）',
    '默认下载路径（未完成的种子）',
    '将 .torrent 文件复制到',
    '将已完成下载的 .torrent 文件复制到',
    '已创建的种子文件目标位置',
    '搜索',
  ];
  const selectLabels = ['当种子分类更改时', '当默认保存路径更改时', '当分类保存路径更改时'];
  const html = '<!doctype html><html><body><div id="app"></div>' + labels.map((l, i) =>
    `<div class="v-input" data-i="${i}"><div class="v-field">
       <div class="v-label">${l}</div>
       <div class="v-field__input"><input role="combobox"></div>
       <div class="v-field__append-inner"></div>
     </div></div>`).join('') +
    selectLabels.map((l, i) =>
      `<div class="v-input v-select" data-s="${i}"><div class="v-field">
         <div class="v-label">${l}</div>
         <div class="v-field__input"><input role="combobox" readonly value="automatic"></div>
         <div class="v-field__append-inner"></div>
       </div></div>`).join('') + '</body></html>';
  const dom = makeDom(html);
  const win = dom.window;
  const doc = win.document;
  await tick();

  const appEl = doc.getElementById('app');
  appEl._vnode = { type: { name: 'Root' }, children: [] };
  appEl.__vue_app__ = { _instance: null, _container: appEl };
  win.__qbPick.refresh();
  await tick();

  const fields = [...doc.querySelectorAll('.v-field')];
  check('设置页 5 个路径字段都挂上按钮',
    fields.slice(0, 5).every((f) => !!f.querySelector('button.qb-pick-btn')));
  check('搜索框不挂按钮', !fields[5].querySelector('button.qb-pick-btn'));
  check('「当…更改时」行为下拉框不挂按钮',
    fields.slice(6).every((f) => !f.querySelector('button.qb-pick-btn')));
  const d = win.__qbPick.diag();
  check('diag 的 labelMatches / labelFallback 正确',
    d.labelMatches === 5 && d.vueWalk && d.vueWalk.labelFallback === 5,
    JSON.stringify({ labelMatches: d.labelMatches, vueWalk: d.vueWalk }));

  // 「已创建的种子文件目标位置」是文件路径：选目录后补 "/" 并提示文件名
  clickButton(fields[4].querySelector('input'));
  deliver(win, authState(win.__opened[win.__opened.length - 1].href), ['/vol1/1000/torrents']);
  await tick();
  check('种子文件目标位置按 file-create 处理',
    fields[4].querySelector('input').value === '/vol1/1000/torrents/',
    fields[4].querySelector('input').value);

  // 已有文件名时：只换目录、保留文件名，提示显示最终文件路径
  // 等待首次回填的延迟复核完成，避免它覆盖第二次选择前手动输入的文件名。
  await tick(80);
  fields[4].querySelector('input').value = '/old/movie.torrent';
  clickButton(fields[4].querySelector('input'));
  deliver(win, authState(win.__opened[win.__opened.length - 1].href), ['/vol1/1000/torrents']);
  await tick();
  check('保留原 .torrent 文件名', fields[4].querySelector('input').value === '/vol1/1000/torrents/movie.torrent',
    fields[4].querySelector('input').value);
  const lastToast = doc.querySelector('.qb-pick-toast');
  check('提示显示最终文件路径（不是目录）', !!lastToast, lastToast ? lastToast.textContent : '');
}
// ---------------------------------------------------------------------------
// 3d. 宿主调用失败后，下一次点击自动改走授权弹窗
// ---------------------------------------------------------------------------
console.log('\n[3d] 宿主调用失败后的降级');
{
  const dom = makeDom('<!doctype html><html><body><input id="p" class="pathDirectory"></body></html>', {
    beforeEval(win) {
      Object.defineProperty(win, 'self', { value: {}, configurable: true });
      Object.defineProperty(win, 'parent', { value: { location: { pathname: '/' } }, configurable: true });
      win.__hostCalls = 0;
      win.__qbSdk = {
        ready: true,
        has(name) { return name === 'pickUserFile'; },
        getMethods() { return ['pickUserFile']; },
        pickUserFile() {
          win.__hostCalls++;
          return Promise.reject(new Error('host boom'));
        },
      };
    },
  });
  const win = dom.window;
  await tick();
  const input = win.document.querySelector('#p');

  clickButton(input);
  await tick(60);
  check('宿主失败时给出错误提示', !!win.document.querySelector('.qb-pick-toast.error'));
  check('失败时不弹授权窗口', win.__opened.length === 0);
  check('lastPick 记录 host-error', win.__qbPick.diag().lastPick.reason === 'host-error',
    JSON.stringify(win.__qbPick.diag().lastPick));

  // 第二次点击：探测结果已被置为不可用，应直接走授权路由
  clickButton(input);
  await tick(60);
  check('第二次点击改走授权路由', win.__opened.length === 1 &&
    win.__opened[0].href.indexOf('/app-auth/pick-user-file?') > 0, JSON.stringify(win.__opened));
  check('不再重复调用失败的宿主方法', win.__hostCalls === 1, String(win.__hostCalls));
}
// ---------------------------------------------------------------------------
// 4. 安全降级：空页面、非网关页面
// ---------------------------------------------------------------------------
console.log('\n[4] 空页面与脱网关页面');
{
  const empty = makeDom('<!doctype html><html><body><p>nothing</p></body></html>');
  await tick();
  check('空页面正常加载', !!empty.window.__qbPick && empty.window.__qbPick.version === empty.window.__qbPickLoaded);

  // fnOS 桌面 iframe：官方 TrimApp SDK 优先，避免自建 Penpal picker 的弹窗生命周期问题。
  const desktopSdkCalls = [];
  const desktopSdk = makeDom(
    '<!doctype html><html><body><input id="desktop-sdk" class="pathDirectory"></body></html>',
    {
      beforeEval(win) {
        win.__qbTrimApp = {
          isStandaloneWeb: false,
          ready: () => Promise.resolve(),
          pickUserFile: (opts) => {
            desktopSdkCalls.push(opts);
            return Promise.resolve({ code: 0, msg: '', data: ['/vol1/desktop-sdk'] });
          },
        };
        win.__qbTrimSDKReady = Promise.resolve();
      },
    }
  );
  await tick();
  const desktopSdkInput = desktopSdk.window.document.querySelector('#desktop-sdk');
  check('飞牛桌面 iframe 显示目录选择按钮', !!buttonOf(desktopSdkInput));
  clickButton(desktopSdkInput);
  await tick(120);
  check('桌面 iframe 优先调用官方 TrimApp.pickUserFile', desktopSdkCalls.length === 1 &&
    desktopSdkCalls[0].directory === true, JSON.stringify(desktopSdkCalls));
  check('桌面 SDK 选择结果回填输入框', desktopSdkInput.value === '/vol1/desktop-sdk', desktopSdkInput.value);
  check('桌面 SDK 通道不再重复打开 App Auth 窗口', desktopSdk.window.__opened.length === 0,
    JSON.stringify(desktopSdk.window.__opened));

  // 顶层飞牛 Android WebView：走官方 TrimApp.pickUserFile，不打开 App Auth 回调页。
  const mobileCalls = [];
  const mobile = makeDom(
    '<!doctype html><html><body><input id="mobile-native" class="pathDirectory"></body></html>',
    {
      standalone: true,
      beforeEval(win) {
        win.__qbTrimApp = {
          isStandaloneWeb: false,
          ready: () => Promise.resolve(),
          pickUserFile: (opts) => {
            mobileCalls.push(opts);
            return Promise.resolve({ code: 0, msg: '', data: ['/vol1/mobile-native'] });
          },
        };
        win.__qbTrimSDKReady = Promise.resolve();
      },
    }
  );
  await tick();
  const mobileInput = mobile.window.document.querySelector('#mobile-native');
  check('飞牛移动端顶层 WebView 显示目录选择按钮', !!buttonOf(mobileInput));
  clickButton(mobileInput);
  await tick(120);
  check('移动端直接调用官方 pickUserFile', mobileCalls.length === 1 &&
    mobileCalls[0].directory === true && mobileCalls[0].multiple === false, JSON.stringify(mobileCalls));
  check('移动端原生选择结果回填输入框', mobileInput.value === '/vol1/mobile-native', mobileInput.value);
  check('移动端不再打开 App Auth 弹窗', mobile.window.__opened.length === 0,
    JSON.stringify(mobile.window.__opened));

  // 独立标签页没有 fnOS 桌面宿主桥，不应伪装成能打开选择器。
  const standalone = makeDom(
    '<!doctype html><html><body><input id="standalone" class="pathDirectory"></body></html>',
    { standalone: true }
  );
  await tick();
  check('独立标签页不展示不可用的目录选择按钮',
    !buttonOf(standalone.window.document.querySelector('#standalone')));

  const offGateway = makeDom('<!doctype html><html><body><input id="x" class="pathDirectory"></body></html>',
    { url: 'http://nas.local:8080/' });
  await tick();
  check('非网关页面不装饰', !buttonOf(offGateway.window.document.querySelector('#x')));
}

// ---------------------------------------------------------------------------
// 5. iframe：Penpal 桥直调 / 桥不可用回退 / 标题栏按钮
// ---------------------------------------------------------------------------
console.log('\n[5] iframe Penpal 桥直调与回退');
{
  const dom = makeDom('<!doctype html><html><body><input id="p" class="pathDirectory"></body></html>', {
    beforeEval(win) {
      // 伪装成 fnOS 桌面里的直接 iframe：父页面是桌面（不在应用前缀下）
      Object.defineProperty(win, 'self', { value: {}, configurable: true });
      Object.defineProperty(win, 'parent', { value: { location: { pathname: '/' } }, configurable: true });
      win.__qbSdk = {
        ready: true,
        has(name) { return name === 'pickUserFile'; },
        getMethods() { return ['pickUserFile', 'openFileManager']; },
        // 故意不提供 getPlatformConfig：探测必须靠方法表判断（老宿主可能没这个方法）
        pickUserFile(opts) {
          win.__hostOpts = opts;
          return Promise.resolve({ code: 0, msg: '', data: { paths: ['/vol1/1000/host-dir'] } });
        },
      };
    },
  });
  const win = dom.window;
  await tick();
  const input = win.document.querySelector('#p');
  check('iframe 模式已装饰', !!buttonOf(input));
  clickButton(input);
  await tick();
  check('直调宿主 pickUserFile(directory:true)',
    !!win.__hostOpts && win.__hostOpts.directory === true, JSON.stringify(win.__hostOpts));
  check('宿主结果回填输入框', input.value === '/vol1/1000/host-dir', input.value);
  check('iframe 模式不弹授权窗口', win.__opened.length === 0, JSON.stringify(win.__opened));

  const hd = win.__qbPick.diag();
  check('diag 暴露宿主方法表', Array.isArray(hd.hostMethods) && hd.hostMethods.indexOf('pickUserFile') >= 0,
    JSON.stringify(hd.hostMethods));
  const hostLp = win.__qbPick.diag().lastPick || {};
  check('diag 记录宿主直调通道', hostLp.channel === 'host' && hostLp.stage === 'done' && hostLp.path === '/vol1/1000/host-dir',
    JSON.stringify(hostLp));
  // 标题栏「选择下载目录」：选择后写 /api/set-save-path
  win.__qbPick.pickIntoDefault();
  await tick();
  const setReq = win.__fetches.filter((f) => f.url.indexOf('/api/set-save-path') >= 0);
  check('标题栏按钮写 set-save-path 接口', setReq.length === 1 &&
    JSON.parse(setReq[0].init.body).path === '/vol1/1000/host-dir', JSON.stringify(setReq));
  check('set-save-path 请求带 X-Qbt-Token',
    !!setReq[0] && setReq[0].init.headers['X-Qbt-Token'] === 'test-token');

  // 桥不可用：等待 qb-sdk-ready 后回退到授权路由
  const fallback = makeDom('<!doctype html><html><body><input id="q" class="pathDirectory"></body></html>', {
    beforeEval(win) {
      Object.defineProperty(win, 'self', { value: {}, configurable: true });
      Object.defineProperty(win, 'parent', { value: { location: { pathname: '/' } }, configurable: true });
      win.__qbSdk = { ready: false };
    },
  });
  const win2 = fallback.window;
  await tick();
  // 探测拿不到宿主响应（没有 getPlatformConfig）→ 点击直接走授权路由
  clickButton(win2.document.querySelector('#q'));
  await tick(60);
  check('桥不可用回退到授权路由', win2.__opened.length === 1 &&
    win2.__opened[0].href.indexOf('/app-auth/pick-user-file?') > 0, JSON.stringify(win2.__opened));

  // 子 iframe（原生 WebUI 对话框）：不做 Penpal 尝试，直接走授权路由
  const nested = makeDom('<!doctype html><html><body><input id="r" class="pathDirectory"></body></html>', {
    beforeEval(win) {
      Object.defineProperty(win, 'self', { value: {}, configurable: true });
      Object.defineProperty(win, 'parent', { value: { location: { pathname: PREFIX + '/' } }, configurable: true });
      win.__qbSdk = { ready: true, pickUserFile: () => Promise.reject(new Error('should not be used')) };
    },
  });
  const win3 = nested.window;
  await tick();
  clickButton(win3.document.querySelector('#r'));
  await tick();
  check('子 iframe 直接走授权路由', win3.__opened.length === 1 &&
    win3.__opened[0].href.indexOf('/app-auth/pick-user-file?') > 0, JSON.stringify(win3.__opened));
}

// ---------------------------------------------------------------------------
// 6. 授权回调页（pick-callback.html）
// ---------------------------------------------------------------------------
console.log('\n[6] 授权回调页');
{
  const html = fs.readFileSync(path.join(repoRoot, 'gateway/assets/pick-callback.html'), 'utf8');
  const script = (html.match(/<script>([\s\S]*?)<\/script>/) || [])[1] || '';
  check('回调页存在内联脚本', script.length > 100, String(script.length));

  function run(query, withOpener = true) {
    const dom = new JSDOM(html, {
      url: 'http://nas.local/app/qbittorrent/__qb-pick-callback.html' + query,
      runScripts: 'outside-only',
      pretendToBeVisual: true,
    });
    const win = dom.window;
    const sent = [];
    let closed = false;
    let backCount = 0;
    win.history.back = () => { backCount++; };
    const state = new URLSearchParams(query.slice(1)).get('state') || '';
    if (state) {
      win.localStorage.setItem('qbPickReturn:' + state, 'http://nas.local/app/qbittorrent/');
    }
    Object.defineProperty(win, 'opener', {
      value: withOpener ? {
        closed: false,
        postMessage: (m, o) => {
          sent.push({ m, o });
          win.localStorage.setItem('qbPickAck:' + m.state, String(Date.now()));
        }
      } : null,
      configurable: true,
    });
    win.close = () => { closed = true; win.closed = true; };
    win.eval(script);
    return { win, sent, isClosed: () => closed, backCount: () => backCount };
  }

  const ok = run('?status=success&state=abc&method=pickUserFile&path=' + encodeURIComponent('["/vol1/1000/dl"]'));
  check('解析成功结果', ok.sent.length === 1 && ok.sent[0].m.type === 'qb:pick' && ok.sent[0].m.state === 'abc',
    JSON.stringify(ok.sent));
  check('带回所选路径', !!ok.sent[0] && ok.sent[0].m.paths[0] === '/vol1/1000/dl',
    JSON.stringify(ok.sent[0] && ok.sent[0].m.paths));
  check('postMessage 用同源 origin', !!ok.sent[0] && ok.sent[0].o === 'http://nas.local',
    ok.sent[0] && ok.sent[0].o);
  check('有 opener 时也持久化结果兜底', !!ok.win.localStorage.getItem('qbPickResult:abc'));
  await new Promise((r) => setTimeout(r, 240));
  check('无需等待 opener ACK，自动通过 history.back 返回', ok.backCount() === 1, String(ok.backCount()));

  const cancelled = run('?status=cancel&state=x1');
  check('取消状态原样带回', !!cancelled.sent[0] && cancelled.sent[0].m.status === 'cancel' &&
    cancelled.sent[0].m.paths.length === 0, JSON.stringify(cancelled.sent[0] && cancelled.sent[0].m));

  const bad = run('?status=success&state=x2&path=not-json');
  check('畸形 path 不抛错且不带路径', !!bad.sent[0] && Array.isArray(bad.sent[0].m.paths) &&
    bad.sent[0].m.paths.length === 0, JSON.stringify(bad.sent[0] && bad.sent[0].m));

  const denied = run('?status=error&error=access_denied&state=x3');
  check('错误码原样带回', !!denied.sent[0] && denied.sent[0].m.error === 'access_denied',
    JSON.stringify(denied.sent[0] && denied.sent[0].m));

  const noOpener = run('?status=success&state=x4&path=' + encodeURIComponent('["/vol1/x"]'), false);
  check('无 opener 时写入同源共享结果', !!noOpener.win.localStorage.getItem('qbPickResult:x4'));
  check('无 opener 时不再依赖 sessionStorage', !noOpener.win.sessionStorage.getItem('qbPickLastResult'));
  check('无 opener 时显示返回应用入口', !noOpener.win.document.getElementById('qb-back').hidden);
  check('保存原页面地址供回调页退出使用', !!noOpener.win.localStorage.getItem('qbPickReturn:x4'));
  await new Promise((resolve) => setTimeout(resolve, 260));
  check('无 opener 时也自动通过 history.back 返回', noOpener.backCount() === 1, String(noOpener.backCount()));
  check('自动返回前保留结果供原页面读取', !!noOpener.win.localStorage.getItem('qbPickResult:x4'));
  noOpener.win.document.getElementById('qb-back').click();
  check('手动返回入口复用 history.back', noOpener.backCount() === 2, String(noOpener.backCount()));
}

// ---------------------------------------------------------------------------
// 6.1 移动端无 opener：通过 storage 事件把结果交回原页面
// ---------------------------------------------------------------------------
console.log('\\n[6.1] 无 opener 跨窗口结果回传');
{
  const dom = makeDom('<!doctype html><html><body><input id="mobile" class="pathDirectory"></body></html>');
  const win = dom.window;
  await tick();
  const input = win.document.querySelector('#mobile');
  clickButton(input);
  const state = authState(win.__opened[win.__opened.length - 1].href);
  const payload = { type: 'qb:pick', state, status: 'success', method: 'pickUserFile', paths: ['/vol1/mobile-dl'] };
  win.localStorage.setItem('qbPickResult:' + state, JSON.stringify(payload));
  const wrong = Object.assign({}, payload, { state: 'another-request' });
  win.dispatchEvent(new win.StorageEvent('storage', {
    key: 'qbPickResult:another-request',
    newValue: JSON.stringify(wrong),
    oldValue: null,
    url: 'http://nas.local/app/qbittorrent/__qb-pick-callback.html'
  }));
  await tick(20);
  check('不匹配的 state 不会回填', input.value === '');
  win.dispatchEvent(new win.StorageEvent('storage', {
    key: 'qbPickResult:' + state,
    newValue: JSON.stringify(payload),
    oldValue: null,
    url: 'http://nas.local/app/qbittorrent/__qb-pick-callback.html'
  }));
  await tick(80);
  check('storage 事件匹配当前 state', input.value === '/vol1/mobile-dl', input.value);
  check('消费结果后清理共享结果', !win.localStorage.getItem('qbPickResult:' + state));
  check('消费结果后写入 ACK', !!win.localStorage.getItem('qbPickAck:' + state));
  win.dispatchEvent(new win.StorageEvent('storage', {
    key: 'qbPickResult:' + state,
    newValue: JSON.stringify(payload),
    oldValue: null,
    url: 'http://nas.local/app/qbittorrent/__qb-pick-callback.html'
  }));
  await tick(30);
  check('重复回调不会重复处理', input.value === '/vol1/mobile-dl');
}

// ---------------------------------------------------------------------------
// 7. 选完的「授权体检」：写探针 → 未授权提示 → 补授权 → 重新回填
// ---------------------------------------------------------------------------
console.log('\n[7] 选择后的授权体检');
{
  // 7a. 探针说不可写：不填值，弹带「去授权」按钮的提示
  let denied = true;
  const probes = [];
  const dom = makeDom('<!doctype html><html><body><input id="p" class="pathDirectory"></body></html>', {
    checkDir(path) {
      probes.push(path);
      return denied
        ? { success: true, ok: false, errno: 'eacces', message: '没有写入权限', path }
        : { success: true, ok: true, path };
    },
  });
  const win = dom.window;
  const doc = win.document;
  await tick();
  const input = doc.querySelector('#p');

  clickButton(input);
  deliver(win, authState(win.__opened[win.__opened.length - 1].href), ['/vol1/1000/locked']);
  await tick(60);

  check('选了但写不进去时不回填', input.value === '', JSON.stringify(input.value));
  check('探针请求带上了所选路径', probes[0] === '/vol1/1000/locked', JSON.stringify(probes));
  const warn = doc.querySelector('.qb-pick-toast.error');
  check('给出「未授权」提示', !!warn && /授权/.test(warn.textContent), warn ? warn.textContent : '');
  const action = warn && warn.querySelector('button.qb-pick-toast-action');
  check('提示里带「去授权」按钮', !!action && /授权/.test(action.textContent), action ? action.textContent : '');
  const lp1 = win.__qbPick.diag().lastPick || {};
  check('diag 记录 decision=denied / reason=unauthorized:eacces',
    lp1.decision === 'denied' && lp1.reason === 'unauthorized:eacces', JSON.stringify(lp1));

  // 7b. 点「去授权」→ 走 authorize-user-file（不是 pick），成功后重探并回填
  const openedBefore = win.__opened.length;
  action.click();
  await tick(60);
  const authOpened = win.__opened.slice(openedBefore);
  check('打开的是 authorize-user-file 授权页',
    authOpened.length === 1 && authOpened[0].href.indexOf('/app-auth/authorize-user-file?') > 0,
    JSON.stringify(authOpened));
  check('授权 URL 带上要授权的 path（含编码）',
    !!authOpened[0] && decodeURIComponent(authOpened[0].href).indexOf('path=/vol1/1000/locked') > 0,
    authOpened[0] && authOpened[0].href);
  check('授权 URL 不再带选择器参数',
    !!authOpened[0] && authOpened[0].href.indexOf('directory=true') < 0 && authOpened[0].href.indexOf('sidebarGroup=') < 0,
    authOpened[0] && authOpened[0].href);

  denied = false;
  const probesBefore = probes.length;
  deliver(win, authState(authOpened[0].href), [], 'success');
  await tick(80);
  check('授权回调后重新探针', probes.length > probesBefore, JSON.stringify(probes));
  check('授权通过后回填输入框', input.value === '/vol1/1000/locked', input.value);
  const lp2 = win.__qbPick.diag().lastPick || {};
  check('diag 记录 reason=authorized', lp2.reason === 'authorized', JSON.stringify(lp2));

  // 7c. 共享空间目录走 authorize-shared-file
  let sharedProbe = { success: true, ok: false, errno: 'eacces', path: '/vol1/@appshare/team/dl' };
  const domShared = makeDom('<!doctype html><html><body><input id="s" class="pathDirectory"></body></html>', {
    checkDir: () => sharedProbe,
  });
  const winS = domShared.window;
  await tick();
  clickButton(winS.document.querySelector('#s'));
  deliver(winS, authState(winS.__opened[winS.__opened.length - 1].href), ['/vol1/@appshare/team/dl']);
  await tick(60);
  const sAction = winS.document.querySelector('.qb-pick-toast-action');
  check('共享空间提示带「去授权」按钮', !!sAction);
  const sBefore = winS.__opened.length;
  sAction.click();
  await tick(60);
  const sOpen = winS.__opened.slice(sBefore);
  check('共享空间走 authorize-shared-file',
    sOpen.length === 1 && sOpen[0].href.indexOf('/app-auth/authorize-shared-file?') > 0,
    JSON.stringify(sOpen));
  check('isSharedPath 判定共享空间', winS.__qbPick.isSharedPath('/vol1/@appshare/x') === true &&
    winS.__qbPick.isSharedPath('/vol1/1000/x') === false);

  // 7d. 用户在授权页取消/被拒：不回填，给出可执行提示
  denied = true;
  const domDeny = makeDom('<!doctype html><html><body><input id="d" class="pathDirectory"></body></html>', {
    checkDir: () => ({ success: true, ok: false, errno: 'eacces', path: '/vol1/1000/deny' }),
  });
  const winD = domDeny.window;
  await tick();
  const inputD = winD.document.querySelector('#d');
  clickButton(inputD);
  deliver(winD, authState(winD.__opened[winD.__opened.length - 1].href), ['/vol1/1000/deny']);
  await tick(60);
  const dAction = winD.document.querySelector('.qb-pick-toast-action');
  dAction.click();
  await tick(60);
  const dHref = winD.__opened[winD.__opened.length - 1].href;
  winD.dispatchEvent(new winD.MessageEvent('message', {
    origin: 'http://nas.local',
    data: { type: 'qb:pick', state: authState(dHref), status: 'error', error: 'access_denied', paths: [] },
  }));
  await tick(60);
  check('授权被拒后不回填', inputD.value === '', inputD.value);
  const denyToast = [...winD.document.querySelectorAll('.qb-pick-toast.error')].pop();
  check('授权被拒给出提示并建议换目录', !!denyToast && /换一个目录/.test(denyToast.textContent),
    denyToast ? denyToast.textContent : '');
  check('diag 记录 authorize-denied', (winD.__qbPick.diag().lastPick || {}).reason === 'authorize-denied',
    JSON.stringify(winD.__qbPick.diag().lastPick));

  // 7e. 目录不存在 / 不是目录：直接报错，不引导去授权
  const domGone = makeDom('<!doctype html><html><body><input id="g" class="pathDirectory"></body></html>', {
    checkDir: () => ({ success: true, ok: false, errno: 'enoent', message: '目录不存在', path: '/vol1/gone' }),
  });
  const winG = domGone.window;
  await tick();
  clickButton(winG.document.querySelector('#g'));
  deliver(winG, authState(winG.__opened[winG.__opened.length - 1].href), ['/vol1/gone']);
  await tick(60);
  check('目录不存在时不回填',
    winG.document.querySelector('#g').value === '', winG.document.querySelector('#g').value);
  check('目录不存在时不引导授权（不出现「去授权」按钮）',
    !winG.document.querySelector('.qb-pick-toast-action'));
  check('diag 记录 reason=enoent', (winG.__qbPick.diag().lastPick || {}).reason === 'enoent',
    JSON.stringify(winG.__qbPick.diag().lastPick));

  // 7e2. 只读空间 / 空间满：补授权解决不了，不弹「去授权」
  const domRO = makeDom('<!doctype html><html><body><input id="ro" class="pathDirectory"></body></html>', {
    checkDir: () => ({ success: true, ok: false, errno: 'erofs', message: '存储空间是只读的', path: '/vol2/ro' }),
  });
  const winRO = domRO.window;
  await tick();
  clickButton(winRO.document.querySelector('#ro'));
  deliver(winRO, authState(winRO.__opened[winRO.__opened.length - 1].href), ['/vol2/ro']);
  await tick(60);
  const roToast = winRO.document.querySelector('.qb-pick-toast.error');
  check('只读空间说明原因', !!roToast && /只读/.test(roToast.textContent), roToast ? roToast.textContent : '');
  check('只读空间不引导去授权', !winRO.document.querySelector('.qb-pick-toast-action'));
  check('只读空间不回填', winRO.document.querySelector('#ro').value === '',
    winRO.document.querySelector('#ro').value);

  // 7f. 老网关没有 /api/check-dir（接口失败/无 ok 字段）：放行，不回退成「不能用」
  const domOld = makeDom('<!doctype html><html><body><input id="o" class="pathDirectory"></body></html>', {
    checkDir: () => ({ success: false, error: 'not found' }),
  });
  const winO = domOld.window;
  await tick();
  clickButton(winO.document.querySelector('#o'));
  deliver(winO, authState(winO.__opened[winO.__opened.length - 1].href), ['/vol1/1000/ok']);
  await tick(60);
  check('探针不可用时仍然回填', winO.document.querySelector('#o').value === '/vol1/1000/ok',
    winO.document.querySelector('#o').value);
  check('探针不可用时不弹未授权提示', !winO.document.querySelector('.qb-pick-toast-action'));

  // 7g. 文件字段：校验所在目录，不是文件本身
  const fileProbe = [];
  const domFile = makeDom('<!doctype html><html><body><input id="f" class="pathFile"></body></html>', {
    checkDir: (p) => { fileProbe.push(p); return { success: true, ok: true, path: p }; },
  });
  const winF = domFile.window;
  await tick();
  clickButton(winF.document.querySelector('#f'));
  deliver(winF, authState(winF.__opened[winF.__opened.length - 1].href), ['/vol1/1000/dl/file.torrent']);
  await tick(60);
  check('.pathFile 字段探针校验父目录', fileProbe[0] === '/vol1/1000/dl', JSON.stringify(fileProbe));
  check('.pathFile 字段正常回填', winF.document.querySelector('#f').value === '/vol1/1000/dl/file.torrent',
    winF.document.querySelector('#f').value);

  // 7h. 标题栏「选择下载目录」同样先探针再写配置
  const defaultProbe = [];
  let defaultDenied = true;
  const domDefault = makeDom('<!doctype html><html><body><p>x</p></body></html>', {
    checkDir(p) {
      defaultProbe.push(p);
      return defaultDenied ? { success: true, ok: false, errno: 'eacces', path: p } : { success: true, ok: true, path: p };
    },
  });
  const winDef = domDefault.window;
  await tick();
  winDef.__qbPick.pickIntoDefault();
  await tick(60);
  deliver(winDef, authState(winDef.__opened[winDef.__opened.length - 1].href), ['/vol1/1000/default-dl']);
  await tick(80);
  check('默认目录未授权时不写 set-save-path',
    winDef.__fetches.filter((f) => f.url.indexOf('/api/set-save-path') >= 0).length === 0,
    JSON.stringify(winDef.__fetches.map((f) => f.url)));
  defaultDenied = false;
  const defAction = winDef.document.querySelector('.qb-pick-toast-action');
  check('默认目录未授权时提示「去授权」', !!defAction);
  defAction.click();
  await tick(60);
  deliver(winDef, authState(winDef.__opened[winDef.__opened.length - 1].href), [], 'success');
  await tick(120);
  check('授权后写 set-save-path',
    winDef.__fetches.filter((f) => f.url.indexOf('/api/set-save-path') >= 0).length === 1,
    JSON.stringify(winDef.__fetches.map((f) => f.url)));
}

// ---------------------------------------------------------------------------
// 8. authorize-* 回调（没有 path 的成功回调）
// ---------------------------------------------------------------------------
console.log('\n[8] 授权回调（authorize-* 无 path）');
{
  const html = fs.readFileSync(path.join(repoRoot, 'gateway/assets/pick-callback.html'), 'utf8');
  const script = (html.match(/<script>([\s\S]*?)<\/script>/) || [])[1] || '';
  const dom = new JSDOM(html, {
    url: 'http://nas.local/app/qbittorrent/__qb-pick-callback.html' +
      '?status=success&state=az1&method=authorizeUserFile',
    runScripts: 'outside-only',
    pretendToBeVisual: true,
  });
  const win = dom.window;
  const sent = [];
  Object.defineProperty(win, 'opener', {
    value: { closed: false, postMessage: (m, o) => sent.push({ m, o }) },
    configurable: true,
  });
  win.close = () => {};
  win.eval(script);
  check('authorize 成功回调仍然 postMessage', sent.length === 1 && sent[0].m.status === 'success',
    JSON.stringify(sent));
  check('authorize 回调 paths 为空但不是失败', !!sent[0] && sent[0].m.paths.length === 0 &&
    sent[0].m.status === 'success', JSON.stringify(sent[0] && sent[0].m));
  check('页面提示「已授权」而不是「未完成」',
    win.document.getElementById('qb-msg').textContent.indexOf('已授权') >= 0,
    win.document.getElementById('qb-msg').textContent);
}

console.log('');
if (failures) {
  console.error(`FAILED: ${failures} 项检查未通过`);
  process.exit(1);
}
console.log('目录选择器前端检查全部通过');
process.exit(0);



















