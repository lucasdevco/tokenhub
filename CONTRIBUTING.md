# Contributing

本文约定 TokenHub（含 `cmd/tokenhub` 本地观测 CLI、`cmd/tokenhub-server` 多租户服务端网关、`desktop/` macOS 菜单栏原生壳与 `web/` 前端工程）的依赖边界、编码规范、代码与测试组织原则及提交前门禁。架构全貌以 [`ARCHITECTURE.md`](ARCHITECTURE.md) 为唯一权威参考。

## 环境要求

开发工具版本由 [`mise.toml`](mise.toml) 统一固定与管理：

- Go `1.27.1`
- Node.js `24.14.1` 与 `pnpm` `11.8.0`（用于 `web/` 前端构建与测试）
- `sqlc` `v1.30.0`（通过 `mise run generate:sql` 调用，无需全局预装）

## 包结构与编译期依赖边界

```text
tokenhub/
├── cmd/
│   ├── tokenhub/                 # 本地观测 CLI 二进制（仅导入 bootstrap/local）
│   └── tokenhub-server/          # 服务端多租户网关二进制（仅导入 bootstrap/server）
├── desktop/                      # 独立 Go 模块：macOS 菜单栏原生壳（MyGo，仅依赖 bootstrap/local）
├── internal/
│   ├── bootstrap/{local,server}  # 双二进制显式依赖注入装配层
│   ├── transport/
│   │   ├── gateway/              # 数据面 4 大协议 HTTP/SSE 接入（local/server 共用）
│   │   ├── inspector/            # 抓包查询与本地代理动态控制 API（零服务端重依赖）
│   │   └── admin/                # 服务端多租户、商业化与审计管理 API（仅 server）
│   ├── usecase/
│   │   ├── relay/                # 流式优先数据面编排（预检 → 预冻结 → 多 Attempt 抓包重试 → 结算/释放）
│   │   ├── adminops/             # 管理面写编排：同事务业务变更 + 审计 + 提交后快照广播（仅 server）
│   │   └── commerce/             # 商业化交易编排：充值订单、幂等回调、订阅周期重置（仅 server）
│   ├── protocol/                 # 零内部依赖：4 大协议模型、保守 Token 估算与 4×4 流式转换
│   ├── routing/                  # 渠道、多 Key 池、分组/权重/映射、熔断与不可变快照（含私有 store）
│   ├── billing/                  # 定点计价引擎、价格版本快照、订阅+钱包双资金源账本（仅 server；含私有 store）
│   ├── auth/                     # API Token、Session/JWT、OAuth/PKCE、Passkey、RBAC（仅 server；含私有 store）
│   ├── audit/                    # Append-Only 操作审计日志与集中递归脱敏器（仅 server；含私有 store）
│   ├── provider/                 # 上游 HTTP/SSE 传输客户端（非 2xx 严禁触碰下游 StreamSink）
│   ├── obslog/                   # 双端共享可观测日志：元数据/载荷分表、对象存储归档与可选内存态实时 tail（含私有 store）
│   ├── worker/                   # 实例心跳巡检、死实例冻结回收、健康探测与快照同步（仅 server）
│   └── infra/
│       ├── db/                   # 标准库 database/sql 事务抽象与 migrations/{sqlite,postgres}（零驱动导入）
│       │   ├── sqlite/           # modernc.org/sqlite 驱动封装
│       │   └── postgres/         # pgx/v5/stdlib 连接池与 LISTEN/NOTIFY（仅 server 导入）
│       ├── cache/                # 进程内事件总线与内存 / Core DB 限流器
│       ├── i18n/                 # 零内部依赖的多语言词典（catalog.json + locales/）与加载器
│       └── telemetry/            # log/slog 结构化日志、W3C traceparent 关联与 Prometheus 指标
├── scripts/archcheck/            # 纯 Go 架构守护总入口：编译期依赖隔离、AST 红线、双库 Schema 对称与反碎片检查器
└── web/                          # 单一 React + TypeScript + Vite 前端工程
    ├── localdist/                # //go:embed 本地观测构建产物（供 bootstrap/local 使用）
    └── serverdist/               # //go:embed 服务端完整控制台构建产物（供 bootstrap/server 使用）
```

所有依赖约束均由 [`scripts/archcheck/main.go`](scripts/archcheck/main.go) 在编译期与单测期强制校验：

- **双二进制彻底隔离**：`cmd/tokenhub`、`desktop/`、`internal/bootstrap/local`、`internal/transport/inspector`、`web/localdist` 的传递依赖严禁出现任何服务端专属包（`bootstrap/server`、`transport/admin`、`usecase/adminops`、`usecase/commerce`、`billing`、`auth`、`audit`、`worker`、`infra/db/postgres`、`infra/cache/redis`、`web/serverdist`、`pgx`、Redis 客户端）。
- **单向分层与接入层禁开事务**：业务领域包（`protocol`、`routing`、`billing`、`auth`、`audit`、`obslog`、`provider`）严禁反向导入 `transport/*`、`usecase/*`、`bootstrap/*` 或 `web/*`；`transport/*` 子包互不导入且严禁直接开启 `db.Tx`，所有跨模块写操作与同事务审计统一归口 `internal/usecase/*`。
- **零内部依赖基础包**：`internal/infra/i18n` 与 `internal/protocol` 必须保持零内部包依赖。
- **SQL 单一事实源与零手写 SQL 红线**：
  - 全部 DDL 仅维护在 `internal/infra/db/migrations/{sqlite,postgres}/*.sql`；局部初始化（如本地版仅初始化可观测日志表）必须通过 `db.Store.ApplyEmbeddedSQL` 复用嵌入式迁移文件，**严禁在 `.go` 代码中复制建表或建索引 DDL**。
  - 全部业务查询统一维护在 `internal/**/internal/store/{sqlite,postgres}/queries.sql`（双库 1:1 对称），经 `mise run generate:sql` 由 `sqlc` 生成纯 `database/sql` 代码，**严禁手工编辑**，且严禁在 `infra/db` 根包或任何 `internal/store/*` 中直接导入第三方数据库驱动。
  - 引擎级控制面原语（`PRAGMA`、`LISTEN`/`NOTIFY`、`schema_migrations`）仅允许收口在 `internal/infra/db/**`。
  - 除 `internal/infra/db/**` 与 `sqlc` 生成包外，所有生产 `.go` 文件**严禁直接调用 `ExecContext` / `QueryContext` / `QueryRowContext` / `QueryRow` 或嵌入 SQL DDL/DML 字面量**，由 `scripts/archcheck` AST 门禁强制拦截。
