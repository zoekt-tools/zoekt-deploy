package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const defaultGCGracePeriod = 24 * time.Hour

type indexConfig struct {
	bucket        string
	githubOrg     string
	repos         []string
	indexerImage  string
	owner         string
	lockLease     time.Duration
	lockRenew     time.Duration
	gcGracePeriod time.Duration
	now           func() time.Time
	gitHistory    *historyPublisher
}

type localShard struct {
	filename string
	path     string
	sha256   string
	size     int64
}

type localRepoIndex struct {
	commit string
	shards []localShard
}

type repoIndexer interface {
	head(ctx context.Context, org, repo string) (branch, commit string, err error)
	indexRepo(ctx context.Context, org, repo, branch, workDir, bareDir string) (localRepoIndex, error)
}

func runIndexCLI(ctx context.Context) error {
	cfg, appID, kmsKeyVersion, err := loadIndexConfig()
	if err != nil {
		return err
	}
	gcs, err := newGCSClient(ctx, cfg.bucket, gcsReadWriteScope)
	if err != nil {
		return err
	}
	indexer := &gitRepoIndexer{
		mint: func(ctx context.Context) (githubTokenGrant, error) {
			return mintGitHubToken(ctx, appID, kmsKeyVersion, cfg.githubOrg, cfg.repos)
		},
	}
	if bucket := strings.TrimSpace(os.Getenv("GIT_HISTORY_BUCKET")); bucket != "" {
		if bucket == cfg.bucket || !historyOrg.MatchString(cfg.githubOrg) {
			return errors.New("git history requires its own bucket and a valid GitHub organization")
		}
		store, err := newGCSClient(ctx, bucket, gcsReadWriteScope)
		if err != nil {
			return err
		}
		gh := newGitHubSCIPClient(githubDefaultAPIBaseURL, nil, func(ctx context.Context, _ string, _ []string) (githubTokenGrant, error) {
			return indexer.token(ctx)
		})
		cfg.gitHistory = &historyPublisher{
			gcs: store, source: historyGit{git: indexer}, workDir: os.Getenv("GIT_HISTORY_WORK_DIR"),
			metadata: func(ctx context.Context, org string, repos []string) ([]repoHead, error) {
				return fetchAllRepoHeads(ctx, gh, org, repos)
			},
		}
	}
	return runIndex(ctx, cfg, gcs, indexer)
}

func loadIndexConfig() (indexConfig, uint64, string, error) {
	bucket := strings.TrimSpace(os.Getenv("INDEX_BUCKET"))
	if bucket == "" {
		return indexConfig{}, 0, "", errors.New("set INDEX_BUCKET to the index Cloud Storage bucket")
	}
	org := strings.TrimSpace(os.Getenv("GITHUB_ORG"))
	if org == "" {
		return indexConfig{}, 0, "", errors.New("set GITHUB_ORG to the GitHub organization login")
	}
	appID, err := strconv.ParseUint(os.Getenv("INDEX_GITHUB_APP_ID"), 10, 64)
	if err != nil || appID == 0 {
		return indexConfig{}, 0, "", errors.New("set INDEX_GITHUB_APP_ID to a positive GitHub App ID")
	}
	kmsKeyVersion := strings.TrimSpace(os.Getenv("INDEX_GITHUB_KMS_KEY_VERSION"))
	if kmsKeyVersion == "" {
		return indexConfig{}, 0, "", errors.New("set INDEX_GITHUB_KMS_KEY_VERSION to the index App's Cloud KMS key version")
	}
	repos := strings.Fields(os.Getenv("REPOSITORIES"))
	if len(repos) == 0 || len(repos) > 500 {
		return indexConfig{}, 0, "", errors.New("set REPOSITORIES to between 1 and 500 repository names")
	}
	for _, repo := range repos {
		if !repoNamePattern.MatchString(repo) || repo == "." || repo == ".." {
			return indexConfig{}, 0, "", fmt.Errorf("invalid repository name %q", repo)
		}
	}
	slices.Sort(repos)
	repos = slices.Compact(repos)

	owner := strings.TrimSpace(os.Getenv("CLOUD_RUN_EXECUTION"))
	if owner == "" {
		host, _ := os.Hostname()
		owner = fmt.Sprintf("%s-%s", host, randomHex(4))
	}

	return indexConfig{
		bucket:        bucket,
		githubOrg:     org,
		repos:         repos,
		indexerImage:  strings.TrimSpace(os.Getenv("INDEXER_IMAGE")),
		owner:         owner,
		lockLease:     defaultLockLease,
		lockRenew:     defaultLockRenew,
		gcGracePeriod: defaultGCGracePeriod,
		now:           time.Now,
	}, appID, kmsKeyVersion, nil
}

