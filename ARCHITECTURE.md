# TokenHub 架构设计

模块化单体 · 显式依赖注入 · 流式优先编排 · 本地观测与服务端网关双二进制 · 全链路可观测与可审计

本文定义 TokenHub 的全局架构边界、跨模块契约与安全不变量。日常开发环境搭建、编码风格与提交门禁见 [`CONTRIBUTING.md`](CONTRIBUTING.md)；编译期依赖方向与 AST 红线由 [`scripts/archcheck/main.go`](scripts/archcheck/main.go) 自动强制执行。

---

## 1. 产品双形态与明确不做

### 双二进制编译期隔离

同一代码库通过编译期依赖隔离交付两种独立形态：

| 形态 | 入口 | 存储与依赖边界 | 核心能力 |
| --- | --- | --- | --- |
| **本地观测版** | `cmd/tokenhub` · `desktop/`（macOS 菜单栏） | `config.toml` + 本地抓包独立 SQLite 索引 + 报文文件；**零引入** `pgx`、`billing`、`auth`、`audit`、`obslog`、`worker`、`admin`、`web/serverdist` | 常驻检视与设置端口（默认 `:5602`）+ 可动态启停/热切服务商的代理端口（默认 `:5601`）、请求与多 Attempt 抓包、SSE 流式解码、TTFT/TPS 与 Token 统计 |
| **服务端网关版** | `cmd/tokenhub-server` | PostgreSQL（生产多实例推荐）或 SQLite（轻量单机）；**零引入** `bootstrap/local`、`transport/inspector`、`web/localdist` | 4 大协议原生透传与 4×4 跨协议流式互转、分组/权重/多 Key/熔断智能路由、订阅+钱包双资金源定点账本、实例心跳崩溃恢复、内存/Core DB 限流、认证/RBAC、同事务不可变审计、结构化日志归档、Prometheus/OTel 观测 |

### 明确不做（Non-Goals）

- **不硬编码数十家小众厂商私有协议**：仅内建 4 大标准协议族（OpenAI Chat Completions、OpenAI Responses、Anthropic Messages、Google Gemini）及通用兼容自定义渠道。
- **不在核心热路径引入异步多模态长任务与嵌入式脚本引擎**：不内置 Image/Audio/Video 异步任务轮询或 JS 插件运行时。
- **不维护多方言数据库与外部缓存组件**：仅支持 SQLite + PostgreSQL（不兼容 MySQL / ClickHouse）；限流与多节点通知直接使用进程内内存或 Core DB（`rate_limit_buckets` + PostgreSQL `LISTEN/NOTIFY`），不引入 Redis。
- **不使用重型 Web / ORM 框架**：统一采用标准库 `net/http` + `database/sql` + `sqlc`，不在生产业务代码中手写裸 SQL。

---

## 2. 需求路由表、包拓扑与依赖方向

### 需求归属路由表

每条业务规则只有一个权威归属包；纯读取查询可由 `transport/*` 直接调用领域包的只读方法，凡涉及跨模块协调、同事务审计、提交后快照广播或状态恢复的写流程统一归口 `internal/usecase/*`。

