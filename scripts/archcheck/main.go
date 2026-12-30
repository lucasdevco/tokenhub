// Command archcheck is the single pure-Go architecture guardrail entrypoint for TokenHub.
// It enforces compile-time package dependency direction & dual-binary isolation (via
// concurrent `go list -json`), directory topology whitelists, anti-fragmentation file
// naming, sqlc generated store integrity, SQLite/PostgreSQL migration symmetry,
// fixed-point money AST rules, InTx I/O & premature-broadcast bans, append-only audit,
// admin write orchestration, low-cardinality metrics, and tracked secret scanning.
package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	_ "modernc.org/sqlite"
)

const modulePrefix = "github.com/lucasdevco/tokenhub"

// Report holds blocking violations and non-blocking cohesion hints.
type Report struct {
	Violations []string
	Hints      []string
}

type goListPackage struct {
	ImportPath string   `json:"ImportPath"`
	Imports    []string `json:"Imports"`
	Deps       []string `json:"Deps"`
}

func main() {
	rootFlag := flag.String("root", ".", "repository root directory")
	flag.Parse()

	root, err := filepath.Abs(*rootFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "archcheck: resolve root: %v\n", err)
		os.Exit(1)
	}

	rep := CheckWorkspace(root)
	for _, h := range rep.Hints {
		fmt.Fprintf(os.Stderr, "ARCH HINT %s\n", h)
	}
	if len(rep.Violations) > 0 {
		for _, v := range rep.Violations {
			fmt.Fprintf(os.Stderr, "ARCH VIOLATION %s\n", v)
		}
		os.Exit(1)
	}
	fmt.Println("Architecture dependency, AST, schema symmetry, cohesion, and secret checks passed.")
}

var (
	allowedInternalPackages = map[string]bool{
		"audit":     true,
		"auth":      true,
		"billing":   true,
		"bootstrap": true,
		"capture":   true,
		"infra":     true,
		"obslog":    true,
		"protocol":  true,
		"provider":  true,
		"routing":   true,
		"transport": true,
		"usecase":   true,
		"worker":    true,
	}

	allowedInfraPackages = map[string]bool{
		"buildinfo": true,
		"cache":     true,
		"db":        true,
		"i18n":      true,
		"logging":   true,
		"telemetry": true,
	}

	serverOnlyDeps = []string{
		modulePrefix + "/internal/bootstrap/server",
		modulePrefix + "/internal/transport/admin",
		modulePrefix + "/internal/usecase/adminops",
		modulePrefix + "/internal/usecase/commerce",
		modulePrefix + "/internal/billing",
		modulePrefix + "/internal/auth",
		modulePrefix + "/internal/audit",
		modulePrefix + "/internal/worker",
		modulePrefix + "/internal/infra/db/postgres",
		modulePrefix + "/internal/infra/cache/redis",
		modulePrefix + "/web/serverdist",
		"github.com/jackc/pgx",
		"github.com/redis",
	}

	localOnlyDeps = []string{
		modulePrefix + "/internal/bootstrap/local",
		modulePrefix + "/internal/transport/inspector",
		modulePrefix + "/web/localdist",
	}

	fragmentedGoFilePattern = regexp.MustCompile(
		`(?i)^(` +
			`helpers?|.*_helpers?|helpers?_.*|` +
			`utils?|.*_utils?|utils?_.*|` +
			`common|.*_common|common_.*|` +
			`misc|.*_misc|misc_.*|` +
			`.*_fix|.*_fix_test|fix_.*|` +
			`.*_patch|.*_patch_test|patch_.*|` +
			`.*_tmp|.*_temp|.*_tmp_test|.*_temp_test` +
			`)\.go$`,
	)

	auditMutationSQLPattern = regexp.MustCompile(`(?i)\b(UPDATE|DELETE\s+FROM|TRUNCATE|DROP\s+TABLE)\s+audit_logs\b`)

	rawSQLStatementPattern = regexp.MustCompile(`(?is)\b(CREATE\s+(?:TABLE|INDEX)|INSERT\s+INTO|DELETE\s+FROM|ALTER\s+TABLE|DROP\s+TABLE|PRAGMA\s+|UPDATE\s+[a-z_][a-z0-9_]*\s+SET\s+|SELECT\s+.+\s+FROM\s+[a-z_][a-z0-9_]*)\b`)

	highCardinalityMetricLabels = []string{
		"tenant_id=",
		"user_id=",
		"request_id=",
		"token_id=",
		"session_id=",
		"trace_id=",
		"attempt_id=",
		"client_ip=",
	}

	secretPatterns = []*struct {
		name string
		re   *regexp.Regexp
	}{
		{
			name: "PEM private key block",
			re:   regexp.MustCompile(`-----BEGIN (?:RSA |EC |OPENSSH |DSA )?PRIVATE KEY-----[\r\n]+[A-Za-z0-9+/=\r\n]{40,}`),
		},
		{
			name: "OpenAI project API key",
			re:   regexp.MustCompile(`\bsk-proj-[A-Za-z0-9_-]{24,}\b`),
		},
		{
			name: "Anthropic live API key",
			re:   regexp.MustCompile(`\bsk-ant-api03-[A-Za-z0-9_-]{24,}\b`),
		},
		{
			name: "AWS access key ID",
			re:   regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
		},
		{
			name: "GitHub personal access token",
			re:   regexp.MustCompile(`\bghp_[A-Za-z0-9]{36}\b`),
		},
	}
)

// CheckWorkspace runs all dependency graph, static AST, schema parity, and secret checks on root.
func CheckWorkspace(root string) Report {
	var rep Report
	checkPackageDependencies(root, &rep)
	checkTopology(root, &rep)
	checkFileCohesionAndStores(root, &rep)
	checkMigrationsSymmetry(root, &rep)
	checkGoASTInvariants(root, &rep)
	checkAuditSQLAppendOnly(root, &rep)
	checkSecrets(root, &rep)
	sort.Strings(rep.Violations)
	sort.Strings(rep.Hints)
	return rep
}