func runIndex(ctx context.Context, cfg indexConfig, gcs *gcsClient, indexer repoIndexer) error {
	lock := newIndexLock(gcs, cfg.owner, cfg.lockLease, cfg.lockRenew, cfg.now)
	acquired, holder, err := lock.acquire(ctx)
	if err != nil {
		return err
	}
	if !acquired {
		fmt.Fprintf(os.Stderr, "skipping run: index lock held by %q\n", holder)
		return nil
	}
	defer lock.release()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopRenewal := lock.startRenewal(runCtx, cancel)
	defer stopRenewal()

	var prevManifest manifest
	var prevGen int64
	hasPrev := false
	prevByName := make(map[string]repoManifest)

	data, meta, err := gcs.get(runCtx, currentObject, "")
	switch {
	case err == nil:
		m, parseErr := parseManifest(data)
		if parseErr != nil {
			return fmt.Errorf("parse existing %s: %w", currentObject, parseErr)
		}
		prevManifest, prevGen, hasPrev = m, meta.Generation, true
		for _, r := range m.Repos {
			prevByName[r.Name] = r
		}
	case errors.Is(err, errNotFound):
	default:
		return fmt.Errorf("read %s: %w", currentObject, err)
	}

	repos := slices.Clone(cfg.repos)
	slices.Sort(repos)

	var history *historyRun
	var historyErr error
	if cfg.gitHistory != nil {
		history, historyErr = cfg.gitHistory.begin(runCtx, cfg)
	}
	results := make([]repoManifest, 0, len(repos))
	for _, repo := range repos {
		if runCtx.Err() != nil {
			return runCtx.Err()
		}
		fullName := fmt.Sprintf("github.com/%s/%s", cfg.githubOrg, repo)
		var prepared preparedHistory
		if history != nil && historyErr == nil {
			prepared, historyErr = history.prepare(runCtx, repo, fullName)
			if historyErr != nil {
				historyErr = fmt.Errorf("prepare git history for %s: %w", fullName, historyErr)
			}
		}
		branch, commit := prepared.branch, prepared.commit
		if branch == "" {
			var err error
			branch, commit, err = indexer.head(runCtx, cfg.githubOrg, repo)
			if err != nil {
				prepared.close()
				return errors.Join(fmt.Errorf("inspect %s/%s: %w", cfg.githubOrg, repo, err), historyErr)
			}
		}
		if prev, ok := prevByName[fullName]; ok &&
			hasPrev &&
			prevManifest.GitHubOrg == cfg.githubOrg &&
			prevManifest.IndexerImage == cfg.indexerImage &&
			prev.DefaultBranch == branch &&
			prev.Commit == commit &&
			shardsExist(runCtx, gcs, prev.Shards) {
			results = append(results, prev)
			prepared.close()
			continue
		}

		entry, err := indexAndUploadRepo(runCtx, gcs, indexer, cfg.githubOrg, repo, fullName, branch, prepared.bareDir)
		prepared.close()
		if err != nil {
			return errors.Join(err, historyErr)
		}
		results = append(results, entry)
	}

	current, indexErr := publishIndex(runCtx, gcs, cfg, prevManifest, prevGen, results)
	if history != nil && historyErr == nil {
		historyErr = history.finish(runCtx)
	}
	if historyErr != nil {
		historyErr = fmt.Errorf("git history publication failed: %w", historyErr)
	}
	if indexErr == nil {
		if err := collectGarbage(runCtx, gcs, current, cfg.now().UTC(), cfg.gcGracePeriod); err != nil {
			fmt.Fprintf(os.Stderr, "warning: garbage collection incomplete: %v\n", err)
		}
	}
	return errors.Join(indexErr, historyErr)
}

