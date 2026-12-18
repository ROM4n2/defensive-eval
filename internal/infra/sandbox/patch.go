package sandbox

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

var ignoredDirs = map[string]bool{
	".git":          true,
	"__pycache__":   true,
	".pytest_cache": true,
	".mypy_cache":   true,
	".ruff_cache":   true,
}

func checkNoSymlinkMode(mode os.FileMode, rel string) error {
	if mode&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s", ErrSymlinkEscape, rel)
	}
	return nil
}

func isIgnoredPath(rel string) bool {
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		if ignoredDirs[part] {
			return true
		}
		if i == len(parts)-1 && (part == ".DS_Store" || strings.HasSuffix(part, ".pyc")) {
			return true
		}
	}
	return false
}

func isValidPatchRelPath(p string) bool {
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

func collectTreeFiles(root string) (map[string][]byte, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if err := checkNoSymlinkMode(info.Mode(), "."); err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("not a directory: %s", root)
	}

	files := map[string][]byte{}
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
		if isIgnoredPath(slash) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		li, err := os.Lstat(full)
		if err != nil {
			return err
		}
		if err := checkNoSymlinkMode(li.Mode(), slash); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !li.Mode().IsRegular() {
			return fmt.Errorf("%w: irregular file %s", ErrSymlinkEscape, slash)
		}
		data, err := os.ReadFile(full)
		if err != nil {
			return err
		}
		files[slash] = data
		return nil
	})
	return files, err
}

