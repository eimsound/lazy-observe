# lazy-observe Web 前端

lazy-observe 一体化可观测性平台的生产前端。前端采用侧栏加顶栏布局、shadcn/ui 组件语言、CSS 变量主题系统和中英双语 i18n，覆盖指标、日志、链路、Issue、Replay、性能与剖析、基础设施、告警、项目管理、AI Assistant 和 LLM 应用可观测性。所有页面都使用真实网关契约，`VITE_MOCK=1` 仅作为离线开发与显式状态演示层。

## 技术栈与关键决策

| 领域 | 选择 | 理由 |
|---|---|---|
| 构建 | Vite 8（Rolldown）+ React 19 + TypeScript 7 | 构建快、生态成熟；类型检查用 `tsc`（TypeScript 7 原生编译器）。 |
| 静态检查 / 单测 | Oxlint / Vitest | `pnpm lint`（`.oxlintrc.json`，规则集与迁移前的 ESLint 一一对应）；`pnpm test`（`vitest run`，断言用 `node:assert/strict`）。 |
| 路由 | 纯 Vite SPA + TanStack Router（代码式路由） | 见下方「为什么不用 TanStack Start」。 |
| 数据请求 | TanStack Query | 查询缓存、加载态、错误态和请求取消（`AbortSignal`）开箱即用。 |
| UI 组件 | shadcn/ui（手写进仓库）+ Radix + Tailwind v4 | 组件代码在仓库内，可直接受主题变量驱动；除布局骨架外不引入第二套组件库。 |
| 图表 | uPlot 1.6 | 轻量 Canvas 时序渲染；通过 `useChartTheme` 消费同一套 CSS 变量。 |
| MetricsQL 编辑器 | CodeMirror 6 + vmui 风格上下文补全 + `@prometheus-io/lezer-promql` | 指标、标签和值由项目隔离网关提供；Lezer 仅用于高亮、查询树和 Explain，不启用会误报 MetricsQL 扩展语法的 PromQL linter。 |
| i18n | i18next + react-i18next | 全量中英双语，默认中文。 |
| 样式 | Tailwind v4（CSS-first，`@theme inline`） | 视觉参数统一收敛为 CSS 变量，契合主题系统架构要求。 |
| 包管理 | pnpm | 锁文件与工作区管理。 |

### 为什么是「纯 Vite SPA + TanStack Router」而不是 TanStack Start

前端采用纯 Vite SPA + TanStack Router：

1. **部署形态匹配**：All-in-One 模式下，前端产物由 Go 后端通过 `go:embed` 嵌入静态资源，并由 Fiber 网关同源提供。这是一个静态 SPA 场景，不需要 TanStack Start 的 Node SSR 运行时，否则会引入与 Go 网关重叠、且无法被 `go:embed` 嵌入的运行时依赖。
2. **成熟度与确定性**：SPA 搭配 TanStack Router 稳定可控，contract test、`tsc` 与 production build 均可确定性复现。
3. **可演进**：路由、Query、Table 均属于 TanStack 生态；未来若需要 SSR 或流式渲染，迁移改动集中在入口层，页面与数据层可以保留。

路由采用代码式定义（`src/router.tsx`）而非文件式生成，避免额外的 codegen 步骤，让 `tsc --noEmit` 自包含且可复现。

## 快速开始

```bash
# 从仓库根目录启动真实后端、VM 套件和 Vite HMR
mise run dev

# 离线开发（无后端，内置正弦波假数据，适合首次体验）
VITE_MOCK=1 mise exec -- pnpm dev

# 对接真实后端（Vite 代理 /api 与 /v1 到 http://localhost:3100）
mise exec -- pnpm dev

# 静态检查（Oxlint）/ 单测（Vitest）/ 类型检查 / 生产构建
mise exec -- pnpm lint
mise exec -- pnpm test
mise exec -- pnpm typecheck
mise exec -- pnpm build
```

- 无头浏览器冒烟测试：`mise run web` 会安装 Chromium headless shell，并在 `VITE_MOCK=1` 下运行 Playwright。单独调试时可在本目录执行 `mise exec -- pnpm test:e2e`，失败时会把 trace 与截图写入 `test-results/`。
- 开发代理：`vite.config.ts` 将 `/api` 和 `/v1` 代理到 `http://localhost:3100`（可用 `VITE_API_TARGET` 覆盖）。生产环境同源提供，无需代理。
- 仓库根目录的 `mise run dev` 会并行启动 Air 后端和 Vite。开发页面由 Vite 的 5173 端口提供，3100 端口只提供后端 API，根路径和前端路由返回 404。
- `VITE_MOCK=1` 时，API 层切换到内置 mock（`src/lib/api/mock.ts`），返回多序列正弦波数据，便于无后端开发与演示。查询里包含 `__empty` 会触发空态，包含 `__error` 会触发错误态。
- 指标查询页按 Prometheus Expression Browser 的功能模型在本项目组件栈中重写。每个查询保持独立卡片、独立时间/分辨率/视图状态，并将非默认状态编码到 `gN.*` URL 参数（默认值不写入 URL）。编辑器使用 CodeMirror 6 和 vmui 风格的项目隔离 MetricsQL 补全，查询树和 Explain 使用官方 Apache-2.0 解析器，版权说明见 `THIRD_PARTY_LICENSES.md`。

## 目录结构

```
web/
├─ index.html              # 含「预上色」脚本：React 挂载前套用持久化的主题，避免闪烁
├─ vite.config.ts          # 插件、@ 别名、/api 与 /v1 代理、uPlot/rrweb/CodeMirror 分包
├─ src/
│  ├─ main.tsx             # 入口：装配 QueryClient / Theme / Sidebar / Tooltip / Router Provider
│  ├─ router.tsx           # 代码式路由表（根路由 = AppShell 布局，叶子 = 页面）
│  ├─ styles/globals.css   # 主题单一事实源：全部 CSS 变量、色板预设、圆角档位
│  ├─ config/
│  │  └─ nav.ts            # 侧栏导航模型（分组 + 图标 + i18n key + 权限）
│  ├─ lib/
│  │  ├─ utils.ts          # cn() className 合并
│  │  ├─ settings.ts       # 当前项目（localStorage）+ IS_MOCK
│  │  ├─ api/              # API 抽象层（见下）
│  │  │  ├─ client.ts      #   fetch 封装：会话 cookie、X-LO-Project、X-CSRF-Token 与统一错误处理
│  │  │  ├─ metrics.ts     #   queryRange()：调用 /query_range 并归一化为 TimeSeries
│  │  │  ├─ mock.ts        #   VITE_MOCK 假数据（正弦波多序列）
│  │  │  ├─ ranges.ts      #   时间范围预设（15m/1h/6h/24h）
│  │  │  └─ types.ts       #   Prometheus 响应类型 + 归一化 TimeSeries
│  │  ├─ i18n/             # i18n（见下）：index.ts + locales/{zh,en}.ts
│  │  └─ theme/            # 主题（见下）：theme-provider.tsx + presets.ts
│  ├─ hooks/
│  │  └─ use-sidebar.tsx   # 侧栏折叠状态（持久化）
│  ├─ components/
│  │  ├─ ui/               # shadcn 原语（button/input/card/select/popover/...）
│  │  ├─ layout/           # app-shell / sidebar / topbar / breadcrumbs / page
│  │  ├─ theme/            # theme-switcher（模式/色板/圆角/字号面板）
│  │  ├─ i18n/             # language-switcher
│  │  └─ charts/           # uPlot 时序图、日志柱状图 + use-chart-theme（读 CSS 变量）
│  └─ routes/              # 全部产品页面；路由与项目/角色守卫集中在 router.tsx
```