// --- Compile-Time Package Dependency Graph & Dual-Binary Isolation ---

func checkPackageDependencies(root string, rep *Report) {
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		return
	}

	var (
		wg          sync.WaitGroup
		rootPkgs    map[string]goListPackage
		rootErr     error
		desktopDeps []string
		hasDesktop  bool
		desktopErr  error
	)

	wg.Add(1)
	go func() {
		defer wg.Done()
		list, err := runGoListJSON(root, "./cmd/...", "./internal/...")
		if err != nil {
			rootErr = err
			return
		}
		rootPkgs = make(map[string]goListPackage, len(list))
		for _, p := range list {
			rootPkgs[p.ImportPath] = p
		}
	}()

	desktopDir := filepath.Join(root, "desktop")
	if _, err := os.Stat(filepath.Join(desktopDir, "go.mod")); err == nil {
		hasDesktop = true
		wg.Add(1)
		go func() {
			defer wg.Done()
			list, err := runGoListJSON(desktopDir, "./...")
			if err != nil {
				desktopErr = err
				return
			}
			seen := make(map[string]bool)
			for _, p := range list {
				for _, imp := range p.Imports {
					if !seen[imp] {
						seen[imp] = true
						desktopDeps = append(desktopDeps, imp)
					}
				}
				for _, dep := range p.Deps {
					if !seen[dep] {
						seen[dep] = true
						desktopDeps = append(desktopDeps, dep)
					}
				}
			}
			sort.Strings(desktopDeps)
		}()
	}

	wg.Wait()

	if rootErr != nil {
		rep.Violations = append(rep.Violations, fmt.Sprintf("[go list ./cmd/... ./internal/...]: %v", rootErr))
		return
	}
	if desktopErr != nil {
		rep.Violations = append(rep.Violations, fmt.Sprintf("[go list desktop/...]: %v", desktopErr))
		return
	}

	checkPackageGraph(rootPkgs, desktopDeps, hasDesktop, rep)
}

func runGoListJSON(dir string, patterns ...string) ([]goListPackage, error) {
	args := append([]string{"list", "-json"}, patterns...)
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	dec := json.NewDecoder(&stdout)
	var pkgs []goListPackage
	for {
		var p goListPackage
		err := dec.Decode(&p)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		pkgs = append(pkgs, p)
	}
	return pkgs, nil
}

