# fnOS 文件夹选择器接入（目录 / 文件路径输入框）

VueTorrent 与 qBittorrent 原生 WebUI 的路径输入框都支持一键调用 fnOS 宿主的文件夹选择器。
本页说明覆盖范围、两条授权通道、实现位置与降级行为，方便后续维护和真机验证。

## 1. 覆盖范围

### VueTorrent

VueTorrent 的路径框统一是 `ServerPathField` 组件（内部为 `v-combobox`），
注入层遍历 Vue 组件树，把按钮插到该组件根节点的 `.v-field__append-inner` 里：

| 位置 | 字段 |
|------|------|
| 设置 → 下载 | 默认保存路径、未完成文件保留在（临时路径）、复制 .torrent 到、已完成 .torrent 复制到、监视文件夹（弹窗内的监视目录） |
| 添加种子 | 保存路径、下载路径（勾选"使用另一路径"后生效） |
| 移动种子 | 设置位置的目标路径（该字段不是 ServerPathField，靠 `history-key` 属性识别） |
| 类别 | 类别的保存路径 / 下载路径 |
| RSS 规则 | 保存路径 / 临时路径 |
| 创建种子 | 源目录；输出 `.torrent` 文件路径（按"选目录 + 补文件名"处理，见第 4 节） |

回填优先调用组件实例的 `emit('update:modelValue', path)`，直接走 v-model；
拿不到组件实例时退化为写 `input.value` 并派发 `input`/`change` 事件。

### qBittorrent 原生 WebUI

原生 WebUI 用 `class="pathDirectory"` / `class="pathFile"` 标记路径输入框
（上游自己的自动补全 `pathAutofill.js` 就按这两个 class 工作），注入层按同样规则挂按钮：

| 位置 | 选择器 |
|------|--------|
| 选项 → 下载 | `#savepath_text`（默认保存路径）、`#temppath_text`（临时路径）、`#torrentBackupDir` / `#torrentBackupFinishedDir`（种子备份目录） |
| 选项 → 日志 | `#filelog_save_path_input` |
| 选项 → 下载 → 监视文件夹 | `#text_watch_N` / `#cb_watch_txt_N`（行是动态创建的，靠 MutationObserver 补挂） |
| 添加种子 | `#savepath`（保存位置）、`#downloadPath`（未完成路径） |
| 设置位置 | `#setLocation` |
| 创建种子 | `#sourcePath`（源目录） |
| 文件类字段 | `#ssl_cert_text` / `#ssl_key_text`（证书、私钥）、`#pythonExecutablePath` 等 `.pathFile` |

**明确排除**：`#webui_files_location_textarea`（选项 → WebUI → 静态文件位置）。
选错目录会让 VueTorrent 直接 404，属于"改坏就起不来"的字段。

## 2. 两条授权通道

选哪个通道由页面运行环境决定，用户无感：

### A. fnOS 桌面 iframe（VueTorrent 默认）

```
页面 → sdk.pickUserFile({directory:true}) → fnOS 宿主原地弹选择器 → 同步返回路径
```

- 通过 Penpal 桥直连宿主，选择器是系统原生弹窗。
- 判定条件：页面在 iframe 里，且 `window.parent.location.pathname` **不在** `/app/qbittorrent` 前缀下
  （即父页面是 fnOS 桌面，而不是应用自己的对话框 iframe）。
- 进入页面后会先用一次 `getPlatformConfig()` 探测宿主桥（2.5s 超时）：
  有回包且方法表里有 `pickUserFile` 才走直调，否则点击时直接走通道 B。
  这样即使 Penpal 桥没连上，也不会出现"点了没反应、一直等"。
- 直调过程中宿主报错（方法未暴露/被拒绝）时，下一次点击自动改用通道 B。

### B. 独立标签页（原生 WebUI 默认、或"新标签页打开"）

```
页面 → window.open('/app-auth/pick-user-file?appName=qbittorrent&directory=true&redirectUri=…&state=…')
     → 系统授权页（弹窗）→ 用户选择
     → 跳转 redirectUri = /app/qbittorrent/__qb-pick-callback.html?status=success&path=[…]&state=…
     → 回调页 window.opener.postMessage({type:'qb:pick', state, paths})
     → 原页面按 state 匹配请求并回填
```

- 回调页由网关**直接返回**（不经过 qBittorrent），响应头固定 `Cache-Control: no-store`，
  CSP 收紧为 `default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'`。
