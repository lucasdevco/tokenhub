# 参与开发指南（Contributing）

欢迎参与 TokenHub 开发。本文面向希望在本地编译、调试或提交 PR 的开发者，介绍环境搭建、前后端联调、常见改动工作流以及代码与测试风格约定。

若你想先了解系统的模块划分、流式推理数据流、双资金源账本与崩溃恢复机制，请直接阅读 [`ARCHITECTURE.md`](ARCHITECTURE.md)。

---

## 1. 5 分钟搭建本地开发环境

项目使用 [`mise`](https://mise.jdx.dev/) 统一锁定开发工具版本（配置见 [`mise.toml`](mise.toml)：Go `1.27.1`、Node.js `24.14.1`、`pnpm` `11.8.0`；`sqlc` 无需预装，生成时由 `go run` 自动按固定版本调用）：

```bash
# 1. 安装 mise.toml 锁定的 Go / Node / pnpm 版本
mise install

# 2. 下载 Go（含 desktop 子模块）与前端依赖
mise run setup
```

### 本地启动与热重载联调

开发模式下（`go run` / `mise run dev:*`），配置与本地数据库默认隔离在 `~/.tokenhub-dev/`，不会污染本机正式安装的 `~/.tokenhub/` 数据：

- **联调本地观测 CLI（`cmd/tokenhub`）**
  ```bash
  mise run dev:local
  ```
  启动后检视与配置控制台位于 `http://127.0.0.1:5602`，本地代理监听 `http://127.0.0.1:5601`。

- **联调 macOS 菜单栏桌面端（`desktop/`）**
  ```bash
  mise run dev:desktop
  ```

- **联调前端热更新（`web/`）**
  在保持 `mise run dev:local`（或 `dev:desktop`）运行的同时，另开一个终端启动 Vite 开发服务器：
  ```bash
  mise run dev:web
  ```
  浏览器打开 `http://127.0.0.1:5173`，前端修改实时热更新，`/api` 请求会自动代理至本地 `127.0.0.1:5602`。

- **联调多租户服务端网关（`cmd/tokenhub-server`）**
  ```bash
  mise run dev:server
  ```
  默认以单机 SQLite 模式监听 `http://127.0.0.1:8080`；首次打开 `http://127.0.0.1:8080/admin` 可直接创建初始管理员并配置上游渠道、定价与令牌。

---

## 2. 常见改动工作流

### 第一步：确定改动属于哪个包

动手前先对照 [`ARCHITECTURE.md` 第 1～2 节](ARCHITECTURE.md) 确认职责归属。所有包依赖方向、本地版与服务端双二进制隔离均由 `mise run check:arch`（[`scripts/archcheck/main.go`](scripts/archcheck/main.go)）自动校验，碰到跨层依赖违规时按门禁提示调整即可。

### 修改数据库表结构或 SQL 查询

项目支持 **SQLite + PostgreSQL** 双引擎，不手写业务层裸 SQL，也不使用 ORM：

1. **改表结构（DDL）**：在 `internal/infra/db/migrations/sqlite/` 与 `internal/infra/db/migrations/postgres/` 下**成对新增**下一个编号的 `.sql` 文件（保持两套引擎的表名、列顺序、`NOT NULL` 与显式索引 1:1 对称；不要修改已合入的历史编号迁移文件）。
2. **改业务查询（DML）**：在对应领域包私有的 `internal/<domain>/internal/store/{sqlite,postgres}/queries.sql` 中同步更新查询语句。
3. **重新生成类型安全代码**：
   ```bash
   mise run generate:sql
   ```
   `internal/**/internal/store/*` 下的 `.go` 文件由 `sqlc` 生成，请勿手工编辑。
4. **（可选）连接真实 PostgreSQL 跑双库集成测试**：
   ```bash
   TOKENHUB_TEST_POSTGRES_DSN="postgres://user:pass@127.0.0.1:5432/tokenhub_test?sslmode=disable" go test -race ./...
   ```

### 修改前端界面或多语言文案

- 前端采用单一工程双产物构建（`pnpm --dir web build` 会同时生成本地版 `web/localdist/dist` 与服务端 `web/serverdist/dist`）。服务端专属管理台代码需通过 `__TOKENHUB_EDITION__ === "server"` 做编译期隔离，构建末尾会自动检查本地版产物零管理台代码泄漏与单包体积预算。
- 前端文件组织（`src/` 下统一 kebab-case）与格式化规范见 [`web/AGENTS.md`](web/AGENTS.md)。
- 新增或修改界面英文文案时，请按 [`internal/infra/i18n/README.md`](internal/infra/i18n/README.md) 同步更新 `internal/infra/i18n/locales/` 下的全部语言词典。
- 修改完成后运行：
  ```bash
  pnpm --dir web fmt && pnpm --dir web test && pnpm --dir web build
  ```

---

## 3. 编码与测试约定

### Go 编码原则

- **标准库优先与显式注入**：HTTP 接入与数据库事务统一基于标准库 `net/http` + `database/sql`；核心组件通过无后台副作用的 `NewXxx` 构造函数显式注入依赖；仅在消费方为多实现或跨层测试替身定义窄接口。
- **错误与并发边界**：
  - 使用哨兵错误或类型化错误配合 `%w` 包装错误链，调用方用 `errors.Is` / `errors.As` 判断；
  - **等待上游 LLM 流式响应期间严禁持有数据库事务**（遵循“短事务预冻结 → 释放连接转发流 → `context.WithoutCancel` 配合有界超时短事务结算/释放”），也不在 `InTx` 未提交前提前广播内存快照；
  - 计费与账本计算统一使用 `*big.Rat` 与定点最小账本单位（nano-USD），禁止用 `float32`/`float64` 做金额运算与取整转换；
  - 日志与审计统一执行集中脱敏，桌面端打开目录等本地能力仅接受固定枚举白名单。

### 高内聚的文件与测试组织

- **按领域所有权聚合，不拆碎片文件**：默认将核心 `struct`、构造器、导出/私有方法及专属局部辅助类型放在同一文件中，按自上而下的阅读顺序组织。文件长度本身不是拆分理由；不要建立 `common` / `utils` / `helpers` 杂物间包，也不要为零散辅助函数单开 `*helper*.go` / `*util*.go`（仅在平台 build tag 或独立状态机/算法子系统边界处拆分）。
- **按行为契约聚合测试**：优先在已有 `*_test.go` 或前端同目录同名 `.test.ts(x)` 的 table-driven 用例表中补充新场景，不要为单个 bugfix 新建 `*_fix_test.go`；重点验证流式分片、非 `2xx` 零下游污染重试、首包后断流结算、并发竞态与回滚一致性；避免用 `>=1s` 的固定 `time.Sleep` 掩盖竞态。
- **测试凭据安全**：所有单测与样本夹具严禁包含真实 API Key、私钥或隐私对话原文，一律使用明显的合成测试值。

---

## 4. 提交与 PR 检查清单

提交代码前，可在根目录一键运行完整回归门禁：

```bash
mise run test
```

或按改动模块分步验证：

```bash
mise run check:arch                              # 编译期包边界、AST 红线、双库迁移对称与密钥扫描
go vet ./... && go test -race ./...              # Go 静态检查与竞态测试
go build ./cmd/tokenhub ./cmd/tokenhub-server    # 双二进制编译验证
(cd desktop && go test ./...)                    # macOS 桌面壳测试
pnpm --dir web fmt:check && pnpm --dir web test && pnpm --dir web build
```

### PR 约定

- **聚焦单一主题**：一个 PR 只解决一个清晰的垂直问题（重构与新特性尽量拆开），不保留无用的旧兼容垫片。
- **中文 Commit Message**：提交信息统一使用简明清晰的中文（例如 `feat: 支持 Anthropic 至 Gemini 流式工具调用转换`、`fix: 修复首包前上游 502 重试计数`）。
