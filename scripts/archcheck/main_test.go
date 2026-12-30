package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLiveRepositoryPassesArchCheck(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	rep := CheckWorkspace(root)
	if len(rep.Violations) > 0 {
		t.Fatalf("live repository violated architecture guardrails:\n%s", strings.Join(rep.Violations, "\n"))
	}
}

func TestPackageDependencyGraphRules(t *testing.T) {
	basePkgs := func() map[string]goListPackage {
		return map[string]goListPackage{
			modulePrefix + "/cmd/tokenhub":        {ImportPath: modulePrefix + "/cmd/tokenhub"},
			modulePrefix + "/cmd/tokenhub-server": {ImportPath: modulePrefix + "/cmd/tokenhub-server"},
		}
	}

	cases := []struct {
		name        string
		mutate      func(pkgs map[string]goListPackage) []string
		wantContain string
	}{
		{
			name: "local binary pulls server billing transitively",
			mutate: func(pkgs map[string]goListPackage) []string {
				pkgs[modulePrefix+"/cmd/tokenhub"] = goListPackage{
					ImportPath: modulePrefix + "/cmd/tokenhub",
					Deps:       []string{modulePrefix + "/internal/billing"},
				}
				return nil
			},
			wantContain: "[cmd/tokenhub]: forbidden dependency " + modulePrefix + "/internal/billing",
		},
		{
			name: "desktop pulls pgx driver transitively",
			mutate: func(_ map[string]goListPackage) []string {
				return []string{"github.com/jackc/pgx/v5/stdlib"}
			},
			wantContain: "[desktop]: forbidden dependency github.com/jackc/pgx",
		},
		{
			name: "server binary pulls localdist embed",
			mutate: func(pkgs map[string]goListPackage) []string {
				pkgs[modulePrefix+"/cmd/tokenhub-server"] = goListPackage{
					ImportPath: modulePrefix + "/cmd/tokenhub-server",
					Deps:       []string{modulePrefix + "/web/localdist"},
				}
				return nil
			},
			wantContain: "[cmd/tokenhub-server]: forbidden dependency " + modulePrefix + "/web/localdist",
		},
		{
			name: "leaf package protocol imports internal package",
			mutate: func(pkgs map[string]goListPackage) []string {
				pkgs[modulePrefix+"/internal/protocol"] = goListPackage{
					ImportPath: modulePrefix + "/internal/protocol",
					Imports:    []string{modulePrefix + "/internal/routing"},
				}
				return nil
			},
			wantContain: "[internal/protocol]: must have zero internal imports",
		},
		{
			name: "sibling transport packages import each other",
			mutate: func(pkgs map[string]goListPackage) []string {
				pkgs[modulePrefix+"/internal/transport/admin"] = goListPackage{
					ImportPath: modulePrefix + "/internal/transport/admin",
					Imports:    []string{modulePrefix + "/internal/transport/inspector"},
				}
				pkgs[modulePrefix+"/internal/transport/inspector"] = goListPackage{
					ImportPath: modulePrefix + "/internal/transport/inspector",
				}
				return nil
			},
			wantContain: "[internal/transport/admin]: forbidden dependency " + modulePrefix + "/internal/transport/inspector",
		},
		{
			name: "peer domain billing imports audit directly",
			mutate: func(pkgs map[string]goListPackage) []string {
				pkgs[modulePrefix+"/internal/billing"] = goListPackage{
					ImportPath: modulePrefix + "/internal/billing",
					Imports:    []string{modulePrefix + "/internal/audit"},
				}
				return nil
			},
			wantContain: "[internal/billing]: forbidden dependency " + modulePrefix + "/internal/audit",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkgs := basePkgs()
			desktopDeps := tc.mutate(pkgs)
			var rep Report
			checkPackageGraph(pkgs, desktopDeps, true, &rep)
			matched := false
			for _, v := range rep.Violations {
				if strings.Contains(v, tc.wantContain) {
					matched = true
					break
				}
			}
			if !matched {
				t.Fatalf("expected violation containing %q, got:\n%s", tc.wantContain, strings.Join(rep.Violations, "\n"))
			}
		})
	}
}