- 原生 WebUI 的对话框（添加种子、选项等）是应用页面里的子 iframe，同样走这条通道。
- 授权 URL 由前端自己拼（与 `@trimjs/web-app` 的 `openAppAuth` 等价），避免为单个功能打包整个 SDK。

## 3. 回填与提示

1. 用户选定后，路径写回输入框（原生 UI 派发 `input`/`change`；VueTorrent 走组件 emit）。
2. 前端调用网关 `/api/convert-path`（POST `{"path":"/vol1/..."}`）把内部路径换成
   fnOS 文件管理器的显示名（如 `存储空间1/admin 的文件/下载`），在提示条里回显。
   接口失败时静默降级为原路径。
3. 选择器会把所选目录 **ACL 授权给应用用户**，因此 qBittorrent 进程随后可以正常读写。

## 4. 特殊字段

- **创建种子的输出文件路径**：这是"新建文件"语义，fnOS 选择器只能选已存在文件。
  处理方式：先选目录，若原值里已有 `*.torrent` 文件名则保留，否则填成 `目录/` 并在提示条
  提醒补文件名（VueTorrent 自身的校验规则也会提示必须以 `.torrent` 结尾）。
- **`.pathFile` 字段**：按"选择已存在文件"处理（不传 `accept`，避免把文件过滤掉）。
- **禁用的输入框**：仍然挂按钮。程序化回填不依赖用户输入事件，所以"先勾选启用项再选目录"
  和"先选目录再勾选"都能工作。

## 5. 降级与限制

| 场景 | 行为 |
|------|------|
| 弹窗被拦截 | 提示"请允许本站弹出窗口后重试"，不修改输入框 |
| 宿主桥无响应 | 探测失败后直接走授权窗口；已有失败记录时后续点击不再尝试直调 |
| 用户关闭授权窗口 / 取消 | 视为取消，不改值、不报错 |
| 授权超时 | 10 分钟后提示超时（目录翻找可能很久，超时设得比较宽） |
| 直接访问 `http://<NAS_IP>:8080` | 页面不经网关，没有注入，也就没有按钮 |
| 旧系统 / 未授予 scope | 选择器调用失败会提示错误；`manifest` 要求 `os_min_version = 1.2.0401` 且声明 `micro_app = true` |
| 上游 UI 改版 | 组件名 / class 找不到时静默跳过（没有按钮，但页面不受影响）；原生 UI 的 `pathDirectory` 是上游稳定契约，优先依赖它 |
| 多用户 | qBittorrent 是全局应用：任一用户选择的目录对所有用户可见可写，这是应用语义而非选择器引入的限制 |

## 6. 实现位置

| 文件 | 作用 |
|------|------|
| `gateway/assets/picker.js.tmpl` | 选择器前端主体（两条通道、装饰、回填、提示）；`{{PREFIX}}` 由网关渲染 |
| `gateway/assets/pick-callback.html` | 独立标签页授权回调页（解析 query → postMessage → 关窗） |
| `gateway/picker.go` | 回调页路由与响应头；渲染并缓存 picker 脚本 |
| `gateway/inject.go` | 把 picker 脚本追加到 HTML 注入片段（在 iframe 判断之外，独立标签页也能拿到） |
| `gateway/api.go` | `/api/convert-path`（带 token + 同源校验，只做路径语义化） |
| `gateway/assets/inject.js.tmpl` | Penpal 桥补齐 `isStandaloneWeb` / `openAppAuth` / `parseAppAuthCallback` 等方法，并暴露 `window.__qbSdk`；标题栏"选择下载目录"改为调用 `__qbPick.pickIntoDefault()` |

两处和上游实现强相关的细节，改代码时别踩回去：

- **VueTorrent 设置页的路径框不是 `ServerPathField`**：2.37 里「设置 → 下载」用的是普通
  `VTextField`（`ServerPathField` 只出现在添加种子/类别/创建种子等对话框）。所以设置页
  完全靠下面这层 DOM 兜底；zh-Hans 下实际标签是「默认保存路径（完成时）」
  「默认下载路径（未完成的种子）」「将 .torrent 文件复制到」「将已完成下载的 .torrent 文件复制到」
  「已创建的种子文件目标位置」等，其中"复制到"类不含"路径/位置"字样，需要单独规则匹配。