// CopyDir recursively copies regular files from src to dst while rejecting symlinks.
func CopyDir(src, dst string) error {
	files, err := collectTreeFiles(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, rel := range keys {
		if !isValidPatchRelPath(rel) {
			return fmt.Errorf("%w: invalid path %q", ErrPatchFailed, rel)
		}
		target := filepath.Join(dst, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, files[rel], 0o600); err != nil {
			return err
		}
	}
	return nil
}

// DiffPatch produces a deterministic unified diff between baselineDir and workDir,
// excluding .git and Python cache artifacts, and rejecting any symlink.
func DiffPatch(baselineDir, workDir string) ([]byte, error) {
	baseFiles, err := collectTreeFiles(baselineDir)
	if err != nil {
		return nil, err
	}
	workFiles, err := collectTreeFiles(workDir)
	if err != nil {
		return nil, err
	}
	allSet := make(map[string]struct{}, len(baseFiles)+len(workFiles))
	for k := range baseFiles {
		allSet[k] = struct{}{}
	}
	for k := range workFiles {
		allSet[k] = struct{}{}
	}
	paths := make([]string, 0, len(allSet))
	for k := range allSet {
		paths = append(paths, k)
	}
	slices.Sort(paths)

	var out bytes.Buffer
	for _, rel := range paths {
		aData, inA := baseFiles[rel]
		bData, inB := workFiles[rel]
		if inA && inB && bytes.Equal(aData, bData) {
			continue
		}
		if !isValidPatchRelPath(rel) {
			return nil, fmt.Errorf("%w: unsafe path %q", ErrPatchFailed, rel)
		}
		aLabel := "a/" + rel
		bLabel := "b/" + rel
		if !inA {
			aLabel = "/dev/null"
		}
		if !inB {
			bLabel = "/dev/null"
		}
		aLines, aNoNL := splitLinesPreserveNL(aData)
		bLines, bNoNL := splitLinesPreserveNL(bData)
		hunks := buildUnifiedHunks(aLines, aNoNL, bLines, bNoNL, 3)
		if len(hunks) == 0 {
			continue
		}
		fmt.Fprintf(&out, "--- %s\n+++ %s\n", aLabel, bLabel)
		for _, h := range hunks {
			out.WriteString(h)
		}
	}
	return out.Bytes(), nil
}

func splitLinesPreserveNL(data []byte) ([]string, bool) {
	if len(data) == 0 {
		return nil, false
	}
	norm := strings.ReplaceAll(string(data), "\r\n", "\n")
	noNL := !strings.HasSuffix(norm, "\n")
	norm = strings.TrimSuffix(norm, "\n")
	return strings.Split(norm, "\n"), noNL
}

type diffOp struct {
	kind byte // ' ', '-', '+'
	text string
	noNL bool
}

func buildUnifiedHunks(aLines []string, aNoNL bool, bLines []string, bNoNL bool, context int) []string {
	ops := diffLines(aLines, aNoNL, bLines, bNoNL)
	type rangeIdx struct{ start, end int }
	var changes []int
	for i, op := range ops {
		if op.kind != ' ' {
			changes = append(changes, i)
		}
	}
	if len(changes) == 0 {
		return nil
	}
	var groups []rangeIdx
	cur := rangeIdx{max(0, changes[0]-context), min(len(ops), changes[0]+context+1)}
	for _, idx := range changes[1:] {
		s := max(0, idx-context)
		e := min(len(ops), idx+context+1)
		if s <= cur.end {
			cur.end = e
		} else {
			groups = append(groups, cur)
			cur = rangeIdx{s, e}
		}
	}
	groups = append(groups, cur)

	// Precompute 1-based line positions prior to each op index.
	aPos := make([]int, len(ops)+1)
	bPos := make([]int, len(ops)+1)
	ai, bi := 1, 1
	for i, op := range ops {
		aPos[i] = ai
		bPos[i] = bi
		if op.kind == ' ' || op.kind == '-' {
			ai++
		}
		if op.kind == ' ' || op.kind == '+' {
			bi++
		}
	}
	aPos[len(ops)] = ai
	bPos[len(ops)] = bi

	var hunks []string
	for _, g := range groups {
		var aCount, bCount int
		for i := g.start; i < g.end; i++ {
			if ops[i].kind == ' ' || ops[i].kind == '-' {
				aCount++
			}
			if ops[i].kind == ' ' || ops[i].kind == '+' {
				bCount++
			}
		}
		aStart := aPos[g.start]
		bStart := bPos[g.start]
		if aCount == 0 {
			aStart = 0
		}
		if bCount == 0 {
			bStart = 0
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "@@ -%d,%d +%d,%d @@\n", aStart, aCount, bStart, bCount)
		for i := g.start; i < g.end; i++ {
			op := ops[i]
			sb.WriteByte(op.kind)
			sb.WriteString(op.text)
			sb.WriteByte('\n')
			if op.noNL {
				sb.WriteString("\\ No newline at end of file\n")
			}
		}
		hunks = append(hunks, sb.String())
	}
	return hunks
}

func diffLines(a []string, aNoNL bool, b []string, bNoNL bool) []diffOp {
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] &&
		!(prefix == len(a)-1 && aNoNL != bNoNL && prefix == len(b)-1) {
		prefix++
	}
	aEnd, bEnd := len(a), len(b)
	for aEnd > prefix && bEnd > prefix && a[aEnd-1] == b[bEnd-1] &&
		!(aEnd == len(a) && bEnd == len(b) && aNoNL != bNoNL) {
		aEnd--
		bEnd--
	}

	var ops []diffOp
	for i := 0; i < prefix; i++ {
		ops = append(ops, diffOp{' ', a[i], i == len(a)-1 && aNoNL && i == len(b)-1 && bNoNL})
	}

	aMid := a[prefix:aEnd]
	bMid := b[prefix:bEnd]
	m, n := len(aMid), len(bMid)
	if m == 0 || n == 0 || m*n > 4_000_000 {
		for i, line := range aMid {
			ops = append(ops, diffOp{'-', line, prefix+i == len(a)-1 && aNoNL})
		}
		for j, line := range bMid {
			ops = append(ops, diffOp{'+', line, prefix+j == len(b)-1 && bNoNL})
		}
	} else {
		dp := make([][]int, m+1)
		for i := range dp {
			dp[i] = make([]int, n+1)
		}
		for i := m - 1; i >= 0; i-- {
			for j := n - 1; j >= 0; j-- {
				if aMid[i] == bMid[j] {
					dp[i][j] = dp[i+1][j+1] + 1
				} else if dp[i+1][j] >= dp[i][j+1] {
					dp[i][j] = dp[i+1][j]
				} else {
					dp[i][j] = dp[i][j+1]
				}
			}
		}
		i, j := 0, 0
		for i < m || j < n {
			if i < m && j < n && aMid[i] == bMid[j] {
				aLastNoNL := prefix+i == len(a)-1 && aNoNL
				bLastNoNL := prefix+j == len(b)-1 && bNoNL
				if aLastNoNL == bLastNoNL {
					ops = append(ops, diffOp{' ', aMid[i], aLastNoNL})
					i++
					j++
					continue
				}
			}
			if i < m && (j == n || dp[i+1][j] >= dp[i][j+1]) {
				ops = append(ops, diffOp{'-', aMid[i], prefix+i == len(a)-1 && aNoNL})
				i++
			} else {
				ops = append(ops, diffOp{'+', bMid[j], prefix+j == len(b)-1 && bNoNL})
				j++
			}
		}
	}

	for k := 0; k < len(a)-aEnd; k++ {
		ai := aEnd + k
		bi := bEnd + k
		ops = append(ops, diffOp{' ', a[ai], ai == len(a)-1 && aNoNL && bi == len(b)-1 && bNoNL})
	}
	return ops
}

