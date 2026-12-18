package experiment

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"dfs-eval/internal/manifest"
	"dfs-eval/internal/preflight"
)

type BundleSource struct{ TasksDir, BaseImage, CLI, Skills string }
type BundlePin string
type frozenFile struct {
	Data       []byte
	Executable bool
}
type FrozenBundle struct {
	Spec  manifest.TaskSpec
	Task  TaskBundle
	Files map[string]frozenFile
	DFS   map[string]frozenFile `json:",omitempty"`
}

func assetHash(data []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(data)) }

// Pin is for trusted preparation only. Admission always receives a prior pin.
func (f FrozenBundle) Pin() BundlePin {
	raw, err := json.Marshal(f)
	if err != nil {
		return ""
	}
	return BundlePin("bundle/1:" + assetHash(raw))
}
func VerifyFrozen(bundle FrozenBundle, pin BundlePin) error {
	if pin == "" || bundle.Pin() != pin {
		return fmt.Errorf("missing or mismatched frozen bundle pin: %s", bundle.Spec.ID)
	}
	return nil
}

func FreezeBundle(spec manifest.TaskSpec, source BundleSource) (FrozenBundle, error) {
	var f FrozenBundle
	if err := validateTaskID(spec.ID); err != nil {
		return f, err
	}
	dir := filepath.Join(source.TasksDir, spec.ID)
	for _, p := range []string{source.TasksDir, dir, filepath.Join(dir, "task_bundle.json")} {
		info, err := os.Lstat(p)
		if err != nil {
			return f, err
		}
		if info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return f, fmt.Errorf("unsafe bundle path %q", p)
		}
	}
	backend := HarborLiveBackend{cfg: LiveBackendConfig{TasksDir: source.TasksDir}}
	tb, _, err := backend.loadTaskBundle(spec.ID)
	if err != nil {
		return f, err
	}
	if !filepath.IsLocal(tb.RepoDir) || filepath.Clean(tb.RepoDir) != tb.RepoDir || strings.TrimSpace(tb.ExistingTestCmd) == "" || assetHash([]byte(tb.Prompt)) != spec.PromptDigest || assetHash([]byte(tb.HiddenVerifySh)) != spec.HiddenVerifierHash {
		return f, fmt.Errorf("invalid task assets: %s", spec.ID)
	}
	if tb.AgentImage == "" {
		tb.AgentImage = source.BaseImage
	}
	for _, ref := range []string{tb.AgentImage, tb.VerifierImage} {
		if ref != "" && (!backendDockerRefRe.MatchString(ref) || strings.Contains(ref, "..")) {
			return f, fmt.Errorf("invalid image reference")
		}
	}
	f = FrozenBundle{Spec: spec, Task: tb}
	root := filepath.Join(dir, tb.RepoDir)
	for parent := filepath.Dir(root); parent != filepath.Clean(dir); parent = filepath.Dir(parent) {
		if filepath.Dir(parent) == parent {
			return f, fmt.Errorf("outside bundle")
		}
		info, err := os.Lstat(parent)
		if err != nil {
			return f, err
		}
		if !info.IsDir() || info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return f, fmt.Errorf("unsafe repository ancestor")
		}
	}
	f.Files, err = freezeTree(root)
	if err != nil {
		return FrozenBundle{}, err
	}
	if source.CLI != "" || source.Skills != "" {
		f.DFS, err = freezeDFS(source.CLI, source.Skills)
		if err != nil {
			return FrozenBundle{}, err
		}
	}
	return f, nil
}

func freezeDFS(cli, skills string) (map[string]frozenFile, error) {
	for _, root := range []string{cli, skills} {
		info, err := os.Lstat(root)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() || info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return nil, fmt.Errorf("unsafe DFS directory")
		}
	}
	files := map[string]frozenFile{}
	stage := func(src, prefix string) error {
		tree, err := freezeTree(src)
		if err != nil {
			return err
		}
		for path, f := range tree {
			files[prefix+"/"+path] = f
		}
		return nil
	}
	if err := stage(filepath.Join(cli, "dfs_cli"), "dfs_cli"); err != nil {
		return nil, err
	}
	dirs, err := os.ReadDir(skills)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, dir := range dirs {
		if !strings.HasPrefix(dir.Name(), "dfs-") {
			continue
		}
		if err := checkFrozenPath(dir.Name(), dir.Type(), seen); err != nil {
			return nil, err
		}
		if !dir.IsDir() {
			return nil, fmt.Errorf("invalid skill directory")
		}
		if err := stage(filepath.Join(skills, dir.Name()), "dfs_skills/"+dir.Name()); err != nil {
			return nil, err
		}
	}
	if len(seen) == 0 {
		return nil, fmt.Errorf("no frozen skills")
	}
	return files, nil
}

func freezeTree(root string) (map[string]frozenFile, error) {
	files := map[string]frozenFile{}
	seen := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "." && d.IsDir() {
			return nil
		}
		if err := checkFrozenPath(rel, d.Type(), seen); err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".venv", ".pytest_cache", "__pycache__":
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("non-file %q", rel)
		}
		if strings.HasSuffix(rel, ".pyc") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[rel] = frozenFile{data, info.Mode()&0111 != 0}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("empty baseline")
	}
	return files, nil
}

func (f FrozenBundle) stage(dst string) error {
	for rel, file := range f.Files {
		p := filepath.Join(dst, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			return err
		}
		mode := fs.FileMode(0600)
		if file.Executable {
			mode = 0700
		}
		if err := os.WriteFile(p, file.Data, mode); err != nil {
			return err
		}
	}
	return nil
}

type admittedBundle struct {
	bundle FrozenBundle
	pin    BundlePin
}

func (b *HarborLiveBackend) admit(m manifest.Manifest, a preflight.Report) (*HarborLiveBackend, error) {
	if len(a.BundlePins) != len(m.Tasks) || len(b.cfg.TrustedPins) != len(m.Tasks) {
		return nil, fmt.Errorf("%w: incomplete bundle selection", ErrPreflightRequired)
	}
	if b.cfg.DFSCLISrcDir == "" || b.cfg.DFSSkillsDir == "" {
		return nil, fmt.Errorf("%w: DFS inputs required", ErrPreflightRequired)
	}
	copyBackend := *b
	copyBackend.assets = map[string]admittedBundle{}
	for _, s := range m.Tasks {
		pin := b.cfg.TrustedPins[s.ID]
		if pin == "" || a.BundlePins[s.ID] != string(pin) {
			return nil, fmt.Errorf("%w: stale bundle admission %s", ErrPreflightRequired, s.ID)
		}
		f, err := FreezeBundle(s, BundleSource{b.cfg.TasksDir, b.cfg.BaseImage, b.cfg.DFSCLISrcDir, b.cfg.DFSSkillsDir})
		if err != nil {
			return nil, err
		}
		if err := VerifyFrozen(f, pin); err != nil {
			return nil, err
		}
		copyBackend.assets[s.ID] = admittedBundle{f, pin}
	}
	return &copyBackend, nil
}
func (b *HarborLiveBackend) verified(id string) (FrozenBundle, error) {
	a := b.assets[id]
	return a.bundle, VerifyFrozen(a.bundle, a.pin)
}

func checkFrozenPath(rel string, mode fs.FileMode, seen map[string]bool) error {
	key := strings.ToLower(rel)
	if strings.Contains(rel, ":") || strings.TrimRight(filepath.Base(rel), " .") != filepath.Base(rel) || seen[key] || strings.Contains(rel, "\\") || mode&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return fmt.Errorf("unsafe or colliding path %q", rel)
	}
	seen[key] = true

	return nil
}
