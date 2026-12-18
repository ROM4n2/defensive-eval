package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validDigest(d string) bool {
	if len(d) != 64 {
		return false
	}
	if d != strings.ToLower(d) {
		return false
	}
	_, err := hex.DecodeString(d)
	return err == nil
}

// PutBlob persists data immutably under its SHA-256 hex digest using temp + fsync + hard link.
func (s *Store) PutBlob(data []byte) (string, error) {
	if s.owner == nil {
		return "", errors.New("read-only store")
	}
	blobsDir := filepath.Join(s.root, "blobs")
	if err := os.MkdirAll(blobsDir, 0o700); err != nil {
		return "", err
	}
	digest := sha256Hex(data)
	if existing, err := s.GetBlob(digest); err == nil {
		if !bytes.Equal(existing, data) {
			return "", fmt.Errorf("%w: hash collision for %s", ErrBlobCorrupt, digest)
		}
		return digest, nil
	} else if !errors.Is(err, ErrNotFound) {
		return "", err
	}

	tmp, err := os.CreateTemp(blobsDir, ".pending-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}

	target := filepath.Join(blobsDir, digest)
	if err := os.Link(tmpName, target); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	if err := syncDir(blobsDir); err != nil {
		return "", err
	}
	if _, err := s.writeDB.Exec("INSERT INTO blobs(digest, size) VALUES(?, ?) ON CONFLICT(digest) DO NOTHING", digest, int64(len(data))); err != nil {
		return "", err
	}
	return digest, nil
}

// GetBlob reads a content-addressed blob and verifies its SHA-256 integrity.
func (s *Store) GetBlob(digest string) ([]byte, error) {
	if !validDigest(digest) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidDigest, digest)
	}
	path := filepath.Join(s.root, "blobs", digest)
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: blob %s", ErrNotFound, digest)
		}
		return nil, err
	}
	if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: unsafe blob file %s", ErrBlobCorrupt, digest)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if sha256Hex(data) != digest {
		return nil, fmt.Errorf("%w: digest mismatch for %s", ErrBlobCorrupt, digest)
	}
	return data, nil
}
