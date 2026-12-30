# 前端规范

- `src` 采用三层目录结构，统一使用 `@/` 路径别名跨层导入：
  - `src/lib/`：无 UI 的共享基础设施（`api.ts`、`config.ts`、`i18n.ts`、`utils.ts`）。
  - `src/components/`：跨页面共享 UI 与 `shadcn/ui` 基础控件（`src/components/ui/`）。
  - `src/routes/`：`@tanstack/react-router` 文件路由（`@tanstack/router-plugin`，自动生成 `src/route-tree.gen.ts`，禁止手改且需提交到仓库）；页面实现直接就近放在路由文件中，页面私有子模块使用 `-` 前缀目录/文件（如 `routes/-logs/`、`routes/settings/-context.ts`），同目录 `*.test.ts(x)` 与 `*.css` 通过 `routeFileIgnorePattern` 自动忽略。
- `src` 下的文件统一使用 kebab-case（例如 `form-controls.tsx`、`use-capture.ts`）；`src/routes/` 下允许使用 TanStack Router 约定文件名（如 `__root.tsx`、`settings_.providers.tsx`）。
- React 组件名称使用 PascalCase，Hook 名称使用 camelCase 并以 `use` 开头。
- 基础 UI 控件基于 `web/components.json` 管理的本地 `shadcn/ui` 组件与 Tailwind CSS 4 语义变量（`web/src/styles.css`）。
- 单一前端工程按 `__TOKENHUB_EDITION__` 构建两套嵌入产物：`pnpm build` 会同时输出 `web/localdist/dist`（本地观测版嵌入）与 `web/serverdist/dist`（服务端网关版嵌入），确保本地版不打入多租户商业化管理台代码。
- 测试与被测模块同目录、同基础文件名，使用 `.test.ts`；含 JSX 时使用 `.test.tsx`。优先在已有测试文件中扩展用例，不为单个回归修复新建碎片测试文件。
- 重命名文件时同步更新所有引用，验证 `pnpm test` 和 `pnpm build`。

## 组件与代码规范

- **页面与组件拆分**：路由文件只负责组装页面壳层、连接 Hook 与子视图；禁止将多个 Tab 表单、弹窗、列表状态堆在单个巨石组件中。复杂页面按域拆出私有子模块（`routes/-<domain>/`）与自定义 Hook（`use-*.ts`）。
- **统一壳层布局**：带顶栏/侧栏的页面统一使用 `@/components/app-shell`（`AppShell`），禁止在各页面重复手写 `topbar` / `layout` / `Sidebar` 骨架。
- **状态与数据请求**：页面级数据加载、轮询、SSE 与提交流程下沉到 `use-*` Hook；统一封装请求辅助函数，禁止在组件 JSX 或 `useEffect` 内散落裸 `fetch` 或重复定义回调。
- **Hook 边界**：单个自定义 Hook 只负责一条数据流或外部副作用，禁止将子组件局部 UI 状态（搜索词、密码显隐、删除确认、局部表单草稿等）提进顶层 Hook 再通过大量 props 透传；若一个 Hook 返回过多松散 `[x, setX]` 字段，属于假抽离，应将状态归还所属组件或拆分为职责单一的窄 Hook。
- **样式规范**：新组件与重构组件统一使用 Tailwind CSS 4 工具类与 `shadcn/ui` 语义变量，**禁止手写内联 `style={{ ... }}`**（仅动态计算坐标/尺寸等运行时数值例外）；不再新增页面级传统全局 CSS。
- **TypeScript 约定**：优先使用 `type` 定义 Props 与数据模型；路由文件中的路由组件函数保持非导出，确保自动代码分割无告警。

## 格式化与静态检查

- 使用 Oxfmt 与 Oxlint：`pnpm fmt` 格式化，`pnpm fmt:check` 检查格式，`pnpm lint` 执行静态检查。
- 修改前端代码后运行 `pnpm fmt`，提交前确保 `pnpm fmt:check`、`pnpm lint`、`pnpm test` 和 `pnpm build` 通过。