func checkPackageGraph(pkgs map[string]goListPackage, desktopDeps []string, hasDesktop bool, rep *Report) {
	allDepsOf := func(p goListPackage) []string {
		out := make([]string, 0, len(p.Imports)+len(p.Deps))
		out = append(out, p.Imports...)
		out = append(out, p.Deps...)
		return out
	}

	checkForbidden := func(label string, actual []string, forbidden ...string) {
		reported := make(map[string]bool)
		for _, rule := range forbidden {
			for _, dep := range actual {
				if matchesForbiddenPkg(dep, rule) && !reported[rule] {
					reported[rule] = true
					rep.Violations = append(rep.Violations, fmt.Sprintf(
						"[%s]: forbidden dependency %s (matched %s)",
						label, rule, dep,
					))
				}
			}
		}
	}

	// 1. Dual-binary transitive dependency isolation.
	localCLI, okLocal := pkgs[modulePrefix+"/cmd/tokenhub"]
	if !okLocal {
		rep.Violations = append(rep.Violations, "[cmd/tokenhub]: entrypoint package missing from go list")
	} else {
		checkForbidden("cmd/tokenhub", allDepsOf(localCLI), serverOnlyDeps...)
	}

	if hasDesktop {
		checkForbidden("desktop", desktopDeps, serverOnlyDeps...)
	}

	serverCLI, okServer := pkgs[modulePrefix+"/cmd/tokenhub-server"]
	if !okServer {
		rep.Violations = append(rep.Violations, "[cmd/tokenhub-server]: entrypoint package missing from go list")
	} else {
		checkForbidden("cmd/tokenhub-server", allDepsOf(serverCLI), localOnlyDeps...)
	}

	// 2. Zero-internal-dependency leaf packages.
	for _, leaf := range []string{
		modulePrefix + "/internal/infra/i18n",
		modulePrefix + "/internal/protocol",
	} {
		if p, ok := pkgs[leaf]; ok {
			for _, imp := range p.Imports {
				if matchesForbiddenPkg(imp, modulePrefix+"/") {
					rep.Violations = append(rep.Violations, fmt.Sprintf(
						"[%s]: must have zero internal imports (found %s)",
						trimModule(leaf), imp,
					))
				}
			}
		}
	}

	// 3. Driver isolation for internal/infra/db root and all */internal/store/* packages.
	if dbRoot, ok := pkgs[modulePrefix+"/internal/infra/db"]; ok {
		checkForbidden("internal/infra/db", dbRoot.Imports, "modernc.org/sqlite", "github.com/jackc/pgx")
	}

	// Collect transport packages for mutual isolation check.
	var transportPkgs []string
	for impPath := range pkgs {
		if strings.HasPrefix(impPath, modulePrefix+"/internal/transport/") {
			transportPkgs = append(transportPkgs, impPath)
		}
	}
	sort.Strings(transportPkgs)

	for impPath, p := range pkgs {
		label := trimModule(impPath)

		// Workspace-wide ban on external Redis client.
		checkForbidden(label, allDepsOf(p), "github.com/redis")

		if strings.Contains(impPath, "/internal/store/") {
			checkForbidden(label, p.Imports, "modernc.org/sqlite", "github.com/jackc/pgx")
		}

		// 4. internal/transport/* isolation (no bootstrap, no web embed, no sibling transport imports).
		if strings.HasPrefix(impPath, modulePrefix+"/internal/transport/") {
			checkForbidden(label, p.Imports,
				modulePrefix+"/internal/bootstrap/",
				modulePrefix+"/web/localdist",
				modulePrefix+"/web/serverdist",
			)
			for _, other := range transportPkgs {
				if other != impPath {
					checkForbidden(label, p.Imports, other)
				}
			}
		}
	}

	// 5. Specific narrow-interface & layer boundaries.
	if gw, ok := pkgs[modulePrefix+"/internal/transport/gateway"]; ok {
		checkForbidden("internal/transport/gateway", gw.Imports,
			modulePrefix+"/internal/auth",
			modulePrefix+"/internal/billing",
			modulePrefix+"/internal/audit",
			modulePrefix+"/internal/provider",
			modulePrefix+"/internal/routing",
		)
	}

	if localBoot, ok := pkgs[modulePrefix+"/internal/bootstrap/local"]; ok {
		checkForbidden("internal/bootstrap/local", localBoot.Imports, "net/http/httputil")
	}

	if adminPkg, ok := pkgs[modulePrefix+"/internal/transport/admin"]; ok {
		checkForbidden("internal/transport/admin", adminPkg.Imports,
			modulePrefix+"/internal/infra/db",
			modulePrefix+"/internal/transport/gateway",
			modulePrefix+"/internal/transport/inspector",
			modulePrefix+"/internal/bootstrap/",
			modulePrefix+"/web/",
		)
	}

	if relayPkg, ok := pkgs[modulePrefix+"/internal/usecase/relay"]; ok {
		checkForbidden("internal/usecase/relay", relayPkg.Imports,
			modulePrefix+"/internal/billing",
			modulePrefix+"/internal/provider",
			modulePrefix+"/internal/transport/",
			modulePrefix+"/internal/bootstrap/",
			modulePrefix+"/web/",
		)
	}

	for _, uc := range []string{
		modulePrefix + "/internal/usecase/adminops",
		modulePrefix + "/internal/usecase/commerce",
	} {
		if p, ok := pkgs[uc]; ok {
			checkForbidden(trimModule(uc), p.Imports,
				modulePrefix+"/internal/transport/",
				modulePrefix+"/internal/bootstrap/",
				modulePrefix+"/web/",
			)
		}
	}

	// 6. Business domain upward-dependency isolation.
	for _, biz := range []string{
		"capture", "protocol", "routing", "billing", "auth", "audit", "obslog", "provider",
	} {
		full := modulePrefix + "/internal/" + biz
		if p, ok := pkgs[full]; ok {
			checkForbidden("internal/"+biz, p.Imports,
				modulePrefix+"/internal/transport/",
				modulePrefix+"/internal/usecase/",
				modulePrefix+"/internal/bootstrap/",
				modulePrefix+"/web/",
			)
		}
	}

	// 7. Peer business-domain isolation.
	peerRules := map[string][]string{
		"auth":    {"audit", "billing", "routing", "capture", "provider"},
		"audit":   {"auth", "billing", "routing", "capture", "provider"},
		"billing": {"auth", "audit", "obslog", "routing", "capture", "provider"},
		"obslog":  {"auth", "audit", "billing", "routing", "capture", "provider"},
	}
	for domain, peers := range peerRules {
		if p, ok := pkgs[modulePrefix+"/internal/"+domain]; ok {
			forbidden := make([]string, 0, len(peers))
			for _, peer := range peers {
				forbidden = append(forbidden, modulePrefix+"/internal/"+peer)
			}
			checkForbidden("internal/"+domain, p.Imports, forbidden...)
		}
	}

	// 8. Worker isolation.
	if wk, ok := pkgs[modulePrefix+"/internal/worker"]; ok {
		checkForbidden("internal/worker", wk.Imports,
			modulePrefix+"/internal/bootstrap/",
			modulePrefix+"/internal/transport/",
			modulePrefix+"/internal/infra/db/postgres",
			"github.com/jackc/pgx",
			modulePrefix+"/web/",
		)
	}
}

func matchesForbiddenPkg(dep, pattern string) bool {
	if strings.HasSuffix(pattern, "/") {
		trimmed := strings.TrimSuffix(pattern, "/")
		return dep == trimmed || strings.HasPrefix(dep, pattern)
	}
	return dep == pattern || strings.HasPrefix(dep, pattern+"/")
}

func trimModule(impPath string) string {
	return strings.TrimPrefix(impPath, modulePrefix+"/")
}

// --- Directory Topology & File Cohesion ---

func checkTopology(root string, rep *Report) {
	internalDir := filepath.Join(root, "internal")
	entries, err := os.ReadDir(internalDir)
	if err == nil {
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			if !allowedInternalPackages[e.Name()] {
				rep.Violations = append(rep.Violations, fmt.Sprintf(
					"[internal/%s]: unauthorized top-level package; place logic inside its owning domain package per ARCHITECTURE.md Section 2 (never create common/utils/helpers/proxy packages)",
					e.Name(),
				))
			}
		}
	}

	infraDir := filepath.Join(root, "internal", "infra")
	infraEntries, err := os.ReadDir(infraDir)
	if err == nil {
		for _, e := range infraEntries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			if !allowedInfraPackages[e.Name()] {
				rep.Violations = append(rep.Violations, fmt.Sprintf(
					"[internal/infra/%s]: unauthorized infra subpackage; infra/ only hosts technical primitives (buildinfo, cache, db, i18n, logging, telemetry)",
					e.Name(),
				))
			}
		}
	}

	if _, err := os.Stat(filepath.Join(root, "internal", "infra", "cache", "redis")); err == nil {
		rep.Violations = append(rep.Violations, "[internal/infra/cache/redis]: removed redis subpackage must not exist")
	}
}