## 主题变量约定（新增页面必须遵守）

主题系统将全部视觉参数收敛为 CSS 变量。四条正交轴统一由 `ThemeProvider` 与 `index.html` 预上色脚本套用并持久化到 localStorage：

| 轴 | 载体 | 取值 | 存储 key |
|---|---|---|---|
| 模式 | `<html>` 上的 `.dark` 类 | 亮 / 暗 / 跟随系统 | `lo-theme-mode` |
| 色板 | `<html>` 上的 `data-palette` 属性 | 中性 / 蓝 / 紫 / 翠绿 / 玫红 / 琥珀 / 青色 | `lo-theme-palette` |
| 圆角 | `<html>` 上的内联 `--radius` 变量 | 0 / S / M / L / XL | `lo-theme-radius` |
| 字号 | `<html>` 上的内联 `--font-scale` 变量 | 小 / 中 / 大 | `lo-theme-font` |

写新页面或组件时需遵守以下四条规则：

1. **禁止硬编码颜色和圆角**：统一使用语义 token，即 Tailwind 工具类（如 `bg-background`、`text-muted-foreground`、`border-border`、`rounded-lg`）或 `var(--token)`。所有 token 定义在 `src/styles/globals.css`，并通过 `@theme inline` 映射为 Tailwind 颜色。
2. **图表颜色走 CSS 变量**：图表使用 `--chart-1` 到 `--chart-5`。图表组件通过 `useChartTheme()`（`src/components/charts/use-chart-theme.ts`）在运行时以 `getComputedStyle` 读取这些变量，并在主题变化时重新读取，不要在图表里写死色值。新增序列色时增加 `--chart-N`。
3. **新增色板只改样式与预设表**：在 `globals.css` 增加 `[data-palette="xxx"] { --primary/--ring/--chart-* ... }`（以及可选 `.dark[data-palette="xxx"]`），再在 `src/lib/theme/presets.ts` 的 `PALETTES` 中追加一项，无需改动组件代码。
4. **只通过 `useTheme()` 修改主题**：调用 `setMode`、`setPalette`、`setRadius`、`setFont` 或 `reset`。它负责更新 DOM、持久化并递增 `version`，以便图表重绘；绕过它直接修改 class 不会触发图表刷新。

## i18n 约定

- 默认中文，支持中英双语。
- 所有 UI 文案都放在词典里，组件内禁止内联硬编码文案，统一通过 `const { t } = useTranslation()` 与 `t("group.key")` 读取。
- 词典位于 `src/lib/i18n/locales/`：`zh.ts` 是事实源，`en.ts` 以 `typeof zh` 做静态类型约束，缺 key 或改名会在 `tsc` 阶段报错。
- 新增文案时先加到 `zh.ts`，再在 `en.ts` 补齐对应 key。插值示例为 `t("metrics.seriesCount", { count })`，对应 `"{{count}} 条序列"`。
- 语言选择持久化在 localStorage（key `lo-language`），并同步更新 `<html lang>`。新增语言只需增加 `locales/xx.ts`（受 `typeof zh` 约束）并在 `src/lib/i18n/index.ts` 注册。

## API 抽象层

所有后端访问统一收口到 `src/lib/api/`，鉴权头、mock 切换和 base path 各自只维护一处：

- **`client.ts`（传输层）**：提供 `apiGet`、`apiGetResponse`、`apiSend`、`apiPostForm` 和 `apiPostFormResponse`。所有请求固定携带 `credentials: "include"`（发送 httpOnly 会话 cookie），并单点注入当前 `X-LO-Project`；`apiSend` 在发起 `POST`/`PATCH`/`PUT`/`DELETE` 时会读取 `lo_csrf` cookie 并回传双提交 `X-CSRF-Token` 请求头。传输层同时支持 `/api` 与 `/api/v1` 两类端点，统一把失败响应转换为 `ApiError`（携带后端错误消息、HTTP status 与可选 `code`），并透传 `AbortSignal`。
- **`metrics.ts`（领域层）**：`queryRange(params, signal, project)` 封装 `GET /api/v1/query_range?query=&start=&end=&step=`（Prometheus 契约，兼容 VictoriaMetrics），将 matrix 响应归一化为 `TimeSeries[]`，把数值字符串转为数字并将 `NaN`/`Inf` 映射为断点。
- **Mock 模式**：当 `IS_MOCK`（`VITE_MOCK=1`）为真时，各领域模块按需加载对应的 `mock-*.ts` 生成确定性数据，不发起 HTTP 请求，其余调用链保持一致。
- **新增接口**：在 `src/lib/api/` 下增加领域模块并复用 `client.ts` 传输函数，页面通过 TanStack Query 的 `useQuery` / `useMutation` 消费，统一获得加载态、错误态、缓存和取消能力。

## 布局

`AppShell`（`components/layout/app-shell.tsx`）由固定左侧栏、顶栏和可滚动内容区组成：

- **侧栏**（`components/layout/sidebar.tsx`）：顶部品牌区内置项目切换器（消费 `useProject()`），下方为分组导航，支持按能力与角色过滤、路由高亮以及折叠为 56px 图标栏（折叠态通过 tooltip 展示名称），折叠状态持久化。导航模型定义在 `config/nav.ts`。
- **顶栏**（`components/layout/topbar.tsx`）：包含面包屑、全局搜索/命令面板入口（`⌘K`）、AI Assistant 按钮、语言切换、主题面板和用户菜单（用户名、全局角色、账户设置入口与登出）。
- **新增导航项**：在 `config/nav.ts` 添加一项，并在 `router.tsx` 注册对应路由。