func publishIndex(
	ctx context.Context,
	gcs *gcsClient,
	cfg indexConfig,
	prev manifest,
	prevGen int64,
	results []repoManifest,
) (manifest, error) {
	sameSource := prev.GitHubOrg == cfg.githubOrg && prev.IndexerImage == cfg.indexerImage
	if sameSource && reposEqual(prev.Repos, results) {
		fmt.Fprintf(os.Stderr, "index unchanged (%d repos, manifest %s)\n", len(results), prev.ID)
		return prev, nil
	}
	now := cfg.now().UTC()
	next := manifest{
		SchemaVersion: manifestSchemaVersion,
		ID:            fmt.Sprintf("%s-%s", now.Format("20060102T150405Z"), randomHex(4)),
		CreatedAt:     now,
		GitHubOrg:     cfg.githubOrg,
		IndexerImage:  cfg.indexerImage,
		Repos:         results,
	}
	encoded, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return manifest{}, err
	}
	encoded = append(encoded, '\n')

	zero := int64(0)
	if _, err := gcs.put(ctx, manifestObjectName(next.ID), "application/json", bytes.NewReader(encoded), int64(len(encoded)), &zero); err != nil {
		return manifest{}, fmt.Errorf("write history manifest %s: %w", next.ID, err)
	}
	if _, err := gcs.put(ctx, currentObject, "application/json", bytes.NewReader(encoded), int64(len(encoded)), &prevGen); err != nil {
		return manifest{}, fmt.Errorf("publish %s: %w", currentObject, err)
	}
	fmt.Fprintf(os.Stderr, "published manifest %s (%d repos)\n", next.ID, len(next.Repos))
	return next, nil
}

func shardsExist(ctx context.Context, gcs *gcsClient, shards []shardManifest) bool {
	if len(shards) == 0 {
		return false
	}
	for _, s := range shards {
		if _, err := gcs.stat(ctx, s.Object); err != nil {
			return false
		}
	}
	return true
}

func indexAndUploadRepo(ctx context.Context, gcs *gcsClient, indexer repoIndexer, org, repo, fullName, branch, bareDir string) (repoManifest, error) {
	workDir, err := os.MkdirTemp("", "zoekt-repo-*")
	if err != nil {
		return repoManifest{}, err
	}
	defer os.RemoveAll(workDir)

	local, err := indexer.indexRepo(ctx, org, repo, branch, workDir, bareDir)
	if err != nil {
		return repoManifest{}, fmt.Errorf("index %s/%s: %w", org, repo, err)
	}
	if len(local.shards) == 0 {
		return repoManifest{}, fmt.Errorf("index %s/%s produced no shards", org, repo)
	}
	slices.SortFunc(local.shards, func(a, b localShard) int {
		return cmp.Compare(a.filename, b.filename)
	})

	shards := make([]shardManifest, 0, len(local.shards))
	zero := int64(0)
	for _, ls := range local.shards {
		objName := shardObjectName(ls.sha256)
		f, err := os.Open(ls.path)
		if err != nil {
			return repoManifest{}, err
		}
		_, uploadErr := gcs.put(ctx, objName, "application/octet-stream", f, ls.size, &zero)
		closeErr := f.Close()
		if uploadErr == nil && !errors.Is(closeErr, os.ErrClosed) {
			uploadErr = closeErr
		}
		if uploadErr != nil && !errors.Is(uploadErr, errPreconditionFailed) {
			return repoManifest{}, fmt.Errorf("upload shard %s for %s/%s: %w", ls.filename, org, repo, uploadErr)
		}
		shards = append(shards, shardManifest{
			Filename: ls.filename,
			Object:   objName,
			SHA256:   ls.sha256,
			Size:     ls.size,
		})
	}

	return repoManifest{
		Name:          fullName,
		DefaultBranch: branch,
		Commit:        local.commit,
		Shards:        shards,
	}, nil
}