func checkFileCohesionAndStores(root string, rep *Report) {
	scanRoots := []string{"cmd", "internal", "desktop", "scripts"}
	type pkgCounts struct {
		prodFiles int
		testFiles int
	}
	counts := make(map[string]*pkgCounts)

	for _, sub := range scanRoots {
		absSub := filepath.Join(root, sub)
		if _, err := os.Stat(absSub); err != nil {
			continue
		}
		_ = filepath.WalkDir(absSub, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			name := d.Name()

			if d.IsDir() {
				if name == "node_modules" || name == ".git" || name == "dist" || name == "build" {
					return filepath.SkipDir
				}
				return nil
			}

			lowerName := strings.ToLower(name)
			if name == ":memory:" ||
				strings.HasSuffix(lowerName, ".db") ||
				strings.HasSuffix(lowerName, ".sqlite") ||
				strings.HasSuffix(lowerName, ".sqlite3") ||
				strings.HasSuffix(lowerName, ".db-wal") ||
				strings.HasSuffix(lowerName, ".db-shm") {
				rep.Violations = append(rep.Violations, fmt.Sprintf(
					"[%s]: stray database artifact in source tree; use t.TempDir() or file::memory: in tests and remove the file",
					rel,
				))
				return nil
			}

			if !strings.HasSuffix(name, ".go") {
				return nil
			}

			if strings.Contains(rel, "/internal/store/") {
				data, rErr := os.ReadFile(path)
				if rErr == nil && !strings.HasPrefix(string(data), "// Code generated by sqlc. DO NOT EDIT.") {
					rep.Violations = append(rep.Violations, fmt.Sprintf(
						"[%s]: files under internal/**/internal/store/* must be generated exclusively by 'mise run generate:sql' (do not hand-edit or add manual Go files)",
						rel,
					))
				}
				return nil
			}

			if fragmentedGoFilePattern.MatchString(name) {
				rep.Violations = append(rep.Violations, fmt.Sprintf(
					"[%s]: fragmented helper/util/patch filename is forbidden; co-locate helpers with their owning core struct or extend existing table-driven *_test.go suites (CONTRIBUTING.md)",
					rel,
				))
			}

			pkgDir := filepath.ToSlash(filepath.Dir(rel))
			c := counts[pkgDir]
			if c == nil {
				c = &pkgCounts{}
				counts[pkgDir] = c
			}
			if strings.HasSuffix(name, "_test.go") {
				c.testFiles++
			} else {
				c.prodFiles++
			}
			return nil
		})
	}

	for pkg, c := range counts {
		if c.prodFiles > 14 {
			rep.Hints = append(rep.Hints, fmt.Sprintf(
				"[%s]: package contains %d non-test .go files; verify files are grouped by cohesive domain ownership rather than per-feature/helper splits",
				pkg, c.prodFiles,
			))
		}
		if c.testFiles > 10 {
			rep.Hints = append(rep.Hints, fmt.Sprintf(
				"[%s]: package contains %d *_test.go files; prefer extending existing contract test suites over adding separate test files",
				pkg, c.testFiles,
			))
		}
	}
}

// --- Dual-DB (SQLite vs PostgreSQL) Migration Symmetry ---

type columnSpec struct {
	name    string
	notNull bool
}

type indexSpec struct {
	name   string
	table  string
	unique bool
}

type schemaSpec struct {
	tables  map[string][]columnSpec
	indexes map[string]indexSpec
}

func checkMigrationsSymmetry(root string, rep *Report) {
	sqDir := filepath.Join(root, "internal", "infra", "db", "migrations", "sqlite")
	pgDir := filepath.Join(root, "internal", "infra", "db", "migrations", "postgres")
	if _, err := os.Stat(sqDir); err != nil {
		return
	}

	sqFiles, err1 := listSQLFiles(sqDir)
	pgFiles, err2 := listSQLFiles(pgDir)
	if err1 != nil || err2 != nil {
		rep.Violations = append(rep.Violations, fmt.Sprintf(
			"[internal/infra/db/migrations]: failed to read sqlite/postgres migration directories: %v / %v",
			err1, err2,
		))
		return
	}

	if strings.Join(sqFiles, ",") != strings.Join(pgFiles, ",") {
		rep.Violations = append(rep.Violations, fmt.Sprintf(
			"[internal/infra/db/migrations]: sqlite (%v) and postgres (%v) migration filenames must mirror 1:1",
			sqFiles, pgFiles,
		))
		return
	}

	sqSchema, err := loadSQLiteSchemaFromMigrations(sqDir, sqFiles)
	if err != nil {
		rep.Violations = append(rep.Violations, fmt.Sprintf(
			"[internal/infra/db/migrations/sqlite]: failed executing SQLite migrations in-memory: %v",
			err,
		))
		return
	}

	pgSchema, err := parsePostgresSchemaFromMigrations(pgDir, pgFiles)
	if err != nil {
		rep.Violations = append(rep.Violations, fmt.Sprintf(
			"[internal/infra/db/migrations/postgres]: failed parsing PostgreSQL migrations: %v",
			err,
		))
		return
	}

	allTables := make(map[string]bool)
	for t := range sqSchema.tables {
		allTables[t] = true
	}
	for t := range pgSchema.tables {
		allTables[t] = true
	}
	for tbl := range allTables {
		sqCols, okSQ := sqSchema.tables[tbl]
		pgCols, okPG := pgSchema.tables[tbl]
		if !okSQ || !okPG {
			rep.Violations = append(rep.Violations, fmt.Sprintf(
				"[internal/infra/db/migrations]: table %q exists in sqlite=%v postgres=%v (both dialects must define identical tables)",
				tbl, okSQ, okPG,
			))
			continue
		}
		if len(sqCols) != len(pgCols) {
			rep.Violations = append(rep.Violations, fmt.Sprintf(
				"[internal/infra/db/migrations]: table %q column count mismatch (sqlite=%d vs postgres=%d)",
				tbl, len(sqCols), len(pgCols),
			))
			continue
		}
		for i := range sqCols {
			if sqCols[i].name != pgCols[i].name {
				rep.Violations = append(rep.Violations, fmt.Sprintf(
					"[internal/infra/db/migrations]: table %q column #%d mismatch (sqlite=%q vs postgres=%q)",
					tbl, i+1, sqCols[i].name, pgCols[i].name,
				))
			} else if sqCols[i].notNull != pgCols[i].notNull {
				rep.Violations = append(rep.Violations, fmt.Sprintf(
					"[internal/infra/db/migrations]: table %q column %q NOT NULL mismatch (sqlite=%v vs postgres=%v)",
					tbl, sqCols[i].name, sqCols[i].notNull, pgCols[i].notNull,
				))
			}
		}
	}

	allIdx := make(map[string]bool)
	for k := range sqSchema.indexes {
		allIdx[k] = true
	}
	for k := range pgSchema.indexes {
		allIdx[k] = true
	}
	for idx := range allIdx {
		sqIdx, okSQ := sqSchema.indexes[idx]
		pgIdx, okPG := pgSchema.indexes[idx]
		if !okSQ || !okPG {
			rep.Violations = append(rep.Violations, fmt.Sprintf(
				"[internal/infra/db/migrations]: index %q exists in sqlite=%v postgres=%v",
				idx, okSQ, okPG,
			))
			continue
		}
		if sqIdx.table != pgIdx.table || sqIdx.unique != pgIdx.unique {
			rep.Violations = append(rep.Violations, fmt.Sprintf(
				"[internal/infra/db/migrations]: index %q definition mismatch (sqlite=%+v vs postgres=%+v)",
				idx, sqIdx, pgIdx,
			))
		}
	}
}

func listSQLFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

func loadSQLiteSchemaFromMigrations(dir string, files []string) (schemaSpec, error) {
	spec := schemaSpec{
		tables:  make(map[string][]columnSpec),
		indexes: make(map[string]indexSpec),
	}
	conn, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return spec, err
	}
	defer func() { _ = conn.Close() }()

	for _, name := range files {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return spec, err
		}
		if _, err := conn.Exec(string(raw)); err != nil {
			return spec, fmt.Errorf("%s: %w", name, err)
		}
	}

	rows, err := conn.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return spec, err
	}
	var tables []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			_ = rows.Close()
			return spec, err
		}
		tables = append(tables, t)
	}
	_ = rows.Close()

	for _, tbl := range tables {
		cRows, err := conn.Query(fmt.Sprintf("PRAGMA table_info(%s)", tbl))
		if err != nil {
			return spec, err
		}
		var cols []columnSpec
		for cRows.Next() {
			var cid, notNull, pk int
			var cname, ctype string
			var dflt sql.NullString
			if err := cRows.Scan(&cid, &cname, &ctype, &notNull, &dflt, &pk); err != nil {
				_ = cRows.Close()
				return spec, err
			}
			cols = append(cols, columnSpec{
				name:    strings.ToLower(cname),
				notNull: notNull != 0 || pk > 0,
			})
		}
		_ = cRows.Close()
		spec.tables[strings.ToLower(tbl)] = cols

		iRows, err := conn.Query(fmt.Sprintf("PRAGMA index_list(%s)", tbl))
		if err != nil {
			return spec, err
		}
		for iRows.Next() {
			var seq, unique, partial int
			var iname, origin string
			if err := iRows.Scan(&seq, &iname, &unique, &origin, &partial); err != nil {
				_ = iRows.Close()
				return spec, err
			}
			if origin == "c" && !strings.HasPrefix(iname, "sqlite_") {
				lowerIdx := strings.ToLower(iname)
				spec.indexes[lowerIdx] = indexSpec{
					name:   lowerIdx,
					table:  strings.ToLower(tbl),
					unique: unique != 0,
				}
			}
		}
		_ = iRows.Close()
	}
	return spec, nil
}

var (
	pgCreateTableRe = regexp.MustCompile(`(?is)CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([a-zA-Z0-9_]+)\s*\((.*?)\)\s*;`)
	pgCreateIndexRe = regexp.MustCompile(`(?is)CREATE\s+(UNIQUE\s+)?INDEX\s+(?:IF\s+NOT\s+EXISTS\s+)?([a-zA-Z0-9_]+)\s+ON\s+([a-zA-Z0-9_]+)\s*\(`)
	pgTablePKRe     = regexp.MustCompile(`(?is)^(?:CONSTRAINT\s+[a-zA-Z0-9_]+\s+)?PRIMARY\s+KEY\s*\(([^)]+)\)`)
)

func parsePostgresSchemaFromMigrations(dir string, files []string) (schemaSpec, error) {
	spec := schemaSpec{
		tables:  make(map[string][]columnSpec),
		indexes: make(map[string]indexSpec),
	}
	for _, name := range files {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return spec, err
		}
		cleaned := stripSQLComments(string(raw))

		for _, m := range pgCreateTableRe.FindAllStringSubmatch(cleaned, -1) {
			tbl := strings.ToLower(m[1])
			items := splitTopLevelComma(m[2])
			var cols []columnSpec
			pkCols := make(map[string]bool)
			for _, item := range items {
				trimmed := strings.TrimSpace(item)
				if trimmed == "" {
					continue
				}
				if pkm := pgTablePKRe.FindStringSubmatch(trimmed); len(pkm) == 2 {
					for _, p := range strings.Split(pkm[1], ",") {
						pkCols[strings.ToLower(strings.Trim(p, " \t\r\n\""))] = true
					}
					continue
				}
				upper := strings.ToUpper(trimmed)
				if strings.HasPrefix(upper, "UNIQUE") ||
					strings.HasPrefix(upper, "FOREIGN ") ||
					strings.HasPrefix(upper, "CHECK") ||
					strings.HasPrefix(upper, "CONSTRAINT ") {
					continue
				}
				fields := strings.Fields(trimmed)
				if len(fields) < 2 {
					continue
				}
				colName := strings.ToLower(strings.Trim(fields[0], `"`))
				notNull := strings.Contains(upper, "NOT NULL") || strings.Contains(upper, "PRIMARY KEY")
				cols = append(cols, columnSpec{name: colName, notNull: notNull})
			}
			for i := range cols {
				if pkCols[cols[i].name] {
					cols[i].notNull = true
				}
			}
			spec.tables[tbl] = cols
		}

		for _, m := range pgCreateIndexRe.FindAllStringSubmatch(cleaned, -1) {
			unique := strings.TrimSpace(m[1]) != ""
			idxName := strings.ToLower(m[2])
			tblName := strings.ToLower(m[3])
			spec.indexes[idxName] = indexSpec{
				name:   idxName,
				table:  tblName,
				unique: unique,
			}
		}
	}
	return spec, nil
}

