package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	defaultListenAddr           = "127.0.0.1:6070"
	defaultPollInterval         = 30 * time.Second
	defaultInitialRetryInterval = 2 * time.Second
)

type serveConfig struct {
	bucket               string
	listenAddr           string
	indexDir             string
	pollInterval         time.Duration
	initialRetryInterval time.Duration
	webserverBin         string
}

func runServeCLI(ctx context.Context) error {
	bucket := strings.TrimSpace(os.Getenv("INDEX_BUCKET"))
	if bucket == "" {
		return errors.New("set INDEX_BUCKET to the index Cloud Storage bucket")
	}
	listen := strings.TrimSpace(os.Getenv("ZOEKT_LISTEN"))
	if listen == "" {
		listen = defaultListenAddr
	}
	gcs, err := newGCSClient(ctx, bucket, gcsReadOnlyScope)
	if err != nil {
		return err
	}
	return runServe(ctx, serveConfig{
		bucket:               bucket,
		listenAddr:           listen,
		pollInterval:         defaultPollInterval,
		initialRetryInterval: defaultInitialRetryInterval,
		webserverBin:         "zoekt-webserver",
	}, gcs)
}

type indexSyncer struct {
	gcs        *gcsClient
	stagingDir string
	activeDir  string
	installed  map[string]string
	lastETag   string
	lastGen    int64
}

func newIndexSyncer(gcs *gcsClient, baseDir string) (*indexSyncer, error) {
	stagingDir := filepath.Join(baseDir, "staging")
	activeDir := filepath.Join(baseDir, "active")
	if err := os.RemoveAll(stagingDir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(activeDir, 0o700); err != nil {
		return nil, err
	}
	return &indexSyncer{
		gcs:        gcs,
		stagingDir: stagingDir,
		activeDir:  activeDir,
		installed:  make(map[string]string),
	}, nil
}

func (s *indexSyncer) syncOnce(ctx context.Context) (changed bool, err error) {
	data, meta, err := s.gcs.get(ctx, currentObject, s.lastETag)
	if errors.Is(err, errNotModified) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	m, err := parseManifest(data)
	if err != nil {
		return false, err
	}
	if s.lastGen != 0 && meta.Generation == s.lastGen {
		s.lastETag = meta.ETag
		return false, nil
	}

	desired := make(map[string]shardManifest)
	for _, repo := range m.Repos {
		for _, shard := range repo.Shards {
			desired[shard.Filename] = shard
		}
	}

	for _, repo := range m.Repos {
		if err := s.syncRepo(ctx, repo); err != nil {
			return false, err
		}
	}

	entries, err := os.ReadDir(s.activeDir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".zoekt") {
			continue
		}
		if _, ok := desired[name]; ok {
			continue
		}
		if err := os.Remove(filepath.Join(s.activeDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		delete(s.installed, name)
	}

	s.lastETag = meta.ETag
	s.lastGen = meta.Generation
	return true, nil
}

func (s *indexSyncer) syncRepo(ctx context.Context, repo repoManifest) error {
	type staged struct {
		tmpPath string
		shard   shardManifest
	}
	var batch []staged
	defer func() {
		for _, item := range batch {
			_ = os.Remove(item.tmpPath)
		}
	}()

	for _, shard := range repo.Shards {
		if s.installed[shard.Filename] == shard.SHA256 {
			continue
		}
		tmpPath, err := s.downloadShard(ctx, shard)
		if err != nil {
			return err
		}
		batch = append(batch, staged{tmpPath: tmpPath, shard: shard})
	}

	for _, item := range batch {
		dst := filepath.Join(s.activeDir, item.shard.Filename)
		if err := advanceMtime(item.tmpPath, dst); err != nil {
			return err
		}
		if err := os.Rename(item.tmpPath, dst); err != nil {
			return err
		}
		s.installed[item.shard.Filename] = item.shard.SHA256
	}
	batch = nil
	return nil
}

func (s *indexSyncer) downloadShard(ctx context.Context, shard shardManifest) (string, error) {
	f, err := os.CreateTemp(s.stagingDir, "shard-*.tmp")
	if err != nil {
		return "", err
	}
	tmpPath := f.Name()
	success := false
	defer func() {
		if !success {
			_ = os.Remove(tmpPath)
		}
	}()

	h := sha256.New()
	meta, err := s.gcs.getStream(ctx, shard.Object, io.MultiWriter(f, h))
	closeErr := f.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if meta.Size != shard.Size {
		return "", fmt.Errorf("shard %s size mismatch: got %d, want %d", shard.Filename, meta.Size, shard.Size)
	}
	if gotHash := hex.EncodeToString(h.Sum(nil)); gotHash != shard.SHA256 {
		return "", fmt.Errorf("shard %s sha256 mismatch: got %s, want %s", shard.Filename, gotHash, shard.SHA256)
	}
	success = true
	return tmpPath, nil
}

func advanceMtime(newPath, existingPath string) error {
	oldInfo, err := os.Stat(existingPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	newInfo, err := os.Stat(newPath)
	if err != nil {
		return err
	}
	if !newInfo.ModTime().After(oldInfo.ModTime()) {
		next := oldInfo.ModTime().Add(time.Second)
		return os.Chtimes(newPath, next, next)
	}
	return nil
}

func runServe(ctx context.Context, cfg serveConfig, gcs *gcsClient) error {
	baseDir := cfg.indexDir
	if baseDir == "" {
		var err error
		baseDir, err = os.MkdirTemp("", "zoekt-serve-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(baseDir)
	}
	syncer, err := newIndexSyncer(gcs, baseDir)
	if err != nil {
		return err
	}

	for {
		if _, err := syncer.syncOnce(ctx); err == nil {
			break
		} else {
			fmt.Fprintf(os.Stderr, "waiting for initial index (%s): %v\n", currentObject, err)
		}
		timer := time.NewTimer(cfg.initialRetryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}

	cmd := exec.Command(cfg.webserverBin, "-index", syncer.activeDir, "-listen", cfg.listenAddr, "-html=false")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", cfg.webserverBin, err)
	}

	childErr := make(chan error, 1)
	go func() {
		childErr <- cmd.Wait()
	}()

	ticker := time.NewTicker(cfg.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case err := <-childErr:
			if err != nil {
				return fmt.Errorf("%s exited: %w", cfg.webserverBin, err)
			}
			return fmt.Errorf("%s exited unexpectedly", cfg.webserverBin)
		case <-ctx.Done():
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-childErr:
			case <-time.After(10 * time.Second):
				_ = cmd.Process.Kill()
				<-childErr
			}
			return nil
		case <-ticker.C:
			changed, err := syncer.syncOnce(ctx)
			if err != nil {
				fmt.Fprintf(os.Stderr, "warning: index poll failed (keeping current index): %v\n", err)
				continue
			}
			if changed {
				fmt.Fprintf(os.Stderr, "synced new index generation %d\n", syncer.lastGen)
			}
		}
	}
}
