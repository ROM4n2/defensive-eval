package main

import (
	"bytes"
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

		// Legacy monolith ban: match path prefixes, path segments, exact basenames, and filename stems.
		for _, legacy := range forbiddenLegacyNames {
			if matchesForbiddenLegacy(slash, legacy) {
				violations = append(violations, fmt.Sprintf("forbidden legacy path present: %s (matches %s)", slash, legacy))
			}
		}
		if d.IsDir() {
			return nil
		}

		isGo := strings.HasSuffix(slash, ".go")
		underInternal := strings.HasPrefix(slash, "internal/")
		if !isGo && !underInternal {
			return nil
		}

		raw, err := os.ReadFile(full)
		if err != nil {
			return err
		}
		// Magpie isolation guard (all .go files, plus non-.go assets under internal/).
		if strings.Contains(strings.ToLower(string(raw)), "magpie") && !allowedMagpieFiles[slash] {
			violations = append(violations, fmt.Sprintf("magpie leakage in disallowed file: %s", slash))
		}
		if !isGo {
			return nil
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
	lines, err := countLines("main.go")
	if err != nil || lines <= 0 || lines >= 50 {
		t.Fatalf("main.go must be 1..49 lines, got %d (err=%v)", lines, err)
	}
}

func matchesForbiddenLegacy(slash, legacy string) bool {
	if strings.Contains(legacy, "/") {
		return slash == legacy || strings.HasPrefix(slash, legacy+"/")
	}
	base := filepath.Base(slash)
	if base == legacy {
		return true
	}
	if strings.Contains(legacy, ".") {
		return false
	}
	for _, seg := range strings.Split(slash, "/") {
		if seg == legacy {
			return true
		}
	}
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	stem = strings.TrimSuffix(stem, "_test")
	return stem == legacy
}

func countLines(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	if len(data) == 0 {
		return 0, nil
	}
	n := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		n++
	}
	return n, nil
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

	// 5. Non-.go magpie leakage under internal/.
	tmp5 := t.TempDir()
	write(tmp5, "internal/app/agents/x.yaml", "name: x\nenv:\n  MAGPIE_KEY: secret\n")
	if v := checkArchitecture(tmp5); len(v) == 0 || !strings.Contains(strings.Join(v, " "), "magpie leakage") {
		t.Fatalf("expected non-.go magpie leakage violation, got %v", v)
	}

	// 6. Legacy filename stem (harbor.go) inside an otherwise allowed package.
	tmp6 := t.TempDir()
	write(tmp6, "internal/engine/harbor.go", "package engine\n")
	if v := checkArchitecture(tmp6); len(v) == 0 || !strings.Contains(strings.Join(v, " "), "harbor") {
		t.Fatalf("expected legacy harbor.go stem violation, got %v", v)
	}

	// 7. 50-line main.go without trailing newline must fail line-count guard.
	tmp7 := t.TempDir()
	lines50 := strings.Repeat("// line\n", 49) + "// line50"
	write(tmp7, "main.go", lines50)
	if n, err := countLines(filepath.Join(tmp7, "main.go")); err != nil || n != 50 {
		t.Fatalf("countLines(50 lines, no trailing newline) = %d, %v; want 50, nil", n, err)
	}

	// 8. Missing file must return an error.
	if n, err := countLines(filepath.Join(tmp7, "does-not-exist.go")); err == nil {
		t.Fatalf("countLines(missing) = %d, nil; want error", n)
	}

	// 9. Single line > 64 KiB must succeed without bufio.Scanner token limit failure.
	longLine := "// " + strings.Repeat("x", 128*1024)
	write(tmp7, "long.go", longLine)
	if n, err := countLines(filepath.Join(tmp7, "long.go")); err != nil || n != 1 {
		t.Fatalf("countLines(>64KiB single line) = %d, %v; want 1, nil", n, err)
	}
}