func stripSQLComments(s string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if idx := strings.Index(line, "--"); idx >= 0 {
			lines[i] = line[:idx]
		}
	}
	return strings.Join(lines, "\n")
}

func splitTopLevelComma(s string) []string {
	var out []string
	depth := 0
	inQuote := false
	start := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '\'' {
			inQuote = !inQuote
			continue
		}
		if inQuote {
			continue
		}
		switch ch {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// --- Go AST Domain & Concurrency Invariants ---

func checkGoASTInvariants(root string, rep *Report) {
	fset := token.NewFileSet()
	scanRoots := []string{"internal", "desktop", "cmd"}

	for _, sub := range scanRoots {
		absSub := filepath.Join(root, sub)
		if _, err := os.Stat(absSub); err != nil {
			continue
		}
		_ = filepath.WalkDir(absSub, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".go") {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			if strings.Contains(rel, "/internal/store/") {
				return nil
			}

			fileAST, parseErr := parser.ParseFile(fset, path, nil, 0)
			if parseErr != nil {
				rep.Violations = append(rep.Violations, fmt.Sprintf("[%s]: parse error: %v", rel, parseErr))
				return nil
			}

			isTest := strings.HasSuffix(rel, "_test.go")
			if isTest {
				checkTestNoLongSleep(fset, fileAST, rel, rep)
				return nil
			}

			if strings.HasPrefix(rel, "internal/billing/") ||
				strings.HasPrefix(rel, "internal/usecase/commerce/") ||
				strings.HasPrefix(rel, "internal/usecase/adminops/") {
				checkMoneyNoFloat(fset, fileAST, rel, rep)
			}

			if strings.HasPrefix(rel, "internal/") {
				checkNoNetworkOrBroadcastInTx(fset, fileAST, rel, rep)
			}

			if strings.HasPrefix(rel, "internal/audit/") {
				checkAuditAppendOnlyAST(fset, fileAST, rel, rep)
			}

			if strings.HasPrefix(rel, "internal/transport/admin/") {
				checkAdminWriteViaUseCase(fset, fileAST, rel, rep)
			}

			if strings.HasPrefix(rel, "internal/infra/telemetry/") {
				checkTelemetryLowCardinality(fset, fileAST, rel, rep)
			}

			if !strings.HasPrefix(rel, "internal/infra/db/") {
				checkNoRawSQLOutsideDBInfra(fset, fileAST, rel, rep)
			}

			return nil
		})
	}
}

func checkMoneyNoFloat(fset *token.FileSet, f *ast.File, rel string, rep *Report) {
	inBilling := strings.HasPrefix(rel, "internal/billing/")

	isFloatTypeExpr := func(expr ast.Expr) bool {
		ident, ok := expr.(*ast.Ident)
		return ok && (ident.Name == "float32" || ident.Name == "float64")
	}
	isAllowedGroupMultName := func(name string) bool {
		if !inBilling {
			return false
		}
		lower := strings.ToLower(name)
		return strings.Contains(lower, "groupmultiplier") || lower == "mult"
	}

	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok || st.Fields == nil {
					continue
				}
				for _, field := range st.Fields.List {
					if !isFloatTypeExpr(field.Type) {
						continue
					}
					for _, name := range field.Names {
						if !isAllowedGroupMultName(name.Name) {
							pos := fset.Position(name.Pos())
							rep.Violations = append(rep.Violations, fmt.Sprintf(
								"[%s:%d]: float field %s.%s is forbidden in billing/commerce/adminops; use int64 fixed-point units or decimal string rates",
								rel, pos.Line, ts.Name.Name, name.Name,
							))
						}
					}
				}
			}

		case *ast.FuncDecl:
			floatVars := make(map[string]bool)
			if d.Type.Params != nil {
				for _, field := range d.Type.Params.List {
					if isFloatTypeExpr(field.Type) {
						for _, name := range field.Names {
							floatVars[name.Name] = true
							if !isAllowedGroupMultName(name.Name) {
								pos := fset.Position(name.Pos())
								rep.Violations = append(rep.Violations, fmt.Sprintf(
									"[%s:%d]: float parameter %q in %s is forbidden; use int64 fixed-point units or *big.Rat",
									rel, pos.Line, name.Name, d.Name.Name,
								))
							}
						}
					}
				}
			}
			if d.Type.Results != nil {
				for _, field := range d.Type.Results.List {
					if isFloatTypeExpr(field.Type) {
						pos := fset.Position(field.Pos())
						rep.Violations = append(rep.Violations, fmt.Sprintf(
							"[%s:%d]: float return value in %s is forbidden; return int64 fixed-point units or *big.Rat",
							rel, pos.Line, d.Name.Name,
						))
					}
				}
			}
			if d.Body == nil {
				continue
			}

			ast.Inspect(d.Body, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.ValueSpec:
					if isFloatTypeExpr(node.Type) {
						for _, name := range node.Names {
							floatVars[name.Name] = true
							if !isAllowedGroupMultName(name.Name) {
								pos := fset.Position(name.Pos())
								rep.Violations = append(rep.Violations, fmt.Sprintf(
									"[%s:%d]: float variable %q is forbidden in billing/commerce/adminops",
									rel, pos.Line, name.Name,
								))
							}
						}
					}
				case *ast.AssignStmt:
					for i, rhs := range node.Rhs {
						if lit, ok := rhs.(*ast.BasicLit); ok && lit.Kind == token.FLOAT {
							if i < len(node.Lhs) {
								if id, ok := node.Lhs[i].(*ast.Ident); ok {
									floatVars[id.Name] = true
									if !isAllowedGroupMultName(id.Name) && !strings.Contains(strings.ToLower(id.Name), "groupmult") {
										pos := fset.Position(lit.Pos())
										rep.Violations = append(rep.Violations, fmt.Sprintf(
											"[%s:%d]: float literal %s assigned to %q is forbidden in billing/commerce/adminops; use *big.Rat decimal strings or int64 units",
											rel, pos.Line, lit.Value, id.Name,
										))
									}
								}
							}
						}
					}
				case *ast.CallExpr:
					if id, ok := node.Fun.(*ast.Ident); ok && (id.Name == "float64" || id.Name == "float32") {
						pos := fset.Position(node.Pos())
						rep.Violations = append(rep.Violations, fmt.Sprintf(
							"[%s:%d]: %s(...) conversion is forbidden in billing/commerce/adminops; use *big.Rat and centralized toLedgerUnits",
							rel, pos.Line, id.Name,
						))
					}
				case *ast.BinaryExpr:
					switch node.Op {
					case token.ADD, token.SUB, token.MUL, token.QUO, token.REM:
						if exprUsesFloat(node.X, floatVars) || exprUsesFloat(node.Y, floatVars) {
							pos := fset.Position(node.Pos())
							rep.Violations = append(rep.Violations, fmt.Sprintf(
								"[%s:%d]: floating-point arithmetic (%s) is forbidden in billing/commerce/adminops; use *big.Rat exact arithmetic",
								rel, pos.Line, node.Op.String(),
							))
						}
					}
				}
				return true
			})
		}
	}
}

