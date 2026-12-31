package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	scipDispatchLockObject    = "dispatch-lock.json"
	scipGraphQLBatchSize      = 100
	scipMaxTarballBytes       = 512 << 20
	scipMaxTarScanEntries     = 500_000
	scipDefaultMaxConcurrency = 5
	cloudRunScope             = "https://www.googleapis.com/auth/cloud-platform"
	cloudRunDefaultBaseURL    = "https://run.googleapis.com"
	githubDefaultAPIBaseURL   = "https://api.github.com"
)

var languageMarkerFiles = map[string]string{
	"go.mod":           "go",
	"tsconfig.json":    "typescript",
	"package.json":     "typescript",
	"pyproject.toml":   "python",
	"requirements.txt": "python",
	"Cargo.toml":       "rust",
	"pom.xml":          "java",
	"build.gradle":     "java",
	"build.gradle.kts": "java",
}

type scipDispatchConfig struct {
	stagingBucket  string
	githubOrg      string
	repos          []string
	signerEmail    string
	gcpProject     string
	gcpRegion      string
	buildJobs      map[string]string
	maxConcurrency int
	urlTTL         time.Duration
	owner          string
	lockLease      time.Duration
	lockRenew      time.Duration
	now            func() time.Time
}

type repoHead struct {
	Name          string
	DatabaseID    int64
	CreatedAt     time.Time
	DefaultBranch string
	CommitSHA     string
}

type sourceManifest struct {
	Repo          string    `json:"repo"`
	GitHubRepoID  int64     `json:"github_repo_id"`
	Commit        string    `json:"commit"`
	DefaultBranch string    `json:"default_branch"`
	Languages     []string  `json:"languages"`
	FetchedAt     time.Time `json:"fetched_at"`
}

type latestMarker struct {
	Commit       string    `json:"commit"`
	GitHubRepoID int64     `json:"github_repo_id"`
	IndexedAt    time.Time `json:"indexed_at"`
	Source       string    `json:"source"`
}

type scipGitHubClient interface {
	batchRepoHeads(ctx context.Context, org string, repos []string) ([]repoHead, error)
	downloadTarball(ctx context.Context, org, repo, commit string, dst io.Writer) (int64, error)
}

type cloudRunJobLauncher interface {
	launchJob(ctx context.Context, project, region, job string, env map[string]string) error
}

