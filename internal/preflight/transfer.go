package preflight

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// CandidateFileSpec identifies a tracked-modified or untracked-new file to transfer to the verifier.
type CandidateFileSpec struct {
	RelPath   string `json:"rel_path"`
	Untracked bool   `json:"untracked"`
}

// CandidateFile holds the normalized metadata and payload of one candidate file.
type CandidateFile struct {
	RelPath    string `json:"rel_path"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
	Executable bool   `json:"executable"`
	Untracked  bool   `json:"untracked"`
	Content    []byte `json:"content"`
}

// CandidateBundle is a self-verifying, deterministic snapshot of tracked and untracked candidate files.
type CandidateBundle struct {
	Digest         string          `json:"digest"`
	FileCount      int             `json:"file_count"`
	UntrackedCount int             `json:"untracked_count"`
	Files          []CandidateFile `json:"files"`
}

// MaterializedResult reports the verified digest after materializing a CandidateBundle in an independent directory.
type MaterializedResult struct {
	ObservedDigest string `json:"observed_digest"`
	FileCount      int    `json:"file_count"`
	UntrackedCount int    `json:"untracked_count"`
}

// PackageCandidate reads and hashes declared tracked and untracked candidate files from srcDir.
func PackageCandidate(srcDir string, specs []CandidateFileSpec) (CandidateBundle, error) {
	if strings.TrimSpace(srcDir) == "" {
		return CandidateBundle{}, errors.New("candidate source directory is required")
	}
	if len(specs) == 0 {
		return CandidateBundle{}, errors.New("candidate file list must not be empty")
	}

	seen := make(map[string]bool, len(specs))
	files := make([]CandidateFile, 0, len(specs))
	untrackedCount := 0

	for _, sp := range specs {
		rel, err := normalizeRelPath(sp.RelPath)
		if err != nil {
			return CandidateBundle{}, fmt.Errorf("invalid candidate path %q: %w", sp.RelPath, err)
		}
		if seen[rel] {
			return CandidateBundle{}, fmt.Errorf("duplicate candidate path %q", rel)
		}
		seen[rel] = true

		info, fullPath, err := statSafeRegularFile(srcDir, rel)
		if err != nil {
			return CandidateBundle{}, err
		}
		data, err := os.ReadFile(fullPath)
		if err != nil {
			return CandidateBundle{}, fmt.Errorf("read candidate file %q: %w", rel, err)
		}
		if sp.Untracked {
			untrackedCount++
		}
		files = append(files, CandidateFile{
			RelPath:    rel,
			SHA256:     sha256Hex(data),
			Size:       int64(len(data)),
			Executable: info.Mode()&0o111 != 0,
			Untracked:  sp.Untracked,
			Content:    data,
		})
	}

	slices.SortFunc(files, func(a, b CandidateFile) int {
		return strings.Compare(a.RelPath, b.RelPath)
	})

	return CandidateBundle{
		Digest:         computeBundleDigest(files),
		FileCount:      len(files),
		UntrackedCount: untrackedCount,
		Files:          files,
	}, nil
}

// MaterializeCandidate verifies a CandidateBundle, writes it into dstDir, and re-hashes the written files from disk.
func MaterializeCandidate(bundle CandidateBundle, dstDir string) (MaterializedResult, error) {
	if strings.TrimSpace(dstDir) == "" {
		return MaterializedResult{}, errors.New("candidate destination directory is required")
	}
	if len(bundle.Files) == 0 || strings.TrimSpace(bundle.Digest) == "" {
		return MaterializedResult{}, errors.New("candidate bundle is empty or missing digest")
	}

	seen := make(map[string]bool, len(bundle.Files))
	normalized := make([]CandidateFile, 0, len(bundle.Files))
	specs := make([]CandidateFileSpec, 0, len(bundle.Files))
	untrackedCount := 0

	for _, f := range bundle.Files {
		rel, err := normalizeRelPath(f.RelPath)
		if err != nil {
			return MaterializedResult{}, fmt.Errorf("invalid bundle path %q: %w", f.RelPath, err)
		}
		if seen[rel] {
			return MaterializedResult{}, fmt.Errorf("duplicate bundle path %q", rel)
		}
		seen[rel] = true

		actualHash := sha256Hex(f.Content)
		if f.SHA256 != actualHash || f.Size != int64(len(f.Content)) {
			return MaterializedResult{}, fmt.Errorf("candidate file %q integrity mismatch", rel)
		}
		if f.Untracked {
			untrackedCount++
		}

		copyFile := f
		copyFile.RelPath = rel
		normalized = append(normalized, copyFile)
		specs = append(specs, CandidateFileSpec{RelPath: rel, Untracked: f.Untracked})
	}
	if bundle.FileCount != len(normalized) || bundle.UntrackedCount != untrackedCount {
		return MaterializedResult{}, fmt.Errorf("candidate bundle header counts mismatch: got files=%d untracked=%d, actual files=%d untracked=%d",
			bundle.FileCount, bundle.UntrackedCount, len(normalized), untrackedCount)
	}

	slices.SortFunc(normalized, func(a, b CandidateFile) int {
		return strings.Compare(a.RelPath, b.RelPath)
	})
	if gotDigest := computeBundleDigest(normalized); gotDigest != bundle.Digest {
		return MaterializedResult{}, fmt.Errorf("candidate bundle digest mismatch: expected %q, computed %q", bundle.Digest, gotDigest)
	}

	for _, f := range normalized {
		if err := ensureNoSymlinkPath(dstDir, f.RelPath); err != nil {
			return MaterializedResult{}, err
		}
		target := filepath.Join(dstDir, filepath.FromSlash(f.RelPath))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return MaterializedResult{}, fmt.Errorf("mkdir for %q: %w", f.RelPath, err)
		}
		mode := os.FileMode(0o600)
		if f.Executable {
			mode = 0o700
		}
		if err := os.WriteFile(target, f.Content, mode); err != nil {
			return MaterializedResult{}, fmt.Errorf("write candidate file %q: %w", f.RelPath, err)
		}
	}

	roundTrip, err := PackageCandidate(dstDir, specs)
	if err != nil {
		return MaterializedResult{}, fmt.Errorf("re-hash materialized candidate: %w", err)
	}
	if roundTrip.Digest != bundle.Digest {
		return MaterializedResult{}, fmt.Errorf("materialized candidate digest mismatch: expected %q, observed %q", bundle.Digest, roundTrip.Digest)
	}

	return MaterializedResult{
		ObservedDigest: roundTrip.Digest,
		FileCount:      roundTrip.FileCount,
		UntrackedCount: roundTrip.UntrackedCount,
	}, nil
}

// BuildSyntheticProbeBundles creates deterministic good and bad candidate bundles (including untracked files) in memory.
func BuildSyntheticProbeBundles() (CandidateBundle, CandidateBundle, error) {
	goodFiles := []CandidateFile{
		newSyntheticFile("preflight_probe_patch.txt", []byte("probe=good\n"), false),
		newSyntheticFile("untracked/preflight_new_file.txt", []byte("untracked=ok\n"), true),
	}
	badFiles := []CandidateFile{
		newSyntheticFile("preflight_probe_patch.txt", []byte("probe=bad\n"), false),
		newSyntheticFile("untracked/preflight_new_file.txt", []byte("untracked=bad\n"), true),
	}
	good := finalizeBundle(goodFiles)
	bad := finalizeBundle(badFiles)
	if good.Digest == bad.Digest {
		return CandidateBundle{}, CandidateBundle{}, errors.New("synthetic good and bad probe bundles collided")
	}
	return good, bad, nil
}

func newSyntheticFile(relPath string, content []byte, untracked bool) CandidateFile {
	return CandidateFile{
		RelPath:   relPath,
		SHA256:    sha256Hex(content),
		Size:      int64(len(content)),
		Untracked: untracked,
		Content:   content,
	}
}

func finalizeBundle(files []CandidateFile) CandidateBundle {
	sorted := append([]CandidateFile(nil), files...)
	slices.SortFunc(sorted, func(a, b CandidateFile) int {
		return strings.Compare(a.RelPath, b.RelPath)
	})
	untracked := 0
	for _, f := range sorted {
		if f.Untracked {
			untracked++
		}
	}
	return CandidateBundle{
		Digest:         computeBundleDigest(sorted),
		FileCount:      len(sorted),
		UntrackedCount: untracked,
		Files:          sorted,
	}
}

func normalizeRelPath(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" || strings.ContainsRune(raw, '\x00') {
		return "", errors.New("empty or NUL path")
	}
	if filepath.IsAbs(raw) || filepath.VolumeName(raw) != "" || strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, `\`) {
		return "", errors.New("absolute path not allowed")
	}
	slashed := strings.ReplaceAll(raw, `\`, "/")
	// Also reject Windows drive-letter style paths on non-Windows hosts.
	if len(slashed) >= 2 && slashed[1] == ':' {
		return "", errors.New("drive-letter path not allowed")
	}
	cleaned := path.Clean(slashed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", errors.New("path traversal not allowed")
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if strings.ContainsRune(seg, ':') {
			return "", errors.New("colon / alternate data stream path not allowed")
		}
		if strings.ToLower(strings.TrimRight(seg, ". ")) == ".git" {
			return "", errors.New(".git metadata path not allowed")
		}
	}
	return cleaned, nil
}

func checkEntryMode(mode os.FileMode, rel string, expectRegular bool) error {
	if mode&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return fmt.Errorf("symlink or reparse point not allowed in candidate path %q", rel)
	}
	if expectRegular {
		if !mode.IsRegular() {
			return fmt.Errorf("candidate path %q is not a regular file", rel)
		}
		return nil
	}
	if !mode.IsDir() {
		return fmt.Errorf("non-directory component in candidate path %q", rel)
	}
	return nil
}

func statSafeRegularFile(rootDir, rel string) (os.FileInfo, string, error) {
	cur := rootDir
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			return nil, "", fmt.Errorf("stat candidate path %q: %w", rel, err)
		}
		isLast := i == len(parts)-1
		if err := checkEntryMode(info.Mode(), rel, isLast); err != nil {
			return nil, "", err
		}
		if isLast {
			return info, cur, nil
		}
	}
	return nil, "", fmt.Errorf("empty candidate path %q", rel)
}

func ensureNoSymlinkPath(rootDir, rel string) error {
	cur := rootDir
	for _, part := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("stat destination path %q: %w", rel, err)
		}
		if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return fmt.Errorf("destination contains symlink or reparse point along path %q", rel)
		}
	}
	return nil
}

func computeBundleDigest(sortedFiles []CandidateFile) string {
	h := sha256.New()
	for _, f := range sortedFiles {
		untrackedBit := "0"
		if f.Untracked {
			untrackedBit = "1"
		}
		fmt.Fprintf(h, "%s\x00%s\x00%d\x00%s\n", f.RelPath, f.SHA256, f.Size, untrackedBit)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
