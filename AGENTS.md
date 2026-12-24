## Agent skills

### Issue tracker

Issues and specs live in GitHub Issues for `lucasdevco/tokenhub`. Before reading or publishing tickets, read `docs/agents/issue-tracker.md`.

### Triage labels

Use the canonical triage labels. Before triaging or labelling tickets, read `docs/agents/triage-labels.md`.

### Domain docs

Use a single-context domain layout. Before investigating domain concepts or architecture decisions, read `docs/agents/domain.md`.

## 任务必读路由表

| 任务场景 | 动手前必读 |
| --- | --- |
| **Go 后端 / 桌面端编码与测试** | [`CONTRIBUTING.md`](CONTRIBUTING.md)（架构边界、编码规范、高内聚代码与测试组织） |
| **前端（`web/`）开发与格式化** | [`web/AGENTS.md`](web/AGENTS.md) · [`DESIGN.md`](DESIGN.md) |
| **界面文案与多语言修改** | [`internal/i18n/README.md`](internal/i18n/README.md) |
| **SQLite Schema / Query 修改** | [`sqlc.yaml`](sqlc.yaml) · [`CONTRIBUTING.md`](CONTRIBUTING.md)（禁止手改 `internal/database/queries/`） |
| **Issue / 需求与领域文档** | [`docs/agents/issue-tracker.md`](docs/agents/issue-tracker.md) · [`docs/agents/triage-labels.md`](docs/agents/triage-labels.md) · [`docs/agents/domain.md`](docs/agents/domain.md) |

## 编码规范与工程红线

1. **单向依赖与模块边界**（详见 [`CONTRIBUTING.md`](CONTRIBUTING.md)）：
   - 保持 `cmd/tokenhub` & `desktop` → `internal/management` → `internal/service` → `internal/proxy` → `internal/capture` → `internal/database` 的单向分层；`internal/service` 禁止反向 import `internal/management` 或 `web`，`internal/proxy` 禁止直接依赖 `internal/service` / `internal/database`，`internal/i18n` 保持零内部依赖。
2. **生成代码与多语言同步**：
   - `internal/database/queries/` 由 `sqlc` 生成，禁止手改；修改 `internal/database/sql/` 后必须运行 `mise run generate:sql`。
   - 新增或修改界面英文文案时，同步更新 `internal/i18n/locales/` 全部词典并通过 `pnpm --dir web i18n:check`。
3. **测试安全与隐私脱敏**：
   - 测试与夹具严禁包含真实 API Key、账号凭据或敏感原文，统一使用合成测试值。
4. **前端规范与格式**：
   - `web/src` 遵循 [`web/AGENTS.md`](web/AGENTS.md)（kebab-case 文件名、Oxfmt 格式化），修改后运行 `pnpm --dir web fmt`。
5. **高内聚的代码与测试组织**（详见 [`CONTRIBUTING.md`](CONTRIBUTING.md)）：
   - 按概念与所有权组织文件，不按行数上限或“每个特性/PR/小 helper 一个文件”机械切碎；核心 `struct` 及其方法、局部辅助类型与 helper 默认放在同一文件，仅在平台 build tag 或独立数据结构子系统边界处拆分。
   - 测试按契约与行为主题聚合，优先扩展已有测试文件与 table-driven 用例，禁止为每个 bugfix 或小改动机械新建 `*_test.go`。

## 提交前必跑门禁

```bash
go vet ./...                 # Go 静态检查
go test -race ./...          # 后端全包竞态测试
(cd desktop && go test ./...) # 涉及 desktop/ 时必跑
pnpm --dir web fmt:check && pnpm --dir web test && pnpm --dir web build  # 涉及 web/ 或 i18n/ 时必跑
```