func runSCIPDispatchCLI(ctx context.Context) error {
	cfg, appID, kmsKeyVersion, err := loadSCIPDispatchConfig()
	if err != nil {
		return err
	}
	gcs, err := newGCSClient(ctx, cfg.stagingBucket, gcsReadWriteScope)
	if err != nil {
		return err
	}
	signer, err := iamBlobSigner(ctx, cfg.signerEmail)
	if err != nil {
		return err
	}
	launcher, err := newCloudRunLauncher(ctx)
	if err != nil {
		return err
	}
	kmsSign, err := googleKMSSigner(ctx, kmsKeyVersion)
	if err != nil {
		return err
	}
	gh := newGitHubSCIPClient(githubDefaultAPIBaseURL, nil, func(callCtx context.Context, org string, repos []string) (githubTokenGrant, error) {
		signCtx, cancel := context.WithTimeout(callCtx, 3*time.Minute)
		defer cancel()
		jwt, err := appJWT(signCtx, kmsSign, appID, time.Now())
		if err != nil {
			return githubTokenGrant{}, err
		}
		client := &http.Client{
			Timeout:       20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		return installationToken(callCtx, client, githubDefaultAPIBaseURL, jwt, org, repos)
	})
	return runSCIPDispatch(ctx, cfg, gcs, gh, signer, launcher)
}

func loadSCIPDispatchConfig() (scipDispatchConfig, uint64, string, error) {
	bucket := strings.TrimSpace(os.Getenv("SCIP_STAGING_BUCKET"))
	if bucket == "" {
		return scipDispatchConfig{}, 0, "", errors.New("set SCIP_STAGING_BUCKET to the SCIP staging Cloud Storage bucket")
	}
	org := strings.TrimSpace(os.Getenv("GITHUB_ORG"))
	if org == "" {
		return scipDispatchConfig{}, 0, "", errors.New("set GITHUB_ORG to the GitHub organization login")
	}
	appID, err := strconv.ParseUint(os.Getenv("INDEX_GITHUB_APP_ID"), 10, 64)
	if err != nil || appID == 0 {
		return scipDispatchConfig{}, 0, "", errors.New("set INDEX_GITHUB_APP_ID to a positive GitHub App ID")
	}
	kmsKeyVersion := strings.TrimSpace(os.Getenv("INDEX_GITHUB_KMS_KEY_VERSION"))
	if kmsKeyVersion == "" {
		return scipDispatchConfig{}, 0, "", errors.New("set INDEX_GITHUB_KMS_KEY_VERSION to the index App's Cloud KMS key version")
	}
	repos := strings.Fields(os.Getenv("REPOSITORIES"))
	if len(repos) == 0 || len(repos) > 500 {
		return scipDispatchConfig{}, 0, "", errors.New("set REPOSITORIES to between 1 and 500 repository names")
	}
	for _, repo := range repos {
		if !repoNamePattern.MatchString(repo) || repo == "." || repo == ".." {
			return scipDispatchConfig{}, 0, "", fmt.Errorf("invalid repository name %q", repo)
		}
	}
	slices.Sort(repos)
	repos = slices.Compact(repos)

	signerEmail := strings.TrimSpace(os.Getenv("SCIP_SIGNER_EMAIL"))
	if signerEmail == "" {
		return scipDispatchConfig{}, 0, "", errors.New("set SCIP_SIGNER_EMAIL to the service account email for V4 URL signing")
	}
	project := strings.TrimSpace(os.Getenv("GCP_PROJECT"))
	if project == "" {
		return scipDispatchConfig{}, 0, "", errors.New("set GCP_PROJECT to the Google Cloud project ID")
	}
	region := strings.TrimSpace(os.Getenv("GCP_REGION"))
	if region == "" {
		return scipDispatchConfig{}, 0, "", errors.New("set GCP_REGION to the Google Cloud region")
	}

	rawJobs := strings.TrimSpace(os.Getenv("SCIP_BUILD_JOBS_JSON"))
	if rawJobs == "" {
		return scipDispatchConfig{}, 0, "", errors.New("set SCIP_BUILD_JOBS_JSON to a JSON map of language to Cloud Run Job name")
	}
	var buildJobs map[string]string
	if err := json.Unmarshal([]byte(rawJobs), &buildJobs); err != nil {
		return scipDispatchConfig{}, 0, "", fmt.Errorf("parse SCIP_BUILD_JOBS_JSON: %w", err)
	}
	if len(buildJobs) == 0 {
		return scipDispatchConfig{}, 0, "", errors.New("SCIP_BUILD_JOBS_JSON must configure at least one builder job")
	}
	for lang, job := range buildJobs {
		if strings.TrimSpace(lang) == "" || strings.TrimSpace(job) == "" {
			return scipDispatchConfig{}, 0, "", fmt.Errorf("invalid entry %q:%q in SCIP_BUILD_JOBS_JSON", lang, job)
		}
	}

	maxConc := scipDefaultMaxConcurrency
	if raw := strings.TrimSpace(os.Getenv("SCIP_MAX_CONCURRENCY")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return scipDispatchConfig{}, 0, "", fmt.Errorf("SCIP_MAX_CONCURRENCY must be a positive integer, got %q", raw)
		}
		maxConc = n
	}

	urlTTL := gcsV4DefaultTTL
	if raw := strings.TrimSpace(os.Getenv("SCIP_SIGNED_URL_TTL")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < time.Second || d > gcsV4MaxTTL {
			return scipDispatchConfig{}, 0, "", fmt.Errorf("SCIP_SIGNED_URL_TTL must be between 1s and 7d, got %q", raw)
		}
		urlTTL = d
	}

	owner := strings.TrimSpace(os.Getenv("CLOUD_RUN_EXECUTION"))
	if owner == "" {
		host, _ := os.Hostname()
		owner = fmt.Sprintf("%s-%s", host, randomHex(4))
	}

	return scipDispatchConfig{
		stagingBucket:  bucket,
		githubOrg:      org,
		repos:          repos,
		signerEmail:    signerEmail,
		gcpProject:     project,
		gcpRegion:      region,
		buildJobs:      buildJobs,
		maxConcurrency: maxConc,
		urlTTL:         urlTTL,
		owner:          owner,
		lockLease:      defaultLockLease,
		lockRenew:      defaultLockRenew,
		now:            time.Now,
	}, appID, kmsKeyVersion, nil
}

