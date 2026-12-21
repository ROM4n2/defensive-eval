package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"dfs-eval/internal/infra/sandbox"
)

// Task is a language-agnostic, content-frozen evaluation task bundle.
type Task struct {
	ID             string
	Dir            string
	Image          string
	Prompt         string
	VerifyEntry    string
	VerifyCmd      []string
	WorkspaceFiles map[string][]byte
	HiddenFiles    map[string][]byte
	VerifyFiles    map[string][]byte
	GoldPatch      []byte
	Digest         string
	WorkspaceExec  map[string]bool
	HiddenExec     map[string]bool
	Contract       ScoringContract
	ScoringRaw     []byte
}

func isSafeRelPath(p string) bool {
	if p == "" || p == "." || !fs.ValidPath(p) || !filepath.IsLocal(p) || strings.ContainsAny(p, "\\:\x00") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if strings.TrimRight(part, " .") != part {
			return false
		}
		stem, _, _ := strings.Cut(part, ".")
		switch strings.ToUpper(stem) {
		case "CON", "PRN", "AUX", "NUL",
			"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
			"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
			return false
		}
	}
	return true
}

func frozenMode(exec bool) os.FileMode {
	if exec {
		return 0o755
	}
	return 0o644
}

func freezeTree(root string) (map[string][]byte, error) {
	files, _, err := freezeTreeWithModes(root)
	return files, err
}

func freezeTreeWithModes(root string) (map[string][]byte, map[string]bool, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return nil, nil, err
	}
	if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !info.IsDir() {
		return nil, nil, fmt.Errorf("%w: unsafe directory %s", ErrTaskInvalid, root)
	}
	files := map[string][]byte{}
	execs := map[string]bool{}
	seenFold := map[string]string{}
	err = filepath.WalkDir(root, func(full string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, full)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		slash := filepath.ToSlash(rel)
		if !isSafeRelPath(slash) {
			return fmt.Errorf("%w: unsafe path %q", ErrTaskInvalid, slash)
		}
		fold := strings.ToLower(slash)
		if prev, dup := seenFold[fold]; dup && prev != slash {
			return fmt.Errorf("%w: case-colliding paths %q and %q", ErrTaskInvalid, prev, slash)
		}
		seenFold[fold] = slash

		li, err := os.Lstat(full)
		if err != nil {
			return err
		}
		if li.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return fmt.Errorf("%w: symlink or irregular file rejected: %s", ErrTaskInvalid, slash)
		}
		if d.IsDir() {
			return nil
		}
		if !li.Mode().IsRegular() {
			return fmt.Errorf("%w: non-regular file %s", ErrTaskInvalid, slash)
		}
		data, err := os.ReadFile(full)
		if err != nil {
			return err
		}
		files[slash] = data
		if li.Mode().Perm()&0o111 != 0 {
			execs[slash] = true
		}
		return nil
	})
	return files, execs, err
}

func readSafeRegularFile(path string) ([]byte, error) {
	li, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if li.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !li.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: unsafe file %s", ErrTaskInvalid, path)
	}
	return os.ReadFile(path)
}

func writeFrozenMap(dst string, files map[string][]byte, mode os.FileMode) error {
	return writeFrozenMapModes(dst, files, nil, mode)
}

func writeFrozenMapModes(dst string, files map[string][]byte, execs map[string]bool, defaultMode os.FileMode) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, rel := range keys {
		if !isSafeRelPath(rel) {
			return fmt.Errorf("%w: unsafe path %q", ErrTaskInvalid, rel)
		}
		full := filepath.Join(dst, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		mode := defaultMode
		if execs != nil {
			mode = frozenMode(execs[rel])
		}
		if err := os.WriteFile(full, files[rel], mode); err != nil {
			return err
		}
		if err := os.Chmod(full, mode); err != nil {
			return err
		}
	}
	return nil
}