## 日志流页（Logs）

`src/routes/logs-page.tsx` 是项目隔离的 LogsQL Explorer，支持普通查询、字段探索、统计图、分组/表格展示与实时 tail，样式沿用 shadcn 与主题 CSS 变量。

- **查询栏**：CodeMirror 6 LogsQL 编辑器，支持字段、字段值与管道补全、查询历史、自动刷新、相对或绝对时间窗和可取消请求。
- **过滤器**：字段与 stream 元数据由 VictoriaLogs 项目隔离端点提供，支持正向、反向、正则过滤以及可序列化到 URL 的结构化过滤器。
- **图表**：`components/charts/logs-histogram.tsx` 使用 uPlot 展示 hits 或 `stats_query_range` 分组结果，支持 top-N、Other、堆叠、累计、步长和拖选时间范围。
- **结果视图**：提供分组（`group`）、表格（`table`）、JSON（`json`）和实时 tail（`live`）四种视图。表格支持字段选择、列宽和分页，文本支持单行、Markdown、ANSI 等受控渲染。
- **分页列表**：默认每页渲染 100 行或 100 组，每行展示时间、level、stream、消息和 trace 跳转。
- **level 色点**：使用语义 token `--level-{error,warn,info,debug,trace}`（在 `globals.css` 定义，通过 `@theme inline` 映射为 `bg-level-*`），亮暗主题各有一套配色，实现见 `components/logs/level-indicator.tsx`。
- **详情抽屉**：`components/logs/log-detail-drawer.tsx`（基于 `ui/sheet.tsx` 和 `ui/tabs.tsx`），提供字段键值表（每个值可一键添加为过滤条件或复制）和原始 JSON 双视图；含 `trace_id` 时可通过「查看链路」跳转到 `/traces/$traceID`。
- **跨页联动**：查询、时间窗、过滤器、图表和展示状态都会同步到 URL（默认值不写入）。从 Trace span 抽屉跳转过来时，会按 `trace_id` 预填并自动执行。

## 链路检索与瀑布页（Traces）

使用 Jaeger JSON 契约，包含检索页 `src/routes/traces-page.tsx` 和详情页 `src/routes/trace-detail-page.tsx`（路由 `/traces/$traceID` 可直达分享）。

- **检索区**：先选 service（`/traces/services`），联动加载 operation（`/traces/services/:svc/operations`），配合时间范围、limit 和 tag 过滤。
- **结果列表**：每行展示根 span 名、根服务、span 数、服务数、trace ID、错误标记、总时长、时间和相对时长条形微图。汇总逻辑位于 `api/traces.ts#summarizeTrace`。
- **瀑布图**：`components/traces/trace-waterfall.tsx`，自研布局与渲染，见下文。
- **span 抽屉**：`components/traces/span-detail-drawer.tsx` 展示摘要（时长、占比、相对起点、span ID）、tags 表和 process 表，并提供「查看关联日志」按 `trace_id` 跳转到日志页。

### 瀑布图实现思路

布局计算收敛在纯函数模块 `src/lib/trace-tree.ts` 中，不耦合渲染：

1. **建树**：`buildTree()` 根据每个 span 的 `references`（`CHILD_OF`）还原父子关系，兄弟节点按 `startTime` 排序，孤儿 span 作为独立根列出。
2. **时间轴**：`bounds()` 计算整条 trace 的 `[start, end]`，将每个 span 归一化为 `[0, 1]` 区间内的 `offset = (span.start - traceStart) / total` 与 `width = span.duration / total`（`width` 下限为 0.4%，避免极短 span 不可见）。
3. **扁平化与折叠**：`flatten(collapsed)` 做前序 DFS，产出带 `depth` 的可见行列表并跳过折叠子树。
4. **着色**：`serviceColorIndex()` 为每个服务循环分配 `--chart-1` 到 `--chart-5`，DOM 上以 `background: var(--chart-N)` 着色，主题切换时自动跟随；错误 span 使用 `var(--level-error)`。

渲染层左列展示可折叠 span 树（按 `depth` 缩进、服务色点、错误 `AlertTriangle` 标记、操作名和服务名），右列按百分比定位时间轴条形，顶部标尺按 `total × {0, 25, 50, 75, 100}%` 标注时长。悬停条形时通过 Radix Tooltip 显示时长与占比，点击行打开 span 抽屉并高亮当前行。整套渲染无硬编码色值。

## API 与 mock 扩展（日志与链路）

- **`api/logs.ts`**：通过统一表单传输访问 query、hits、`stats_query_range`、字段/stream 元数据、查询时间窗和 tail。NDJSON 解析支持增量 UTF-8 解码，所有有限请求均透传 `AbortSignal`。
- **`api/traces.ts`**：导出 `getServices`、`getOperations`、`searchTraces`、`getTrace`（遵循 Jaeger 契约，时间单位为 μs）及 `summarizeTrace`、`findRootSpan`、`isErrorSpan` 辅助函数。
- **mock 层（`VITE_MOCK=1`）**：`mock-random.ts` 提供可复现 PRNG 与 hex ID 生成；`mock-logs.ts` 生成多 stream 与不同 level 的日志，约 18% 带 `trace_id`，按 `trace_id` 过滤时全量命中；`mock-traces.ts` 以 `traceID` 为纯函数输入生成 5–30 个 span、含并行/串行与约 30% 错误路径的 Jaeger trace，保证 `getTrace(id)` 与检索列表结构一致且日志里的 `trace_id` 均可解析。查询含 `__empty` 时触发空态，含 `__error` 时触发错误态。

## 认证、会话守卫与身份

浏览器统一通过 httpOnly 会话 cookie 认证，不再保留无会话 token 后备。