func runSCIPDispatch(
	ctx context.Context,
	cfg scipDispatchConfig,
	gcs *gcsClient,
	gh scipGitHubClient,
	signer blobSigner,
	launcher cloudRunJobLauncher,
) error {
	if cfg.now == nil {
		cfg.now = time.Now
	}
	if cfg.maxConcurrency < 1 {
		cfg.maxConcurrency = scipDefaultMaxConcurrency
	}
	if cfg.urlTTL == 0 {
		cfg.urlTTL = gcsV4DefaultTTL
	}
	if cfg.lockLease == 0 {
		cfg.lockLease = defaultLockLease
	}
	if cfg.lockRenew == 0 {
		cfg.lockRenew = defaultLockRenew
	}

	lock := newObjectLock(gcs, scipDispatchLockObject, cfg.owner, cfg.lockLease, cfg.lockRenew, cfg.now)
	acquired, holder, err := lock.acquire(ctx)
	if err != nil {
		return err
	}
	if !acquired {
		fmt.Fprintf(os.Stderr, "skipping scip-dispatch: lock held by %q\n", holder)
		return nil
	}
	defer lock.release()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopRenewal := lock.startRenewal(runCtx, cancel)
	defer stopRenewal()

	repos := slices.Clone(cfg.repos)
	slices.Sort(repos)
	repos = slices.Compact(repos)

	heads, err := fetchAllRepoHeads(runCtx, gh, cfg.githubOrg, repos)
	if err != nil {
		return fmt.Errorf("query repository heads: %w", err)
	}

	sem := make(chan struct{}, cfg.maxConcurrency)
	var (
		wg      sync.WaitGroup
		errMu   sync.Mutex
		runErrs []error
	)

	for _, head := range heads {
		if runCtx.Err() != nil {
			break
		}
		if head.CommitSHA == "" {
			fmt.Fprintf(os.Stderr, "skipping %s/%s: empty default branch HEAD\n", cfg.githubOrg, head.Name)
			continue
		}

		skip, err := shouldSkipRepo(runCtx, gcs, cfg.githubOrg, head)
		if err != nil {
			errMu.Lock()
			runErrs = append(runErrs, fmt.Errorf("check status for %s/%s: %w", cfg.githubOrg, head.Name, err))
			errMu.Unlock()
			continue
		}
		if skip {
			continue
		}

		select {
		case sem <- struct{}{}:
		case <-runCtx.Done():
			break
		}
		if runCtx.Err() != nil {
			break
		}

		wg.Add(1)
		go func(h repoHead) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := dispatchRepo(runCtx, cfg, gcs, gh, signer, launcher, h); err != nil {
				fmt.Fprintf(os.Stderr, "error dispatching %s/%s: %v\n", cfg.githubOrg, h.Name, err)
				errMu.Lock()
				runErrs = append(runErrs, fmt.Errorf("dispatch %s/%s: %w", cfg.githubOrg, h.Name, err))
				errMu.Unlock()
			}
		}(head)
	}

	wg.Wait()
	if runCtx.Err() != nil {
		return runCtx.Err()
	}
	return errors.Join(runErrs...)
}

