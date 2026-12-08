package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
)

const (
	// BlobPrefix identifies a content-addressed Zstd blob reference.
	BlobPrefix = "zstd:"
	// DefaultOffloadThreshold is the default size at which JSON payloads are
	// stored outside SQLite.
	DefaultOffloadThreshold = 4096
)

// BlobStats summarizes the blobs currently stored on disk.
type BlobStats struct {
	Files int64
	Bytes int64
}

// BlobStore stores compressed content by SHA-256 under
// <dir>/blobs/<first two hash characters>/<hash>.zst.
type BlobStore struct {
	root string
	enc  *zstd.Encoder
	dec  *zstd.Decoder

	mu     sync.RWMutex
	closed bool
}

// NewBlobStore initializes a blob store rooted at dir.
func NewBlobStore(dir string) (*BlobStore, error) {
	if dir == "" {
		return nil, errors.New("blob store: data directory is empty")
	}

	root := filepath.Join(dir, "blobs")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("create blob directory: %w", err)
	}

	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(0))
	if err != nil {
		return nil, fmt.Errorf("create zstd encoder: %w", err)
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(0))
	if err != nil {
		_ = enc.Close()
		return nil, fmt.Errorf("create zstd decoder: %w", err)
	}

	return &BlobStore{root: root, enc: enc, dec: dec}, nil
}

// Put compresses data and stores it by content hash. Existing content is
// deduplicated and its on-disk size is returned.
func (s *BlobStore) Put(data []byte) (ref string, compressedBytes int64, err error) {
	if s == nil {
		return "", 0, errors.New("blob store is nil")
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return "", 0, errors.New("blob store is closed")
	}

	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	ref = BlobPrefix + hash
	target := s.pathForHash(hash)

	info, statErr := os.Stat(target)
	switch {
	case statErr == nil:
		if !info.Mode().IsRegular() {
			return "", 0, fmt.Errorf("blob path is not a regular file: %s", target)
		}
		return ref, info.Size(), nil
	case !errors.Is(statErr, fs.ErrNotExist):
		return "", 0, fmt.Errorf("stat blob %s: %w", ref, statErr)
	}

	compressed := s.enc.EncodeAll(data, nil)
	if err := writeFileAtomic(target, compressed); err != nil {
		return "", 0, fmt.Errorf("write blob %s: %w", ref, err)
	}

	return ref, int64(len(compressed)), nil
}

// Get resolves and decompresses a zstd reference.
func (s *BlobStore) Get(ref string) ([]byte, error) {
	if s == nil {
		return nil, errors.New("blob store is nil")
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, errors.New("blob store is closed")
	}

	hash, err := parseBlobRef(ref)
	if err != nil {
		return nil, err
	}
	compressed, err := os.ReadFile(s.pathForHash(hash))
	if err != nil {
		return nil, fmt.Errorf("read blob %s: %w", ref, err)
	}
	data, err := s.dec.DecodeAll(compressed, nil)
	if err != nil {
		return nil, fmt.Errorf("decode blob %s: %w", ref, err)
	}
	return data, nil
}

// MaybeOffload keeps small payloads inline and stores larger payloads as blobs.
func (s *BlobStore) MaybeOffload(raw string, threshold int) (stored string, offloaded bool, err error) {
	if len(raw) < threshold {
		return raw, false, nil
	}
	ref, _, err := s.Put([]byte(raw))
	if err != nil {
		return "", false, err
	}
	return ref, true, nil
}

// Resolve expands blob references and leaves ordinary inline values untouched.
func (s *BlobStore) Resolve(val string) (string, error) {
	if !strings.HasPrefix(val, BlobPrefix) {
		return val, nil
	}
	data, err := s.Get(val)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// Stats counts regular blob files and their compressed on-disk bytes.
func (s *BlobStore) Stats() (BlobStats, error) {
	if s == nil {
		return BlobStats{}, errors.New("blob store is nil")
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var stats BlobStats
	err := filepath.WalkDir(s.root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			stats.Files++
			stats.Bytes += info.Size()
		}
		return nil
	})
	if err != nil {
		return BlobStats{}, fmt.Errorf("walk blob directory: %w", err)
	}
	return stats, nil
}

// Close releases the shared encoder and decoder.
func (s *BlobStore) Close() error {
	if s == nil {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true

	err := s.enc.Close()
	s.dec.Close()
	return err
}

func (s *BlobStore) pathForHash(hash string) string {
	return filepath.Join(s.root, hash[:2], hash+".zst")
}

func parseBlobRef(ref string) (string, error) {
	if !strings.HasPrefix(ref, BlobPrefix) {
		return "", fmt.Errorf("invalid blob reference: missing %q prefix", BlobPrefix)
	}
	hash := strings.TrimPrefix(ref, BlobPrefix)
	if len(hash) != sha256.Size*2 {
		return "", fmt.Errorf("invalid blob reference: expected 64 hex characters")
	}
	if _, err := hex.DecodeString(hash); err != nil {
		return "", fmt.Errorf("invalid blob reference: %w", err)
	}
	return strings.ToLower(hash), nil
}

func writeFileAtomic(target string, data []byte) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".blob-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	removeTmp := true
	defer func() {
		if removeTmp {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		return err
	}
	removeTmp = false
	return nil
}