- **传输层（`api/client.ts`）**：所有请求都携带 `credentials: "include"`，项目作用域由 `identityHeaders()` 单点注入 `X-LO-Project: <slug>`。`apiSend()` 处理 JSON 请求体的 `POST`/`PATCH`/`PUT`/`DELETE`，并从 `lo_csrf` cookie 读取双提交令牌通过 `X-CSRF-Token` 请求头回传。`API_ROOT` 指向平台与鉴权端点 `/api`。
- **认证域（`api/auth.ts`）**：提供 `getMe()`（`GET /api/auth/me`，401 归一化为 `null`）、`login()` 和 `logout()`。全局账号角色为 `admin` 或 `user`，项目内有效角色由所选项目的显式成员身份决定（`admin`、`member`、`viewer`；全局 `admin` 在所有项目中都是 `admin`）。Mock 模式下使用 localStorage 保存假会话：用户名含 `admin` 视为全局管理员（`emptyadmin` 演示 0 项目管理员），其余为普通用户（`noproject` 演示 0 项目用户，`alice`、`bob`、`viewer` 演示不同项目权限），密码任意。
- **全局状态（`lib/auth/auth-provider.tsx` 与 `lib/auth/use-effective-role.ts`）**：`AuthProvider` 用 TanStack Query 维护 `me` 资源，通过 `useAuth()` 暴露 `{ user, role, status, login, logout }`（`status` 为 `loading`、`anon` 或 `authed`）；`useEffectiveRole()` 结合当前活动项目返回有效角色。Provider 挂在 `main.tsx` 的 `QueryClientProvider` 内部、`RouterProvider` 外部。
- **路由守卫（`components/layout/app-layout.tsx` 与 `components/layout/authenticated-app-layout.tsx`）**：无路径的 layout route 包裹所有应用页。`loading` 态显示带加载文案的 `Loader2` 旋转指示器；`anon` 态跳转到 `/login` 并携带 `redirect`（保留完整站内 URL，包含 `pathname`、`search` 与 `hash`，并对 `/login` 短路以避免循环重定向）；若已登录用户的 `must_change_password` 为真，则跳转到 `/change-password` 并同样保留 `redirect`（对 `/change-password` 短路）；其余 `authed` 态挂载 `ProjectProvider` 与 `AppShell`。用户尚无任何可访问项目时，全局页面（`/account`、`/settings/*`）正常渲染，项目作用域页面统一显示引导空态，不发起无效查询。登录页 `routes/login-page.tsx` 独立于 layout 渲染，登录成功后通过 `window.location.assign(redirect)` 返回原目标 URL。
- **权限（`lib/auth/permissions.ts`）**：维护细粒度能力表 `CAPABILITY_MIN_ROLE`、路由访问规则 `ROUTE_ACCESS_RULES` 以及 `hasCapability`、`canManageProjects`、`canManageUsers`、`canManageAlerts`、`canUseAi` 等辅助函数。前端据此控制入口显示、按钮禁用和提示，后端仍执行最终鉴权校验。

## 项目切换器与 X-LO-Project

`lib/project/project-provider.tsx` 挂载在已登录 layout 内，负责拉取 `/api/projects`，自动选中首个或上次持久化的项目（`lib/settings.ts` 的 `getProjectSlug` / `setProjectSlug`，localStorage 键 `lo-project`），并在遇到 `403 project_forbidden` 时引导用户切换到可访问项目或前往 `/account`。切换项目时会写入新 slug 并调用 `switchProjectQueries()` 重置项目作用域缓存。侧栏顶部的项目切换器（`sidebar.tsx`）消费 `useProject()`；顶栏用户菜单展示用户名、全局角色（`admin` / `user`）、账户设置入口与登出操作。

## 平台管理页

- **项目（`routes/projects-page.tsx`，`/settings/projects`）**：展示项目列表与每项目当前有效角色徽章，全局 `admin` 可新建、重命名、删除项目（内置自监控项目 `lazy-observe` 不可编辑、删除或管理摄取令牌），可打开成员弹窗（`components/projects/project-members-dialog.tsx`）为 `user` 账号授予、变更或移除 `member` / `viewer` 角色。项目的「管理令牌」对话框包含两部分：仅摄取的项目 API Token（签发后只显示一次，附复制按钮、提醒文案与可复制 DSN `<origin>/p/<slug>@<token>`，片段由 `lib/tokens/token-usage.ts` 纯函数生成），以及仅 `admin` 可见的 Source Map 上传令牌（`components/projects/source-map-upload-tokens.tsx`，`los_...`，用于构建阶段上传 Source Map）。
- **个人账户与 API Token（`routes/account-page.tsx`，`/account`，从顶栏用户菜单「账户设置」进入）**：包含个人资料、修改密码、会话管理与个人 API Token（`components/settings/user-api-tokens-card.tsx`）。创建个人 API Token 时可选择项目范围（默认 `all_accessible`，或 `selected_projects` 指定项目集合；若绑定项目全部被删除则显示 `0 个项目（无权限）` fail-closed 徽章）。签发后除 token 值外，还会提供可复制的 MCP 命令 `lazy-observe mcp --dsn '<origin>/p/<slug>@<lou_token>'`（无可用项目时以 `<project-slug>` 占位）与 Grafana Prometheus 数据源配置要点（网关根 URL 加 `Authorization: Bearer …` 与 `X-LO-Project: <slug>` 两个请求头），口径以 `docs/deployment.md` 为准。
- **用户（`routes/users-page.tsx`，`/settings/users`，`users:manage`）**：用户列表、新建（用户名、密码、全局角色 `admin` 或 `user`）、行内修改全局角色与删除，禁止修改或删除当前登录账户。无权限用户直达时渲染无访问权限空态，侧栏也会隐藏该项。
- **审计日志（`routes/audit-page.tsx`，`/settings/audit`，`audit:read`）**：调用 `GET /api/audit`（`api/audit.ts`），支持按 `action` 与 `actor` 筛选和游标分页，展示管理操作审计记录。
- **系统诊断（`routes/diagnostics-page.tsx`，`/settings/diagnostics`，`diagnostics:read`）**：调用 `/healthz` 和 `GET /api/system/error-inbox`（`api/system.ts`），展示组件健康状态与错误收件箱诊断统计。

## 告警页组（侧栏「告警」分组）