func exprUsesFloat(expr ast.Expr, floatVars map[string]bool) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.BasicLit:
			if v.Kind == token.FLOAT {
				found = true
				return false
			}
		case *ast.Ident:
			if floatVars[v.Name] {
				found = true
				return false
			}
		case *ast.CallExpr:
			if id, ok := v.Fun.(*ast.Ident); ok && (id.Name == "float64" || id.Name == "float32") {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func checkNoNetworkOrBroadcastInTx(fset *token.FileSet, f *ast.File, rel string, rep *Report) {
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "InTx" {
			return true
		}
		for _, arg := range call.Args {
			fnLit, ok := arg.(*ast.FuncLit)
			if !ok || fnLit.Body == nil {
				continue
			}
			inspectTxBody(fset, fnLit.Body, rel, rep)
		}
		return true
	})
}

func inspectTxBody(fset *token.FileSet, body *ast.BlockStmt, rel string, rep *Report) {
	forbiddenAlways := map[string]string{
		"ExecuteStream":      "upstream stream execution inside db.Tx holds locks during network I/O",
		"RoundTrip":          "HTTP RoundTrip inside db.Tx holds locks during network I/O",
		"Dial":               "network Dial inside db.Tx holds locks during network I/O",
		"DialContext":        "network DialContext inside db.Tx holds locks during network I/O",
		"Publish":            "event bus Publish inside db.Tx publishes uncommitted state; broadcast strictly AFTER InTx returns",
		"publishAfterCommit": "publishAfterCommit must only be called AFTER InTx commits",
		"NotifyChanged":      "snapshot NotifyChanged must only be called AFTER InTx commits",
	}
	httpMethods := map[string]bool{"Do": true, "Get": true, "Post": true, "PostForm": true, "Head": true}

	ast.Inspect(body, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := c.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		mName := sel.Sel.Name
		if reason, bad := forbiddenAlways[mName]; bad {
			pos := fset.Position(c.Pos())
			rep.Violations = append(rep.Violations, fmt.Sprintf("[%s:%d]: forbidden call %q inside InTx closure (%s)", rel, pos.Line, mName, reason))
			return true
		}
		if httpMethods[mName] && receiverLooksLikeHTTPClient(sel.X) {
			pos := fset.Position(c.Pos())
			rep.Violations = append(rep.Violations, fmt.Sprintf(
				"[%s:%d]: forbidden HTTP client call %q inside InTx closure; release DB transaction before external network I/O",
				rel, pos.Line, mName,
			))
		}
		return true
	})
}

func receiverLooksLikeHTTPClient(expr ast.Expr) bool {
	var name string
	switch v := expr.(type) {
	case *ast.Ident:
		name = v.Name
	case *ast.SelectorExpr:
		name = v.Sel.Name
	}
	lower := strings.ToLower(name)
	return lower == "http" ||
		strings.Contains(lower, "client") ||
		strings.Contains(lower, "provider") ||
		strings.Contains(lower, "runner")
}

func checkAuditAppendOnlyAST(fset *token.FileSet, f *ast.File, rel string, rep *Report) {
	badPrefixes := []string{"Update", "Delete", "Remove", "Purge", "Truncate", "Drop", "Modify", "Edit"}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || !ast.IsExported(fn.Name.Name) {
			continue
		}
		for _, pre := range badPrefixes {
			if strings.HasPrefix(fn.Name.Name, pre) {
				pos := fset.Position(fn.Pos())
				rep.Violations = append(rep.Violations, fmt.Sprintf(
					"[%s:%d]: exported mutation %q violates append-only internal/audit contract (ARCHITECTURE.md Section 8.2)",
					rel, pos.Line, fn.Name.Name,
				))
			}
		}
	}
}

func checkAuditSQLAppendOnly(root string, rep *Report) {
	paths := []string{
		"internal/audit/internal/store/sqlite/queries.sql",
		"internal/audit/internal/store/postgres/queries.sql",
	}
	for _, rel := range paths {
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			continue
		}
		if m := auditMutationSQLPattern.FindString(string(raw)); m != "" {
			rep.Violations = append(rep.Violations, fmt.Sprintf(
				"[%s]: SQL mutation %q on audit_logs is forbidden; audit_logs is strictly append-only",
				rel, m,
			))
		}
	}
}