func fetchAllRepoHeads(ctx context.Context, gh scipGitHubClient, org string, repos []string) ([]repoHead, error) {
	heads := make([]repoHead, 0, len(repos))
	for start := 0; start < len(repos); start += scipGraphQLBatchSize {
		end := min(start+scipGraphQLBatchSize, len(repos))
		batch, err := gh.batchRepoHeads(ctx, org, repos[start:end])
		if err != nil {
			return nil, err
		}
		heads = append(heads, batch...)
	}
	return heads, nil
}

func shouldSkipRepo(ctx context.Context, gcs *gcsClient, org string, head repoHead) (bool, error) {
	latestObj := scipLatestObject(org, head.Name)
	data, _, err := gcs.get(ctx, latestObj, "")
	if err == nil {
		var latest latestMarker
		if jsonErr := json.Unmarshal(data, &latest); jsonErr == nil {
			if latest.Commit == head.CommitSHA && latest.GitHubRepoID == head.DatabaseID {
				return true, nil
			}
		}
	} else if !errors.Is(err, errNotFound) {
		return false, fmt.Errorf("read %s: %w", latestObj, err)
	}

	srcObj := scipSourceManifestObject(org, head.Name)
	srcData, _, err := gcs.get(ctx, srcObj, "")
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", srcObj, err)
	}
	var src sourceManifest
	if jsonErr := json.Unmarshal(srcData, &src); jsonErr != nil {
		return false, nil
	}
	if src.Commit != head.CommitSHA || src.GitHubRepoID != head.DatabaseID {
		return false, nil
	}
	for _, lang := range src.Languages {
		if _, err := gcs.stat(ctx, scipRawIndexObject(org, head.Name, head.CommitSHA, lang)); err != nil {
			if errors.Is(err, errNotFound) {
				return false, nil
			}
			return false, err
		}
	}
	return true, nil
}