- **事件（`alert-events-page.tsx`，`/alerts`）**：调用 `GET /api/alerts?status=`，支持分段过滤（全部、触发中、已恢复），展示 severity 徽章、label chips、起止时间和活跃计数徽章，每 30 秒轮询一次。
- **规则（`alert-rules-page.tsx`，`/alerts/rules`，`alerts:read` / `alerts:write`）**：`/api/alert-rules` CRUD。支持 `metrics` 和 `logs` 两种信号，表达式按信号切换为 CodeMirror 编辑器 `PromQLEditor` 或 `LogsQLEditor`。表单包含 `name`、`signal`、`expr`、`for`、按规则覆盖的 `evaluation_interval` 与 `repeat_interval`、`severity`、`labels` 与 `annotations`（`common/kv-editor.tsx`）、渠道多选和 `enabled` 开关，并带前端预校验；列表支持行内即时切换 `enabled` 以及编辑、删除。
- **静默（`silences-page.tsx`，`/alerts/silences`，`alerts:read` / `alerts:write`）**：`/api/silences` CRUD。包含 matcher 编辑器（增删 `name`、`=` / `=~`、`value`）、`datetime-local` 起止时间（本地时区与 ISO 互转）与备注，按 `ends_at` 分为生效中和已过期两区，剩余或已结束时长用 `format.ts#formatDurationShort` 格式化。
- **抑制规则（`inhibition-rules-page.tsx`，`/alerts/inhibitions`，`alerts:read` / `alerts:write`）**：`/api/inhibition-rules` CRUD。支持配置 `source_matchers`、`target_matchers`、`equal_labels`、备注以及启用开关。
- **渠道（`channels-page.tsx`，`/alerts/channels`，`channels:write`）**：项目级 `/api/channels` CRUD 与 `POST /:id/test`（项目成员 `member` 及以上可读写和测试）。支持 6 种渠道类型：`webhook`、`feishu`、`dingtalk`、`wecom`、`smtp`、`slack`，均由 `CHANNEL_FIELDS` 描述符驱动动态表单；测试发送会在行内展示成功或失败结果（mock 模式下缺少有效接收地址时返回失败态）。
- **通知历史（`notification-history-page.tsx`，`/alerts/notifications`，`alerts:read`）**：调用 `GET /api/notifications`（`api/notifications.ts`），支持按投递状态（`pending`、`processing`、`delivered`、`dead`）筛选与游标分页；具备 `alerts:write` 权限时，对 `dead` 状态记录展示手动重试按钮（调用 `POST /api/notifications/:id/retry`）。
- **告警设置（`alert-settings-page.tsx`，`/alerts/settings`，`alerts:read`）**：见下方「项目告警设置」。
- **共享组件**：`components/alerts/severity.tsx` 导出 `SeverityBadge`、`StatusBadge` 和 `LabelChips`，severity 复用 `--level-*` 语义色。

## 总览（`overview-page.tsx`，`/`）

预置响应式卡片网格（`grid-cols-1 md:2 lg:3`），全部复用既有图表组件与领域 API：请求速率、P95 时延和错误率各自使用 `queryRange` 渲染迷你 `TimeSeriesChart` 与 KPI 值；活跃告警卡调用 `listAlerts("firing")` 展示 severity 分布并可跳转到 `/alerts`；日志量直方图调用 `logsHits` 与 `LogsHistogramChart`（跨 2 列）；最近 3 条未解决 Issues 调用 `listIssues` 按 `last_seen` 排序，覆盖加载、空态与错误态并可进入详情。整页共享同一时间窗（`useTimeWindow("1h")`）。

## 问题追踪页组（Issues）

错误事件按 fingerprint 聚合为 Issue，包含列表页 `routes/issues-page.tsx`（`/issues`）和详情页 `routes/issue-detail-page.tsx`（`/issues/$issueId`，支持 `?event=` 深链某次事件，供 Replay 跳转使用）。

- **列表**：支持状态 tab（`open` / `resolved` / `ignored`）、level 过滤、标题搜索（按 Enter 执行）、排序（`last_seen` / `count`）与分页。每行包含复选框、level 徽章、标题、首末次相对时间、迷你趋势（`common/sparkline.tsx`，纯 SVG `currentColor`）、计数与用户数以及行内状态操作。resolve、ignore、reopen 使用 `useMutation` 做乐观更新，先把该行从当前 tab 移除，再在 `onSettled` 失效缓存，并支持顶部动作条批量操作。搜索包含 `__empty` 触发空态，包含 `__error` 触发错误态。
- **详情**：顶部展示 level 徽章、标题、culprit、状态操作与计数卡。堆栈查看器（`components/issues/stacktrace-viewer.tsx`）高亮函数名和 `file:line:col`，按 `in_app` 区分应用帧与系统帧（系统帧灰显并可整体折叠），含 `context_line` 的帧可展开，同时存在原始堆栈和符号化堆栈时支持 raw/symbolicated 切换。页面还提供最近事件上下切换器、关联跳转（`contexts.trace.trace_id` 跳 `/traces/$traceID`，`session_id` 跳 `/replays/$sessionId`）、上下文卡（browser、os、url、user 与 tags chips）和事件原始 JSON 抽屉（`components/issues/event-json-drawer.tsx`）。
- **级别徽章**：`components/issues/issue-level-badge.tsx` 导出 `IssueLevelBadge` 与 `IssueLevelDot`，`error`/`warning`/`info` 复用 `--level-*` 语义色。

## 会话回放页组（Replay，rrweb）

包含列表页 `routes/replays-page.tsx`（`/replays`）和播放页 `routes/replay-detail-page.tsx`（`/replays/$sessionId`）。

- **列表**：支持 `has_error` 过滤开关，展示 `page_url`、开始时间、估算时长（`last_seen_at - started_at`）、分片数、大小和错误徽章，并支持分页。
- **播放器（`components/replay/replay-player.tsx`）**：直接驱动 rrweb 的 `Replayer` 引擎并自绘控制条（播放/暂停、进度轨、倍速、时间），不依赖 `rrweb-player`（rrweb-player 2.x 的 Svelte 组件在 React 中挂载时内部 Replayer 无法实例化，会出现空白帧且无报错）。自绘控制条全部使用主题 token，直接适配亮暗主题；录制画面通过 `transform: scale()` 与 `ResizeObserver` 随容器宽度缩放。
- **分片加载**：详情页按 `seq` 顺序拉取全部分片并拼接成单一事件流后再挂载播放器（`getReplaySegment` 在真实模式下解压 gzip，mock 模式直接返回事件数组）。
- **时间轴标记**：支持 `error`、`http`、`vital` 三类结构化标记（见 `api/replay-contract.ts`），并可按类型筛选显示。进度轨按 `(markerTime - startedAt) / durationMs` 定位彩色 tick（错误与 Web Vitals 按级别或评级使用 `--level-*`，失败或异常 `http` 标记使用 `--level-error`，正常 `http` 标记使用 `--primary`），下方附标记列表。点击进度轨或标记标题可 `seek` 到对应时刻，关联 Issue 的 `error` 标记额外提供「查看问题」按钮跳转到 `/issues/$issueId?event=`。

## 性能页（`performance-page.tsx`，`/performance`）

包含 Web Vitals 和后端接口两个 tab：