func collectGarbage(ctx context.Context, gcs *gcsClient, current manifest, now time.Time, gracePeriod time.Duration) error {
	protected := make(map[string]struct{})
	for _, r := range current.Repos {
		for _, s := range r.Shards {
			protected[s.Object] = struct{}{}
		}
	}

	manifests, err := gcs.list(ctx, manifestPrefix)
	if err != nil {
		return fmt.Errorf("list manifests: %w", err)
	}
	currentHistoryName := manifestObjectName(current.ID)
	var deleteManifests []objectMeta
	for _, obj := range manifests {
		if !strings.HasSuffix(obj.Name, ".json") {
			continue
		}
		if obj.Name == currentHistoryName {
			continue
		}
		if now.Sub(obj.TimeCreated) >= gracePeriod {
			deleteManifests = append(deleteManifests, obj)
			continue
		}
		data, _, err := gcs.get(ctx, obj.Name, "")
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read retained manifest %s: %w", obj.Name, err)
		}
		m, err := parseManifest(data)
		if err != nil {
			return fmt.Errorf("parse retained manifest %s: %w", obj.Name, err)
		}
		for _, r := range m.Repos {
			for _, s := range r.Shards {
				protected[s.Object] = struct{}{}
			}
		}
	}

	shards, err := gcs.list(ctx, shardPrefix)
	if err != nil {
		return fmt.Errorf("list shards: %w", err)
	}
	for _, s := range shards {
		if _, ok := protected[s.Name]; ok || now.Sub(s.TimeCreated) < gracePeriod {
			continue
		}
		gen := s.Generation
		if err := gcs.delete(ctx, s.Name, &gen); err != nil &&
			!errors.Is(err, errNotFound) && !errors.Is(err, errPreconditionFailed) {
			return fmt.Errorf("delete unreferenced shard %s: %w", s.Name, err)
		}
	}

	for _, m := range deleteManifests {
		gen := m.Generation
		if err := gcs.delete(ctx, m.Name, &gen); err != nil &&
			!errors.Is(err, errNotFound) && !errors.Is(err, errPreconditionFailed) {
			return fmt.Errorf("delete expired manifest %s: %w", m.Name, err)
		}
	}
	return nil
}

type gitRepoIndexer struct {
	mint  func(context.Context) (githubTokenGrant, error)
	grant githubTokenGrant
}

func (g *gitRepoIndexer) token(ctx context.Context) (githubTokenGrant, error) {
	if g.grant.Token == "" || time.Until(g.grant.ExpiresAt) <= 10*time.Minute {
		grant, err := g.mint(ctx)
		if err != nil {
			return githubTokenGrant{}, err
		}
		g.grant = grant
	}
	return g.grant, nil
}

func (g *gitRepoIndexer) gitEnv(ctx context.Context) ([]string, error) {
	grant, err := g.token(ctx)
	if err != nil {
		return nil, err
	}
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + grant.Token))
	return append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=http.https://github.com/.extraheader",
		"GIT_CONFIG_VALUE_0=AUTHORIZATION: basic "+basic,
		"GIT_CONFIG_KEY_1=http.followRedirects",
		"GIT_CONFIG_VALUE_1=false",
	), nil
}