type patchHunk struct {
	oldStart int
	oldCount int
	newStart int
	newCount int
	lines    []diffOp
}

type filePatch struct {
	oldPath string
	newPath string
	hunks   []patchHunk
}

// ApplyPatch applies a unified diff cleanly onto targetDir, validating all paths and context lines.
func ApplyPatch(targetDir string, patch []byte) error {
	if len(bytes.TrimSpace(patch)) == 0 {
		return nil
	}
	files, err := parseUnifiedPatch(patch)
	if err != nil {
		return err
	}
	for _, fp := range files {
		if err := applyFilePatch(targetDir, fp); err != nil {
			return err
		}
	}
	return nil
}

func parseUnifiedPatch(patch []byte) ([]filePatch, error) {
	lines := strings.Split(strings.ReplaceAll(string(patch), "\r\n", "\n"), "\n")
	var out []filePatch
	i := 0
	for i < len(lines) {
		line := lines[i]
		if !strings.HasPrefix(line, "--- ") {
			i++
			continue
		}
		oldRaw := strings.TrimSpace(strings.TrimPrefix(line, "--- "))
		if i+1 >= len(lines) || !strings.HasPrefix(lines[i+1], "+++ ") {
			return nil, fmt.Errorf("%w: missing +++ header after %q", ErrPatchFailed, oldRaw)
		}
		newRaw := strings.TrimSpace(strings.TrimPrefix(lines[i+1], "+++ "))
		i += 2

		oldPath := stripDiffPrefix(oldRaw, "a/")
		newPath := stripDiffPrefix(newRaw, "b/")
		if oldPath == "/dev/null" && newPath == "/dev/null" {
			return nil, fmt.Errorf("%w: patch has /dev/null on both sides", ErrPatchFailed)
		}
		if oldPath != "/dev/null" && !isValidPatchRelPath(oldPath) {
			return nil, fmt.Errorf("%w: unsafe source path %q", ErrPatchFailed, oldPath)
		}
		if newPath != "/dev/null" && !isValidPatchRelPath(newPath) {
			return nil, fmt.Errorf("%w: unsafe target path %q", ErrPatchFailed, newPath)
		}

		fp := filePatch{oldPath: oldPath, newPath: newPath}
		for i < len(lines) && strings.HasPrefix(lines[i], "@@ ") {
			h, nextIdx, err := parseHunk(lines, i)
			if err != nil {
				return nil, err
			}
			fp.hunks = append(fp.hunks, h)
			i = nextIdx
		}
		out = append(out, fp)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no file headers found", ErrPatchFailed)
	}
	return out, nil
}

func stripDiffPrefix(raw, prefix string) string {
	// Drop optional timestamp after tab.
	p, _, _ := strings.Cut(raw, "\t")
	p = strings.TrimSpace(p)
	if p == "/dev/null" {
		return p
	}
	return strings.TrimPrefix(p, prefix)
}

func parseHunk(lines []string, start int) (patchHunk, int, error) {
	hdr := lines[start]
	endHdr := strings.Index(hdr[3:], " @@")
	if endHdr < 0 {
		return patchHunk{}, 0, fmt.Errorf("%w: invalid hunk header %q", ErrPatchFailed, hdr)
	}
	spec := strings.TrimSpace(hdr[3 : 3+endHdr])
	parts := strings.Fields(spec)
	if len(parts) != 2 || !strings.HasPrefix(parts[0], "-") || !strings.HasPrefix(parts[1], "+") {
		return patchHunk{}, 0, fmt.Errorf("%w: malformed hunk range %q", ErrPatchFailed, hdr)
	}
	oldStart, oldCount, err := parseRange(parts[0][1:])
	if err != nil {
		return patchHunk{}, 0, err
	}
	newStart, newCount, err := parseRange(parts[1][1:])
	if err != nil {
		return patchHunk{}, 0, err
	}
	h := patchHunk{oldStart: oldStart, oldCount: oldCount, newStart: newStart, newCount: newCount}
	i := start + 1
	for i < len(lines) {
		ln := lines[i]
		if strings.HasPrefix(ln, "@@ ") || strings.HasPrefix(ln, "--- ") || strings.HasPrefix(ln, "diff --git ") {
			break
		}
		if ln == `\ No newline at end of file` {
			if len(h.lines) > 0 {
				h.lines[len(h.lines)-1].noNL = true
			}
			i++
			continue
		}
		if ln == "" {
			i++
			continue
		}
		kind := ln[0]
		if kind != ' ' && kind != '-' && kind != '+' {
			return patchHunk{}, 0, fmt.Errorf("%w: invalid hunk line %q", ErrPatchFailed, ln)
		}
		h.lines = append(h.lines, diffOp{kind: kind, text: ln[1:]})
		i++
	}
	return h, i, nil
}