- **Web Vitals**：汇总与多维下钻（按页面、设备、浏览器、系统和国家过滤与分组）通过 `GET /api/v1/performance/vitals`（`getVitalsBreakdown`）读取，单项指标趋势通过 `queryVitalSeries`（底层复用 `queryRange`）渲染 `TimeSeriesChart`。页面展示 LCP、INP、CLS、TTFB、FCP 五张指标卡（含值、阈值配色与迷你趋势）、选中项趋势图以及按页面聚合表。阈值评级使用语义变量 `--vital-good`、`--vital-ni`、`--vital-poor`（定义在 `globals.css`，通过 `@theme inline` 映射为 `text-vital-*`，亮暗主题各一套），评级函数位于 `api/performance.ts#rateVital`。
- **后端接口**：调用 `GET /api/v1/performance/endpoints`（`getEndpointStats`），获取网关基于 VictoriaMetrics 的 `http.server.request.duration` 直方图指标派生的 p50、p95、p99、吞吐和错误率。表格支持按列排序，点击任意接口行通过 `buildEndpointTraceSearch` 跳转到 `/traces` 查看对应链路。

## 持续剖析页（Profiling，`profiling-page.tsx`，`/profiling`）

消费剖析 API（端点在 `/api`，非 `/api/v1`），火焰图组件完全自研，不引入 d3 或第三方图表库。

- **顶栏控件**：service 下拉（`/profiles/services`）、type 分段切换（`cpu` / `heap` / `goroutine`）、时间范围（复用 `api/ranges.ts` 的 `RANGE_PRESETS`；从 Trace 跳转携带显式 `start`/`end` 时显示为「关联时段」自定义档）以及刷新按钮。
- **搜索栏**：匹配函数名的帧高亮显示（`ring`），其余帧降饱和（`opacity`），并显示全树匹配计数（`countMatches`，不仅统计当前可见节点）。
- **剖析记录抽屉（`components/profiling/profile-list-drawer.tsx`）**：列出当前窗口 `listProfiles` 返回的记录（时间、类型、大小与原始 pprof 下载）。mock 模式通过自包含 `data:` URL 下载，真实模式调用 `downloadRawProfile()`，经 `apiGetResponse` 请求 `/api/profiles/:id/raw` 并携带 `X-LO-Project` 与会话 cookie 后触发下载。
- **截断提示**：树中任意节点含 `truncated` 时显示「已截断」提示条（`hasTruncated`）。

### 火焰图实现思路

布局计算收敛在纯函数模块 `src/lib/flamegraph.ts`，渲染组件在 `components/profiling/flamegraph.tsx`：

1. **Icicle 布局**：根在上、深度向下，每个节点为一个色块。`computeLayout(focusPath, query)` 将树扁平化为绝对定位行，宽度按当前视图 `[0, 1]` 比例计算，聚焦节点铺满全宽，子节点按 `value` 降序从左紧密排列，未被子节点占满的尾部留白即 self-time。
2. **缩放与聚焦**：点击节点将其追加进 `focusPath` 并铺满全宽，面包屑支持逐级返回，Home 返回根节点。坐标始终相对焦点重算，原本极窄的帧放大后会自然展开。
3. **虚拟化裁剪**：视图宽度小于 `0.5%`（`MIN_WIDTH`）的兄弟节点合并为单个「…」占位（`aggregated`），避免渲染亚像素 DOM 节点，放大父节点后再恢复可见。
4. **主题着色**：`frameColor()` 取帧的顶层模块名（`moduleKey`，Go 路径取前三段使同仓库保持同色系）哈希到 `--chart-N`，runtime 与 syscall 帧使用 `--muted` 灰阶。色块采用 `color-mix(in oklab, var(--chart-N) …%, var(--card))` 淡染加同色左边框，兼顾亮暗主题可读性，并在切换主题或色板时即时生效。
5. **交互**：使用单一光标跟随 tooltip 展示完整函数名、样本数、占总样本百分比和占父级百分比，避免为每个节点挂载 Radix Tooltip；节点带 `role="button"`，支持 Enter 键放大。

### API 与 mock 扩展（剖析）

- **`api/profiles.ts`**：导出 `getProfileServices`、`listProfiles`、`getFlamegraph`、`profileRawHref`、`fetchRawProfileBlob` 和 `downloadRawProfile`（`ProfileType = "cpu" | "heap" | "goroutine"`，`FlameNode` 递归树），均按 `IS_MOCK` 分流，真实请求走 `base = /api`。
- **`api/mock-profiles.ts`**：以 `(service, type)` 为纯函数输入生成确定性火焰图，根值 10000，五个顶层帧固定占比（46%、24%、14%、11%、5%），深层通过 seeded PRNG 展开（不少于 4 层、60 个节点），注入可搜索特征帧 `github.com/lazy-observe/profiler.collectFlameSamples`，并确定性标记一个深叶 `truncated` 用于验证提示条。记录列表按窗口派生，raw 下载返回自包含文本占位内容。

## API 与 mock 扩展（管理与告警）

- **域文件**：`api/projects.ts`、`api/users.ts`、`api/alerts.ts`、`api/audit.ts`、`api/notifications.ts` 与 `api/system.ts` 均基于 `/api` 端点封装。
- **mock 存储**：`api/mock-admin.ts`（项目、令牌、用户）与 `api/mock-alerts.ts`（规则、抑制规则、渠道、静默、事件）维护模块级可变数组，在标签页生命周期内支持完整 CRUD，事件列表由已启用规则派生。

## API 与 mock 扩展（Issues、Replay 与性能）

- **域文件**：`api/issues.ts` 负责列表、详情、`PATCH` 状态和事件原始 JSON（协议 v1 `ErrorEvent`）；`api/replay.ts` 负责会话列表、详情和分片（`RRWebEvent = @rrweb/types#eventWithTime`）；`api/performance.ts` 导出 `VITALS` 元数据与阈值、`rateVital`、`getVitalsBreakdown`（`GET /api/v1/performance/vitals`）、`queryVitalSeries`（`queryRange`）以及 `getEndpointStats`（`GET /api/v1/performance/endpoints`）。
- **交叉链接**：`api/mock-sessions.ts` 提供无循环依赖的共享 session 身份，会话 ID、时间窗与是否含错误都由 ID 纯函数决定。`mock-issues.ts` 仅给最近一条事件挂 `session_id`（时间落在对应会话窗口内）和可解析的 `trace_id`；`mock-replay.ts` 反向调用 `errorEventsForSession()` 读取该会话的 Issue 事件作为时间轴标记，保证两端时间一致。
- **rrweb mock**：`mock-replay.ts` 手写合法 rrweb 事件，分片 0 为 Meta 与 FullSnapshot（自包含小 DOM），后续分片为增量快照（鼠标移动、文本变更，以及错误时刻的点击与错误横幅）。录制页里的样式属于回放数据而非应用 UI。
- **性能 mock**：`mock-performance.ts` 按页面将 vitals 分布到 good、ni、poor 三档，并派生满足 `p50 < p95 < p99` 的接口统计数据。
- **依赖与分包**：`rrweb`（MIT）和 `@rrweb/types` 用于会话回放；`vite.config.ts` 将 `rrweb` 单独拆分为 `replay-engine` chunk，与 `uplot` 一样从主壳隔离。

