package ops

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"hi-stock/backend/internal/storage"
)

type VolumeSnapshotInfo struct {
	Filename  string `json:"filename"`
	SizeBytes int64  `json:"size_bytes"`
	CreatedAt string `json:"created_at"`
	SHA256    string `json:"sha256"`
}

func (a *API) volumeSnapshots(http.ResponseWriter, *http.Request) (any, error) {
	dir := defaultSnapshotDir(a.store, a.hooks.SnapshotDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return []VolumeSnapshotInfo{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read snapshot directory: %w", err)
	}
	out := make([]VolumeSnapshotInfo, 0)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".tar.zst") && !strings.HasSuffix(name, ".dump") {
			continue
		}
		path := filepath.Join(dir, name)
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		digest, err := snapshotDigest(path)
		if err != nil {
			return nil, err
		}
		out = append(out, VolumeSnapshotInfo{
			Filename: name, SizeBytes: info.Size(),
			CreatedAt: info.ModTime().UTC().Format(time.RFC3339),
			SHA256:    digest,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt == out[j].CreatedAt {
			return out[i].Filename > out[j].Filename
		}
		return out[i].CreatedAt > out[j].CreatedAt
	})
	return out, nil
}

func (a *API) volumeExport(_ http.ResponseWriter, r *http.Request) (int, any, error) {
	info, err := a.ExportVerifiedSnapshot(r.Context())
	return http.StatusCreated, info, err
}

// ExportVerifiedSnapshot exports a private archive and verifies the bytes and
// archive structure before publishing it. It does not run a restore.
func (a *API) ExportVerifiedSnapshot(ctx context.Context) (VolumeSnapshotInfo, error) {
	a.volumeMu.Lock()
	defer a.volumeMu.Unlock()

	var info VolumeSnapshotInfo
	if err := ctx.Err(); err != nil {
		return info, err
	}
	dir := defaultSnapshotDir(a.store, a.hooks.SnapshotDir)
	if err := ensureDir(dir); err != nil {
		return info, err
	}
	if err := a.store.OLTP.Checkpoint(ctx); err != nil {
		return info, fmt.Errorf("sqlite checkpoint: %w", err)
	}
	if err := a.store.OLAP.Checkpoint(ctx); err != nil {
		return info, fmt.Errorf("duckdb checkpoint: %w", err)
	}

	stamp := time.Now().Format("20060102-150405")
	filename := "snapshot-" + stamp + ".tar.zst"
	for sequence := 2; ; sequence++ {
		_, archiveErr := os.Lstat(filepath.Join(dir, filename))
		_, sidecarErr := os.Lstat(filepath.Join(dir, filename+".sha256"))
		if errors.Is(archiveErr, os.ErrNotExist) && errors.Is(sidecarErr, os.ErrNotExist) {
			break
		}
		for _, err := range []error{archiveErr, sidecarErr} {
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return info, err
			}
		}
		filename = fmt.Sprintf("snapshot-%s-%d.tar.zst", stamp, sequence)
	}

	temp, err := os.CreateTemp(dir, ".snapshot-*")
	if err != nil {
		return info, err
	}
	defer os.Remove(temp.Name())
	defer temp.Close()

	hash := sha256.New()
	encoder, err := zstd.NewWriter(io.MultiWriter(temp, hash), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return info, err
	}
	tarWriter := tar.NewWriter(encoder)
	if err := errors.Join(a.writeSnapshotEntries(ctx, tarWriter), tarWriter.Close(), encoder.Close()); err != nil {
		return info, err
	}
	if err := temp.Sync(); err != nil {
		return info, err
	}
	if err := temp.Close(); err != nil {
		return info, err
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	if err := verifySnapshot(ctx, temp.Name(), digest); err != nil {
		return info, fmt.Errorf("verify snapshot: %w", err)
	}
	stat, err := os.Stat(temp.Name())
	if err != nil {
		return info, err
	}
	if err := ctx.Err(); err != nil {
		return info, err
	}
	target := filepath.Join(dir, filename)
	sidecar, err := os.OpenFile(target+".sha256", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return info, err
	}
	_, writeErr := fmt.Fprintf(sidecar, "%s  %s\n", digest, filename)
	if err := errors.Join(writeErr, sidecar.Close()); err != nil {
		_ = os.Remove(sidecar.Name())
		return info, err
	}
	// Link publishes the archive atomically without replacing a preexisting file.
	if err := os.Link(temp.Name(), target); err != nil {
		_ = os.Remove(sidecar.Name())
		return info, err
	}
	return VolumeSnapshotInfo{
		Filename: filename, SizeBytes: stat.Size(),
		CreatedAt: stat.ModTime().UTC().Format(time.RFC3339), SHA256: digest,
	}, nil
}

