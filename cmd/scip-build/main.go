package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
)

const (
	defaultMaxExtractFiles = 200_000
	defaultMaxExtractBytes = 512 << 20
	httpTimeout            = 10 * time.Minute
)

type buildConfig struct {
	Repo            string
	Commit          string
	Language        string
	SrcURL          string
	OutURL          string
	HashesURL       string
	IndexerCmd      string
	MaxExtractFiles int
	MaxExtractBytes int64
}

type hashesPayload struct {
	Files map[string]string `json:"files"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := loadBuildConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	client := &http.Client{
		Timeout:       httpTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if err := runBuild(ctx, cfg, client); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func loadBuildConfig() (buildConfig, error) {
	cfg := buildConfig{
		Repo:            strings.TrimSpace(os.Getenv("SCIP_REPO")),
		Commit:          strings.TrimSpace(os.Getenv("SCIP_COMMIT")),
		Language:        strings.TrimSpace(os.Getenv("SCIP_LANGUAGE")),
		SrcURL:          strings.TrimSpace(os.Getenv("SCIP_SRC_URL")),
		OutURL:          strings.TrimSpace(os.Getenv("SCIP_OUT_URL")),
		HashesURL:       strings.TrimSpace(os.Getenv("SCIP_HASHES_URL")),
		IndexerCmd:      strings.TrimSpace(os.Getenv("SCIP_INDEXER_CMD")),
		MaxExtractFiles: defaultMaxExtractFiles,
		MaxExtractBytes: defaultMaxExtractBytes,
	}
	if cfg.SrcURL == "" {
		return buildConfig{}, errors.New("SCIP_SRC_URL is required")
	}
	if cfg.OutURL == "" {
		return buildConfig{}, errors.New("SCIP_OUT_URL is required")
	}
	if cfg.HashesURL == "" {
		return buildConfig{}, errors.New("SCIP_HASHES_URL is required")
	}
	if cfg.IndexerCmd == "" {
		return buildConfig{}, errors.New("SCIP_INDEXER_CMD is required")
	}
	return cfg, nil
}

func runBuild(ctx context.Context, cfg buildConfig, client *http.Client) error {
	if cfg.MaxExtractFiles <= 0 {
		cfg.MaxExtractFiles = defaultMaxExtractFiles
	}
	if cfg.MaxExtractBytes <= 0 {
		cfg.MaxExtractBytes = defaultMaxExtractBytes
	}

	workDir, err := os.MkdirTemp("", "scip-build-*")
	if err != nil {
		return fmt.Errorf("create work dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	srcDir := filepath.Join(workDir, "src")
	outDir := filepath.Join(workDir, "out")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return err
	}

	if err := downloadAndExtract(ctx, client, cfg.SrcURL, srcDir, cfg.MaxExtractFiles, cfg.MaxExtractBytes); err != nil {
		return err
	}

	hashes, err := hashSourceTree(srcDir)
	if err != nil {
		return fmt.Errorf("hash source tree: %w", err)
	}

	outFile := filepath.Join(outDir, "index.scip")
	cmd := exec.CommandContext(ctx, "sh", "-c", cfg.IndexerCmd)
	cmd.Dir = srcDir
	cmd.Env = append(os.Environ(), "SCIP_OUT_FILE="+outFile)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("run SCIP indexer (%s): %w", cfg.Language, err)
	}

	scipPath := outFile
	if _, err := os.Stat(scipPath); errors.Is(err, os.ErrNotExist) {
		fallback := filepath.Join(srcDir, "index.scip")
		if _, err2 := os.Stat(fallback); err2 == nil {
			scipPath = fallback
		} else {
			return fmt.Errorf("SCIP indexer did not produce %s or %s", outFile, fallback)
		}
	}

	scipZstPath := filepath.Join(outDir, "index.scip.zst")
	scipZstSize, err := compressFileZstd(scipPath, scipZstPath)
	if err != nil {
		return fmt.Errorf("compress SCIP index: %w", err)
	}
	scipZstFile, err := os.Open(scipZstPath)
	if err != nil {
		return err
	}
	uploadErr := putZstd(ctx, client, cfg.OutURL, scipZstFile, scipZstSize)
	_ = scipZstFile.Close()
	if uploadErr != nil {
		return fmt.Errorf("upload SCIP index: %w", uploadErr)
	}

	hashesJSON, err := json.Marshal(hashesPayload{Files: hashes})
	if err != nil {
		return fmt.Errorf("encode hashes.json: %w", err)
	}
	hashesZst, err := compressBytesZstd(hashesJSON)
	if err != nil {
		return fmt.Errorf("compress hashes.json: %w", err)
	}
	if err := putZstd(ctx, client, cfg.HashesURL, bytes.NewReader(hashesZst), int64(len(hashesZst))); err != nil {
		return fmt.Errorf("upload hashes.json: %w", err)
	}
	return nil
}

func downloadAndExtract(ctx context.Context, client *http.Client, srcURL, dstDir string, maxFiles int, maxBytes int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srcURL, nil)
	if err != nil {
		return fmt.Errorf("build download request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download source tarball: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download source tarball: HTTP %d", resp.StatusCode)
	}
	return extractTarGz(resp.Body, dstDir, maxFiles, maxBytes)
}

func extractTarGz(r io.Reader, dstDir string, maxFiles int, maxBytes int64) error {
	cleanRoot, err := filepath.Abs(dstDir)
	if err != nil {
		return err
	}

	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("open gzip stream: %w", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	var (
		fileCount  int
		totalBytes int64
	)

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar header: %w", err)
		}

		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeGNULongName || hdr.Typeflag == tar.TypeGNULongLink {
			continue
		}

		rel, ok, err := stripTarRootDir(hdr.Name)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}

		dstPath := filepath.Join(cleanRoot, filepath.FromSlash(rel))
		if !isWithinRoot(cleanRoot, dstPath) {
			return fmt.Errorf("tar entry %q escapes extraction root", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := ensureNoSymlinkParents(cleanRoot, dstPath); err != nil {
				return err
			}
			if err := os.MkdirAll(dstPath, 0o755); err != nil {
				return err
			}

		case tar.TypeReg, tar.TypeRegA:
			fileCount++
			if fileCount > maxFiles {
				return fmt.Errorf("tarball exceeds maximum file count (%d)", maxFiles)
			}
			if err := ensureNoSymlinkParents(cleanRoot, dstPath); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
				return err
			}
			if err := rejectExistingSymlink(dstPath); err != nil {
				return err
			}
			remaining := maxBytes - totalBytes
			if remaining < 0 {
				return fmt.Errorf("tarball exceeds maximum decompressed size (%d bytes)", maxBytes)
			}
			mode := fs.FileMode(hdr.Mode) & 0o777
			if mode == 0 {
				mode = 0o644
			}
			f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			n, copyErr := io.Copy(f, io.LimitReader(tr, remaining+1))
			closeErr := f.Close()
			if copyErr != nil {
				return fmt.Errorf("extract %s: %w", rel, copyErr)
			}
			if closeErr != nil {
				return fmt.Errorf("close %s: %w", rel, closeErr)
			}
			totalBytes += n
			if totalBytes > maxBytes {
				return fmt.Errorf("tarball exceeds maximum decompressed size (%d bytes)", maxBytes)
			}

		case tar.TypeSymlink:
			fileCount++
			if fileCount > maxFiles {
				return fmt.Errorf("tarball exceeds maximum file count (%d)", maxFiles)
			}
			if hdr.Linkname == "" || strings.HasPrefix(hdr.Linkname, "/") || strings.ContainsRune(hdr.Linkname, '\x00') || strings.Contains(hdr.Linkname, `\`) {
				return fmt.Errorf("symlink %q has disallowed target %q", hdr.Name, hdr.Linkname)
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(dstPath), filepath.FromSlash(hdr.Linkname)))
			if !isWithinRoot(cleanRoot, resolved) {
				return fmt.Errorf("symlink %q target %q escapes extraction root", hdr.Name, hdr.Linkname)
			}
			if err := ensureNoSymlinkParents(cleanRoot, dstPath); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
				return err
			}
			_ = os.Remove(dstPath)
			if err := os.Symlink(hdr.Linkname, dstPath); err != nil {
				return fmt.Errorf("create symlink %s: %w", rel, err)
			}

		case tar.TypeLink:
			fileCount++
			if fileCount > maxFiles {
				return fmt.Errorf("tarball exceeds maximum file count (%d)", maxFiles)
			}
			linkRel, linkOK, err := stripTarRootDir(hdr.Linkname)
			if err != nil || !linkOK {
				return fmt.Errorf("hardlink %q has disallowed target %q", hdr.Name, hdr.Linkname)
			}
			targetPath := filepath.Join(cleanRoot, filepath.FromSlash(linkRel))
			if !isWithinRoot(cleanRoot, targetPath) {
				return fmt.Errorf("hardlink %q target %q escapes extraction root", hdr.Name, hdr.Linkname)
			}
			if err := ensureNoSymlinkParents(cleanRoot, dstPath); err != nil {
				return err
			}
			if err := ensureNoSymlinkParents(cleanRoot, targetPath); err != nil {
				return err
			}
			if err := rejectExistingSymlink(targetPath); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
				return err
			}
			if err := os.Link(targetPath, dstPath); err != nil {
				return fmt.Errorf("create hardlink %s: %w", rel, err)
			}

		default:
		}
	}
	return nil
}

func stripTarRootDir(rawName string) (string, bool, error) {
	if rawName == "" || strings.ContainsRune(rawName, '\x00') || strings.Contains(rawName, `\`) {
		return "", false, fmt.Errorf("invalid tar entry name %q", rawName)
	}
	if strings.HasPrefix(rawName, "/") {
		return "", false, fmt.Errorf("absolute tar entry path %q is not allowed", rawName)
	}
	trimmed := strings.TrimPrefix(rawName, "./")
	trimmed = strings.TrimSuffix(trimmed, "/")
	if trimmed == "" || trimmed == "." {
		return "", false, nil
	}
	segments := strings.Split(trimmed, "/")
	for _, seg := range segments {
		if seg == ".." {
			return "", false, fmt.Errorf("path traversal in tar entry %q", rawName)
		}
	}
	// Strip GitHub's single top-level directory (<org>-<repo>-<sha>/).
	if len(segments) == 1 {
		return "", false, nil
	}
	var cleaned []string
	for _, seg := range segments[1:] {
		if seg == "" || seg == "." {
			continue
		}
		cleaned = append(cleaned, seg)
	}
	if len(cleaned) == 0 {
		return "", false, nil
	}
	rel := strings.Join(cleaned, "/")
	if !filepath.IsLocal(filepath.FromSlash(rel)) {
		return "", false, fmt.Errorf("non-local tar entry path %q", rawName)
	}
	return rel, true, nil
}

func isWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func ensureNoSymlinkParents(root, target string) error {
	rel, err := filepath.Rel(root, filepath.Dir(target))
	if err != nil {
		return err
	}
	if rel == "." {
		return nil
	}
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("path traverses symlink %q", cur)
		}
	}
	return nil
}

func rejectExistingSymlink(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to overwrite symlink %q", path)
	}
	return nil
}

func hashSourceTree(srcDir string) (map[string]string, error) {
	hashes := make(map[string]string)
	err := filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		digest, err := hashFileLFNormalized(path)
		if err != nil {
			return fmt.Errorf("hash %s: %w", rel, err)
		}
		hashes[filepath.ToSlash(rel)] = digest
		return nil
	})
	if err != nil {
		return nil, err
	}
	return hashes, nil
}

func hashFileLFNormalized(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	return hashReaderLFNormalized(f)
}

func hashReaderLFNormalized(r io.Reader) (string, error) {
	h := sha256.New()
	inBuf := make([]byte, 32*1024)
	outBuf := make([]byte, 0, len(inBuf)+1)
	pendingCR := false

	for {
		n, err := r.Read(inBuf)
		if n > 0 {
			outBuf = outBuf[:0]
			for _, b := range inBuf[:n] {
				if pendingCR {
					if b == '\n' {
						outBuf = append(outBuf, '\n')
						pendingCR = false
						continue
					}
					outBuf = append(outBuf, '\r')
					pendingCR = false
				}
				if b == '\r' {
					pendingCR = true
					continue
				}
				outBuf = append(outBuf, b)
			}
			if len(outBuf) > 0 {
				_, _ = h.Write(outBuf)
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
	}
	if pendingCR {
		_, _ = h.Write([]byte{'\r'})
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:8]), nil
}

func compressFileZstd(srcPath, dstPath string) (int64, error) {
	in, err := os.Open(srcPath)
	if err != nil {
		return 0, err
	}
	defer func() { _ = in.Close() }()

	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	enc, err := zstd.NewWriter(out)
	if err != nil {
		_ = out.Close()
		return 0, err
	}
	if _, err := io.Copy(enc, in); err != nil {
		_ = enc.Close()
		_ = out.Close()
		return 0, err
	}
	if err := enc.Close(); err != nil {
		_ = out.Close()
		return 0, err
	}
	info, err := out.Stat()
	if err != nil {
		_ = out.Close()
		return 0, err
	}
	if err := out.Close(); err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func compressBytesZstd(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf)
	if err != nil {
		return nil, err
	}
	if _, err := enc.Write(data); err != nil {
		_ = enc.Close()
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func putZstd(ctx context.Context, client *http.Client, endpoint string, body io.Reader, size int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/zstd")
	req.ContentLength = size
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("PUT returned HTTP %d", resp.StatusCode)
	}
	return nil
}