func checkAdminWriteViaUseCase(fset *token.FileSet, f *ast.File, rel string, rep *Report) {
	readOnlyDomains := map[string]bool{
		"routing": true,
		"billing": true,
		"audit":   true,
	}
	allowedPrefixes := []string{"Get", "List", "Query", "Lookup", "Has", "Count"}

	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		method := sel.Sel.Name
		var domainField string
		switch recv := sel.X.(type) {
		case *ast.SelectorExpr:
			domainField = recv.Sel.Name
		case *ast.Ident:
			domainField = recv.Name
		}
		if !readOnlyDomains[domainField] {
			return true
		}
		allowed := false
		for _, pre := range allowedPrefixes {
			if strings.HasPrefix(method, pre) && !strings.HasSuffix(method, "Tx") {
				allowed = true
				break
			}
		}
		if !allowed {
			pos := fset.Position(call.Pos())
			rep.Violations = append(rep.Violations, fmt.Sprintf(
				"[%s:%d]: transport/admin must not invoke write method %s.%s directly; route mutations through usecase/adminops or usecase/commerce for atomic audit & post-commit broadcast",
				rel, pos.Line, domainField, method,
			))
		}
		return true
	})
}

func checkTelemetryLowCardinality(fset *token.FileSet, f *ast.File, rel string, rep *Report) {
	ast.Inspect(f, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		unquoted, err := strconv.Unquote(lit.Value)
		if err != nil {
			unquoted = lit.Value
		}
		lower := strings.ToLower(unquoted)
		for _, bad := range highCardinalityMetricLabels {
			if strings.Contains(lower, bad) {
				pos := fset.Position(lit.Pos())
				rep.Violations = append(rep.Violations, fmt.Sprintf(
					"[%s:%d]: high-cardinality Prometheus label %q is forbidden in telemetry metrics (ARCHITECTURE.md Section 8.3)",
					rel, pos.Line, strings.TrimSuffix(bad, "="),
				))
			}
		}
		return true
	})
}

func checkNoRawSQLOutsideDBInfra(fset *token.FileSet, f *ast.File, rel string, rep *Report) {
	alwaysForbiddenSQLCalls := map[string]bool{
		"ExecContext":     true,
		"QueryContext":    true,
		"QueryRowContext": true,
		"QueryRow":        true,
	}

	ast.Inspect(f, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			sel, ok := node.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			method := sel.Sel.Name
			if alwaysForbiddenSQLCalls[method] || ((method == "Exec" || method == "Query") && receiverLooksLikeSQLHandle(sel.X)) {
				pos := fset.Position(node.Pos())
				rep.Violations = append(rep.Violations, fmt.Sprintf(
					"[%s:%d]: direct database/sql call %q is forbidden outside internal/infra/db and sqlc stores; define queries in queries.sql and run 'mise run generate:sql'",
					rel, pos.Line, method,
				))
			}
		case *ast.BasicLit:
			if node.Kind != token.STRING {
				return true
			}
			unquoted, err := strconv.Unquote(node.Value)
			if err != nil {
				return true
			}
			if m := rawSQLStatementPattern.FindString(unquoted); m != "" {
				pos := fset.Position(node.Pos())
				rep.Violations = append(rep.Violations, fmt.Sprintf(
					"[%s:%d]: raw SQL literal (%q) is forbidden outside internal/infra/db and sqlc stores; keep DDL in migrations/*.sql and queries in queries.sql",
					rel, pos.Line, strings.TrimSpace(m),
				))
			}
		}
		return true
	})
}

func receiverLooksLikeSQLHandle(expr ast.Expr) bool {
	switch v := expr.(type) {
	case *ast.Ident:
		lower := strings.ToLower(v.Name)
		return lower == "db" || lower == "tx" || lower == "sqldb" || lower == "rawdb" || lower == "coredb"
	case *ast.SelectorExpr:
		lower := strings.ToLower(v.Sel.Name)
		return lower == "db" || lower == "tx" || lower == "sqldb" || lower == "coredb"
	case *ast.CallExpr:
		if sel, ok := v.Fun.(*ast.SelectorExpr); ok {
			return sel.Sel.Name == "DB" || sel.Sel.Name == "SQLTx"
		}
	}
	return false
}

func checkTestNoLongSleep(fset *token.FileSet, f *ast.File, rel string, rep *Report) {
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Sleep" {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok || id.Name != "time" {
			return true
		}
		usesSecondOrMore := false
		ast.Inspect(call.Args[0], func(argNode ast.Node) bool {
			s, ok := argNode.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := s.X.(*ast.Ident); ok && pkg.Name == "time" {
				if s.Sel.Name == "Second" || s.Sel.Name == "Minute" || s.Sel.Name == "Hour" {
					usesSecondOrMore = true
					return false
				}
			}
			return true
		})
		if usesSecondOrMore {
			pos := fset.Position(call.Pos())
			rep.Violations = append(rep.Violations, fmt.Sprintf(
				"[%s:%d]: time.Sleep with >=1s duration is forbidden in tests; use channels, fake Now clocks, or short (<50ms) deadline polling",
				rel, pos.Line,
			))
		}
		return true
	})
}

// --- Secret Leak Scanner ---

func checkSecrets(root string, rep *Report) {
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			switch name {
			case ".git", "node_modules", "dist", "build", ".pnpm-store", ".idea":
				return filepath.SkipDir
			}
			return nil
		}
		switch name {
		case "pnpm-lock.yaml", "go.sum":
			return nil
		}
		ext := strings.ToLower(filepath.Ext(name))
		switch ext {
		case ".png", ".ico", ".jpg", ".jpeg", ".gif", ".webp", ".woff", ".woff2", ".icns", ".dmg", ".exe", ".so", ".dylib":
			return nil
		}
		info, sErr := d.Info()
		if sErr != nil || info.Size() > 2<<20 {
			return nil
		}
		raw, rErr := os.ReadFile(path)
		if rErr != nil {
			return nil
		}
		content := string(raw)
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		for _, pat := range secretPatterns {
			if pat.re.MatchString(content) {
				rep.Violations = append(rep.Violations, fmt.Sprintf(
					"[%s]: detected high-risk credential pattern (%s); replace with clearly synthetic test placeholders",
					rel, pat.name,
				))
			}
		}
		return nil
	})
}