func (a *API) writeSnapshotEntries(ctx context.Context, tarWriter *tar.Writer) error {
	files := []string{
		filepath.Join(a.store.DataDir, "oltp.db"),
		filepath.Join(a.store.DataDir, "market.duckdb"),
	}
	for _, path := range files {
		if err := addFileToTar(ctx, tarWriter, path, filepath.Base(path)); err != nil {
			return err
		}
	}
	blobRoot := filepath.Join(a.store.DataDir, "blobs")
	if err := filepath.WalkDir(blobRoot, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == blobRoot {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			header, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			header.Name = "blobs/"
			header.Mode = 0o755
			return tarWriter.WriteHeader(header)
		}
		relative, err := filepath.Rel(a.store.DataDir, path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(relative)
		if entry.IsDir() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			header, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			header.Name = name + "/"
			header.Mode = 0o755
			return tarWriter.WriteHeader(header)
		}
		return addFileToTar(ctx, tarWriter, path, name)
	}); err != nil {
		return fmt.Errorf("archive blobs: %w", err)
	}
	return nil
}

func addFileToTar(ctx context.Context, tarWriter *tar.Writer, path, name string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return err
	}
	header.Name = filepath.ToSlash(name)
	header.Mode = 0o644
	if err := tarWriter.WriteHeader(header); err != nil {
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = io.Copy(tarWriter, snapshotReader{ctx, file})
	return err
}

// snapshotReader lets both copying and verification stop on job cancellation.
type snapshotReader struct {
	ctx context.Context
	io.Reader
}

func (r snapshotReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func verifySnapshot(ctx context.Context, path, digest string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	compressed := io.TeeReader(snapshotReader{ctx, file}, hash)
	decoder, err := zstd.NewReader(compressed, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return err
	}
	defer decoder.Close()
	reader := tar.NewReader(decoder)
	var sqlite, duck, blobs bool
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		switch header.Name {
		case "oltp.db":
			sqlite = header.Typeflag == tar.TypeReg
			if err := validateSnapshotHeader(reader, header.Name); err != nil {
				return err
			}
		case "market.duckdb":
			duck = header.Typeflag == tar.TypeReg
			if err := validateSnapshotHeader(reader, header.Name); err != nil {
				return err
			}
		case "blobs/":
			blobs = header.Typeflag == tar.TypeDir
		}
		// Consume the entry now so a short payload cannot look like a clean end.
		if _, err := io.Copy(io.Discard, reader); err != nil {
			return err
		}
	}
	// Drain the frame footer too, triggering Zstandard's checksum verification.
	if _, err := io.Copy(io.Discard, decoder); err != nil {
		return err
	}
	if !sqlite || !duck || !blobs {
		return errors.New("snapshot missing oltp.db, market.duckdb or blobs directory")
	}
	if hex.EncodeToString(hash.Sum(nil)) != digest {
		return errors.New("snapshot sha256 mismatch")
	}
	return nil
}

func hashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func snapshotDigest(path string) (string, error) {
	for _, candidate := range []string{
		path + ".sha256",
		strings.TrimSuffix(path, filepath.Ext(path)) + ".sha256",
	} {
		raw, err := os.ReadFile(candidate)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return "", err
		}
		fields := strings.Fields(string(raw))
		if len(fields) > 0 && regexp.MustCompile(`^[a-fA-F0-9]{64}$`).MatchString(fields[0]) {
			return strings.ToLower(fields[0]), nil
		}
	}
	return hashFile(path)
}