| 改动场景 | 权威模块 | 关键契约 |
| --- | --- | --- |
| 数据面协议接入、请求体限流与鉴权拦截 | `internal/transport/gateway` | 限制最大请求体；通过消费方窄接口接入鉴权与限流 |
| 本地抓包浏览与本地代理动态启停/热切 API | `internal/transport/inspector` | 零服务端多租户依赖；代理停止期间仍可查阅历史抓包 |
| 服务端管理后台、认证与商业化 HTTP API | `internal/transport/admin` | 强制服务端 Session + RBAC；Handler 内零 `db.Tx`，写操作必走 `adminops` / `commerce` |
| 4 大协议解析、保守 Token 预估与 4×4 流式互转 | `internal/protocol` | 零内部依赖；乘数入参上界校验；SSE 逐帧状态机转换与 Usage 归一化不整包缓冲 |
| 上游 HTTP/SSE 传输客户端 | `internal/provider` | 仅上游返回 `2xx` 才允许向 `StreamSink` 写头与流事件 |
| 数据面流式编排、预检、首包保护与重试 | `internal/usecase/relay` | 无可用渠道零写库返回 `503`；首包写出后禁止换渠；按 `attempt` 留痕 |
| 渠道池、多 Key 轮换、模型映射、亲和性与熔断 | `internal/routing` | `atomic.Pointer` 无锁快照读取；熔断与亲和性按租户隔离 |
| 版本化定价、定点金额计算与双资金源账本 | `internal/billing` | `*big.Rat` + nano-USD 定点饱和转换（零浮点金额运算）；防负扣费、防双花双退 |
| 管理面写操作编排 | `internal/usecase/adminops` | 业务变更与 `audit.RecordTx` 同事务提交；严格在事务提交后广播刷新快照 |
| 充值订单、支付回调与订阅周期重置 | `internal/usecase/commerce` | `(payment_provider, external_order_id)` 幂等入账；同事务写账本、审计与 Outbox |
| API Token、Session/JWT、OAuth/PKCE、Passkey、RBAC | `internal/auth` | Token 仅存不可逆哈希；单次有效 Challenge 防重放；高敏操作要求近期重认证 |
| 操作与安全审计日志 | `internal/audit` | Append-Only 禁改删；集中递归脱敏器拦截所有密钥/令牌/哈希字段 |
| 本地原始抓包、流式解码与保留期清理 | `internal/capture` | `1 Request + N Attempt` 落盘；默认脱敏认证头；与 Core DB 物理隔离 |
| 服务端结构化请求日志与冷数据归档 | `internal/obslog` | 元数据与报文载荷分表存储；支持批量归档至对象存储并裁剪数据库大字段 |
| 实例心跳、死实例冻结回收、健康探测与快照同步 | `internal/worker` | 仅接管死实例或超全局硬限的悬空记录，不误杀存活节点的长思考流 |
| 数据库事务底座、事件总线、日志与低基数指标 | `internal/infra/{db,cache,logging,telemetry,i18n,buildinfo}` | 仅承载零业务语义的技术原语；`infra/db` 根包零第三方驱动导入；`infra/i18n` 零内部依赖 |

### 目录与编译期依赖方向

```text
tokenhub/
├── cmd/{tokenhub,tokenhub-server}    # 本地观测 CLI 入口 / 服务端多租户网关入口
├── desktop/                          # 独立 Go 模块：macOS 菜单栏原生壳（仅依赖 bootstrap/local）
├── internal/
│   ├── bootstrap/{local,server}      # 双二进制显式依赖注入与生命周期装配
│   ├── transport/{gateway,inspector,admin}
│   ├── usecase/{relay,adminops,commerce}
│   ├── protocol/                     # 零内部依赖协议与流式互转引擎
│   ├── provider/                     # 上游 HTTP/SSE 客户端
│   ├── routing/                      # 智能路由与健康熔断（含私有 internal/store/{sqlite,postgres}）
│   ├── billing/                      # 定点计价与双资金源账本（仅 server；含私有 store）
│   ├── auth/                         # 认证与 RBAC（仅 server；含私有 store）
│   ├── audit/                        # Append-Only 审计与集中脱敏（仅 server；含私有 store）
│   ├── capture/                      # 本地抓包记录、流式解码与独立 SQLite 索引（含私有 store/sqlite）
│   ├── obslog/                       # 服务端请求观测分表与对象存储归档（仅 server；含私有 store）
│   ├── worker/                       # 后台恢复、探测、归档与快照同步（仅 server）
│   └── infra/{db,cache,i18n,logging,telemetry,buildinfo}
├── scripts/archcheck/                # 纯 Go 编译期依赖、AST 红线与双库 Schema 对称守护
└── web/{localdist,serverdist}        # 单一前端工程，按 __TOKENHUB_EDITION__ 构建两套隔离嵌入产物
```

```mermaid
flowchart TD
    CL["cmd/tokenhub & desktop"] --> BL["bootstrap/local"]
    CS["cmd/tokenhub-server"] --> BS["bootstrap/server"]

    BL --> DBSQL["infra/db/sqlite"]
    BL --> WLOC["web/localdist"]
    BL --> GW["transport/gateway"]
    BL --> INSP["transport/inspector"]
    BL --> RELAY["usecase/relay"]
    BL --> ROUT["internal/routing"]
    BL --> CAP["internal/capture"]
    BL --> PROV["internal/provider"]

    BS --> DBPG["infra/db/postgres"]
    BS --> DBSQL
    BS --> WSRV["web/serverdist"]
    BS --> GW
    BS --> ADM["transport/admin"]
    BS --> WK["internal/worker"]
    BS --> RELAY
    BS --> ADMOPS["usecase/adminops"]
    BS --> COMM["usecase/commerce"]
    BS --> BILL["internal/billing"]
    BS --> AUTH["internal/auth"]
    BS --> AUDIT["internal/audit"]
    BS --> OBS["internal/obslog"]
    BS --> PROV

    GW --> RELAY
    GW --> PROTO["internal/protocol"]
    INSP --> CAP

    ADM --> ADMOPS
    ADM --> COMM
    ADM --> AUTH
    ADM --> AUDIT
    ADM --> BILL
    ADM --> ROUT
    ADM --> OBS

    RELAY --> PROTO
    RELAY --> ROUT
    RELAY --> CAP
    ADMOPS --> ROUT
    ADMOPS --> BILL
    ADMOPS --> AUTH
    ADMOPS --> AUDIT
    COMM --> BILL
    COMM --> AUDIT
    PROV --> PROTO
```