## 基础设施页组（侧栏「基础设施」分组）

负责主机监控与抓取目标管理，接口封装在 `api/hosts.ts` 与 `api/scrape-targets.ts`（均按 `IS_MOCK` 分流，端点在 `/api`）。

- **主机页（`hosts-page.tsx`，`/infrastructure/hosts`）**：调用 `GET /api/hosts` 渲染主机卡片网格。每张卡片显示 `hostname`、up/down/unknown 状态点、`instance`、CPU 核数、按 load/核分档着色的负载，以及内存和磁盘使用率条形微图；后端暂无样本时字段为 `null`，界面显示 `—`。点击卡片进入主机详情。
- **主机详情（`host-detail-page.tsx`，`/infrastructure/hosts/$instance`）**：展示主机基本信息与 CPU、内存、磁盘、网络、负载 5 张指标图。图表直接调用 `queryRange` 和 `TimeSeriesChart`，通过 `useTimeWindow("1h")` 使用最近 1 小时窗口与 30 秒步长（3600 秒 / 120 个采样点）。
- **抓取目标（`scrape-targets-page.tsx`，`/infrastructure/scrape-targets`）**：`/api/scrape-targets` CRUD 与 `GET /api/scrape-targets/health` 批量健康查询。表格展示名称、URL、抓取间隔、单次批量拉取的健康状态点（仅在存在启用目标时请求，按 `staleTime: 60_000` 缓存且无定时轮询，附 `last_scrape_at` 相对时间；非 `up` 且启用目标存在 `last_error` 时展示截断错误与可聚焦提示框，可通过顶部刷新按钮失效重拉）和行内 `enabled` 开关。新建与编辑弹窗使用 `new URL()` 校验 http(s) 协议。写操作按 `hasCapability(role, "scrape:write")`（`admin` / `member`）控制，viewer 为只读（禁用新建按钮并附只读提示）。

## 项目告警设置（`/alerts/settings`）

`components/settings/alert-config-card.tsx` 渲染在 `routes/alert-settings-page.tsx`（`/alerts/settings`，需要 `alerts:read` / 写入需 `member` 及以上），作用于当前选中项目（`useProject().current`）。接口为 `GET/PUT /api/projects/:id/alert-config`（`api/alert-config.ts`），支持配置 `new_issue` 与 `regression` 开关、`error_rate_threshold_per_min` 数字输入和渠道多选（复用 `listChannels` 数据源，以 chip 切换）。保存通过 `useMutation` 提交，成功后写回 query 缓存并显示 1.5 秒「已保存」提示。

## 主题系统扩展

`theme-switcher.tsx` 使用完整 Sheet 面板管理四条主题轴（模式三态、色板、圆角、字号）并提供一键重置：

- **字号轴**：在 `<html>` 上设置内联 `--font-scale` 变量（`presets.ts#FONT_SIZES` 定义小、中、大三档为 `0.9375`、`1`、`1.0625`，存储键 `lo-theme-font`）。`globals.css` 通过 `html { font-size: calc(100% * var(--font-scale)) }` 缩放根字号，全站 `rem` 尺寸随之联动。`ThemeProvider` 暴露 `font`、`setFont` 和 `reset()`（四轴恢复默认），`index.html` 预上色脚本同步应用以避免首屏闪烁。
- **7 套色板**：提供中性、蓝、紫、翠绿、玫红（`rose`）、琥珀（`amber`）和青色（`cyan`）共 7 套色板，全部以 OKLCH 编写并亮暗成对（`globals.css` 的 `[data-palette]` 与 `.dark[data-palette]` 块，以及 `presets.ts#PALETTES` 的预览色值），无需修改业务组件。
- **持久化**：四条轴均持久化到 localStorage，通过 `useTheme()` 统一更新并触发图表重绘。

## API 与 mock 扩展（基础设施与告警配置）

- **域文件**：`api/hosts.ts`（含 `usageRating`、`loadRating` 阈值分档）、`api/scrape-targets.ts` 与 `api/alert-config.ts`。
- **mock 存储**：`api/mock-infra.ts` 内置 5 台主机样本（覆盖 good、ni、poor 三档且含 1 台 down）、可变抓取目标数组（支持 CRUD 与按 ID 派生的健康状态）以及按项目 ID 存储的告警配置。mock 模式下的 `query_range` 对任意表达式返回正弦波数据，主机详情页图表可直接渲染。

## LLM 应用可观测性（`llm-observability-page.tsx`，`/llm`）

- **项目隔离 API**：`api/llm.ts` 复用 `client.ts` 发送会话 cookie 与 `X-LO-Project`，请求 `/api/llm/summary`、`/api/llm/calls` 和 `/api/llm/timeseries`；`llm-contract.ts` 在渲染前校验聚合数据、调用记录、RFC3339 时间、trace ID、耗时单位与趋势序列。切换项目会重置模型和服务筛选并重新查询。
- **面板内容**：展示调用数、输入/输出 Token、估算 USD 成本和价格覆盖 KPI，按模型与服务分组聚合，提供调用、Token 和成本趋势图，以及最近 100 条调用列表（支持模型/服务筛选与 trace 跳转）。汇总、趋势和列表各自维护独立的加载、空态、错误和截断状态。
- **同契约 Mock**：`mock-llm.ts` 生成确定性调用与成本数据，并走同一套 normalizer；mock trace ID 可直接进入瀑布图并展示 GenAI 属性。
- **隐私边界**：trace 抽屉优先识别 `gen_ai.provider.name` 及结构化 input/output messages，同时兼容旧字段 `gen_ai.system`、`prompt`、`completion`。内容不另行请求且默认折叠，只展示当前已授权 trace 中由 SDK 显式 opt-in 采集的数据。

## AI 能力页组（Assistant 面板、Issue AI 分析卡与 AI 设置）

后端 BYO AI 能力的前端界面。AI 默认关闭以保护隐私，未启用态与无 Key 态都有清晰引导，前端不会展示或回显已保存的 API Key。

### 形态选型：全局 Sheet 面板