- **行为下拉框要排除**：设置页里「当种子分类更改时 / 当默认保存路径更改时 / 当分类保存路径更改时」
  是 `v-select`（自动/手动/询问），标签里带"保存路径"，会被标签规则误判成路径框。
  兜底判定里先排除 `v-select`（保留 `v-combobox`/`v-autocomplete`）与只读输入框；
  `diag().labelMatches` 用同一套判定，计数不会把这些下拉框算进去。
- **没有 `</head>` 的页面也要注入**：qBittorrent 的 `views/*.html` 是片段，直接当页面打开时
  源码里没有 `</head>`。`rewriteHTML` 在找不到 `</head>` 时改为插到 `<body ...>` 之后，
  连 body 都没有就放最前面——否则这些页面既没有选择器，调用自有 API 还会 403。
- **宿主调用失败要失效探测缓存**：探测结果是缓存的 promise，调用失败后必须把缓存换成
  `false`，否则下一次点击还会走同一个失败通道。
- **隐藏页签里的字段**：挂载时量不到宽度会按内联布局处理；字段显示出来后重新量一次宽，
  占满一行的字段升级为 flex 布局，避免输入框被压窄。
- **兜底按钮丢失会补回**：Vuetify 重渲染 append-inner 时按钮可能被丢掉，兜底路径每次扫描
  会确认标记节点里还有按钮，丢了就重新挂。
- **组件树不是唯一入口**：遍历只认 `ServerPathField`（和「移动种子」的 `HistoryField`）。
  上游改版改名时遍历会一无所获，所以遍历结束后还有一层 DOM 兜底：按可见标签里的路径关键词
  （路径/目录/文件夹/位置/path/folder/…）或「combobox 当前值是绝对路径」来识别，
  命中才挂按钮，避免给搜索框/分类框误挂。兜底路径的回填走 `input` + `change` 事件。
- **VueTorrent 生产构建不写 `app._instance`**。Vue 3 的 dev 版为了 devtools 会在 mount 时记录
  `app._instance`，但这步在 production bundle 里被裁掉了；`app.mount()` 只会设置
  `container.__vue_app__` 和 `container._vnode`。组件树必须从 `#app._vnode`（根 vnode）开始遍历，
  只看 `app._instance` 会得到"完全没有按钮"。
- **注入脚本见 token 的时机**：`/api/download-path`、`/api/convert-path` 等自有端点要求
  `X-Qbt-Token`，而 token 脚本必须在注入脚本之前注入（现在放在 `<head>` 最前面）。
  早先 token 注入在 `</body>`，头部脚本一执行就 fetch，必然 403。
- **原生 UI 的监视文件夹"保存位置"是绝对定位叠放**：`select` 和"其他…"输入框都
  `position:absolute` 叠在 22px 的 `.select-watched-folder-editable` 里，输入框用 `hidden` 切换。
  这个格子不能套 flex 包装层（会把按钮挤到左边盖住"默认保存位置"文字）。
  另外 `select` 默认宽 158px 几乎占满 160px 的格子，按钮直接贴右端会压住下拉箭头；
  现在的做法是把 `select` 和输入框都缩到 `calc(100% - 22px)`，右上角留出固定一格放按钮，
  按钮落在下拉文字之后、不遮挡箭头，并跟随输入框的 `hidden` 显示/隐藏。

## 7. 诊断

### 先确认控制台选的是哪个 frame

fnOS 桌面和 app 是两层页面：`__qbPick` 只存在于 **app 的 iframe**（`/app/qbittorrent/...`），
不在顶层桌面页。DevTools Console 默认执行在顶层 frame，直接输入会得到
`Uncaught ReferenceError: __qbPick is not defined` —— 这通常不代表脚本没跑。

把 Console 左上角的执行上下文切到应用 frame 后执行；或者在顶层 frame 里查所有子页面：

```js
[...document.querySelectorAll('iframe')].map(f => {
  try { return [f.src, !!f.contentWindow.__qbPickLoaded]; }
  catch (e) { return [f.src, 'cross-origin']; }
})
```

（返回 `cross-origin` 说明应用不在同源 iframe 里，只能从 DevTools 的 frame 下拉框切过去。）

判定表：