关键分层边界：
- **窄接口解耦双形态**：`transport/gateway` 与 `usecase/relay` 只依赖自身定义的消费方窄接口（`Authenticator`、`RateLimiter`、`Biller`、`StreamRunner`）；`bootstrap/local` 注入本地轻量实现，`bootstrap/server` 注入多租户认证、DB 限流与真实账本。
- **对等领域包互不耦合**：`auth`、`audit`、`billing`、`obslog`、`routing` 互不直接导入，跨领域事务与审计编排统一在 `usecase/{adminops,commerce}` 或 `bootstrap/server` 适配层完成。
- **物理表私有化**：Core DB DDL 唯一真相源为 `internal/infra/db/migrations/{sqlite,postgres}`；各领域查询代码由 `sqlc` 生成在私有 `internal/<domain>/internal/store/{sqlite,postgres}` 内，编译期封死跨包直写账本或篡改审计表。

---

## 3. 数据面流式编排契约

数据面 `usecase/relay` 按“**内存预检 → 短事务预冻结 → 按 Attempt 抓包选渠重试 → 独立上下文结算/释放**”单一路径执行，并根据入口协议与渠道协议自动切换：
- **原生透传路径（Fast Path）**：协议一致时直接流式透传字节至 `StreamSink`，旁路增量提取 `Usage` 与 TTFT/TPS，保持最低首字延迟与零失真。
- **跨协议转换路径（Translate Path）**：协议不一致时由 `internal/protocol` 执行请求转换、SSE 逐帧状态机互转与 Usage 口径归一化，全程流式写出，绝不整包缓冲响应体。

五条流式硬约束：
1. **预检零写库与 `O(1)` 预估**：请求体经 `http.MaxBytesReader` 限长并校验 `max_tokens` / `n` 等乘数上界；先读无锁路由快照确认模型可达（无可用渠道直接返回 `503`，零 DB 写），再用 `O(1)` 字节/字符上界估算输入 Token 执行短事务预冻结，**等待上游流期间绝不持有任何数据库事务**。
2. **非 `2xx` 严禁触碰 `StreamSink`**：上游连接失败或返回 `4xx/5xx` 时，`provider` 不得调用 `sink.WriteHeader` / `WriteEvent`，必须通过 `ExecutionReport` 返回状态码与有界错误体，由 `relay` 记录失败 Attempt 并在 `sink.BytesWritten() == 0` 时安全换渠或轮换 Key 重试。
3. **首包锁定**：一旦 `sink.BytesWritten() > 0`（响应头或首帧已下发客户端），严禁任何自动换渠重试，防止流拼接错乱。
4. **首包后断流按实结算**：首包前全部尝试失败则幂等 `Release` 全额退还冻结；首包后上游中断或客户端主动取消 `ctx`，立即终止上游并按流式旁路已观测用量 `Settle`（打标 `partial_stream`），防止断连逃费。
5. **独立收尾上下文**：流结束后的账本结算、释放与日志落盘统一使用 `context.WithoutCancel(ctx)` 配合显式超时，避免客户端断开连接连带取消本地收尾写库。

---

## 4. 定点双资金源账本与崩溃恢复状态机

### 计价与资金安全防线（`internal/billing`）

- **版本化定价快照**：`Reserve` 时锁定当前生效的 `pricing_version` 与模型阶梯/缓存（`cache_read`、`cache_write_5m`、`cache_write_1h`，命中部分从总输入中扣除只计一次）/工具费率快照，`Settle` 严格按冻结快照计费，不受运行期调价影响。
- **精确有理数与定点饱和转换**：金额统一以 `1 USD = 1,000,000,000` nano-USD 定点整数存储，计算全程使用 `*big.Rat` 并经唯一集中函数向上取整与饱和截断；**严禁浮点金额算术**，确保任何极端输入绝不产生负扣费或整数溢出回绕。
- **订阅优先 + 钱包协同双资金源**：单笔请求优先冻结并扣减有效订阅周期可用额度，不足部分由钱包余额补齐；`billing_ledger_entries` 以 `UNIQUE(request_id, entry_type)` 保证幂等，冻结状态通过条件更新（`reserved/settling -> settled` 与 `reserved -> released` 互斥）杜绝同一请求既退款又扣款。

