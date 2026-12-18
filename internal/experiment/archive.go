package experiment

import (
	"bytes"

	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type AttemptKey struct {
	Root, TrialKey string
	Attempt        int
}
type EvidencePolicy struct{ Agent, Verifier, Candidate bool }
type ArchiveReceipt struct {
	Dir      string `json:"-"`
	TrialKey string
	Attempt  int
	Policy   EvidencePolicy
	Digests  map[string]string
	Missing  []string
}

func ArchiveAttempt(src string, key AttemptKey, required EvidencePolicy) (ArchiveReceipt, error) {
	var empty ArchiveReceipt
	if strings.TrimSpace(key.Root) == "" || key.TrialKey == "" || key.Attempt < 1 {
		return empty, errors.New("invalid archive key")
	}
	parent := filepath.Join(key.Root, strings.TrimPrefix(assetHash([]byte(key.TrialKey)), "sha256:"))
	dst := filepath.Join(parent, fmt.Sprintf("attempt-%d", key.Attempt))
	r := ArchiveReceipt{Dir: dst, TrialKey: key.TrialKey, Attempt: key.Attempt, Policy: required, Digests: map[string]string{}}
	files := map[string][]byte{}
	for _, item := range []struct {
		path     string
		required bool
	}{
		{"agent/trial_agent_result.json", required.Agent}, {"agent/pi_stdout.jsonl", false}, {"agent/pi_stderr.txt", false}, {"agent/candidate_summary.txt", required.Candidate}, {"verifier/verifier_result.json", required.Verifier}, {"verifier/test-stdout.txt", false},
	} {
		p, err := findTrialFile(src, item.path)
		if errors.Is(err, os.ErrNotExist) && !item.required {
			r.Missing = append(r.Missing, item.path)
			continue
		}
		if err != nil {
			return empty, fmt.Errorf("archive %s: %w", item.path, err)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return empty, err
		}
		if item.required && len(data) == 0 {
			return empty, fmt.Errorf("empty required artifact %s", item.path)
		}
		name := filepath.Base(p)
		files[name] = data
		r.Digests[name] = assetHash(data)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return empty, err
	}
	files["manifest.json"] = raw
	if err := os.MkdirAll(parent, 0700); err != nil {
		return empty, err
	}
	if info, err := os.Lstat(parent); err != nil || !info.IsDir() {
		return empty, fmt.Errorf("unsafe archive parent %s", parent)
	}
	if info, err := os.Lstat(dst); err == nil {
		if !info.IsDir() {
			return empty, errors.New("unsafe archive destination")
		}
		entries, err := os.ReadDir(dst)
		if err != nil {
			return empty, err
		}
		if len(entries) != len(files) {
			return empty, errors.New("archive file set conflict")
		}
		for _, entry := range entries {
			want, ok := files[entry.Name()]
			if !ok || !entry.Type().IsRegular() {
				return empty, errors.New("unexpected archive entry")
			}
			got, err := os.ReadFile(filepath.Join(dst, entry.Name()))
			if err != nil {
				return empty, err
			}
			if !bytes.Equal(got, want) {
				return empty, fmt.Errorf("archive conflict: %s", entry.Name())
			}
		}
		return r, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return empty, err
	}
	tmp, err := os.MkdirTemp(parent, ".pending-")
	if err != nil {
		return empty, err
	}
	for name, data := range files {
		path := filepath.Join(tmp, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			return empty, err
		}
		got, err := os.ReadFile(path)
		if err != nil {
			return empty, err
		}
		if !bytes.Equal(got, data) {
			return empty, fmt.Errorf("archive staging mismatch: %s", name)
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		return empty, err
	}
	return r, nil
}
