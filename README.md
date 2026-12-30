# TokenHub

模块化单体 AI API 本地可观测代理与自托管多租户网关。

TokenHub 在同一代码库中通过**编译期依赖隔离**交付两种产品形态：

| 形态 | 入口 | 数据库与依赖 | 核心能力 |
| --- | --- | --- | --- |
| **本地观测版** | `cmd/tokenhub` · `desktop/`（macOS 菜单栏） | 单文件 SQLite（零 `pgx` / Redis / 账本 / 商业化依赖） | 常驻检视控制台（`:5602`）+ 可动态启停代理（`:5601`）、请求与多 Attempt 原始抓包、SSE 流式解码、TTFT/TPS 与 Token 明细 |
| **服务端网关版** | `cmd/tokenhub-server` | PostgreSQL（推荐，支持多实例）或 SQLite（单机） | 4 大协议原生流式透传与 4×4 跨协议逐帧转换、分组/权重/多 Key/熔断智能路由、订阅+钱包双资金源定点账本、实例心跳崩溃恢复、内存/DB RPM/TPM 限流、认证/RBAC、同事务不可变操作审计、Prometheus/OTel 可观测 |

完整系统设计、数据流与安全不变量见 [`ARCHITECTURE.md`](ARCHITECTURE.md)；代码规范与门禁见 [`CONTRIBUTING.md`](CONTRIBUTING.md)。

---

## 支持的协议端点

网关数据面原生接入以下 4 类主流协议族，并支持任意协议入口与上游渠道之间的流式逐帧互转：

- **OpenAI Chat Completions**：`POST /v1/chat/completions`
- **OpenAI Responses**：`POST /v1/responses`
- **Anthropic Messages**：`POST /v1/messages`
- **Google Gemini**：`POST /v1beta/models/{model}:generateContent` · `POST /v1beta/models/{model}:streamGenerateContent`
- **模型列表**：`GET /v1/models`

---

## 快速开始

开发环境依赖由 [`mise.toml`](mise.toml) 管理（Go 1.27+、Node.js 24+、`pnpm` 11+）。首次编译前先构建嵌入前端产物：

```bash
mise run build:web
```

### 1. 本地观测版（`tokenhub` CLI / macOS 桌面端）

支持零配置直接启动：配置优先读取当前工作目录的 `./config.toml`，不存在时开发模式（`go run` / `mise run dev:*`）回退到 `~/.tokenhub-dev/config.toml`，生产打包（`mise run build` / macOS `.app`）回退到 `~/.tokenhub/config.toml`。

```bash
# 命令行零配置启动（首次运行自动初始化配置与本地 SQLite 索引；完整字段参考 configs/local.example.toml）
mise run dev:local
# 或直接运行：go run ./cmd/tokenhub

# 或直接运行 macOS 菜单栏原生壳
mise run dev:desktop
```

- **抓包日志与控制台**：`http://127.0.0.1:5602/logs/` · `http://127.0.0.1:5602/settings/providers`（可在界面直接配置模型提供商与多账号 API Key；代理停止期间仍可浏览历史抓包）
- **本地代理接入地址**：`http://127.0.0.1:5601`（OpenAI 兼容客户端填 `http://127.0.0.1:5601/v1`）

### 2. 服务端网关版（`tokenhub-server`）

零配置单机启动（默认监听 `127.0.0.1:8080`；未传 `-config` 时优先读取当前工作目录 `./server.toml`，其次读取 `~/.tokenhub-dev/server.toml`（生产构建为 `~/.tokenhub/server.toml`），均不存在则使用内置默认值并在默认数据目录自动建表与持久化单机 JWT 密钥）：

```bash
mise run dev:server
# 或直接运行：go run ./cmd/tokenhub-server
```

首次启动后打开 `http://127.0.0.1:8080/admin` 即可在界面上创建初始管理员，并直接配置上游渠道、API Key、定价与客户端令牌。

也可复制 [`configs/server.example.toml`](configs/server.example.toml) 并通过 `-config` 或 `TOKENHUB_*` 环境变量配置 PostgreSQL、限流、计费、管理后台与上游渠道：

```bash
cp configs/server.example.toml server.toml
go run ./cmd/tokenhub-server -config server.toml
```

常用环境变量覆盖项：

| 环境变量 | 说明 |
| --- | --- |
| `TOKENHUB_LISTEN` | 服务监听地址（默认 `127.0.0.1:8080`） |
| `TOKENHUB_MULTI_NODE` | 多实例模式开关（启用时强制要求 `postgres` 并禁止本地磁盘抓包） |
| `TOKENHUB_DB_DRIVER` / `TOKENHUB_DB_DSN` | Core DB 驱动（`sqlite` / `postgres`）与连接串 |
| `TOKENHUB_RATE_LIMIT_BACKEND` | 限流后端：`memory`（单机默认）或 `db`（基于 Core DB，多实例自动启用） |
| `TOKENHUB_BILLING_ENABLED` | 是否启用预冻结与双资金源账本结算 |

探针端点：`GET /healthz`（存活）与 `GET /readyz`（就绪；收到 `SIGTERM` 优雅摘流期间立即返回 `503`）。

---

## 构建与验证

```bash
mise run build        # 构建嵌入前端、macOS 桌面安装包及 build/tokenhub、build/tokenhub-server
mise run build:server # 仅构建服务端二进制 build/tokenhub-server
mise run test         # 运行 Go 静态检查、竞态测试、桌面端测试、编译期架构隔离门禁与前端测试
```
