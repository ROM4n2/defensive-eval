package main

import (
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const modulePrefix = "dfs-eval/"

var forbiddenLegacyNames = []string{
	"harbor",
	"evalproc",
	"coordinator",
	"readiness",
	"agent.py",
	"taskpack",
	"internal/core",
	"internal/domain",
	"internal/report",
	"internal/gateway",
	"internal/store",
	"internal/subject",
}

var allowedMagpieFiles = map[string]bool{
	"internal/infra/meter/magpie.go":      true,
	"internal/infra/meter/magpie_test.go": true,
	"internal/app/config.go":              true,
	"internal/app/upstream.go":            true,
	"arch_test.go":                        true,
}

func allowedInternalImports(relDir string) ([]string, bool) {
	switch relDir {
	case ".":
		return []string{"dfs-eval/internal/app"}, true
	case "internal/infra/meter", "internal/infra/sandbox", "internal/infra/store":
		return nil, true // L1: ZERO internal imports (not even siblings)
	case "internal/engine":
		return []string{
			"dfs-eval/internal/infra/meter",
			"dfs-eval/internal/infra/sandbox",
			"dfs-eval/internal/infra/store",
		}, true
	case "internal/app":
		return []string{
			"dfs-eval/internal/engine",
			"dfs-eval/internal/infra/meter",
			"dfs-eval/internal/infra/sandbox",
			"dfs-eval/internal/infra/store",
		}, true
	default:
		return nil, false
	}
}

func checkArchitecture(root string) []string {
	var violations []string
	fset := token.NewFileSet()

	err := filepath.WalkDir(root, func(full string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, full)
		if err != nil {
			return err
		}
		slash := filepath.ToSlash(rel)
		if slash == "." {
			return nil
		}
		if d.IsDir() && (slash == ".git" || slash == ".dfs" || slash == "docs" || slash == "docker" || slash == ".github") {
			return filepath.SkipDir
		}

		// Legacy monolith ban.
		for _, legacy := range forbiddenLegacyNames {
			if slash == legacy || strings.HasPrefix(slash, legacy+"/") || filepath.Base(slash) == legacy {
				violations = append(violations, fmt.Sprintf("forbidden legacy path present: %s (matches %s)", slash, legacy))
			}
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(slash, ".go") {
			return nil
		}

		// Magpie isolation guard.
		raw, err := os.ReadFile(full)
		if err != nil {
			return err
		}
		if strings.Contains(strings.ToLower(string(raw)), "magpie") && !allowedMagpieFiles[slash] {
			violations = append(violations, fmt.Sprintf("magpie leakage in disallowed file: %s", slash))
		}

		// Layer import allowlist.
		relDir := filepath.ToSlash(filepath.Dir(slash))
		allowed, known := allowedInternalImports(relDir)
		if !known {
			violations = append(violations, fmt.Sprintf("unexpected Go package directory outside 3-layer funnel: %s (%s)", relDir, slash))
			return nil
		}
		fileAST, err := parser.ParseFile(fset, full, raw, parser.ImportsOnly)
		if err != nil {
			violations = append(violations, fmt.Sprintf("parse error %s: %v", slash, err))
			return nil
		}
		for _, imp := range fileAST.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			if !strings.HasPrefix(impPath, modulePrefix) {
				continue
			}
			if !slices.Contains(allowed, impPath) {
				violations = append(violations, fmt.Sprintf("forbidden import in %s (layer %s): %s", slash, relDir, impPath))
			}
		}
		return nil
	})
	if err != nil {
		violations = append(violations, fmt.Sprintf("walk failed: %v", err))
	}
	return violations
}

func TestThreeLayerArchitectureAndCompliance(t *testing.T) {
	if violations := checkArchitecture("."); len(violations) > 0 {
		t.Fatalf("ADR-0005 architecture violations:\n- %s", strings.Join(violations, "\n- "))
	}
	// Verify root main.go stays thin (< 50 lines).
	raw, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	lines := strings.Count(string(raw), "\n")
	if lines >= 50 {
		t.Fatalf("main.go must stay < 50 lines, got %d", lines)
	}
}

func TestArchitectureGuardCatchesSyntheticViolations(t *testing.T) {
	write := func(root, rel, content string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. L1 sibling import.
	tmp1 := t.TempDir()
	write(tmp1, "internal/infra/meter/bad.go", "package meter\nimport _ \"dfs-eval/internal/infra/store\"\n")
	if v := checkArchitecture(tmp1); len(v) == 0 || !strings.Contains(strings.Join(v, " "), "forbidden import") {
		t.Fatalf("expected L1 sibling import violation, got %v", v)
	}

	// 2. Legacy Harbor re-introduction.
	tmp2 := t.TempDir()
	write(tmp2, "internal/harbor/agent.py", "# legacy")
	if v := checkArchitecture(tmp2); len(v) == 0 || !strings.Contains(strings.Join(v, " "), "harbor") {
		t.Fatalf("expected legacy harbor violation, got %v", v)
	}

	// 3. Magpie leakage outside magpie.go.
	tmp3 := t.TempDir()
	write(tmp3, "internal/engine/leak.go", "package engine\n// calls magpie\n")
	if v := checkArchitecture(tmp3); len(v) == 0 || !strings.Contains(strings.Join(v, " "), "magpie leakage") {
		t.Fatalf("expected magpie leakage violation, got %v", v)
	}

	// 4. main.go importing L1 directly.
	tmp4 := t.TempDir()
	write(tmp4, "main.go", "package main\nimport _ \"dfs-eval/internal/infra/store\"\nfunc main() {}\n")
	if v := checkArchitecture(tmp4); len(v) == 0 || !strings.Contains(strings.Join(v, " "), "forbidden import") {
		t.Fatalf("expected main.go layer violation, got %v", v)
	}
}
