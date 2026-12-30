## 任务必读路由表

| 任务场景 | 动手前必读 |
| --- | --- |
| **架构边界、模块归属与核心数据流** | [`ARCHITECTURE.md`](ARCHITECTURE.md) |
| **Go 后端 / 桌面端编码与高内聚组织** | [`CONTRIBUTING.md`](CONTRIBUTING.md) · [`ARCHITECTURE.md`](ARCHITECTURE.md) |
| **数据库 Schema / `sqlc` 查询修改** | [`sqlc.yaml`](sqlc.yaml) · `internal/infra/db/migrations/{sqlite,postgres}` |
| **前端（`web/`）开发与格式化** | [`web/AGENTS.md`](web/AGENTS.md) |
| **界面文案与多语言修改** | [`internal/infra/i18n/README.md`](internal/infra/i18n/README.md) |

## 裁判文件禁改令

- `ARCHITECTURE.md`、`AGENTS.md`、`CONTRIBUTING.md`、`sqlc.yaml`、`scripts/archcheck/**`、`web/scripts/check-*.mjs` 及已合入的历史编号 `migrations/*.sql` 属于**架构裁判文件**。
- **未经用户在当前请求中明确授权，严禁修改裁判文件、扩大白名单、手改 `sqlc` 生成代码或弱化/删除已有测试断言来绕过门禁报错**；若需求与守护规则冲突，立即停下并向用户说明冲突点。

## 改动后必跑闭环

修改完成后，按涉及范围立即执行对应门禁（所有包边界、AST 红线、双库对称、脱敏与前端隔离细则均由门禁输出驱动修复）：

```bash
# 1. 修改了任何 .sql 迁移或查询文件：
mise run generate:sql

# 2. 修改了任何 Go 代码、SQL 或脚本（cmd/、internal/、scripts/）：
go run ./scripts/archcheck && go vet ./... && go test -race ./... && go build ./cmd/tokenhub ./cmd/tokenhub-server

# 3. 修改涉及 desktop/ 或其依赖的 bootstrap/local：
(cd desktop && go test ./...)

# 4. 修改了 web/ 或 internal/infra/i18n/：
pnpm --dir web fmt && pnpm --dir web fmt:check && pnpm --dir web test && pnpm --dir web build
```
