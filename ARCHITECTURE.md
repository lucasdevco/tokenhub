# TokenHub 架构设计文档

模块化单体 · 显式依赖注入 · 流式优先编排 · 本地观测与服务端网关双二进制 · 全链路可观测与可审计

> **设计目标**　新人能从一个入口读懂完整推理流程；修改一条计价或路由规则时只需改动单一模块；排查任何一次异常扣费、慢响应或后台变更时，能一站式串联账本流水、抓包证据与操作审计日志。

本文定义 TokenHub 的全新目标架构（**不背负旧版配置文件、旧数据库 Schema 或旧内部包兼容包袱**）。架构采用模块化单体、显式依赖注入与幂等账本恢复设计，使用 Go 标准库 `net/http` + `database/sql` + `sqlc` 与高内聚文件组织风格，同时覆盖本地深度可观测与自托管商业化多租户网关的核心能力。

---

## 0. 产品定位与边界（做什么 & 明确不做）

### 核心定位

TokenHub 以**同一代码库、两个独立二进制（外加独立 `desktop/` 模块）**支撑两种产品形态，靠编译期依赖隔离保证桌面端轻量、服务端完备：

- **本地观测版（`cmd/tokenhub` + `desktop/`）**：单文件 SQLite 开箱即用，完整保留双端口独立生命周期（管理与抓包日志端口常驻，代理转发端口支持从 CLI / macOS 菜单栏动态启停与热切服务商）、实时抓包、流式事件解码、TTFT/TPS 耗时与 Token 明细审计；**编译期零引入** PostgreSQL 驱动（`pgx`）、Redis、OAuth/Passkey、支付 SDK 或多租户账本/审计代码。
- **服务端网关版（`cmd/tokenhub-server`）**：面向个人自托管、小团队与商业化部署的多租户网关，推荐 PostgreSQL（单机小团队亦支持 SQLite）+ 可选 Redis，完整启用多协议互转、智能路由、钱包与订阅双资金源账本、RPM/TPM 限流、OAuth/Passkey/RBAC、充值支付、同事务操作审计日志、Prometheus/OpenTelemetry 可观测与后台恢复 Worker。

### 明确做减法（Explicit Non-Goals）

| 不做项 | 原因与替代边界 |
| --- | --- |
| 硬编码 40+ 小众厂商渠道 | 仅内建 4 大主流标准协议族（OpenAI Chat/Completions、OpenAI Responses、Anthropic Messages、Google Gemini）+ 通用 OpenAI 兼容自定义渠道 |
| 多模态异步长任务与 JS 插件运行时 | 不在核心热路径引入 Image/Audio/Video/Midjourney/Suno/Embeddings/Rerank 及嵌入式 JS 引擎；未来如有需要作为独立扩展模块接入 |
| MySQL / ClickHouse 兼容 | 仅维护 SQLite + PostgreSQL 双引擎，避免多方言迁移与锁语义泥潭 |
| Gin / GORM 框架 | 使用 Go 标准库 `net/http` + `database/sql` + `sqlc`，杜绝框架上下文穿透业务层与 ORM 隐式行为 |
| 旧版历史兼容包袱 | **不做**旧版 `config.yaml` 服务商配置、旧版 `tokenhub.db` 表结构或旧 HTTP 接口的向后兼容迁移；本地版与服务端统一由各自 Core DB 管理渠道配置 |

---

## 1. 先判断改动属于哪里

接到需求时，先确定哪条业务规则会变。一次需求可能跨越多个模块，但每条规则只能有一个权威归属。

| 需求 | 首先打开 | 需要验证的行为 |
| --- | --- | --- |
| 新增一种 HTTP 协议接入格式 | `internal/transport/gateway` | 请求体大小限制、鉴权/限流拦截与协议错误体映射正确 |
| 调整抓包日志查询或本地代理启停/切换 API | `internal/transport/inspector` | 零多租户依赖；代理停止期间仍可正常浏览历史抓包 |
| 新增或修正跨协议流式转换 | `internal/protocol` | 请求、SSE 逐帧响应与 Usage 归一化无信息丢失 |
| 新增缓存命中/写入、阶梯或工具计价 | `internal/billing` | 冻结锁版本、命中只计一次、无溢出或负扣费 |
| 调整渠道权重、模型映射、多 Key 或熔断 | `internal/routing` | 只读快照原子切换；熔断与亲和性不跨租户串扰 |
| 调整路由预检、首包保护、重试或失败结算 | `internal/usecase/relay` | 无可用渠道不写库；首包下发后禁换渠；按 `attempt` 留痕 |
| 新增订阅套餐、充值或支付渠道回调 | `internal/usecase/commerce` | 支付回调幂等入账；订阅周期重置不重加不漏置 |
| 新增改价、调账、改渠道/Key/RBAC 等管理写操作 | `internal/usecase/adminops` | 业务变更与 `audit_logs` 同事务提交；提交后才广播刷新快照 |
| 新增 OAuth/OIDC、Passkey 或权限点 | `internal/auth` | 服务端强制鉴权与防重放；认证事件落审计 |
| 新增操作审计事件模型或敏感字段脱敏规则 | `internal/audit` | 集中脱敏零凭据泄漏；Append-Only 不可改删 |
| 调整抓包脱敏、按 `attempt` 落盘或保留期清理 | `internal/capture` | 默认脱敏密钥头；大报文落盘与 Core DB 物理隔离 |
| 新增 Prometheus 指标或 OTel Trace 字段 | `internal/infra/telemetry` | 指标低基数；`request_id`/`trace_id` 全链路贯通 |
| 崩溃冻结回收、待结算重试或心跳巡检 | `internal/worker` | 仅回收死实例或超硬限记录；绝不误杀长推理活跃流 |

纯读取查询可由 `transport/inspector` 或 `transport/admin` 直接调用各领域包的只读查询方法，不为无副作用读请求套空壳 UseCase；凡涉及**管理面写操作、跨模块协调、同事务审计、提交后快照广播或失败恢复**的写流程，一律归口到 `internal/usecase/*`（`relay`、`adminops`、`commerce`），禁止在 HTTP Handler 中直接开启数据库事务。

