# Contributing

本文约定 `tokenhub`（含 `cmd/tokenhub` CLI、`desktop/` macOS 菜单栏应用与 `web/` 前端界面）的代码规范、组织原则与提交前检查流程。

## 环境要求

工具版本由 [`mise.toml`](mise.toml) 统一管理：

- Go 1.26+（`mise.toml` 固定 `1.27.1`）
- Node.js 24+ 与 `pnpm` 11+（用于 `web/` 前端构建与测试）
- `sqlc` v1.30.0（通过 `mise run generate:sql` 调用，无需全局预装）

## 架构与依赖边界

```text
tokenhub/
├── cmd/tokenhub/             # CLI 入口（同时启动代理与管理服务）
├── desktop/                  # 独立 Go 模块：macOS 菜单栏原生壳（MyGo）
├── internal/
│   ├── capture/              # 请求/响应抓包、流式解码、指标统计与落盘清理
│   ├── database/             # SQLite 初始化、schema 与 sqlc 生成的 queries/
│   ├── i18n/                 # 多语言词典（catalog.json + locales/）与加载器
│   ├── management/           # 管理端 HTTP API、日志查询、配置/服务商管理与嵌入前端托管
│   ├── proxy/                # 本地 HTTP/WebSocket 反向代理与上游转发
│   └── service/              # 配置加载、服务商状态、运行时生命周期与管理器
└── web/                      # React + TypeScript + Vite 前端（构建产物经 web/embed.go 嵌入）
```

- **单向依赖**：
  - `cmd/tokenhub` / `desktop` → `internal/management` / `internal/service`
  - `internal/management` → `internal/service`、`internal/capture`、`internal/database`、`internal/i18n`、`web`
  - `internal/service` → `internal/proxy`、`internal/capture`、`internal/database`（禁止反向依赖 `internal/management` 或 `web`）
  - `internal/proxy` → `internal/capture`（禁止直接依赖 `internal/service`、`internal/management` 或 `internal/database`）
  - `internal/capture` → `internal/database`
  - `internal/i18n` 保持零内部依赖
- **生成代码边界**：`internal/database/queries/` 由 `sqlc` 生成，**严禁手工编辑**；修改 `internal/database/sql/` 后必须运行 `mise run generate:sql` 同步生成。
- **接口定义在使用方**：只为多实现或测试替身抽象小接口，避免为单实现预先抽接口。

## 编码规范

### Go

- **格式化与导入**：使用 `gofmt` 保持标准格式；导入按标准库 / 第三方库 / 本项目（`github.com/lucasdevco/tokenhub`）分组。
- **错误处理**：优先使用哨兵错误或类型化错误并用 `%w` 包装保留错误链，调用方使用 `errors.Is` / `errors.As` 匹配，不依赖错误文本字符串做逻辑分支。
- **构造与契约**：核心组件统一通过 `NewXxx` 构造，在构造期完成必填依赖校验、默认值归一化与切片/Map 的防御性拷贝；构造本身无副作用（不启动后台 goroutine、不发起外部 I/O）；类型名不重复包名。
- **并发与关闭**：所有后台循环与长连接必须响应 `context.Context` 取消；停机收尾的写盘/关闭操作使用有限超时；SQLite 连接保持 `SetMaxOpenConns(1)` 与 WAL / `busy_timeout` 配置（见 `internal/database/database.go`）；并发安全的导出类型应在注释中说明。
- **安全与隐私边界**：禁止向客户端或日志泄露未授权的本地文件路径、密钥原文或任意文件系统访问能力（参见 `DESIGN.md` 中目录打开白名单约定）。

### 前端（`web/`）与国际化（`internal/i18n/`）

- 前端文件命名、组件/Hook 命名与 Oxfmt 格式化遵循 [`web/AGENTS.md`](web/AGENTS.md)。
- 新增或修改界面文案遵循 [`internal/i18n/README.md`](internal/i18n/README.md)，同步更新全部语言词典并通过 `pnpm --dir web i18n:check`。

## 代码组织

以**高内聚文件**组织 Go 包，而不是按行数上限、单个 PR、单个特性或小 helper 机械切碎。

- **主类型与生命周期聚合**：默认把一个核心 `struct`、它的导出/非导出方法、仅服务于它的辅助函数，以及局部辅助类型放在同一个文件中，按自上而下的阅读流排布（主类型 → 构造 → 公开入口紧跟其私有核心实现 → 局部类型紧贴消费者）。**文件长度本身不是拆分的理由**。
- **避免零散碎片文件**：不要为每个新特性、单个 `interface`、少量错误码或只被单处调用的辅助函数新建文件（警惕“零类型、全裸函数”的 helper 碎片文件，或“零方法、纯结构体/接口”的薄壳文件）；不要把同一个核心 `struct` 的方法散落到多个文件。
- **仅在清晰边界时拆分**：
  - 平台或 build tag 拆分（如 `*_darwin.go` / `*_other.go`）；
  - 拥有独立数据结构、算法或状态边界的子系统（拆分后应形成内聚的类型或函数组）；
  - 体量较大且纯属配置样板的选项定义（选项很少时直接留在主文件）。

## 测试规范

测试用于保护有意义的可观察行为，便于查找和维护；**测试文件数量和断言数量本身不是目标**。

- **按契约与行为主题聚合（Go）**：优先在已有测试文件或已有 table-driven 用例中补充新场景，不强制要求与源码文件 1:1 对应，**禁止为每个 bugfix 或小改动机械新建 `*_test.go`**。仅当测试覆盖独立行为契约或大型专项套件（如端到端集成测试 `integration_test.go`、WebSocket 专项套件）时才单开文件。
- **前端测试（`web/`）**：遵循 [`web/AGENTS.md`](web/AGENTS.md) 与被测模块同目录同名的约定，同样在对应 `.test.ts` / `.test.tsx` 中扩展用例，不为单个回归修复另起碎片测试文件。
- **聚焦可观察结果与真实失败模式**：重点验证协议透传、流式/压缩解码、并发竞争、取消与超时、配置与状态切换、权限与路径防泄漏及边界错误；避免测试内部实现细节或在每一层重复验证同一契约。
- **复用夹具与持续收敛**：扩展已有用例表、复用测试夹具，避免在多个小测试文件间复制 setup；Review 时主动合并重叠测试、删除冗余断言，同时保留有价值的回归覆盖；测试样本严禁包含真实 API Key 或敏感原文。

## 常用命令

```bash
# Go 后端与桌面端检查
go vet ./...
go test -race ./...
(cd desktop && go test ./...)

# 前端检查与构建
pnpm --dir web fmt:check
pnpm --dir web test          # 含 i18n:check + vitest run
pnpm --dir web build         # 含 i18n:check + tsc --noEmit + vite build

# 全量回归 / SQL 生成（mise）
mise run test
mise run generate:sql
```

## 提交与 PR 约定

- 分支职责单一，不混入无关改动；Commit 遵循 Conventional Commits（`feat:`、`fix:`、`refactor:`、`docs:`、`test:`、`chore:`、`ci:`）。
- 提交前确保受影响模块的格式化、静态检查与测试门禁全部通过；修改 `web/` 静态资源后需重新构建并确认嵌入产物与后端测试一致。