| 现象 | 含义 | 处理 |
|------|------|------|
| `__qbPickLoaded` 存在、`__qbPick` 也有 | 正常 | 再执行 `__qbPick.diag()` |
| `__qbPickLoaded` 存在、`__qbPick` 没有 | 脚本执行到一半异常 | 看 `__qbPickError` 与控制台 `[qb-pick] init failed` |
| 连 `__qbPickLoaded` 都没有 | 页面根本没注入 | `view-source:` 搜 `__QB_PICKER__`；搜不到就说明是旧构建/旧进程，重装并**重启应用** |
| 控制台有 `Refused to execute inline script` | CSP 拦截 | 检查网关返回的 CSP 是否能执行内联脚本（正常应带 `unsafe-inline`） |

### 读诊断数据

```js
__qbPick.diag()
```

| 字段 | 含义 |
|------|------|
| `vFields` / `decorated` / `labelMatches` | 页面字段数 / 已挂按钮数 / 按标签识别出的路径框数 |
| `vueWalk` | 最近一次组件树遍历：`visited`（访问 vnode 数）、`candidates`（匹配 ServerPathField 数）、`decorated`、`skipped`、`labelFallback`（DOM 兜底挂载数） |
| `vueApp` / `vueRootVNode` | Vue 应用与根 vnode 是否拿到 |
| `hostFrame` / `hostProbeOk` / `hostMethods` | 是否 fnOS iframe / 宿主桥是否可用 / 宿主暴露的方法名 |
| `lastPick` | 最近一次点击：`channel`、`stage`、`reason`、`path`、`error` |

判定顺序：

1. `vFields = 0`：当前页面没有 Vuetify 字段（多半没打开「设置 → 下载」这类对话框），先打开再测。
2. `vFields > 0 && decorated = 0`：
   - `labelMatches > 0` → 字段认出来了但没挂上，属于缺陷；
   - `labelMatches = 0` 且 `vueWalk.candidates = 0` → 组件改名且标签不含路径关键词。
3. `hostProbeOk = false`：点击会改用授权弹窗；`lastPick.reason` 会写 `host-probe-failed` /
   `popup-blocked` / `host-error`，据此判断是桥、弹窗还是宿主拒绝。

地址后加 `?qbdebug=1` 会打印 `[qb-pick]` 前缀的详细日志；注入成功时每个 frame 固定输出一行
`[qb-pick] loaded v1.0.0 frames: iframe|top`，5 秒后还有一行 `[qb-pick] state {...}`。
控制台会合并所有 frame 的日志，所以不用切执行上下文也能从这些行看出按钮挂没挂。

## 8. 真机验证清单

1. fnOS 桌面打开 qBittorrent（VueTorrent）→ 设置 → 下载：五个路径框旁都有文件夹按钮；
   点默认保存路径 → 选择器原地弹出 → 选目录 → 输入框出现内部路径、提示条出现语义路径。
2. 标题栏"选择下载目录"按钮：选完提示"下载目录已设置"，页面刷新后设置页路径已更新。
3. 添加种子对话框 → 保存路径 → 选择 → 提交后任务落在所选目录。
4. 切换到原生 WebUI（关闭"使用备用 WebUI"）→ 自动在新标签页打开 → 选项 → 下载：
   路径框有按钮，点击弹出**授权窗口**，选完回填且当前页面不刷新。
5. 原生 WebUI → 添加种子 → 保存位置 → 选目录 → 添加成功。
6. 选项 → WebUI → 静态文件位置：**没有**按钮。
7. 原生 UI → 选项 → 下载 → 自动从此处添加 torrent：默认只显示"保存位置"下拉框，**没有**按钮；
   选"其他…"后输入框出现，按钮在最右端且不压住文字。
8. 阻止本站弹窗后再点按钮：出现"请允许本站弹出窗口"提示。
9. 用 `http://<NAS_IP>:8080` 直接打开：没有按钮（页面未经过网关）。

## 9. 前端回归测试（可选）

`scripts/test_picker_js.mjs` 用 jsdom 覆盖上面大部分行为（字段装饰、两条通道、弹窗拦截、
取消、Vue 组件 emit、子 iframe 回退）。它依赖 jsdom，CI 默认不跑：

```bash
mkdir -p /tmp/qb-picker && cd /tmp/qb-picker && pnpm add jsdom
cd <repo>
NODE_PATH=/tmp/qb-picker/node_modules node scripts/test_picker_js.mjs
```

后端侧（注入内容、回调页响应头、`/api/convert-path` 校验与降级）由 `gateway/picker_test.go` 覆盖，随 `go test ./...` 执行。