---

## 2. 包结构、双二进制装配与依赖方向

### 目录职责

```text
tokenhub/
├── cmd/
│   ├── tokenhub/                 # 本地观测 CLI 二进制（只导入 bootstrap/local）
│   └── tokenhub-server/          # 服务端多租户网关二进制（只导入 bootstrap/server）
├── desktop/                      # 独立 Go 模块：macOS 菜单栏原生壳（只依赖 bootstrap/local）
├── internal/
│   ├── bootstrap/
│   │   ├── local/                # 本地/桌面装配（db/sqlite + capture + 轻量 relay + inspector 动态启停代理）
│   │   └── server/               # 服务端装配（db/postgres|sqlite + Redis + auth + billing + audit + worker）
│   ├── transport/
│   │   ├── gateway/              # 数据面 HTTP/SSE 接入（通过窄接口注入鉴权/限流，local/server 共用）
│   │   ├── inspector/            # 抓包查询 & 本地代理控制 API（零服务端重依赖，local/server 共用）
│   │   └── admin/                # 服务端多租户、商业化与审计查询 API（仅 server 引入）
│   ├── usecase/
│   │   ├── relay/                # 数据面流式转发编排（通过 Biller 窄接口隔离本地 No-Op 与服务端账本）
│   │   ├── adminops/             # 管理面写操作编排：业务变更 + 同事务审计 + 提交后快照广播（仅 server）
│   │   └── commerce/             # 商业化交易编排：充值订单、支付回调、订阅购买与续费（仅 server）
│   ├── protocol/                 # 4 大协议模型、保守 Token 上界估算、跨协议请求/SSE 转换与 Usage 归一化
│   ├── routing/                  # 渠道、多 Key 池、分组/权重/映射、亲和性与熔断（含私有 internal/store/{sqlite,postgres}）
│   ├── billing/                  # 计价引擎、价格快照、双资金源账本（仅 server 引入；含私有 internal/store/{sqlite,postgres}）
│   ├── auth/                     # API Token、Session/JWT、OAuth/OIDC、Passkey、RBAC（仅 server；含私有 store）
│   ├── audit/                    # 操作与安全审计日志：事件模型、脱敏器、同事务写入与检索（仅 server；含私有 store）
│   ├── provider/                 # 上游 HTTP/SSE 传输适配器（实现 relay.StreamRunner）
│   ├── capture/                  # 请求+多 Attempt 抓包、流式解码、TTFT/TPS、脱敏与独立存储（本地文件或对象存储）
│   ├── worker/                   # 后台调度：实例心跳、死实例冻结回收、订阅重置、健康探测、过期归档（仅 server）
│   └── infra/
│       ├── db/                   # 纯标准库 database/sql 事务接口与 migrations/{sqlite,postgres}（零第三方驱动导入）
│       │   ├── sqlite/           # modernc.org/sqlite 连接与初始化（local/server 按需装配）
│       │   └── postgres/         # pgx/v5/stdlib 连接池与 LISTEN/NOTIFY 通道（仅 bootstrap/server 导入）
│       ├── cache/                # 内存限流/广播默认实现；redis/ 子包仅由 bootstrap/server 导入
│       ├── i18n/                 # 零内部依赖的多语言词典与加载器
│       └── telemetry/            # log/slog 结构化日志、Prometheus 指标与 OpenTelemetry 追踪
└── web/                          # 单一前端工程，分拆两个薄 embed 子包避免桌面端打入商业化前端
    ├── localdist/                # //go:embed 本地观测与服务商切换构建产物（供 bootstrap/local 使用）
    └── serverdist/               # //go:embed 完整管理台+观测+审计构建产物（供 bootstrap/server 使用）
```

### 编译期依赖方向

下图箭头表示 Go 源码真实的 **package import 方向**（省略各包对 `infra/telemetry`、`infra/i18n` 的基础引用）。注意本地链路（左侧）与服务端专属包之间**没有任何编译期连通路径**：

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
    BS --> INSP
    BS --> ADM["transport/admin"]
    BS --> WK["internal/worker"]
    BS --> RELAY
    BS --> ADMOPS["usecase/adminops"]
    BS --> COMM["usecase/commerce"]
    BS --> BILL["internal/billing"]
    BS --> AUTH["internal/auth"]
    BS --> AUDIT["internal/audit"]
    BS --> PROV

    GW --> RELAY
    GW --> PROTO["internal/protocol"]
    INSP --> CAP
    INSP --> ROUT

    ADM --> ADMOPS
    ADM --> COMM
    ADM --> AUTH
    ADM --> AUDIT
    ADM --> BILL
    ADM --> ROUT

    WK --> RELAY
    WK --> COMM
    WK --> BILL
    WK --> ROUT
    WK --> CAP
    WK --> AUDIT

    RELAY --> PROTO
    RELAY --> ROUT
    RELAY --> CAP
    ADMOPS --> ROUT
    ADMOPS --> BILL
    ADMOPS --> AUTH
    ADMOPS --> AUDIT
    COMM --> BILL
    COMM --> AUDIT
    AUTH --> AUDIT
    PROV --> PROTO

    DBSQL --> DB["infra/db"]
    DBPG --> DB
    ROUT --> DB
    BILL --> DB
    AUTH --> DB
    AUDIT --> DB
    ADMOPS --> DB
    COMM --> DB