func dispatchRepo(
	ctx context.Context,
	cfg scipDispatchConfig,
	gcs *gcsClient,
	gh scipGitHubClient,
	signer blobSigner,
	launcher cloudRunJobLauncher,
	head repoHead,
) error {
	tmpFile, err := os.CreateTemp("", "scip-tarball-*.tar.gz")
	if err != nil {
		return fmt.Errorf("create temp tarball file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}()

	size, err := gh.downloadTarball(ctx, cfg.githubOrg, head.Name, head.CommitSHA, tmpFile)
	if err != nil {
		return fmt.Errorf("download tarball: %w", err)
	}
	if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind tarball: %w", err)
	}

	langs, err := inferLanguagesFromTarGz(tmpFile, cfg.buildJobs)
	if err != nil {
		return fmt.Errorf("infer languages: %w", err)
	}

	if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind tarball for upload: %w", err)
	}

	tarObj := scipSourceTarballObject(cfg.githubOrg, head.Name, head.CommitSHA)
	if _, err := gcs.put(ctx, tarObj, "application/gzip", tmpFile, size, nil); err != nil {
		return fmt.Errorf("upload %s: %w", tarObj, err)
	}

	now := cfg.now().UTC()
	fullRepo := fmt.Sprintf("github.com/%s/%s", cfg.githubOrg, head.Name)
	manifestPayload, err := json.MarshalIndent(sourceManifest{
		Repo:          fullRepo,
		GitHubRepoID:  head.DatabaseID,
		Commit:        head.CommitSHA,
		DefaultBranch: head.DefaultBranch,
		Languages:     langs,
		FetchedAt:     now,
	}, "", "  ")
	if err != nil {
		return err
	}
	manifestPayload = append(manifestPayload, '\n')
	srcManifestObj := scipSourceManifestObject(cfg.githubOrg, head.Name)
	if _, err := gcs.put(ctx, srcManifestObj, "application/json", bytes.NewReader(manifestPayload), int64(len(manifestPayload)), nil); err != nil {
		return fmt.Errorf("upload %s: %w", srcManifestObj, err)
	}

	for _, lang := range langs {
		jobName := cfg.buildJobs[lang]
		srcURL, err := signGCSURLV4(ctx, signer, v4SignRequest{
			Method:              http.MethodGet,
			Bucket:              cfg.stagingBucket,
			Object:              tarObj,
			Expires:             cfg.urlTTL,
			Now:                 now,
			ServiceAccountEmail: cfg.signerEmail,
		})
		if err != nil {
			return fmt.Errorf("sign GET URL for %s: %w", tarObj, err)
		}

		outObj := scipRawIndexObject(cfg.githubOrg, head.Name, head.CommitSHA, lang)
		outURL, err := signGCSURLV4(ctx, signer, v4SignRequest{
			Method:              http.MethodPut,
			Bucket:              cfg.stagingBucket,
			Object:              outObj,
			ContentType:         "application/zstd",
			Expires:             cfg.urlTTL,
			Now:                 now,
			ServiceAccountEmail: cfg.signerEmail,
		})
		if err != nil {
			return fmt.Errorf("sign PUT URL for %s: %w", outObj, err)
		}

		hashesObj := scipRawHashesObject(cfg.githubOrg, head.Name, head.CommitSHA, lang)
		hashesURL, err := signGCSURLV4(ctx, signer, v4SignRequest{
			Method:              http.MethodPut,
			Bucket:              cfg.stagingBucket,
			Object:              hashesObj,
			ContentType:         "application/zstd",
			Expires:             cfg.urlTTL,
			Now:                 now,
			ServiceAccountEmail: cfg.signerEmail,
		})
		if err != nil {
			return fmt.Errorf("sign PUT URL for %s: %w", hashesObj, err)
		}

		env := map[string]string{
			"SCIP_REPO":       fullRepo,
			"SCIP_COMMIT":     head.CommitSHA,
			"SCIP_LANGUAGE":   lang,
			"SCIP_SRC_URL":    srcURL,
			"SCIP_OUT_URL":    outURL,
			"SCIP_HASHES_URL": hashesURL,
		}
		if err := launcher.launchJob(ctx, cfg.gcpProject, cfg.gcpRegion, jobName, env); err != nil {
			return fmt.Errorf("launch builder job %s (%s): %w", jobName, lang, err)
		}
	}
	return nil
}

func inferLanguagesFromTarGz(r io.Reader, configuredJobs map[string]string) ([]string, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("open gzip stream: %w", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	found := make(map[string]struct{})
	entries := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar header: %w", err)
		}
		entries++
		if entries > scipMaxTarScanEntries {
			return nil, fmt.Errorf("tarball exceeds %d entries", scipMaxTarScanEntries)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}
		base := path.Base(strings.TrimSuffix(hdr.Name, "/"))
		lang, ok := languageMarkerFiles[base]
		if !ok {
			continue
		}
		if _, enabled := configuredJobs[lang]; enabled {
			found[lang] = struct{}{}
		}
	}

	langs := make([]string, 0, len(found))
	for lang := range found {
		langs = append(langs, lang)
	}
	slices.Sort(langs)
	return langs, nil
}

func scipSourceTarballObject(org, repo, commit string) string {
	return fmt.Sprintf("src/%s/%s/%s.tar.gz", org, repo, commit)
}

func scipSourceManifestObject(org, repo string) string {
	return fmt.Sprintf("src/%s/%s/source.json", org, repo)
}

func scipRawIndexObject(org, repo, commit, lang string) string {
	return fmt.Sprintf("raw/%s/%s/%s-%s.scip.zst", org, repo, commit, lang)
}

func scipRawHashesObject(org, repo, commit, lang string) string {
	return fmt.Sprintf("raw/%s/%s/%s-%s.hashes.json.zst", org, repo, commit, lang)
}

func scipLatestObject(org, repo string) string {
	return fmt.Sprintf("raw/%s/%s/latest.json", org, repo)
}

