package app

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"dfs-eval/internal/engine"
)

func TestPiVariantLaunch(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"AGENTS.md", "skills/dfs-debug/SKILL.md", "bin/dfs-cli", "pylib/dfs_cli/data/hooks/pi-stop.ts"} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("test"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, arm := range []string{"A", "B", "C", "D"} {
		t.Run(arm, func(t *testing.T) {
			vc := VariantConfig{Name: arm, Agent: "pi", RequirePiStop: arm == "D"}
			vars := engine.TemplateVars{Prompt: "do not expand $(false)", Model: "test"}
			if arm != "A" {
				vc.Overlay = dir
				vars.OverlayDir = "/overlay"
			}
			if arm == "C" {
				vc.PromptPrefix = "forced"
			}
			vs, _, err := loadVariants(EvalConfig{Variants: []VariantConfig{vc}})
			if err != nil {
				t.Fatal(err)
			}
			cmd, _, _, err := engine.RenderAgentExecution(vs[0].Agent, vars)
			if err != nil {
				t.Fatal(err)
			}
			for arg, want := range map[string]bool{
				"--no-extensions": true, "--no-context-files": true, "--no-skills": arm == "A",
				"/overlay/skills": arm != "A", "/overlay/AGENTS.md": arm != "A",
				"/overlay/pylib/dfs_cli/data/hooks/pi-stop.ts": arm == "D", vars.Prompt: true,
			} {
				if slices.Contains(cmd, arg) != want {
					t.Errorf("argument %q: want present=%t", arg, want)
				}
			}
		})
	}
}