func parseRange(s string) (start, count int, err error) {
	a, b, hasComma := strings.Cut(s, ",")
	start, err = strconv.Atoi(a)
	if err != nil || start < 0 {
		return 0, 0, fmt.Errorf("%w: invalid hunk start %q", ErrPatchFailed, s)
	}
	if !hasComma {
		return start, 1, nil
	}
	count, err = strconv.Atoi(b)
	if err != nil || count < 0 {
		return 0, 0, fmt.Errorf("%w: invalid hunk count %q", ErrPatchFailed, s)
	}
	return start, count, nil
}

func applyFilePatch(targetDir string, fp filePatch) error {
	// Deletion.
	if fp.newPath == "/dev/null" {
		full := filepath.Join(targetDir, filepath.FromSlash(fp.oldPath))
		if li, err := os.Lstat(full); err == nil {
			if err := checkNoSymlinkMode(li.Mode(), fp.oldPath); err != nil {
				return err
			}
		} else if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: cannot delete missing file %s", ErrPatchFailed, fp.oldPath)
		}
		return os.Remove(full)
	}

	var curLines []string
	if fp.oldPath != "/dev/null" {
		srcFull := filepath.Join(targetDir, filepath.FromSlash(fp.oldPath))
		li, err := os.Lstat(srcFull)
		if err != nil {
			return fmt.Errorf("%w: read source %s: %v", ErrPatchFailed, fp.oldPath, err)
		}
		if err := checkNoSymlinkMode(li.Mode(), fp.oldPath); err != nil {
			return err
		}
		raw, err := os.ReadFile(srcFull)
		if err != nil {
			return fmt.Errorf("%w: read %s: %v", ErrPatchFailed, fp.oldPath, err)
		}
		curLines, _ = splitLinesPreserveNL(raw)
	}

	var result []string
	outNoNL := false
	cursor := 0
	for _, h := range fp.hunks {
		startIdx := h.oldStart - 1
		if h.oldStart == 0 {
			startIdx = 0
		}
		if startIdx < cursor || startIdx > len(curLines) {
			return fmt.Errorf("%w: hunk out of range for %s (start=%d len=%d)", ErrPatchFailed, fp.newPath, h.oldStart, len(curLines))
		}
		result = append(result, curLines[cursor:startIdx]...)
		idx := startIdx
		for _, op := range h.lines {
			switch op.kind {
			case ' ':
				if idx >= len(curLines) || curLines[idx] != op.text {
					return fmt.Errorf("%w: context mismatch in %s at line %d", ErrPatchFailed, fp.newPath, idx+1)
				}
				result = append(result, curLines[idx])
				outNoNL = op.noNL
				idx++
			case '-':
				if idx >= len(curLines) || curLines[idx] != op.text {
					return fmt.Errorf("%w: delete mismatch in %s at line %d", ErrPatchFailed, fp.newPath, idx+1)
				}
				idx++
			case '+':
				result = append(result, op.text)
				outNoNL = op.noNL
			}
		}
		cursor = idx
	}
	if cursor < len(curLines) {
		result = append(result, curLines[cursor:]...)
		outNoNL = false
	}

	dstFull := filepath.Join(targetDir, filepath.FromSlash(fp.newPath))
	if li, err := os.Lstat(dstFull); err == nil {
		if err := checkNoSymlinkMode(li.Mode(), fp.newPath); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(dstFull), 0o755); err != nil {
		return err
	}
	var payload string
	if len(result) > 0 {
		payload = strings.Join(result, "\n")
		if !outNoNL {
			payload += "\n"
		}
	}
	return os.WriteFile(dstFull, []byte(payload), 0o600)
}
