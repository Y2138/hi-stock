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

type volumeSnapshotInfo struct {
	Filename  string `json:"filename"`
	SizeBytes int64  `json:"size_bytes"`
	CreatedAt string `json:"created_at"`
	SHA256    string `json:"sha256"`
}

func (a *API) volumeSnapshots(http.ResponseWriter, *http.Request) (any, error) {
	dir := defaultSnapshotDir(a.store, a.hooks.SnapshotDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return []volumeSnapshotInfo{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read snapshot directory: %w", err)
	}
	out := make([]volumeSnapshotInfo, 0)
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
		out = append(out, volumeSnapshotInfo{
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
	a.volumeMu.Lock()
	defer a.volumeMu.Unlock()

	ctx := context.Background()
	dir := defaultSnapshotDir(a.store, a.hooks.SnapshotDir)
	if err := ensureDir(dir); err != nil {
		return 0, nil, err
	}
	if err := a.store.OLTP.Checkpoint(ctx); err != nil {
		return 0, nil, fmt.Errorf("sqlite checkpoint: %w", err)
	}
	if err := a.store.OLAP.Checkpoint(ctx); err != nil {
		return 0, nil, fmt.Errorf("duckdb checkpoint: %w", err)
	}

	now := time.Now()
	filename := "snapshot-" + now.Format("20060102-150405") + ".tar.zst"
	target := filepath.Join(dir, filename)
	for sequence := 2; ; sequence++ {
		_, statErr := os.Stat(target)
		if errors.Is(statErr, os.ErrNotExist) {
			break
		}
		if statErr != nil {
			return 0, nil, statErr
		}
		filename = fmt.Sprintf("snapshot-%s-%d.tar.zst", now.Format("20060102-150405"), sequence)
		target = filepath.Join(dir, filename)
	}

	temp, err := os.CreateTemp(dir, ".snapshot-*.tar.zst")
	if err != nil {
		return 0, nil, err
	}
	tempPath := temp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tempPath)
		}
	}()

	encoder, err := zstd.NewWriter(temp, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	if err != nil {
		_ = temp.Close()
		return 0, nil, err
	}
	tarWriter := tar.NewWriter(encoder)
	if err := a.writeSnapshotEntries(tarWriter); err != nil {
		_ = tarWriter.Close()
		_ = encoder.Close()
		_ = temp.Close()
		return 0, nil, err
	}
	if err := tarWriter.Close(); err != nil {
		_ = encoder.Close()
		_ = temp.Close()
		return 0, nil, err
	}
	if err := encoder.Close(); err != nil {
		_ = temp.Close()
		return 0, nil, err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return 0, nil, err
	}
	if err := temp.Close(); err != nil {
		return 0, nil, err
	}
	if err := os.Rename(tempPath, target); err != nil {
		return 0, nil, err
	}
	cleanup = false
	digest, err := hashFile(target)
	if err != nil {
		return 0, nil, err
	}
	if err := os.WriteFile(target+".sha256", []byte(digest+"  "+filename+"\n"), 0o644); err != nil {
		return 0, nil, err
	}
	info, err := os.Stat(target)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, volumeSnapshotInfo{
		Filename: filename, SizeBytes: info.Size(),
		CreatedAt: info.ModTime().UTC().Format(time.RFC3339), SHA256: digest,
	}, nil
}

func (a *API) writeSnapshotEntries(tarWriter *tar.Writer) error {
	files := []string{
		filepath.Join(a.store.DataDir, "oltp.db"),
		filepath.Join(a.store.DataDir, "market.duckdb"),
	}
	for _, path := range files {
		if err := addFileToTar(tarWriter, path, filepath.Base(path)); err != nil {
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
		return addFileToTar(tarWriter, path, name)
	}); err != nil {
		return fmt.Errorf("archive blobs: %w", err)
	}
	return nil
}

func addFileToTar(tarWriter *tar.Writer, path, name string) error {
	info, err := os.Stat(path)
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
	_, err = io.Copy(tarWriter, file)
	return err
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
	sqliteHeader := make([]byte, 16)
	sqliteFile, err := os.Open(filepath.Join(staging, "oltp.db"))
	if err != nil {
		return err
	}
	if _, err := io.ReadFull(sqliteFile, sqliteHeader); err != nil {
		_ = sqliteFile.Close()
		return fmt.Errorf("oltp.db 头部不完整")
	}
	_ = sqliteFile.Close()
	if string(sqliteHeader) != "SQLite format 3\x00" {
		return fmt.Errorf("oltp.db 不是有效 SQLite 文件")
	}
	duckHeader := make([]byte, 12)
	duckFile, err := os.Open(filepath.Join(staging, "market.duckdb"))
	if err != nil {
		return err
	}
	if _, err := io.ReadFull(duckFile, duckHeader); err != nil {
		_ = duckFile.Close()
		return fmt.Errorf("market.duckdb 头部不完整")
	}
	_ = duckFile.Close()
	if string(duckHeader[8:12]) != "DUCK" {
		return fmt.Errorf("market.duckdb 不是有效 DuckDB 文件")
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