func TestArchCheckDetectsAllGuardrailViolations(t *testing.T) {
	cases := []struct {
		name      string
		files     map[string]string
		wantMatch string
	}{
		{
			name: "unauthorized internal common package",
			files: map[string]string{
				"internal/common/stuff.go": "package common\n",
			},
			wantMatch: "internal/common]: unauthorized top-level package",
		},
		{
			name: "fragmented helper or fix test filename",
			files: map[string]string{
				"internal/routing/routing_fix_test.go": "package routing\n",
			},
			wantMatch: "fragmented helper/util/patch filename is forbidden",
		},
		{
			name: "hand-edited sqlc store file",
			files: map[string]string{
				"internal/billing/internal/store/sqlite/manual.go": "package sqlite\n",
			},
			wantMatch: "must be generated exclusively by 'mise run generate:sql'",
		},
		{
			name: "sqlite and postgres migration column drift",
			files: map[string]string{
				"internal/infra/db/migrations/sqlite/0001_init.sql":   "CREATE TABLE t (id TEXT PRIMARY KEY, a INTEGER NOT NULL);",
				"internal/infra/db/migrations/postgres/0001_init.sql": "CREATE TABLE t (id TEXT PRIMARY KEY, b BIGINT NOT NULL);",
			},
			wantMatch: "column #2 mismatch",
		},
		{
			name: "floating point money calculation in billing",
			files: map[string]string{
				"internal/billing/bad.go": `package billing
func badCost(tokens int64) int64 {
	return int64(float64(tokens) * 0.002)
}
`,
			},
			wantMatch: "float64(...) conversion is forbidden in billing/commerce/adminops",
		},
		{
			name: "network or premature publish inside InTx closure",
			files: map[string]string{
				"internal/usecase/adminops/bad.go": `package adminops
func (u *UseCase) bad() {
	_ = u.store.InTx(nil, func(tx any) error {
		u.bus.Publish(nil, "routing", 1)
		return nil
	})
}
`,
			},
			wantMatch: `forbidden call "Publish" inside InTx closure`,
		},
		{
			name: "append-only audit delete export",
			files: map[string]string{
				"internal/audit/bad.go": `package audit
func (s *Service) DeleteAuditLog(id string) error { return nil }
`,
			},
			wantMatch: `exported mutation "DeleteAuditLog" violates append-only internal/audit`,
		},
		{
			name: "transport admin direct domain write bypassing usecase",
			files: map[string]string{
				"internal/transport/admin/bad.go": `package admin
func (h *Handler) bad() {
	_ = h.billing.CreditWallet(nil, "t1", 100, "r1", "topup")
}
`,
			},
			wantMatch: "transport/admin must not invoke write method billing.CreditWallet directly",
		},
		{
			name: "high cardinality prometheus label in telemetry",
			files: map[string]string{
				"internal/infra/telemetry/bad.go": `package telemetry
const badMetric = "tokenhub_requests_total{tenant_id=\"t1\"} 1\n"
`,
			},
			wantMatch: `high-cardinality Prometheus label "tenant_id" is forbidden`,
		},
		{
			name: "long fixed time.Sleep in test",
			files: map[string]string{
				"internal/worker/flaky_test.go": `package worker
import (
	"testing"
	"time"
)
func TestFlaky(t *testing.T) {
	time.Sleep(2 * time.Second)
}
`,
			},
			wantMatch: "time.Sleep with >=1s duration is forbidden in tests",
		},
		{
			name: "direct database/sql ExecContext outside infra/db",
			files: map[string]string{
				"internal/bootstrap/server/bad_sql.go": `package server
func badExec(db any) {
	_ = db.(interface{ ExecContext(any, string) error }).ExecContext(nil, "SELECT 1")
}
`,
			},
			wantMatch: `direct database/sql call "ExecContext" is forbidden outside internal/infra/db`,
		},
		{
			name: "raw SQL DDL literal outside infra/db",
			files: map[string]string{
				"internal/obslog/bad_ddl.go": `package obslog
const badDDL = "CREATE TABLE foo (id TEXT PRIMARY KEY);"
`,
			},
			wantMatch: `raw SQL literal ("CREATE TABLE") is forbidden outside internal/infra/db`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for rel, content := range tc.files {
				full := filepath.Join(root, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				if err := os.WriteFile(full, []byte(content), 0644); err != nil {
					t.Fatalf("write %s: %v", rel, err)
				}
			}
			rep := CheckWorkspace(root)
			matched := false
			for _, v := range rep.Violations {
				if strings.Contains(v, tc.wantMatch) {
					matched = true
					break
				}
			}
			if !matched {
				t.Fatalf("expected violation containing %q, got:\n%s", tc.wantMatch, strings.Join(rep.Violations, "\n"))
			}
		})
	}
}