```

关键装配与编译期隔离说明：
- **为什么 `cmd/tokenhub` 与 `desktop` 绝不会链入 `auth`、`billing`、`pgx` 或 Redis**：
  1. `transport/gateway` 定义消费方窄接口 `Authenticator` 与 `RateLimiter`，自身**不导入** `internal/auth` 或 Redis；`bootstrap/local` 注入本地 `client_key` 校验器，`bootstrap/server` 注入 `internal/auth` 实现。
  2. `usecase/relay` 定义消费方窄接口 `Biller` 与 `StreamRunner`，自身**不导入** `internal/billing` 或 `internal/provider`；`bootstrap/local` 注入零写库的参考费用估算器，`bootstrap/server` 注入真实 `*billing.Service`。
  3. `internal/infra/db` 及各域私有 `internal/<domain>/internal/store/{sqlite,postgres}` 全部基于标准库 `database/sql` 生成（`sqlc` 配置 `sql_package: "database/sql"`），**不直接导入任何第三方数据库驱动**；只有 `infra/db/postgres` 导入 `pgx`，而它仅被 `bootstrap/server` 引用。
- **保留本地版“双端口独立启停”契约**：在 `bootstrap/local` 中，`transport/inspector`（默认 `127.0.0.1:5602`）常驻服务，而 `transport/gateway`（默认 `127.0.0.1:5601`）由运行时控制器独立管理 Listener 的启动、停止与端口热重绑；代理停止或配置有误时，用户仍可在 `:5602` 查阅历史抓包并修正配置。
- **管理面只读直调、写必走编排**：`transport/admin` 对 `billing`、`routing`、`audit`、`auth` 的直接依赖**仅限只读查询与鉴权中间件**；所有写操作统一走 `usecase/adminops` 或 `usecase/commerce`。

### 边界约定与文件组织

- **双二进制彻底隔离**：`cmd/tokenhub`、`desktop/`、`internal/bootstrap/local`、`internal/transport/inspector`、`web/localdist` 严禁依赖任何服务端专属包（`bootstrap/server`、`transport/admin`、`usecase/adminops`、`usecase/commerce`、`billing`、`auth`、`audit`、`infra/db/postgres`、`infra/cache/redis`、`web/serverdist`、支付 SDK）。
- **接入层禁开事务**：`transport/*` 互不导入，且严禁在 Handler 中直接持有 `db.Tx` 或触发快照广播。
- **唯一 Schema 真相源与物理表隔离**：Core DB 的 DDL 统一维护在 `internal/infra/db/migrations/{sqlite,postgres}`；各业务域的 `queries.sql` 与 `sqlc` 生成代码私有化存放在 `internal/<domain>/internal/store/{sqlite,postgres}`，由 Go 编译器物理阻止跨包直写账本或篡改审计表。
- **`infra/` 只放零业务语义的技术原语**：`internal/infra/` 仅承载数据库连接/事务底座（`db`）、基础缓存与广播（`cache`）、观测原语（`telemetry`）与多语言加载器（`i18n`）；**严禁**将业务表 SQL 仓储、上游 LLM 适配器或支付网关 SDK 塞入 `infra/`，更严禁退化为 `common/` 杂物间。延续 `CONTRIBUTING.md` 的高内聚文件组织原则，按概念与所有权聚合核心 `struct` 与方法，不机械拆碎文件。

### 双二进制装配差异

| 维度 | 本地观测版（`cmd/tokenhub` + `desktop/`） | 服务端网关版（`cmd/tokenhub-server`） |
| --- | --- | --- |
| 装配与监听模型 | `bootstrap/local`：常驻 `inspector` 端口 + 可动态启停 `gateway` 端口 | `bootstrap/server`：数据面与管理面可同端口分路由或分端口绑定，带 `/healthz` `/readyz` |
| 核心库与驱动 | 仅 `infra/db/sqlite`（单文件开箱即用） | `infra/db/postgres`（推荐）或 `infra/db/sqlite`（单机小团队） |
| 认证与授权 | 本地单租户，可选 `client_key` | 多租户、API Token、Session/JWT、OAuth/Passkey、RBAC |
| 计费策略 | 本地 `Biller`（仅统计 Token 与参考费用，零账本写事务） | `internal/billing`（预冻结、订阅+钱包双资金源、不可变账本） |
| 限流与同步 | 进程内内存限流与本地配置热切 | 内存或可选 Redis 分布式限流与多节点配置广播 |
| 可观测与审计 | 全量本地抓包（`capture`）+ 终端可读日志 | 抓包（单机本地 / 多机共享对象存储，按策略脱敏）+ `audit` 操作审计 + Prometheus + OTel + `slog` JSON |
| 嵌入前端 | `web/localdist`（抓包调试 + 服务商切换） | `web/serverdist`（抓包调试 + 多租户/账本/审计管理台） |

---

## 3. 核心数据面：流式优先的单一编排入口

AI 网关 80%+ 流量为 SSE 流式响应，且常伴随原生透传与跨协议互转，核心编排以**流式优先**建模。

### 消费方接口与双执行路径

```go
// internal/usecase/relay/ports.go
type StreamSink interface {
    WriteHeader(status int, headers map[string]string) error
    WriteEvent(ctx context.Context, chunk []byte) error
    Flush() error
    BytesWritten() int64
}

// StreamRunner 必须遵守：仅当上游返回可转发的 2xx 响应头时才允许调用 sink.WriteHeader / WriteEvent；
// 连接失败或上游返回非 2xx（如 429/502/400）时严禁触碰 sink，须将上游状态码与有界错误体装入 ExecutionReport 返回，
// 以便编排层在 sink.BytesWritten() == 0 时记录本次失败 Attempt 并安全切换渠道重试。
type StreamRunner interface {
    ExecuteStream(ctx context.Context, attempt protocol.Attempt, sink StreamSink) (protocol.ExecutionReport, error)
}

type Biller interface {
    Reserve(ctx context.Context, req ReserveInput) (Reservation, error)
    Settle(ctx context.Context, res Reservation, usage protocol.Usage, flags SettleFlags) error
    Release(ctx context.Context, res Reservation, reason string) error
}
```

每次上游尝试根据入口协议与目标渠道协议自动选择两条路径之一：

1. **原生透传路径（Fast Path）**：入口协议 == 上游协议且无需结构改写时，直接流式透传上游字节到 `StreamSink`，旁路增量解析 SSE 事件用于提取 `Usage`、TTFT/TPS 与 `capture` 记录——保留原 TokenHub 零失真、最低首字延迟（TTFT）优势。
2. **跨协议转换路径（Translate Path）**：入口协议 ≠ 上游协议（如 Anthropic Messages 入口路由至 OpenAI Responses / Gemini 上游）时，由 `internal/protocol` 完成请求转换、SSE 逐帧状态机转换与 Usage 口径归一化，同样流式写入 `StreamSink`，绝不整包缓冲响应体。

### 单一编排入口（先路由预检，后冻结，按 Attempt 抓包）

```go
// internal/usecase/relay/execute.go
func (u *UseCase) Execute(ctx context.Context, in Input, sink StreamSink) error {
    // 1. 纯内存前置校验：乘数上界检查 + 路由只读快照预检（模型不可达或全熔断时零 DB 写直接失败，并锁定最大候选分组倍率）
    plan, err := u.precheck(ctx, in)
    if err != nil {
        return err
    }

    // 2. O(1) 字节/字符保守上界估算输入 Token + 短事务预冻结（local 模式为 No-Op Biller）
    res, err := u.biller.Reserve(ctx, plan.ReserveInput())
    if err != nil {
        return err
    }

    // 3. 开启请求级抓包会话（1 Request + N Attempt 子记录，与 Core DB 物理隔离）
    reqTap := u.capture.StartRequest(ctx, res.RequestID, in)
    var lastErr error
    var lastReport protocol.ExecutionReport

    // 4. 按计划选渠与有限重试（仅在 sink 未写出任何响应头/字节前允许换渠或轮换 Key）
    for attemptIdx := range plan.MaxAttempts() {
        target, err := u.router.Select(ctx, plan.SelectQuery(attemptIdx))
        if err != nil {
            lastErr = err
            break
        }

        attempt := plan.BuildAttempt(res, target, attemptIdx)
        attemptTap := reqTap.StartAttempt(attempt)
        teeSink := wrapAttemptSink(sink, attemptTap)

        report, runErr := u.runner.ExecuteStream(ctx, attempt, teeSink)
        lastReport = report
        attemptTap.Finish(report, runErr)
        u.router.RecordOutcome(target, report, runErr)

        if runErr == nil {
            reqTap.Finish(report, nil)
            return u.finish(ctx, res, report)
        }
        lastErr = runErr

        // 首包已发送给客户端，严禁透明换渠重试
        if sink.BytesWritten() > 0 || !u.canRetry(runErr) {
            break
        }
    }

    reqTap.Finish(lastReport, lastErr)
    return u.resolveFailure(ctx, res, lastReport, lastErr, sink.BytesWritten() > 0)
}
```

| 步骤 | 必须兑现的契约 |
| --- | --- |
| `precheck` | 校验 `max_tokens` 等乘数上界；读内存路由快照确认模型可达并算出候选分组最大倍率，无可用渠道直接 `503`（零写库） |
| `Reserve` | 采用 `O(1)` 字节/字符保守上界估算输入 Token，在短事务内锁定 `pricing_version`、`owner_instance_id` 并完成预冻结 |
| `ExecuteStream` | 仅 `2xx` 允许写 `teeSink`；非 `2xx` 错误体经 `ExecutionReport` 返回，由 `attemptTap` 按 `attempt_id` 独立留痕 |
| `finish` | 使用独立超时上下文幂等结算实际 `Usage`；若账本写库暂败，先在冻结行持久化 `<200B` 的 `usage_snapshot` 供 Worker 恢复 |
| `resolveFailure` | 首包前无输出则幂等释放冻结；首包后断流或客户端取消则按已观测流式用量结算并打标 `partial_stream`，严禁按零退光 |

### 流式推理与估算的五条硬约束

1. **请求体有界与 `O(1)` 预估**：`transport/gateway` 通过 `http.MaxBytesReader` 强制限制最大请求体字节数；预冻结阶段统一使用字节/UTF-8 字符上界快速估算输入 Token（不阻塞跑重型分词器），结算阶段以上游真实 `Usage`（缺失时再走流后分词统计）多退少补。
2. **非 `2xx` 禁写下游 `StreamSink`**：上游返回 `429/5xx` 时若提前把状态码刷进 `StreamSink`，下游响应头即被锁定无法重试；`provider` 必须在确认 `2xx` 后再开始向 `StreamSink` 写头与流事件。
3. **首包锁定**：一旦 `sink.BytesWritten() > 0`，禁止任何自动换渠或重发，避免拼接或重复输出。
4. **客户端断连不白嫖 & 写后结算异常异步收口**：客户端取消 `ctx` 时立即取消上游并按已观测流式 Token 结算；响应流已开始后若结算写库失败，不改 HTTP 状态，转交后台 Worker 按 `reservation_id` 继续完成。
5. **独立收尾上下文**：流结束后的结算、释放与抓包收尾统一使用 `context.WithoutCancel(ctx)` 配合显式超时（如 5s），防止客户端断连连带取消本地写库。

---

## 4. 计费账本、安全不变量与双资金源

`internal/billing` 是价格、额度、冻结与账本的唯一权威模块（仅 `cmd/tokenhub-server` 引入）；账本表 `sqlc` 访问封装在私有子包 `internal/billing/internal/store/{sqlite,postgres}` 中，编译期封死绕过入口。

### 计价模型

- **版本化定价快照**：冻结时将当前生效的 `pricing_version` 与模型规则绑定到本次请求，结算必须使用冻结时的版本，不受运行期调价漂移影响。
- **自包含阶梯/表达式计价**：以真实美元/百万 Token 为基准，支持上下文长度阶梯（如 >128K / >200K 档位）、输入/输出独立单价、缓存读（`cache_read`）与缓存写（`cache_write_5m` / `cache_write_1h`）独立倍率、内置工具调用附加费（如 `web_search`）及候选分组倍率。
- **纯函数可测**：价格计算与舍入逻辑完全抽离为无 I/O 纯函数，由表驱动测试覆盖全部边界。

### 计费安全不变量（防线）

1. **绝不产生负扣费**：任何溢出、非法倍率或异常输入都不得导致算术回绕成负数（变相充值）。
2. **入口有界校验**：所有可作为计费乘数的用户入参（如 `max_tokens`、`max_completion_tokens`、`max_output_tokens`、`n`）必须在解析层做明确上界校验，超界直接返回 `400`；防备透传字段和无符号整数回绕绕过校验。
3. **集中定点计算与饱和转换**：金额计算统一使用 `decimal` / 定点最小计量单位，所有向整数账本单位的转换走 `billing` 内单一集中函数（统一舍入规则 + 饱和边界），禁止在业务代码里写裸 `int(float64(x) * ratio)`；触发饱和时记录结构化审计标记并告警。
4. **超限预扣必须拒绝**：若预估费用触及单次上限或余额不足，预冻结直接失败并返回 `402/403`，不放行上游调用。

### 双资金源统一账本（订阅 + 钱包）与实例心跳防误杀

一次请求的扣款可由**订阅套餐额度**与**钱包余额**协同覆盖（优先扣减有效订阅周期额度，不足或未订阅时扣减钱包余额）：

- **冻结（Reserve）与长流保护**：在同一短事务内创建 `billing_reservations` 记录（含 `request_id`、`pricing_version`、冻结明细、`owner_instance_id`、全局最大硬截止时间 `hard_deadline_at = now + max_stream_duration + grace`），并原子扣减对应订阅/钱包可用额度。**不采用短固定 `expires_at` 租约**，而是配合进程级 `instance_heartbeats` 表（每个存活节点每 10s 单行更新一次心跳），确保长达数分钟的深度思考流（Extended Thinking / Reasoning）在节点存活期间绝不会被恢复 Worker 误判超时释放。
- **结算（Settle）**：在同一事务内写入不可变 `billing_ledger_entries`（`UNIQUE(request_id, entry_type)` 防止重复扣款），按条件更新 `WHERE id = ? AND status IN ('reserved', 'settling')` 置为 `settled`，多退少补返还差额。
- **释放（Release）**：通过条件更新 `WHERE id = ? AND status = 'reserved'` 置为 `released` 并退还冻结额度，确保**同一冻结凭证绝不可能既被释放又被结算**。

---

## 5. 双数据库（SQLite + PostgreSQL）与三账物理分离

### 统一 `database/sql` 事务抽象与三类存储边界

Core DB 统一构建在 Go 标准库 `database/sql` 之上（SQLite 使用 `modernc.org/sqlite`，PostgreSQL 使用 `pgx/v5/stdlib`；仅 PG `LISTEN/NOTIFY` 在 `infra/db/postgres` 内部单开一条专用监听连接）。因此 `infra/db.Tx` 底层统一包装 `*sql.Tx`，跨 `billing` + `audit` 或 `routing` + `audit` 传递同一事务零方言转换成本。

| 存储边界 | 承载数据 | 部署形态与约束 |
| --- | --- | --- |
| **Core DB**（强一致交易与审计权威） | 用户、API Token、分组、渠道、多 Key、价格版本、钱包、订阅、冻结记录（含轻量 `<200B` `usage_snapshot`）、不可变账本流水（`billing_ledger_entries`）、不可变操作审计表（`audit_logs`）、实例心跳（`instance_heartbeats`）、充值订单、RBAC、Outbox | SQLite 或 PostgreSQL；DDL 唯一真相源位于 `internal/infra/db/migrations/{sqlite,postgres}`，各域私有 `internal/store/{sqlite,postgres}` 仅维护各自 `queries.sql` |
| **Capture Store**（高频抓包可观测数据） | 原始请求体、每次 `attempt` 的响应体/SSE 流切片、消息与工具调用摘要、TTFT/TPS、全文搜索索引与分桶统计 | **单机部署**（`local` 或单节点 `server`）：独立 SQLite 索引库 + 本地报文文件目录；**多实例部署**（多副本 `server`）：必须配置共享索引表 + S3 兼容对象存储（或关闭原文抓包仅保留 `slog`/OTel），严禁在多实例负载均衡下使用节点本地磁盘抓包；**任何模式下严禁将大体积原始报文写入 Core DB** |
| **Cache / Redis**（可选协调层） | 多节点分布式 RPM/TPM 滑窗限流、渠道健康短时状态、配置变更 Pub/Sub 通知 | 单机默认纯内存实现；多实例启用 Redis。**Redis 不作为账本或审计权威源** |

### SQLite 与 PostgreSQL 的显式差异约定

| 机制 | PostgreSQL（生产推荐） | SQLite（本地 / 轻量单机） |
| --- | --- | --- |
| 连接与并发 | 连接池并发读写（`pgx/v5/stdlib`） | `SetMaxOpenConns(1)` + `WAL` + `busy_timeout`，串行写避免 `SQLITE_BUSY` |
| 账本与冻结锁 | 事务内 `SELECT ... FOR UPDATE` 行锁 | 单写连接事务（或 `BEGIN IMMEDIATE`）保证串行一致性 |
| Worker 任务认领 | `SELECT ... FOR UPDATE SKIP LOCKED` 无锁竞争认领 | 单实例事务内按状态与时间条件更新认领 |
| 多节点支持 | 原生支持多实例无状态水平扩展 | 明确限定单实例部署（启动期检测到多节点配置直接报错退出） |
| 事务提交原则 | 严禁在等待上游 LLM 响应期间持有任何数据库事务 | 同左：调用前短事务冻结，提交后发起 HTTP/SSE，结束后再开短事务结算 |

---

## 6. 可恢复失败状态机与务实对账策略

最危险的窗口是**上游已经产生推理费用，但网关尚未写完结算就崩溃或断连**。本架构让崩溃恢复**只依赖共享 Core DB**（不依赖可能位于其他节点本地磁盘的 Capture Store），并用实例心跳保护长耗时思考流。

```mermaid
flowchart TD
    A["已冻结 reserved（绑定 owner_instance_id）"] --> B{"执行与收尾"}
    B -->|"首包前失败 / 确认无输出"| C["释放冻结 released"]
    B -->|"正常完成或首包后断流"| D["Core DB 写 usage_snapshot 并进入 settling"]
    D -->|"同事务或紧随账本扣款成功"| H["已结算 settled"]
    D -->|"暂时性写库失败"| I["Worker 退避重试结算"]
    I --> H
    B -->|"节点崩溃（实例心跳超时）或超 hard_deadline_at"| F["Worker 接管悬空 reserved"]
    F -->|"行内已有 usage_snapshot"| D
    F -->|"无 usage_snapshot（流中途进程被强杀）"| G["按超时策略释放或兜底并写异常审计"]
```

### 关键恢复约定

1. **同步推理不制造“人工核对黑洞”**：绝大多数 OpenAI/Claude/Gemini 同步接口不支持按 `attempt_id` 反查账单。首包前超时/5xx 且未输出字节按策略重试或释放冻结；首包后中断或客户端取消按流式旁路已观测 Token 结算并打标 `partial_stream`。
2. **实例心跳判定崩溃，不误杀长流**：`internal/worker` 仅接管满足以下任一条件的未终态冻结：① `owner_instance_id` 在 `instance_heartbeats` 中已超 30s 未续跳（实例已死）；② 当前时间超过 `hard_deadline_at`（超过网关全局硬超时上限）。若冻结行已写入 `usage_snapshot`（结算写库中途失败），Worker 直接幂等完成结算；若进程在流传输中途被 `SIGKILL` 未留下 `usage_snapshot`，按配置的悬空策略（默认释放并写入 `audit_logs` 异常告警与指标）确定性收口。
3. **优雅停机摘流（Graceful Drain）**：`cmd/tokenhub-server` 收到 `SIGTERM` 时先将 `/readyz` 置为未就绪，等待在途流在宽限期内自然完成并执行 `finish()`，同时在停机等待期间继续维持实例心跳；超出宽限期退出后，剩余记录由其他存活节点的 Worker 在心跳超时后安全接管。
4. **商业化异步闭环（Outbox + 幂等键）**：
   - **在线充值/支付回调**：以 `(payment_provider, external_order_id)` 唯一约束保证回调重放不重复入账，订单状态更新、钱包加款与操作审计在同一事务完成。
   - **订阅周期重置**：由 `internal/worker` 按周期键 `(subscription_id, period_start)` 幂等执行额度重置，多实例通过数据库租约防重跑。
   - **异步告警与通知**：低余额提醒、异常扣费告警在同事务写入 `outbox_events` 表，由 Worker 异步消费，消费端保持幂等。

---

## 7. 运行时动态配置热更新与多节点同步

AI 网关的渠道、多 Key 池、模型映射、路由权重、定价版本与 RBAC 策略在运行期高频变更，既不能要求重启进程，也不能退化为散落的全局变量加读写锁。

- **不可变只读快照（Snapshot Store）**：`routing`、`billing`、`auth` 各自持有受 `atomic.Pointer[Snapshot]` 保护的不可变内存快照。数据面热路径读取配置**完全无锁**，单次请求内引用同一快照，避免请求中途配置撕裂。
- **管理写编排（`internal/usecase/adminops`）**：所有修改渠道、Key、价格版本、路由权重、用户额度或 RBAC 的管理动作，统一经 `usecase/adminops` 按“**同事务写业务与审计 → 提交后刷新快照并广播**”的固定三步执行，绝不在事务未提交前提前发布内存快照：

```go
// internal/usecase/adminops/pricing.go
func (u *UseCase) UpdateModelPricing(ctx context.Context, actor audit.Actor, in UpdatePricingInput) error {
    var newVersion int64
    err := u.tx.InTx(ctx, func(tx db.Tx) error {
        before, after, ver, err := u.billing.SaveModelPricingTx(ctx, tx, in)
        if err != nil {
            return err
        }
        newVersion = ver
        return u.audit.RecordTx(ctx, tx, audit.Event{
            Actor:        actor,
            Action:       "pricing.update",
            ResourceType: "model_pricing",
            ResourceID:   in.Model,
            Before:       before, // RecordTx 内统一执行敏感字段脱敏
            After:        after,
            Result:       audit.ResultSuccess,
        })
    })
    if err != nil {
        return err
    }

    // 事务确认提交后，刷新本机只读快照并通知其他实例
    u.snapshots.NotifyChanged(ctx, TopicPricing, newVersion)
    return nil
}
```

- **多节点传播**：单机模式进程内事件总线直接重建快照；多节点 PG 模式经 Redis Pub/Sub 或 PostgreSQL `LISTEN/NOTIFY` 秒级广播各实例重建快照，辅以低频兜底轮询（如 60s）防止通知丢失。
- **健康检查与熔断**：渠道与单 Key 的失败计数、冷却时间与主动探测由 `internal/routing` 独立维护，不回写静态配置表；探测任务由 `internal/worker` 统一调度。

---

## 8. 认证权限、操作审计与全链路可观测

### 8.1 认证与权限边界（`internal/auth`）

所有认证与授权控制一律在服务端强制执行，遵循 OWASP ASVS 与认证/会话管理实践：

- **数据面认证（API Token）**：Token 仅在创建时展示一次，数据库仅存不可逆哈希（SHA-256）与非敏感前缀；支持绑定租户、分组、模型白名单、IP 限制、过期时间与独立额度上限。
- **管理面认证（用户与登录）**：支持密码（Argon2id/bcrypt）、OAuth/OIDC（严格校验 `state`、`nonce`/PKCE 与发行者签名）与 WebAuthn/Passkey（单次有效 challenge、防重放与会话轮换）；修改支付、密钥、权限或人工调账等高敏感操作要求重新认证。
- **精细 RBAC**：基于角色与租户/分组作用域的权限策略在 `transport/admin` 中间件统一校验；前端隐藏菜单绝不替代服务端校验。

### 8.2 操作审计日志体系（`internal/audit`）

将管理与安全操作日志提升为独立一等模块，与抓包数据（`capture`）和资金流水（`billing`）严格分账，共同构成可审计闭环：

- **统一审计事件模型**：

| 字段 | 说明 |
| --- | --- |
| `audit_id` / `occurred_at` | 唯一事件 ID 与 UTC 毫秒时间戳 |
| `actor_type` / `actor_id` | 操作主体类型（`user` / `admin` / `system_worker` / `webhook`）与标识 |
| `tenant_id` | 所属租户或全局系统域 |
| `action` | 规范动作名（如 `pricing.update`、`quota.adjust`、`channel.key.rotate`、`rbac.policy.update`、`auth.login.failed`） |
| `resource_type` / `resource_id` | 目标资源类型与 ID（如 `channel`、`model_pricing`、`user`、`api_token`、`subscription`、`payment_order`） |
| `before_summary` / `after_summary` | 经集中脱敏后的结构化关键字段 Diff（JSON） |
| `result` / `reason_code` | 执行结果（`success` / `denied` / `failed`）与标准原因码 |
| `client_ip` / `user_agent` / `request_id` / `trace_id` | 来源网络信息与全链路关联 ID |

- **四条审计红线**：
  1. **高危变更同事务强一致**：改价、人工调账、渠道/Key 增删改、RBAC 变更、Token 创建/吊销、充值/退款确认等高危写操作，审计记录与业务写入**必须共享同一个 `db.Tx` 提交**——要么同成，要么同滚，杜绝“改了余额却查不到操作记录”。
  2. **Append-Only 不可篡改**：`internal/audit` 只对外提供 `Record` 与 `Query` 能力，严禁提供修改或删除单条审计记录的业务 API；超期合规归档仅由独立运维/后台任务按保留期执行。
  3. **认证与越权事件必录**：登录成功/失败、OAuth/Passkey 绑定解绑、敏感操作重认证、RBAC `403` 拒绝全部记录；对高频 Token 爆破或非法 Key 探测采用时间窗聚合采样，防止日志风暴打爆 Core DB。
  4. **集中脱敏零泄漏**：所有进入 `before_summary`、`after_summary` 和失败原因的字段必须经过 `audit` 集中脱敏器，严禁落盘密码、验证码、恢复码、私钥、可用 Session Token、完整 API Key 或上游密钥（仅保留密钥 ID 或掩码前缀如 `sk-****abcd`）。

### 8.3 全链路可观测性三支柱（`internal/infra/logging` + `internal/infra/telemetry` + `internal/capture`）

- **Metrics（Prometheus `/metrics`）**：
  - 严格控制低基数标签（`protocol`、`model`、`channel`、`status_class`、`error_type`），高基数 ID 绝不进入指标标签。
  - 核心指标：请求 QPS 与错误率、TTFT 与总耗时直方图（P50/P95/P99）、输出速度（TPS）、重试率、渠道与 Key 熔断状态、死实例待回收冻结数、最老待结算记录年龄、Core DB 事务耗时、抓包写盘丢弃数。
- **Tracing（OpenTelemetry）**：
  - 入口解析并透传 W3C `traceparent`，跨 HTTP 接入 → 预冻结事务 → 每次上游尝试（`attempt_id`）→ 结算事务串联完整 Span，支持按采样率导出至 OTLP 后端。
- **Structured Logs（`log/slog`）**：
  - 服务端统一输出结构化 JSON（固定携带 `request_id`、`trace_id`、`attempt_id`、`actor_id`），直接对接 Loki / ELK；本地模式输出人类可读日志。
- **隐私与抓取治理**：
  - 抓包按“1 条 Request 主记录 + N 条 `Attempt` 子记录”组织，默认对 `Authorization`、`x-api-key`、`x-goog-api-key`、`Cookie` 做不可逆脱敏；
  - 服务端支持全局与租户级“是否记录 Prompt/Response 原文”开关及自动保留期清理（`internal/worker`）。
- **一站式排障闭环**：
  - 凭任意 `request_id` 可串联：**账本流水**（冻结/价格版本/实际扣费）+ **路由重试轨迹**（每次 `attempt_id` 的渠道、状态码与上游报错体）+ **抓包流式明细**（TTFT、每帧事件与原文）；
  - 凭任意 `resource_id` 或 `actor_id` 可在 `audit_logs` 中还原完整配置变更、权限调整与人工调账历史。

---

## 9. 测试策略与 CI 门禁

### 关键测试矩阵

| 场景 | 测试方式 | 关键断言 |
| --- | --- | --- |
| 阶梯/缓存/工具计价与溢出 | `internal/billing` 表驱动单测 | 按冻结版本结算；边界值饱和不产生负扣费 |
| 4 协议请求与 SSE 互转 | `internal/protocol` 黄金样本单测 | 流式分片、工具调用与 Usage 归一化无丢失 |
| 渠道调度、多 Key 轮换与熔断 | `internal/routing` 表驱动单测 | 失败 Key 自动降权冷却；快照切换无数据竞争 |
| 模型不可达、余额不足与乘数超界 | `usecase/relay` 单测（假 `StreamRunner`） | 模型无渠道时 `Reserve` 调用次数为 0；上游调用次数为 0 |
| 上游非 `2xx` 重试与首包后断流 | `usecase/relay` 流式单测 | 非 `2xx` 不触碰下游 `StreamSink` 且留存失败 `Attempt` 抓包；首包后断流不换渠并按已观测用量结算 |
| 长耗时推理流与死实例冻结回收 | **SQLite + PostgreSQL 双库集成测试** | 实例心跳存活时 5 分钟长流不被 Worker 误杀；心跳超时后 Worker 凭 `usage_snapshot` 幂等收口 |
| 同请求并发冻结、释放与结算竞态 | **SQLite + PostgreSQL 双库集成测试** | 仅一个认领生效；同一冻结仅一个终态生效 |
| 支付回调重放与订阅周期重置 | **SQLite + PostgreSQL 双库集成测试** | 重复回调仅入账一次；多实例并发重置仅执行一次 |
| OAuth/Passkey/RBAC 失败与越权 | `internal/auth` 回归测试 | 过期/重放/跨租户访问均被服务端拒绝 |
| 管理写编排、审计一致性与脱敏 | `usecase/adminops` + **双库集成测试** | 业务失败回滚时审计同步回滚且不误发快照广播；提交后脱敏 Diff 可查且新快照生效 |

### CI 门禁

```bash
go vet ./...
go test -race ./...
go build ./cmd/tokenhub ./cmd/tokenhub-server
(cd desktop && go test ./...)
mise run generate:sql && git diff --exit-code internal/
pnpm --dir web fmt:check && pnpm --dir web test && pnpm --dir web build
```

配合 `go list` 自动检查编译期依赖与双二进制隔离（写入 CI 脚本）：

```bash
# 1. 检查内部包单向依赖
go list -f '{{.ImportPath}} {{join .Imports " "}}' ./internal/...

# 2. 检查本地 CLI 与桌面端传递依赖（禁止拉入服务端重依赖）
go list -deps ./cmd/tokenhub
(cd desktop && go list -deps ./...)
```

门禁硬规则：
- `cmd/tokenhub`、`desktop`、`internal/bootstrap/local`、`internal/transport/inspector`、`web/localdist` 的传递依赖中，**严禁出现** `internal/bootstrap/server`、`internal/transport/admin`、`internal/usecase/adminops`、`internal/usecase/commerce`、`internal/billing`、`internal/auth`、`internal/audit`、`internal/infra/db/postgres`、`internal/infra/cache/redis`、`web/serverdist`、`pgx`、Redis 客户端或支付 SDK；
- 业务包（`protocol`、`routing`、`billing`、`auth`、`audit`、`capture`、`provider`）严禁导入 `transport/*`、`usecase/*`、`bootstrap/*` 或 `web/*`；
- `transport/gateway`、`transport/inspector`、`transport/admin` 互不导入，且 `transport/*` 内严禁直接开启 `db.Tx`；
- `internal/infra/db` 根包与各域 `internal/store/*` 严禁直接导入第三方数据库驱动包（驱动仅限 `infra/db/sqlite` 与 `infra/db/postgres`）；
- `internal/infra/i18n` 保持零内部依赖。

---

## 10. 全新实现路线图（按垂直切面分 5 阶段交付）

不保留旧版兼容垫片，直接按目标架构清场立基，分 5 个可独立编译、独立测试验收的阶段推进：

1. **阶段 1：清场立基（双二进制骨架、`infra/*` 底座与工程门禁对齐）**
   - 清理旧 `internal/{service,management,proxy,database}` 历史包，同步更新仓库 `AGENTS.md`、`CONTRIBUTING.md`、`mise.toml` 与 `web/scripts/check-i18n.mjs`；
   - 建立 `cmd/{tokenhub,tokenhub-server}`、`internal/bootstrap/{local,server}`、`internal/infra/{db,cache,i18n,telemetry}`（含 `db/sqlite`、`db/postgres` 与 `migrations/`）及 `web/{localdist,serverdist}`；
   - 在 CI / 本地脚本中率先跑通 `go list -deps` 双二进制编译期依赖隔离门禁。
2. **阶段 2：数据面最小闭环（`protocol` + 基础 `routing` + `provider` + `capture` + `usecase/relay`）**
   - 落地 `internal/routing` 最小只读 `Snapshot` 与渠道选择模型（本地版与服务端统一从各自 Core DB 加载，不维护旧 `config.yaml` 双轨制）；
   - 落地 `internal/provider`（仅 `2xx` 写 `StreamSink` 契约）、`internal/capture`（`1 Request + N Attempt` 独立落盘与脱敏）与 `internal/usecase/relay`；
   - 打通 4 大协议原生 SSE 透传（Fast Path）、Usage 提取以及 `transport/{gateway,inspector}`，让 `cmd/tokenhub` 与 `desktop/` 在新架构上跑通端到端转发、代理动态启停与抓包检视。
3. **阶段 3：跨协议流式互转与完整智能路由**
   - 补齐 `internal/protocol` 4 大协议间的请求与 SSE 逐帧状态机转换（Translate Path）；
   - 扩充 `internal/routing` 分组、模型映射、优先级/权重、多 Key 轮换、亲和性、熔断器、`atomic.Pointer` 热更新与后台健康探测。
4. **阶段 4：`billing` 强一致账本、实例心跳防误杀与限流**
   - 落地纯函数计价引擎（阶梯/缓存/工具/安全不变量）、双资金源（钱包+订阅）预冻结、行内 `usage_snapshot` 与幂等结算；
   - 落地 `instance_heartbeats` + `worker` 死实例冻结回收、优雅停机摘流与内存/Redis RPM/TPM 限流，跑通 SQLite + PostgreSQL 双库并发集成测试。
5. **阶段 5：`auth`、`audit`、`adminops`/`commerce` 编排与服务端完整管理台**
   - 落地 `internal/auth`（API Token、Session/JWT、OAuth/OIDC、Passkey、RBAC）与 `internal/audit`（Append-Only 操作审计存储与集中脱敏器）；
   - 落地 `internal/usecase/adminops`（同事务业务变更与审计 + 提交后快照广播）与 `internal/usecase/commerce`（充值订单、支付回调、订阅周期重置）；
   - 接入完整 Prometheus 指标、OpenTelemetry Tracing 及多实例共享 Capture 对象存储支持，交付 `transport/admin` 与 `web/serverdist` 完整管理台。

### 合并前检查清单

- [ ] `go list -deps ./cmd/tokenhub` 与 `desktop/` 中是否完全不包含 `pgx`、Redis、支付、`billing`、`auth`、`audit`、`usecase/adminops`、`usecase/commerce`、`transport/admin`、`web/serverdist`？
- [ ] 本地版代理停止或启动失败时，`:5602` 管理/抓包页与 `desktop/` 菜单栏是否仍可正常查看历史抓包并动态重绑启动代理？
- [ ] 能否仅凭 `internal/usecase/relay/execute.go` 看清“内存预检 → 预冻结 → 按 Attempt 抓包重试 → 首包保护 → 结算/释放”全流程，且模型不可达时零数据库写操作？
- [ ] `StreamRunner` 在上游返回非 `2xx` 时是否做到了绝不写入下游 `StreamSink`，且失败 `Attempt` 的报错报文可在抓包中按 `attempt_id` 查到？
- [ ] 持续数分钟的深度思考流在实例心跳正常时是否绝不会被恢复 Worker 误释放，而实例崩溃后能否仅凭 Core DB 的 `usage_snapshot`（不依赖节点本地磁盘抓包）完成恢复？
- [ ] `transport/admin` Handler 中是否零 `db.Tx`，所有高危管理写操作均已收敛到 `usecase/adminops` 或 `usecase/commerce`（同事务写 `audit_logs`、提交后才发快照广播）？
- [ ] 并发重复请求、首包后断连、进程崩溃与支付回调重放，是否均有 SQLite + PostgreSQL 双库测试验证？