### 实例心跳保护长流与崩溃恢复（`internal/worker`）

为避免深度推理长流（数分钟 Thinking 流）被固定短租约误杀，同时保证网关崩溃后仅凭共享 Core DB 即可自愈：

```mermaid
flowchart TD
    A["已冻结 reserved（记录 owner_instance_id 与 hard_deadline_at）"] --> B{"流执行与收尾"}
    B -->|"首包前失败且零字节写出"| C["条件更新为 released 并退还冻结额度"]
    B -->|"流完成或首包后断流"| D["短事务幂等扣款并置为 settled"]
    D -->|"账本写库暂败"| E["行内保存 <200B usage_snapshot 并置为 settling"]
    E -->|"Worker 退避重试"| D
    B -->|"实例心跳超 30s 未续跳 或 超全局 hard_deadline_at"| F["Worker 接管悬空记录"]
    F -->|"已有 usage_snapshot"| D
    F -->|"无 usage_snapshot（流中途进程被 SIGKILL）"| G["释放为 expired_released 并记录指标/审计"]
```

- **存活心跳防误杀**：每个运行中的 `tokenhub-server` 每 10s 更新 `instance_heartbeats`；只要所属节点心跳存活且未超全局硬上限 `hard_deadline_at`，恢复 Worker 绝不触碰在途 `reserved` 记录。
- **优雅停机摘流（Graceful Drain）**：收到 `SIGTERM` 时立即将 `/readyz` 置为 `503` 摘除负载均衡流量，同时在停机宽限期内**继续维持实例心跳**等待在途流自然收尾；超宽限期退出后，遗留记录由存活节点在心跳过期后接管。

---

## 5. 双引擎存储分离、无锁快照与审计可观测红线

### 存储分离与 SQLite / PostgreSQL 差异约定

- **大报文不进交易主表**：Core DB 强一致承载账户、渠道、价格版本、钱包/订阅、冻结（仅含 `<200B` `usage_snapshot`）、账本流水、审计与限流桶；高频原始报文在本地版由独立 `capture` SQLite + 文件目录承载，在服务端由 `obslog` 元数据/载荷分表承载并支持定期归档至对象存储后裁剪数据库载荷。
- **双引擎对称与并发模型**：`migrations/sqlite` 与 `migrations/postgres` 严格保持 1:1 表、列与索引对称。PostgreSQL 采用连接池并发读写与行锁，支持多实例水平扩展；SQLite 固定 `SetMaxOpenConns(1)` + `WAL` + `busy_timeout` 串行写以避免 `SQLITE_BUSY`，并在启动校验中禁止 `multi_node` 配置。

### 无锁快照同步与管理写编排

- **热路径无锁读取**：`routing`、`billing`、`auth`（RBAC）均通过 `atomic.Pointer` 持有不可变内存快照，单次请求内读取同一快照引用，零锁竞争、零配置撕裂。
- **同事务审计 + 提交后广播**：`usecase/adminops` 与 `usecase/commerce` 中的所有管理变更与支付回调均在同一个 `db.Tx` 内完成业务写入与 `audit.RecordTx`（业务失败回滚时审计同步回滚），**严格在事务提交成功后**才触发进程内 `EventBus` 与多节点 PostgreSQL `LISTEN/NOTIFY`（配合 60s 低频轮询兜底）刷新快照。

### 安全、审计与可观测边界

- **四条审计红线（`internal/audit`）**：① 高危管理与资金变更必须同事务写 `audit_logs`；② 严格 Append-Only（禁止提供任何修改或删除单条审计日志的 API 或 SQL）；③ 登录失败、重认证与 RBAC `403` 越权必录（高频探测按时间窗限流采样防刷爆存储）；④ `before_summary` / `after_summary` 统一经集中递归脱敏器抹除密码、私钥、完整 API Key、Session/JWT、签名与哈希值。
- **低基数指标与全链路关联（`internal/infra/telemetry`）**：Prometheus `/metrics` 严格限定 `protocol`、`model`（有界集合）、`status_class`、`outcome` 等低基数标签，严禁放入 `tenant_id`、`user_id`、`request_id`、`token_id`；入口统一解析/生成 W3C `traceparent` 与 `request_id`，贯通结构化日志、账本流水、请求观测与操作审计。