type tokenMinter func(ctx context.Context, org string, repos []string) (githubTokenGrant, error)

type githubSCIPClient struct {
	apiBaseURL       string
	hc               *http.Client
	mint             tokenMinter
	extraAllowedHost string
}

func newGitHubSCIPClient(apiBaseURL string, hc *http.Client, mint tokenMinter) *githubSCIPClient {
	if hc == nil {
		hc = &http.Client{
			Timeout:       2 * time.Minute,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	var extraHost string
	if u, err := url.Parse(apiBaseURL); err == nil && u.Hostname() != "" && !isGitHubHost(u.Hostname()) {
		extraHost = u.Host
	}
	return &githubSCIPClient{
		apiBaseURL:       strings.TrimRight(apiBaseURL, "/"),
		hc:               hc,
		mint:             mint,
		extraAllowedHost: extraHost,
	}
}

func (c *githubSCIPClient) batchRepoHeads(ctx context.Context, org string, repos []string) ([]repoHead, error) {
	if len(repos) == 0 {
		return nil, nil
	}
	grant, err := c.mint(ctx, org, repos)
	if err != nil {
		return nil, fmt.Errorf("mint GitHub token for GraphQL batch: %w", err)
	}

	var varDecls strings.Builder
	var repoFields strings.Builder
	variables := make(map[string]string, len(repos)+1)
	variables["org"] = org
	varDecls.WriteString("$org: String!")
	for i, repo := range repos {
		alias := fmt.Sprintf("r%d", i)
		varDecls.WriteString(", $")
		varDecls.WriteString(alias)
		varDecls.WriteString(": String!")
		fmt.Fprintf(&repoFields, "%s: repository(name: $%s) { name databaseId createdAt defaultBranchRef { name target { oid } } }\n", alias, alias)
		variables[alias] = repo
	}
	query := fmt.Sprintf("query(%s) {\n  organization(login: $org) {\n%s  }\n}", varDecls.String(), repoFields.String())

	reqBody, err := json.Marshal(struct {
		Query     string            `json:"query"`
		Variables map[string]string `json:"variables"`
	}{
		Query:     query,
		Variables: variables,
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBaseURL+"/graphql", bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+grant.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GitHub GraphQL request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub GraphQL returned HTTP %d", resp.StatusCode)
	}

	var gqlResp struct {
		Data struct {
			Organization map[string]*struct {
				Name             string    `json:"name"`
				DatabaseID       int64     `json:"databaseId"`
				CreatedAt        time.Time `json:"createdAt"`
				DefaultBranchRef *struct {
					Name   string `json:"name"`
					Target struct {
						OID string `json:"oid"`
					} `json:"target"`
				} `json:"defaultBranchRef"`
			} `json:"organization"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONObjectSize)).Decode(&gqlResp); err != nil {
		return nil, fmt.Errorf("decode GitHub GraphQL response: %w", err)
	}
	if gqlResp.Data.Organization == nil {
		if len(gqlResp.Errors) > 0 {
			return nil, fmt.Errorf("GitHub GraphQL error: %s", gqlResp.Errors[0].Message)
		}
		return nil, errors.New("GitHub GraphQL returned empty organization data")
	}

	heads := make([]repoHead, 0, len(repos))
	for i := range repos {
		alias := fmt.Sprintf("r%d", i)
		entry := gqlResp.Data.Organization[alias]
		if entry == nil {
			continue
		}
		head := repoHead{
			Name:       entry.Name,
			DatabaseID: entry.DatabaseID,
			CreatedAt:  entry.CreatedAt,
		}
		if entry.DefaultBranchRef != nil {
			head.DefaultBranch = entry.DefaultBranchRef.Name
			head.CommitSHA = entry.DefaultBranchRef.Target.OID
		}
		heads = append(heads, head)
	}
	return heads, nil
}

func (c *githubSCIPClient) downloadTarball(ctx context.Context, org, repo, commit string, dst io.Writer) (int64, error) {
	grant, err := c.mint(ctx, org, []string{repo})
	if err != nil {
		return 0, fmt.Errorf("mint 1-repo GitHub token for %s/%s: %w", org, repo, err)
	}

	endpoint := fmt.Sprintf("%s/repos/%s/%s/tarball/%s",
		c.apiBaseURL,
		url.PathEscape(org),
		url.PathEscape(repo),
		url.PathEscape(commit),
	)
	initialURL, err := url.Parse(endpoint)
	if err != nil {
		return 0, err
	}

	dlClient := *c.hc
	dlClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects downloading tarball")
		}
		if !isSafeTarballRedirect(req.URL, c.extraAllowedHost) {
			return fmt.Errorf("disallowed tarball redirect target %q", req.URL.Redacted())
		}
		if !strings.EqualFold(req.URL.Host, initialURL.Host) {
			req.Header.Del("Authorization")
		}
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+grant.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := dlClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("fetch tarball for %s/%s@%s: %w", org, repo, commit, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("tarball download for %s/%s returned HTTP %d", org, repo, resp.StatusCode)
	}

	n, err := io.Copy(dst, io.LimitReader(resp.Body, scipMaxTarballBytes+1))
	if err != nil {
		return 0, fmt.Errorf("read tarball body: %w", err)
	}
	if n > scipMaxTarballBytes {
		return 0, fmt.Errorf("tarball for %s/%s exceeds %d byte limit", org, repo, scipMaxTarballBytes)
	}
	return n, nil
}

func isSafeTarballRedirect(u *url.URL, extraAllowedHost string) bool {
	if u == nil {
		return false
	}
	if extraAllowedHost != "" && strings.EqualFold(u.Host, extraAllowedHost) && (u.Scheme == "http" || u.Scheme == "https") {
		return true
	}
	if u.Scheme != "https" {
		return false
	}
	return isGitHubHost(u.Hostname())
}

func isGitHubHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	return h == "github.com" ||
		h == "api.github.com" ||
		h == "codeload.github.com" ||
		strings.HasSuffix(h, ".github.com") ||
		strings.HasSuffix(h, ".githubusercontent.com")
}

type httpCloudRunLauncher struct {
	hc      *http.Client
	baseURL string
}

func newCloudRunLauncher(ctx context.Context) (*httpCloudRunLauncher, error) {
	baseHTTP := &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, baseHTTP)
	hc, err := google.DefaultClient(ctx, cloudRunScope)
	if err != nil {
		return nil, fmt.Errorf("find Cloud Run credentials: %w", err)
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &httpCloudRunLauncher{
		hc:      hc,
		baseURL: cloudRunDefaultBaseURL,
	}, nil
}

type runJobRequest struct {
	Overrides runJobOverrides `json:"overrides"`
}

type runJobOverrides struct {
	ContainerOverrides []runContainerOverride `json:"containerOverrides"`
}

type runContainerOverride struct {
	Env []runEnvVar `json:"env"`
}

type runEnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func (l *httpCloudRunLauncher) launchJob(ctx context.Context, project, region, job string, env map[string]string) error {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	envVars := make([]runEnvVar, 0, len(keys))
	for _, k := range keys {
		envVars = append(envVars, runEnvVar{Name: k, Value: env[k]})
	}

	payload, err := json.Marshal(runJobRequest{
		Overrides: runJobOverrides{
			ContainerOverrides: []runContainerOverride{{Env: envVars}},
		},
	})
	if err != nil {
		return err
	}

	endpoint := fmt.Sprintf("%s/v2/projects/%s/locations/%s/jobs/%s:run",
		strings.TrimRight(l.baseURL, "/"),
		url.PathEscape(project),
		url.PathEscape(region),
		url.PathEscape(job),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := l.hc.Do(req)
	if err != nil {
		return fmt.Errorf("call Cloud Run job %s: %w", job, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Cloud Run job %s:run returned HTTP %d", job, resp.StatusCode)
	}
	return nil
}