- **消费方窄接口**：仅在消费方包内为多实现（如本地 No-Op 与服务端真实实现）或跨边界测试替身定义最小接口，不为单一实现预先抽空壳接口。

## 编码规范

### Go

- **标准库优先与格式化**：HTTP 路由与数据库访问统一基于标准库 `net/http` + `database/sql`（不引入 Gin / GORM）；代码格式以 `gofmt` 为准，导入按标准库 / 第三方库 / 本项目（`github.com/lucasdevco/tokenhub`）分组。
- **错误处理**：使用哨兵错误或类型化错误配合 `%w` 保留错误链，调用方通过 `errors.Is` / `errors.As` 判定语义，不依赖错误文本字符串分支。
- **构造与无副作用初始化**：核心组件通过 `NewXxx` 构造并在构造期完成必填依赖校验、默认值归一化与集合防御性拷贝；构造函数本身不隐式启动后台 goroutine 或发起网络探测。
- **并发、事务与关闭**：
  - 等待上游 LLM 流式响应期间**严禁持有任何数据库事务**（必须遵循“短事务冻结 → 释放连接跑流 → 独立超时上下文短事务结算/释放”）；
  - 流收尾结算、释放与抓包落盘统一使用 `context.WithoutCancel(ctx)` 配合有限超时，避免客户端断连中断本地账本与日志收口；
  - SQLite 连接保持 `SetMaxOpenConns(1)`、`WAL` 与 `busy_timeout`。
- **安全、计费与隐私边界**：
  - 金额计算统一走定点最小计量单位与集中饱和转换，严禁在业务代码中对金额做裸 `float64` 乘除取整；所有计费乘数入参必须在入口层校验上界；
  - 抓包与审计日志默认执行集中敏感字段脱敏，严禁落盘明文密码、完整 API Key、Session Token 或私钥；
  - 桌面端打开本地目录等受保护接口仅接受固定枚举白名单，严禁接收客户端传入的任意文件系统路径。

### 前端（`web/`）与国际化（`internal/infra/i18n/`）

- 前端文件组织、双产物构建与 Oxfmt 格式化遵循 [`web/AGENTS.md`](web/AGENTS.md)。
- 新增或修改界面文案遵循 [`internal/infra/i18n/README.md`](internal/infra/i18n/README.md)，同步更新 `internal/infra/i18n/locales/` 全部语言词典并通过 `pnpm --dir web i18n:check`。

## 代码组织

以**高内聚文件**组织 Go 包，按领域概念与状态所有权聚合，不按行数上限、单个 PR、单个特性或小 helper 机械切碎：

- **主类型与生命周期聚合**：将核心 `struct`、构造器、导出与私有方法及专属局部辅助类型放在同一文件中，按自上而下的阅读流排布。文件长度本身不是拆分理由。
- **杜绝碎片文件**：禁止为单个 `interface`、少量错误定义或单处调用的辅助函数单开文件；禁止将同一核心 `struct` 的方法无边界地散落到多个零散文件。
- **仅在清晰子系统边界拆分**：平台 build tag（如 `*_darwin.go` / `*_other.go`），或拥有独立数据结构、状态机与算法边界的内聚子模块。

## 测试规范

- **按契约与行为主题聚合**：优先在已有测试文件与 table-driven 用例表中扩展场景，**禁止为每个小改动或单个 bugfix 机械新建 `*_test.go`**；前端测试遵循 [`web/AGENTS.md`](web/AGENTS.md) 同目录同名 `.test.ts` / `.test.tsx` 约定。
- **聚焦可观察契约与真实故障窗口**：重点覆盖协议转换与流式分片、非 `2xx` 零下游污染重试、首包后断流部分结算、计价边界防溢出、死实例心跳超时回收、同事务审计回滚一致性以及 SQLite + PostgreSQL 双库并发竞态。
- **测试凭据脱敏红线**：所有单测、黄金样本与集成夹具严禁包含真实 API Key、账号凭据或敏感隐私原文，一律使用合成测试值。

## 常用命令与提交前门禁

```bash
# SQL 代码生成并校验无未提交差异
mise run generate:sql

# Go 静态检查、全包竞态测试、双二进制编译与架构隔离门禁
go vet ./...
go test -race ./...
go build ./cmd/tokenhub ./cmd/tokenhub-server
go run ./scripts/archcheck
(cd desktop && go test ./...)

# 前端格式、i18n、单测与双产物构建
pnpm --dir web fmt:check
pnpm --dir web test
pnpm --dir web build
```

## 提交约定

- 分支与提交职责单一，不保留无用历史兼容垫片；Git Commit Message 统一使用清晰的中文描述（如 `feat: 落地双资金源预冻结与实例心跳回收`、`docs: 按新架构精简并重写根目录文档`）。
- 提交前必须确保上述受影响模块门禁与 `go run ./scripts/archcheck` 全部通过。