在顶栏打开全局 Sheet 对话面板与独立 `/assistant` 页面两种方案中，前端采用顶栏「AI 助手」按钮打开右侧全局 Sheet 面板：

1. **保持当前上下文**：用户在查看某条指标或某个 Issue 时可直接发问，无需切换路由或丢失当前视图。
2. **多轮会话跨页持久**：对话历史保存在 `AssistantProvider` 与 localStorage 中，挂在 `AppShell` 内只需挂载一次。
3. **复用既有抽屉语言**：基于 `ui/sheet.tsx` 和主题 token 构建，与日志详情、链路详情抽屉保持一致交互。

### 1. AI Assistant 面板（`components/ai/`，全局）

- **入口**：点击顶栏「AI 助手」按钮（`layout/topbar.tsx`）调用 `useAssistant().setOpen(true)`。面板与 Provider 在 `layout/app-shell.tsx` 中全局挂载一次。
- **状态分层**：`assistant-provider.tsx` 维护 `open` 与多轮 `turns`（乐观追加 pending 并在完成或失败后回填），由 `assistant-storage.ts` 按用户与项目隔离持久化最近 20 轮到 localStorage（键格式 `lo-assistant-history:<user>:<project>`，丢弃进行中请求；`lo-assistant-history` 仅为遗留键常量 `ASSISTANT_HISTORY_LEGACY_KEY`）；`assistant-panel.tsx` 专注展示。
- **单次问答流程**：输入自然语言并选择信号（自动、指标或日志）与时间范围，调用 `assistantQuery` 后依次展示：生成的查询代码块（始终可复制）、「在指标/日志页打开」跳转按钮（带参数跳往 `/metrics?q=&run=1` 或 `/logs?q=&range=` 并自动执行）、文字解释以及内联结果（指标走 180px 迷你 `TimeSeriesChart`，日志展示前 8 行含时间、level 色点和消息）。
- **异常态**：`execution_error` 保留查询代码（可复制）与解释并提示错误；429 显示限额提示；AI 未启用时展示引导卡（指向 `/settings/ai`）并禁用输入。
- **演示 token**：问句包含 `__error` 时触发 `execution_error` 演示态。

### 2. Issue AI 分析卡（`components/ai/issue-ai-analysis-card.tsx`）

- 嵌入在 `routes/issue-detail-page.tsx` 的头部与事件切换器之间。
- 尚未生成（GET 返回 404）时显示「AI 分析」按钮（需要 `member` 及以上，`permissions.ts#canUseAi`）；生成中显示 loading；生成后展示 summary、`probable_causes`（confidence 通过 `ai/confidence-badge.tsx` 复用 `--vital-{good,ni,poor}` 映射 high/medium/low）、`suggested_actions` 以及相对生成时间；结果为 stale 时提示有新事件并提供刷新按钮（`POST ?refresh=1`）。
- AI 未启用或当前角色为 `viewer` 时禁用按钮并给出 tooltip 说明。

### 3. AI 设置页（`routes/ai-settings-page.tsx`，`/settings/ai`）

- 由 `capability: "ai:manage"` 守卫（对应 `admin` 角色）。无权限用户直达时渲染无访问权限空态，侧栏与命令面板也会按同一能力隐藏该入口。
- 顶部状态卡展示 `enabled`、`provider` 和 `model`（不返回 API Key）；启用后可点击「测试连接」调用 `POST /api/ai/test` 查看延迟与回显。
- 配置表单通过 `GET /api/ai/settings` 读取、通过 `PUT /api/ai/settings` 保存启用开关、模型服务商（OpenAI、DeepSeek、Anthropic、Ollama）、Base URL、模型名、API Key（留空保留已有密钥，也可主动清除）和 `max_tokens`。服务端密文落库并热切换 provider client，无需重启。
- Mock 模式下页面底部渲染一条说明卡片，配置表单保存后的数据持久化在 localStorage 的 `lo-mock-ai-settings` 键中，并刷新 `["ai-status"]` 查询缓存，使 Assistant 面板与 Issue 分析卡即时反映启用状态。

### API 与 mock 扩展（AI）

- **`api/ai.ts`**（`base = /api`）：导出 `getAiStatus`、`testAi`、`getAiSettings`、`updateAiSettings`、`assistantQuery`、`assistantExplain`、`getIssueAiAnalysis` 和 `generateIssueAiAnalysis`。领域层将 assistant 原始结果归一化为 `AssistantResult = { kind: "metrics", series } | { kind: "logs", rows }`，并将分析接口的 404 归一化为 `null`。
- **`api/mock-ai.ts`**：保持确定性行为。配置读写落盘到 `lo-mock-ai-settings`；assistant 按问句哈希派生稳定的查询、解释和内联结果（指标复用 `mockQueryRange`，日志复用 `mockQueryLogs`）；Issue 分析按 ID 生成一次并缓存在内存中，半数 ID（`hash % 2`）标记为 stale 以演示刷新流程，刷新后清除 stale 标记；生成文本跟随当前界面语言。禁用状态下 `test`、`query` 和 `generate` 返回 409。
- **入口与权限**：`config/nav.ts` 系统分组通过 `capability: "ai:manage"` 控制 AI 设置入口；`permissions.ts#canUseAi` 控制 `admin` 和 `member` 使用分析能力。

## 新增页面的自测约定

- **无硬编码色值与文案**：颜色统一使用语义 token（`--chart-N`、`--level-*`、`--vital-*` 等），文案统一放入 `locales/zh.ts`（事实源）并在 `locales/en.ts` 补齐（受 `typeof zh` 约束）。可在 `web/` 目录运行 `rg '#[0-9a-fA-F]{3,8}|rgba?\(' src -g '*.tsx'` 自查组件中的硬编码颜色（当前 `.tsx` 命中仅限 `log-message-renderers.tsx` 的 ANSI 日志色板，以及 `change-password-page.tsx` 注释中 `#361` 编号触发的误匹配；Canvas 兜底色位于 `use-chart-theme.ts`，色板预览在 `presets.ts` 中使用 `oklch(...)`）。
- **常用 UI 原语与复用组件**：原语包括 `ui/sheet.tsx`（侧滑抽屉）、`ui/tabs.tsx`（标签页）、`ui/dialog.tsx`（居中模态框）、`ui/switch.tsx`（开关）和 `ui/textarea.tsx`（多行输入），均遵循 shadcn 写法并由主题 token 驱动；通用复合组件包括 `common/confirm-dialog.tsx`、`common/empty-state.tsx` 和 `common/kv-editor.tsx`。