// LoadTask validates and freezes a language-agnostic task directory:
// required: prompt.md, workspace/, verify (or verify.sh);
// optional: hidden/, gold.patch.
func LoadTask(dir string) (Task, error) {
	if strings.TrimSpace(dir) == "" {
		return Task{}, Permanent(fmt.Errorf("%w: empty directory", ErrTaskInvalid))
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return Task{}, Permanent(fmt.Errorf("%w: %v", ErrTaskInvalid, err))
	}
	info, err := os.Lstat(absDir)
	if err != nil || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !info.IsDir() {
		return Task{}, Permanent(fmt.Errorf("%w: invalid task dir %s", ErrTaskInvalid, absDir))
	}
	promptBytes, err := readSafeRegularFile(filepath.Join(absDir, "prompt.md"))
	if err != nil {
		return Task{}, Permanent(fmt.Errorf("%w: read prompt.md: %v", ErrTaskInvalid, err))
	}
	wsFiles, wsExec, err := freezeTreeWithModes(filepath.Join(absDir, "workspace"))
	if err != nil {
		return Task{}, Permanent(fmt.Errorf("%w: freeze workspace: %v", ErrTaskInvalid, err))
	}
	if len(wsFiles) == 0 {
		return Task{}, Permanent(fmt.Errorf("%w: workspace is empty", ErrTaskInvalid))
	}

	var verifyEntry string
	var verifyData []byte
	for _, cand := range []string{"verify", "verify.sh"} {
		data, vErr := readSafeRegularFile(filepath.Join(absDir, cand))
		if vErr == nil {
			verifyEntry = cand
			verifyData = data
			break
		}
		if !errors.Is(vErr, os.ErrNotExist) {
			return Task{}, Permanent(fmt.Errorf("%w: read %s: %v", ErrTaskInvalid, cand, vErr))
		}
	}
	if verifyEntry == "" {
		return Task{}, Permanent(fmt.Errorf("%w: missing verify script (verify or verify.sh)", ErrTaskInvalid))
	}

	var hiddenFiles map[string][]byte
	var hiddenExec map[string]bool
	hiddenDir := filepath.Join(absDir, "hidden")
	if _, hStatErr := os.Lstat(hiddenDir); hStatErr == nil {
		hiddenFiles, hiddenExec, err = freezeTreeWithModes(hiddenDir)
		if err != nil {
			return Task{}, Permanent(fmt.Errorf("%w: freeze hidden: %v", ErrTaskInvalid, err))
		}
	}

	var goldPatch []byte
	goldPath := filepath.Join(absDir, "gold.patch")
	if _, gStatErr := os.Lstat(goldPath); gStatErr == nil {
		goldPatch, err = readSafeRegularFile(goldPath)
		if err != nil {
			return Task{}, Permanent(fmt.Errorf("%w: read gold.patch: %v", ErrTaskInvalid, err))
		}
	}

	var contract ScoringContract
	var scoringRaw []byte
	scoringPath := filepath.Join(absDir, "scoring.json")
	if _, sStatErr := os.Lstat(scoringPath); sStatErr == nil {
		scoringRaw, err = readSafeRegularFile(scoringPath)
		if err != nil {
			return Task{}, Permanent(fmt.Errorf("%w: read scoring.json: %v", ErrTaskInvalid, err))
		}
		contract, err = parseScoringContract(scoringRaw)
		if err != nil {
			return Task{}, Permanent(fmt.Errorf("%w: scoring.json: %v", ErrTaskInvalid, err))
		}
	} else if !errors.Is(sStatErr, os.ErrNotExist) {
		return Task{}, Permanent(fmt.Errorf("%w: stat scoring.json: %v", ErrTaskInvalid, sStatErr))
	}

	t := Task{
		ID:             filepath.Base(absDir),
		Dir:            absDir,
		Prompt:         string(promptBytes),
		VerifyEntry:    verifyEntry,
		VerifyCmd:      []string{"sh", "/verify/" + verifyEntry},
		WorkspaceFiles: wsFiles,
		WorkspaceExec:  wsExec,
		HiddenFiles:    hiddenFiles,
		HiddenExec:     hiddenExec,
		VerifyFiles:    map[string][]byte{verifyEntry: verifyData},
		GoldPatch:      goldPatch,
		Contract:       contract,
		ScoringRaw:     scoringRaw,
	}
	t.Digest = computeTaskDigest(t)
	return t, nil
}