func (g *gitRepoIndexer) head(ctx context.Context, org, repo string) (branch, commit string, err error) {
	env, err := g.gitEnv(ctx)
	if err != nil {
		return "", "", err
	}
	repoURL := fmt.Sprintf("https://github.com/%s/%s.git", org, repo)
	cmd := exec.CommandContext(ctx, "git", "ls-remote", "--symref", repoURL, "HEAD")
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return "", "", fmt.Errorf("git ls-remote failed: %w", err)
	}
	return parseLSRemoteHEAD(out)
}

func parseLSRemoteHEAD(out []byte) (branch, commit string, err error) {
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := scanner.Text()
		if rest, ok := strings.CutPrefix(line, "ref: "); ok {
			fields := strings.Fields(rest)
			if len(fields) == 2 && fields[1] == "HEAD" {
				branch = strings.TrimPrefix(fields[0], "refs/heads/")
			}
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == "HEAD" {
			commit = fields[0]
		}
	}
	if err := scanner.Err(); err != nil {
		return "", "", err
	}
	if branch == "" || commit == "" {
		return "", "", errors.New("could not determine default branch and HEAD commit")
	}
	return branch, commit, nil
}

func (g *gitRepoIndexer) indexRepo(ctx context.Context, org, repo, branch, workDir, bareDir string) (localRepoIndex, error) {
	if bareDir == "" {
		env, err := g.gitEnv(ctx)
		if err != nil {
			return localRepoIndex{}, err
		}
		bareDir = filepath.Join(workDir, repo+".git")
		repoURL := fmt.Sprintf("https://github.com/%s/%s.git", org, repo)
		if err := runCmd(ctx, env, "git", "clone", "--quiet", "--bare", "--depth=1", "--branch", branch, repoURL, bareDir); err != nil {
			return localRepoIndex{}, fmt.Errorf("git clone failed: %w", err)
		}
	}
	out, err := gitOutput(ctx, nil, bareDir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return localRepoIndex{}, fmt.Errorf("resolve fetched HEAD: %w", err)
	}
	commit := strings.TrimSpace(string(out))
	if !historyOID.MatchString(commit) && !sha256HexPattern.MatchString(commit) {
		return localRepoIndex{}, errors.New("fetched HEAD has an invalid object ID")
	}
	shardsDir := filepath.Join(workDir, "shards")
	if err := os.MkdirAll(shardsDir, 0o700); err != nil {
		return localRepoIndex{}, err
	}

	for _, kv := range [][2]string{
		{"zoekt.name", fmt.Sprintf("github.com/%s/%s", org, repo)},
		{"zoekt.default-branch", branch},
		{"zoekt.web-url", fmt.Sprintf("https://github.com/%s/%s", org, repo)},
		{"zoekt.web-url-type", "github"},
	} {
		if err := runCmd(ctx, nil, "git", "-C", bareDir, "config", kv[0], kv[1]); err != nil {
			return localRepoIndex{}, fmt.Errorf("git config %s failed: %w", kv[0], err)
		}
	}
	if err := runCmd(ctx, nil, "zoekt-git-index", "-index", shardsDir, bareDir); err != nil {
		return localRepoIndex{}, fmt.Errorf("zoekt-git-index failed: %w", err)
	}

	matches, err := filepath.Glob(filepath.Join(shardsDir, "*.zoekt"))
	if err != nil {
		return localRepoIndex{}, err
	}
	shards := make([]localShard, 0, len(matches))
	for _, p := range matches {
		sum, size, err := hashFile(p)
		if err != nil {
			return localRepoIndex{}, err
		}
		shards = append(shards, localShard{
			filename: filepath.Base(p),
			path:     p,
			sha256:   sum,
			size:     size,
		})
	}
	return localRepoIndex{commit: commit, shards: shards}, nil
}

func runCmd(ctx context.Context, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	if env != nil {
		cmd.Env = env
	}
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
