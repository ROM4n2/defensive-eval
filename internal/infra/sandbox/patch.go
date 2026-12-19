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

// treeFile is a regular file captured from a tree walk.
type treeFile struct {
	data []byte
	exec bool
}

func isExecPerm(m os.FileMode) bool { return m.Perm()&0o111 != 0 }

func modeFor(exec bool) os.FileMode {
	if exec {
		return 0o755
	}
	return 0o644
}

func collectTreeFiles(root string) (map[string]treeFile, error) {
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

	files := map[string]treeFile{}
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
		files[slash] = treeFile{data: data, exec: isExecPerm(li.Mode())}
		return nil
	})
	return files, err
}

func writeFileMode(path string, data []byte, exec bool) error {
	mode := modeFor(exec)
	if err := os.WriteFile(path, data, mode); err != nil {
		return err
	}
	return os.Chmod(path, mode) // defeat umask so 0o755/0o644 are exact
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
		if err := writeFileMode(target, files[rel].data, files[rel].exec); err != nil {
			return err
		}
	}
	return nil
}

func modeString(exec bool) string {
	if exec {
		return "100755"
	}
	return "100644"
}

// DiffPatch produces a deterministic unified diff between baselineDir and workDir,
// excluding .git and Python cache artifacts, and rejecting any symlink. Created/deleted
// empty files and executable-bit changes are carried as header-only entries with mode lines.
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
		a, inA := baseFiles[rel]
		b, inB := workFiles[rel]
		if inA && inB && bytes.Equal(a.data, b.data) && a.exec == b.exec {
			continue
		}
		if !isValidPatchRelPath(rel) {
			return nil, fmt.Errorf("%w: unsafe path %q", ErrPatchFailed, rel)
		}
		if bytes.IndexByte(a.data, 0) >= 0 || bytes.IndexByte(b.data, 0) >= 0 {
			return nil, fmt.Errorf("%w: binary (NUL) file not supported: %s", ErrPatchFailed, rel)
		}
		aLabel, bLabel := "a/"+rel, "b/"+rel
		switch {
		case !inA:
			aLabel = "/dev/null"
			fmt.Fprintf(&out, "new file mode %s\n", modeString(b.exec))
		case !inB:
			bLabel = "/dev/null"
			fmt.Fprintf(&out, "deleted file mode %s\n", modeString(a.exec))
		case a.exec != b.exec:
			fmt.Fprintf(&out, "old mode %s\nnew mode %s\n", modeString(a.exec), modeString(b.exec))
		}
		fmt.Fprintf(&out, "--- %s\n+++ %s\n", aLabel, bLabel)
		for _, h := range buildUnifiedHunks(splitLines(a.data), splitLines(b.data), 3) {
			out.WriteString(h)
		}
	}
	return out.Bytes(), nil
}

// lineTok is one logical line; noNL marks a final line lacking a trailing newline.
// Carriage returns stay part of the text so CRLF files round-trip byte-exactly.
type lineTok struct {
	text string
	noNL bool
}

func splitLines(data []byte) []lineTok {
	if len(data) == 0 {
		return nil
	}
	s := string(data)
	noNL := !strings.HasSuffix(s, "\n")
	parts := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	toks := make([]lineTok, len(parts))
	for i, p := range parts {
		toks[i] = lineTok{text: p}
	}
	toks[len(toks)-1].noNL = noNL
	return toks
}

func joinLines(toks []lineTok) []byte {
	var sb strings.Builder
	for i, t := range toks {
		sb.WriteString(t.text)
		if !(t.noNL && i == len(toks)-1) {
			sb.WriteByte('\n')
		}
	}
	return []byte(sb.String())
}

type diffOp struct {
	kind byte // ' ', '-', '+'
	text string
	noNL bool
}