func computeTaskDigest(t Task) string {
	h := sha256.New()
	writeSection := func(label string, data []byte) {
		_, _ = fmt.Fprintf(h, "[%s:%d]\n", label, len(data))
		h.Write(data)
		h.Write([]byte("\n"))
	}
	writeMap := func(label string, m map[string][]byte, execs map[string]bool) {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if execs[k] {
				writeSection(label+":exec:"+k, m[k])
			} else {
				writeSection(label+":"+k, m[k])
			}
		}
	}
	writeSection("prompt", []byte(t.Prompt))
	writeMap("workspace", t.WorkspaceFiles, t.WorkspaceExec)
	writeMap("hidden", t.HiddenFiles, t.HiddenExec)
	writeMap("verify", t.VerifyFiles, nil)
	writeSection("gold", t.GoldPatch)
	if t.ScoringRaw != nil {
		writeSection("scoring", t.ScoringRaw)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// MaterializeWorkspace writes ONLY public workspace files for the Agent container (never hidden/ or verify).
func (t Task) MaterializeWorkspace(dst string) error {
	execs := t.WorkspaceExec
	if execs == nil {
		execs = map[string]bool{}
	}
	return writeFrozenMapModes(dst, t.WorkspaceFiles, execs, 0o644)
}

// MaterializeVerifier constructs a clean workspaceDir (baseline + candidatePatch + hidden/)
// and a read-only verifyDir containing the verify script.
func (t Task) MaterializeVerifier(workspaceDir, verifyDir string, candidatePatch []byte) error {
	wsExec := t.WorkspaceExec
	if wsExec == nil {
		wsExec = map[string]bool{}
	}
	if err := writeFrozenMapModes(workspaceDir, t.WorkspaceFiles, wsExec, 0o644); err != nil {
		return err
	}
	if len(candidatePatch) > 0 {
		if err := sandbox.ApplyPatch(workspaceDir, candidatePatch); err != nil {
			return fmt.Errorf("apply candidate.patch: %w", err)
		}
	}
	if len(t.HiddenFiles) > 0 {
		hExec := t.HiddenExec
		if hExec == nil {
			hExec = map[string]bool{}
		}
		if err := writeFrozenMapModes(workspaceDir, t.HiddenFiles, hExec, 0o644); err != nil {
			return err
		}
	}
	return writeFrozenMapModes(verifyDir, t.VerifyFiles, nil, 0o755)
}

// MaterializeVerifierV2 materializes the v2 isolation layout: a patched workspace,
// a pristine baseline, hidden tests in a separate directory (never in workspace),
// and the read-only verify script directory.
func (t Task) MaterializeVerifierV2(workspaceDir, baselineDir, hiddenDir, verifyDir string, candidatePatch []byte) error {
	wsExec := t.WorkspaceExec
	if wsExec == nil {
		wsExec = map[string]bool{}
	}
	if err := writeFrozenMapModes(baselineDir, t.WorkspaceFiles, wsExec, 0o644); err != nil {
		return err
	}
	if err := writeFrozenMapModes(workspaceDir, t.WorkspaceFiles, wsExec, 0o644); err != nil {
		return err
	}
	if len(candidatePatch) > 0 {
		if err := sandbox.ApplyPatch(workspaceDir, candidatePatch); err != nil {
			return fmt.Errorf("apply candidate.patch: %w", err)
		}
	}
	hExec := t.HiddenExec
	if hExec == nil {
		hExec = map[string]bool{}
	}
	if err := writeFrozenMapModes(hiddenDir, t.HiddenFiles, hExec, 0o644); err != nil {
		return err
	}
	if err := writeFrozenMapModes(verifyDir, t.VerifyFiles, nil, 0o755); err != nil {
		return err
	}
	if len(t.ScoringRaw) > 0 {
		scoringPath := filepath.Join(verifyDir, "scoring.json")
		if err := os.WriteFile(scoringPath, t.ScoringRaw, 0o644); err != nil {
			return err
		}
		return os.Chmod(scoringPath, 0o644)
	}
	return nil
}