func (a *API) volumeRestore(_ http.ResponseWriter, r *http.Request) (any, error) {
	body, err := readBodyMap(r)
	if err != nil {
		return nil, err
	}
	confirm, _ := body["confirm"].(bool)
	if !confirm {
		return nil, apiErr(http.StatusBadRequest, "CONFIRM_REQUIRED", "恢复会覆盖现有业务数据，必须显式提交 confirm: true")
	}
	if value, exists := body["target"]; exists && value != nil {
		return nil, badRequest("恢复目标由服务端连接决定，不接受请求体传入连接串")
	}
	rawName := ""
	if value, ok := body["filename"].(string); ok {
		rawName = strings.TrimSpace(value)
	}
	if rawName == "" {
		if value, ok := body["path"].(string); ok {
			rawName = strings.TrimSpace(value)
		}
	}
	if rawName == "" {
		if value, ok := body["snapshot"].(string); ok {
			rawName = strings.TrimSpace(value)
		}
	}
	if rawName == "" {
		return nil, badRequest("缺少 filename（快照文件名）")
	}
	base := filepath.Base(rawName)
	if rawName != base || base == "." || base == ".." || strings.ContainsAny(rawName, `/\`) {
		return nil, badRequest("快照文件名不能包含路径")
	}
	if !strings.HasSuffix(base, ".tar.zst") {
		return nil, badRequest("快照必须是 .tar.zst 文件")
	}
	dir := defaultSnapshotDir(a.store, a.hooks.SnapshotDir)
	archivePath := filepath.Join(dir, base)
	if relative, err := filepath.Rel(dir, archivePath); err != nil || relative != base {
		return nil, badRequest("快照文件名不能包含路径")
	}
	if info, err := os.Lstat(archivePath); err != nil || !info.Mode().IsRegular() {
		if errors.Is(err, os.ErrNotExist) {
			return nil, notFound("NOT_FOUND", "快照文件不存在")
		}
		return nil, badRequest("快照文件不可读")
	}
	expectedDigest := ""
	for _, sidecar := range []string{
		archivePath + ".sha256",
		strings.TrimSuffix(archivePath, filepath.Ext(archivePath)) + ".sha256",
	} {
		if raw, err := os.ReadFile(sidecar); err == nil {
			fields := strings.Fields(string(raw))
			if len(fields) > 0 {
				expectedDigest = strings.ToLower(fields[0])
			}
			break
		}
	}
	actualDigest, err := hashFile(archivePath)
	if err != nil {
		return nil, err
	}
	if expectedDigest != "" && expectedDigest != actualDigest {
		return nil, conflict("SNAPSHOT_CHECKSUM_MISMATCH", "快照 sha256 校验失败（文件可能被篡改）")
	}

	staging, err := os.MkdirTemp(a.store.DataDir, ".restore-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(staging)
	if err := extractSnapshot(archivePath, staging); err != nil {
		return nil, apiErr(http.StatusBadRequest, "SNAPSHOT_INVALID", "快照校验失败："+err.Error())
	}
	for _, name := range []string{"oltp.db", "market.duckdb"} {
		info, err := os.Stat(filepath.Join(staging, name))
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return nil, apiErr(http.StatusBadRequest, "SNAPSHOT_INVALID", "快照缺少 "+name)
		}
	}
	if info, err := os.Stat(filepath.Join(staging, "blobs")); err != nil || !info.IsDir() {
		return nil, apiErr(http.StatusBadRequest, "SNAPSHOT_INVALID", "快照缺少 blobs 目录")
	}
	if err := validateSnapshotDBs(staging); err != nil {
		return nil, apiErr(http.StatusBadRequest, "SNAPSHOT_INVALID", "快照数据库文件无效："+err.Error())
	}

	a.volumeMu.Lock()
	defer a.volumeMu.Unlock()

	ctx := context.Background()
	dataDir := a.store.DataDir
	stamp := time.Now().UnixNano()
	backups := map[string]string{}
	currentPaths := []string{
		filepath.Join(dataDir, "oltp.db"),
		filepath.Join(dataDir, "oltp.db-wal"),
		filepath.Join(dataDir, "oltp.db-shm"),
		filepath.Join(dataDir, "market.duckdb"),
		filepath.Join(dataDir, "market.duckdb.wal"),
		filepath.Join(dataDir, "blobs"),
	}
	if err := a.store.Close(); err != nil {
		return nil, fmt.Errorf("close store before restore: %w", err)
	}
	for _, path := range currentPaths {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		backup := fmt.Sprintf("%s.restore-backup-%d", path, stamp)
		if err := os.Rename(path, backup); err != nil {
			a.rollbackRestore(dataDir, backups)
			return nil, fmt.Errorf("stage current data for restore: %w", err)
		}
		backups[path] = backup
	}
	for _, name := range []string{"oltp.db", "market.duckdb", "blobs"} {
		source := filepath.Join(staging, name)
		target := filepath.Join(dataDir, name)
		if err := os.Rename(source, target); err != nil {
			a.rollbackRestore(dataDir, backups)
			return nil, fmt.Errorf("install restored %s: %w", name, err)
		}
	}
	fresh, err := storage.Open(ctx, dataDir)
	if err != nil {
		a.rollbackRestore(dataDir, backups)
		return nil, fmt.Errorf("reopen restored store: %w", err)
	}
	*a.store = *fresh
	for _, backup := range backups {
		_ = os.RemoveAll(backup)
	}
	return map[string]any{
		"filename": base, "restored": true, "verified": true,
		"sha256": actualDigest, "restored_at": nowISO(), "diffs": []string{},
	}, nil
}

func extractSnapshot(archivePath, staging string) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()
	decoder, err := zstd.NewReader(file)
	if err != nil {
		return err
	}
	defer decoder.Close()
	reader := tar.NewReader(decoder)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimSpace(header.Name)
		if name == "" || filepath.IsAbs(name) || strings.ContainsAny(name, `\`) {
			return fmt.Errorf("非法归档路径：%s", header.Name)
		}
		for _, segment := range strings.Split(filepath.ToSlash(name), "/") {
			if segment == ".." {
				return fmt.Errorf("非法归档路径：%s", header.Name)
			}
		}
		clean := filepath.Clean(name)
		if clean == "." {
			continue
		}
		if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("非法归档路径：%s", header.Name)
		}
		target := filepath.Join(staging, clean)
		relative, err := filepath.Rel(staging, target)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return fmt.Errorf("非法归档路径：%s", header.Name)
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}
			copyErr := func() error {
				defer out.Close()
				_, err := io.Copy(out, reader)
				return err
			}()
			if copyErr != nil {
				return copyErr
			}
		case tar.TypeSymlink, tar.TypeLink, tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return fmt.Errorf("归档包含不允许的文件类型：%s", header.Name)
		default:
			return fmt.Errorf("归档包含未知文件类型：%s", header.Name)
		}
	}
	return nil
}

func validateSnapshotDBs(staging string) error {
	for _, name := range []string{"oltp.db", "market.duckdb"} {
		file, err := os.Open(filepath.Join(staging, name))
		if err != nil {
			return err
		}
		err = validateSnapshotHeader(file, name)
		_ = file.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func validateSnapshotHeader(r io.Reader, name string) error {
	magic, offset := "SQLite format 3\x00", 0
	if name == "market.duckdb" {
		magic, offset = "DUCK", 8
	}
	header := make([]byte, offset+len(magic))
	if _, err := io.ReadFull(r, header); err != nil {
		return fmt.Errorf("%s 头部不完整: %w", name, err)
	}
	if string(header[offset:]) != magic {
		return fmt.Errorf("%s 数据库格式无效", name)
	}
	return nil
}

func (a *API) rollbackRestore(dataDir string, backups map[string]string) {
	for _, name := range []string{"oltp.db", "market.duckdb", "blobs"} {
		_ = os.RemoveAll(filepath.Join(dataDir, name))
	}
	for original, backup := range backups {
		_ = os.Rename(backup, original)
	}
	fresh, err := storage.Open(context.Background(), dataDir)
	if err == nil {
		*a.store = *fresh
	}
}