func buildUnifiedHunks(a, b []lineTok, context int) []string {
	ops := diffLines(a, b)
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

	// 1-based line positions prior to each op index.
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
		aStart, bStart := aPos[g.start], bPos[g.start]
		if aCount == 0 {
			aStart-- // empty range is addressed as "after line N"
		}
		if bCount == 0 {
			bStart--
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

// diffLines diffs whole line tokens; a line with and without a trailing newline are different tokens,
// so EOF-newline changes surface as an explicit -/+ pair with the marker on the right side.
func diffLines(a, b []lineTok) []diffOp {
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	aEnd, bEnd := len(a), len(b)
	for aEnd > prefix && bEnd > prefix && a[aEnd-1] == b[bEnd-1] {
		aEnd--
		bEnd--
	}

	var ops []diffOp
	for i := 0; i < prefix; i++ {
		ops = append(ops, diffOp{' ', a[i].text, a[i].noNL})
	}
	aMid, bMid := a[prefix:aEnd], b[prefix:bEnd]
	m, n := len(aMid), len(bMid)
	if m == 0 || n == 0 || m*n > 4_000_000 {
		for _, t := range aMid {
			ops = append(ops, diffOp{'-', t.text, t.noNL})
		}
		for _, t := range bMid {
			ops = append(ops, diffOp{'+', t.text, t.noNL})
		}
	} else {
		dp := make([][]int, m+1)
		for i := range dp {
			dp[i] = make([]int, n+1)
		}
		for i := m - 1; i >= 0; i-- {
			for j := n - 1; j >= 0; j-- {
				switch {
				case aMid[i] == bMid[j]:
					dp[i][j] = dp[i+1][j+1] + 1
				case dp[i+1][j] >= dp[i][j+1]:
					dp[i][j] = dp[i+1][j]
				default:
					dp[i][j] = dp[i][j+1]
				}
			}
		}
		i, j := 0, 0
		for i < m || j < n {
			switch {
			case i < m && j < n && aMid[i] == bMid[j]:
				ops = append(ops, diffOp{' ', aMid[i].text, aMid[i].noNL})
				i++
				j++
			case i < m && (j == n || dp[i+1][j] >= dp[i][j+1]):
				ops = append(ops, diffOp{'-', aMid[i].text, aMid[i].noNL})
				i++
			default:
				ops = append(ops, diffOp{'+', bMid[j].text, bMid[j].noNL})
				j++
			}
		}
	}
	for k := aEnd; k < len(a); k++ {
		ops = append(ops, diffOp{' ', a[k].text, a[k].noNL})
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
	mode    os.FileMode // 0 = unspecified
}

// ApplyPatch applies a unified diff cleanly onto targetDir, validating all paths and context lines.
func ApplyPatch(targetDir string, patch []byte) error {
	if len(bytes.TrimSpace(patch)) == 0 {
		return nil
	}
	if bytes.IndexByte(patch, 0) >= 0 {
		return fmt.Errorf("%w: binary (NUL) patch not supported", ErrPatchFailed)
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

func parseModeLine(line, prefix string) (os.FileMode, bool) {
	v, ok := strings.CutPrefix(line, prefix)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimSpace(v), 8, 32)
	if err != nil {
		return 0, false
	}
	return modeFor(n&0o111 != 0), true
}

func parseUnifiedPatch(patch []byte) ([]filePatch, error) {
	lines := strings.Split(string(patch), "\n")
	var out []filePatch
	var pendingMode os.FileMode
	i := 0
	for i < len(lines) {
		line := strings.TrimRight(lines[i], "\r")
		if m, ok := parseModeLine(line, "new file mode "); ok {
			pendingMode = m
		} else if m, ok := parseModeLine(line, "new mode "); ok {
			pendingMode = m
		}
		if !strings.HasPrefix(line, "--- ") {
			i++
			continue
		}
		oldRaw := strings.TrimSpace(strings.TrimPrefix(line, "--- "))
		if i+1 >= len(lines) || !strings.HasPrefix(lines[i+1], "+++ ") {
			return nil, fmt.Errorf("%w: missing +++ header after %q", ErrPatchFailed, oldRaw)
		}
		newRaw := strings.TrimSpace(strings.TrimPrefix(strings.TrimRight(lines[i+1], "\r"), "+++ "))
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

		fp := filePatch{oldPath: oldPath, newPath: newPath, mode: pendingMode}
		pendingMode = 0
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

// parseHunk consumes exactly oldCount old-side and newCount new-side lines (plus "\ No newline"
// markers), so hunk bodies such as "--- x" (a deleted "-- x") or "+++ y" are never mistaken for headers.
func parseHunk(lines []string, start int) (patchHunk, int, error) {
	hdr := strings.TrimRight(lines[start], "\r")
	endHdr := strings.Index(hdr[3:], " @@")
	if endHdr < 0 {
		return patchHunk{}, 0, fmt.Errorf("%w: invalid hunk header %q", ErrPatchFailed, hdr)
	}
	parts := strings.Fields(strings.TrimSpace(hdr[3 : 3+endHdr]))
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
	oldSeen, newSeen := 0, 0
	i := start + 1
	for i < len(lines) {
		ln := lines[i]
		if strings.TrimRight(ln, "\r") == `\ No newline at end of file` {
			if len(h.lines) > 0 {
				h.lines[len(h.lines)-1].noNL = true
			}
			i++
			continue
		}
		if oldSeen >= oldCount && newSeen >= newCount {
			break
		}
		kind, text := byte(' '), ""
		if ln != "" { // an empty line inside a hunk is an empty context line (whitespace-stripped patch)
			kind, text = ln[0], ln[1:]
		}
		switch kind {
		case ' ':
			oldSeen++
			newSeen++
		case '-':
			oldSeen++
		case '+':
			newSeen++
		default:
			return patchHunk{}, 0, fmt.Errorf("%w: invalid hunk line %q", ErrPatchFailed, ln)
		}
		h.lines = append(h.lines, diffOp{kind: kind, text: text})
		i++
	}
	if oldSeen != oldCount || newSeen != newCount {
		return patchHunk{}, 0, fmt.Errorf("%w: hunk %q declares -%d +%d lines but has -%d +%d", ErrPatchFailed, hdr, oldCount, newCount, oldSeen, newSeen)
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

// checkParentsConfined rejects any existing parent component of rel (inside targetDir) that is a
// symlink, junction/irregular entry, or non-directory, so writes can never be redirected outside.
func checkParentsConfined(targetDir, rel string) error {
	dir := filepath.Dir(filepath.FromSlash(rel))
	if dir == "." {
		return nil
	}
	cur := targetDir
	for _, seg := range strings.Split(dir, string(filepath.Separator)) {
		cur = filepath.Join(cur, seg)
		li, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return nil // remaining components will be freshly created by us
		}
		if err != nil {
			return err
		}
		if li.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return fmt.Errorf("%w: parent component %s of %s", ErrSymlinkEscape, seg, rel)
		}
		if !li.IsDir() {
			return fmt.Errorf("%w: parent component %s of %s is not a directory", ErrPatchFailed, seg, rel)
		}
	}
	return nil
}

func applyFilePatch(targetDir string, fp filePatch) error {
	for _, rel := range []string{fp.oldPath, fp.newPath} {
		if rel == "/dev/null" {
			continue
		}
		if err := checkParentsConfined(targetDir, rel); err != nil {
			return err
		}
	}

	// Deletion.
	if fp.newPath == "/dev/null" {
		full := filepath.Join(targetDir, filepath.FromSlash(fp.oldPath))
		li, err := os.Lstat(full)
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: cannot delete missing file %s", ErrPatchFailed, fp.oldPath)
		}
		if err != nil {
			return err
		}
		if err := checkNoSymlinkMode(li.Mode(), fp.oldPath); err != nil {
			return err
		}
		return os.Remove(full)
	}

	dstFull := filepath.Join(targetDir, filepath.FromSlash(fp.newPath))
	dstInfo, dstErr := os.Lstat(dstFull)
	dstExists := dstErr == nil
	if dstExists {
		if err := checkNoSymlinkMode(dstInfo.Mode(), fp.newPath); err != nil {
			return err
		}
	}

	var cur []lineTok
	if fp.oldPath == "/dev/null" {
		if dstExists {
			return fmt.Errorf("%w: cannot create %s: already exists", ErrPatchFailed, fp.newPath)
		}
	} else {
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
		if bytes.IndexByte(raw, 0) >= 0 {
			return fmt.Errorf("%w: binary (NUL) file not supported: %s", ErrPatchFailed, fp.oldPath)
		}
		cur = splitLines(raw)
	}

	var result []lineTok
	cursor := 0
	for _, h := range fp.hunks {
		startIdx := max(0, h.oldStart-1)
		if h.oldCount == 0 {
			startIdx = h.oldStart // pure insertion: "after line oldStart"
		}
		if startIdx < cursor || startIdx > len(cur) {
			return fmt.Errorf("%w: hunk out of range for %s (start=%d len=%d)", ErrPatchFailed, fp.newPath, h.oldStart, len(cur))
		}
		result = append(result, cur[cursor:startIdx]...)
		idx := startIdx
		for _, op := range h.lines {
			switch op.kind {
			case ' ':
				if idx >= len(cur) || cur[idx].text != op.text {
					return fmt.Errorf("%w: context mismatch in %s at line %d", ErrPatchFailed, fp.newPath, idx+1)
				}
				result = append(result, cur[idx])
				idx++
			case '-':
				if idx >= len(cur) || cur[idx].text != op.text {
					return fmt.Errorf("%w: delete mismatch in %s at line %d", ErrPatchFailed, fp.newPath, idx+1)
				}
				idx++
			case '+':
				result = append(result, lineTok{text: op.text, noNL: op.noNL})
			}
		}
		cursor = idx
	}
	result = append(result, cur[cursor:]...)

	if err := os.MkdirAll(filepath.Dir(dstFull), 0o755); err != nil {
		return err
	}
	exec := fp.mode != 0 && fp.mode&0o111 != 0
	if dstExists && fp.mode == 0 {
		exec = isExecPerm(dstInfo.Mode())
	}
	return writeFileMode(dstFull, joinLines(result), exec)
}
