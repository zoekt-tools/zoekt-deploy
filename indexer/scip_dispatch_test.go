package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func buildTestTarGz(t *testing.T, prefix string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		body := files[name]
		hdr := &tar.Header{
			Name:     prefix + "/" + name,
			Mode:     0o644,
			Size:     int64(len(body)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %s: %v", name, err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatalf("write tar body %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func testRSASigner(t *testing.T) (*rsa.PrivateKey, blobSigner) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	signer := func(_ context.Context, payload []byte) ([]byte, error) {
		sum := sha256.Sum256(payload)
		return rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	}
	return key, signer
}

func TestSignGCSURLV4_CanonicalRequestAndSignature(t *testing.T) {
	key, signer := testRSASigner(t)
	now := time.Date(2026, 5, 1, 12, 30, 45, 0, time.UTC)
	email := "zoekt-indexer@example-proj.iam.gserviceaccount.com"

	t.Run("GET without content-type", func(t *testing.T) {
		got, err := signGCSURLV4(context.Background(), signer, v4SignRequest{
			Method:              http.MethodGet,
			Bucket:              "my-staging-bucket",
			Object:              "src/acme/repo-a/deadbeef.tar.gz",
			Expires:             30 * time.Minute,
			Now:                 now,
			ServiceAccountEmail: email,
		})
		if err != nil {
			t.Fatalf("signGCSURLV4 GET: %v", err)
		}

		parsed, err := url.Parse(got)
		if err != nil {
			t.Fatalf("parse signed URL: %v", err)
		}
		if parsed.Scheme != "https" || parsed.Host != "storage.googleapis.com" {
			t.Fatalf("unexpected scheme/host: %s://%s", parsed.Scheme, parsed.Host)
		}
		if parsed.Path != "/my-staging-bucket/src/acme/repo-a/deadbeef.tar.gz" {
			t.Fatalf("unexpected path: %s", parsed.Path)
		}
		q := parsed.Query()
		if q.Get("X-Goog-Algorithm") != "GOOG4-RSA-SHA256" {
			t.Fatalf("algorithm = %q", q.Get("X-Goog-Algorithm"))
		}
		if q.Get("X-Goog-Date") != "20260501T123045Z" {
			t.Fatalf("date = %q", q.Get("X-Goog-Date"))
		}
		if q.Get("X-Goog-Expires") != "1800" {
			t.Fatalf("expires = %q", q.Get("X-Goog-Expires"))
		}
		if q.Get("X-Goog-SignedHeaders") != "host" {
			t.Fatalf("signedHeaders = %q", q.Get("X-Goog-SignedHeaders"))
		}

		wantCred := email + "/20260501/auto/storage/goog4_request"
		if q.Get("X-Goog-Credential") != wantCred {
			t.Fatalf("credential = %q, want %q", q.Get("X-Goog-Credential"), wantCred)
		}
		idx := strings.LastIndex(parsed.RawQuery, "&X-Goog-Signature=")
		if idx < 0 {
			t.Fatalf("missing signature parameter in %q", parsed.RawQuery)
		}
		canonicalQuery := parsed.RawQuery[:idx]
		canonicalReq := strings.Join([]string{
			"GET",
			"/my-staging-bucket/src/acme/repo-a/deadbeef.tar.gz",
			canonicalQuery,
			"host:storage.googleapis.com\n",
			"host",
			"UNSIGNED-PAYLOAD",
		}, "\n")
		reqHash := sha256.Sum256([]byte(canonicalReq))
		stringToSign := strings.Join([]string{
			"GOOG4-RSA-SHA256",
			"20260501T123045Z",
			"20260501/auto/storage/goog4_request",
			hex.EncodeToString(reqHash[:]),
		}, "\n")

		sigBytes, err := hex.DecodeString(q.Get("X-Goog-Signature"))
		if err != nil {
			t.Fatalf("decode signature hex: %v", err)
		}
		stsHash := sha256.Sum256([]byte(stringToSign))
		if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, stsHash[:], sigBytes); err != nil {
			t.Fatalf("RSA signature verification failed: %v", err)
		}
	})

	t.Run("PUT with content-type", func(t *testing.T) {
		got, err := signGCSURLV4(context.Background(), signer, v4SignRequest{
			Method:              http.MethodPut,
			Bucket:              "my-staging-bucket",
			Object:              "raw/acme/repo a/abc-go.scip.zst",
			ContentType:         "application/zstd",
			Expires:             15 * time.Minute,
			Now:                 now,
			ServiceAccountEmail: email,
		})
		if err != nil {
			t.Fatalf("signGCSURLV4 PUT: %v", err)
		}
		if !strings.Contains(got, "/my-staging-bucket/raw/acme/repo%20a/abc-go.scip.zst?") {
			t.Fatalf("expected RFC3986 path escaping in %q", got)
		}
		parsed, err := url.Parse(got)
		if err != nil {
			t.Fatalf("parse URL: %v", err)
		}
		q := parsed.Query()
		if q.Get("X-Goog-SignedHeaders") != "content-type;host" {
			t.Fatalf("signedHeaders = %q, want content-type;host", q.Get("X-Goog-SignedHeaders"))
		}
		if q.Get("X-Goog-Expires") != "900" {
			t.Fatalf("expires = %q, want 900", q.Get("X-Goog-Expires"))
		}
		idx := strings.LastIndex(parsed.RawQuery, "&X-Goog-Signature=")
		canonicalQuery := parsed.RawQuery[:idx]
		canonicalReq := strings.Join([]string{
			"PUT",
			"/my-staging-bucket/raw/acme/repo%20a/abc-go.scip.zst",
			canonicalQuery,
			"content-type:application/zstd\nhost:storage.googleapis.com\n",
			"content-type;host",
			"UNSIGNED-PAYLOAD",
		}, "\n")
		reqHash := sha256.Sum256([]byte(canonicalReq))
		stringToSign := strings.Join([]string{
			"GOOG4-RSA-SHA256",
			"20260501T123045Z",
			"20260501/auto/storage/goog4_request",
			hex.EncodeToString(reqHash[:]),
		}, "\n")
		sigBytes, err := hex.DecodeString(q.Get("X-Goog-Signature"))
		if err != nil {
			t.Fatalf("decode signature hex: %v", err)
		}
		stsHash := sha256.Sum256([]byte(stringToSign))
		if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, stsHash[:], sigBytes); err != nil {
			t.Fatalf("RSA signature verification failed: %v", err)
		}
	})
}

func TestSignBlobWithClient(t *testing.T) {
	var gotPath string
	var gotPayload []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		var body struct {
			Payload []byte `json:"payload"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotPayload = body.Payload
		_ = json.NewEncoder(w).Encode(map[string]any{
			"signedBlob": []byte("signed-bytes"),
		})
	}))
	defer srv.Close()

	sig, err := signBlobWithClient(context.Background(), srv.Client(), srv.URL, "svc@proj.iam.gserviceaccount.com", []byte("hello"))
	if err != nil {
		t.Fatalf("signBlobWithClient: %v", err)
	}
	if gotPath != "/v1/projects/-/serviceAccounts/svc@proj.iam.gserviceaccount.com:signBlob" {
		t.Fatalf("unexpected path: %q", gotPath)
	}
	if string(gotPayload) != "hello" || string(sig) != "signed-bytes" {
		t.Fatalf("got payload=%q sig=%q", gotPayload, sig)
	}
}

func TestGitHubSCIPClient_GraphQLBatching(t *testing.T) {
	var (
		mu          sync.Mutex
		batchSizes  []int
		mintedCalls [][]string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/graphql" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Query     string            `json:"query"`
			Variables map[string]string `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		orgMap := make(map[string]any)
		count := 0
		for k, v := range req.Variables {
			if k == "org" {
				continue
			}
			count++
			orgMap[k] = map[string]any{
				"name":       v,
				"databaseId": 1000 + count,
				"createdAt":  "2025-01-01T00:00:00Z",
				"defaultBranchRef": map[string]any{
					"name":   "main",
					"target": map[string]any{"oid": "sha-" + v},
				},
			}
		}
		mu.Lock()
		batchSizes = append(batchSizes, count)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"organization": orgMap},
		})
	}))
	defer srv.Close()

	gh := newGitHubSCIPClient(srv.URL, srv.Client(), func(_ context.Context, _ string, repos []string) (githubTokenGrant, error) {
		mu.Lock()
		mintedCalls = append(mintedCalls, slices.Clone(repos))
		mu.Unlock()
		return githubTokenGrant{Token: "tok", ExpiresAt: time.Now().Add(time.Hour)}, nil
	})

	repos := make([]string, 105)
	for i := range repos {
		repos[i] = fmt.Sprintf("repo-%03d", i)
	}
	heads, err := fetchAllRepoHeads(context.Background(), gh, "acme", repos)
	if err != nil {
		t.Fatalf("fetchAllRepoHeads: %v", err)
	}
	if len(heads) != 105 {
		t.Fatalf("got %d heads, want 105", len(heads))
	}
	if !slices.Equal(batchSizes, []int{100, 5}) {
		t.Fatalf("batchSizes = %v, want [100 5]", batchSizes)
	}
	if len(mintedCalls) != 2 || len(mintedCalls[0]) != 100 || len(mintedCalls[1]) != 5 {
		t.Fatalf("unexpected mintedCalls lens: %d", len(mintedCalls))
	}
	if heads[0].Name != "repo-000" || heads[0].CommitSHA != "sha-repo-000" || heads[0].DefaultBranch != "main" {
		t.Fatalf("unexpected first head: %+v", heads[0])
	}
}

func TestGitHubSCIPClient_TarballRedirectSafety(t *testing.T) {
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("evil"))
	}))
	defer evil.Close()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evil.URL+"/steal", http.StatusFound)
	}))
	defer api.Close()

	gh := newGitHubSCIPClient(api.URL, api.Client(), func(_ context.Context, _ string, repos []string) (githubTokenGrant, error) {
		if !slices.Equal(repos, []string{"repo-a"}) {
			return githubTokenGrant{}, fmt.Errorf("expected 1-repo token, got %v", repos)
		}
		return githubTokenGrant{Token: "one-repo-tok"}, nil
	})

	var buf bytes.Buffer
	_, err := gh.downloadTarball(context.Background(), "acme", "repo-a", "abc123", &buf)
	if err == nil || !strings.Contains(err.Error(), "disallowed tarball redirect") {
		t.Fatalf("expected disallowed redirect error, got: %v", err)
	}
}

func TestInferLanguagesFromTarGz(t *testing.T) {
	archive := buildTestTarGz(t, "acme-poly-1234", map[string]string{
		"go.mod":                   "module example.com/poly\n",
		"web/tsconfig.json":        "{}",
		"scripts/pyproject.toml":   "[project]\n",
		"native/Cargo.toml":        "[package]\n",
		"jvm/build.gradle.kts":     "",
		"README.md":                "hello",
	})

	allJobs := map[string]string{
		"go":         "job-go",
		"typescript": "job-ts",
		"python":     "job-py",
		"rust":       "job-rs",
		"java":       "job-java",
	}
	got, err := inferLanguagesFromTarGz(bytes.NewReader(archive), allJobs)
	if err != nil {
		t.Fatalf("inferLanguagesFromTarGz(all): %v", err)
	}
	wantAll := []string{"go", "java", "python", "rust", "typescript"}
	if !slices.Equal(got, wantAll) {
		t.Fatalf("got %v, want %v", got, wantAll)
	}

	subsetJobs := map[string]string{
		"go":         "job-go",
		"typescript": "job-ts",
	}
	gotSubset, err := inferLanguagesFromTarGz(bytes.NewReader(archive), subsetJobs)
	if err != nil {
		t.Fatalf("inferLanguagesFromTarGz(subset): %v", err)
	}
	if !slices.Equal(gotSubset, []string{"go", "typescript"}) {
		t.Fatalf("got %v, want [go typescript]", gotSubset)
	}
}

func TestRunSCIPDispatch_EndToEndAndUnchangedSkip(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	fakeStore, gcs := newFakeGCS(t, "scip-staging", func() time.Time { return now })

	unchangedMarker, _ := json.Marshal(latestMarker{
		Commit:       "commit-unchanged",
		GitHubRepoID: 101,
		IndexedAt:    now.Add(-time.Hour),
		Source:       "ci",
	})
	fakeStore.objects["raw/acme/unchanged-repo/latest.json"] = &fakeGCSObject{
		data:        unchangedMarker,
		generation:  1,
		timeCreated: now.Add(-time.Hour),
	}

	recreatedMarker, _ := json.Marshal(latestMarker{
		Commit:       "commit-recreated",
		GitHubRepoID: 200,
		IndexedAt:    now.Add(-time.Hour),
		Source:       "pull",
	})
	fakeStore.objects["raw/acme/recreated-repo/latest.json"] = &fakeGCSObject{
		data:        recreatedMarker,
		generation:  2,
		timeCreated: now.Add(-time.Hour),
	}

	goTsTar := buildTestTarGz(t, "acme-changed-commit-changed", map[string]string{
		"go.mod":            "module example.com/changed\n",
		"ui/package.json":   `{"name":"ui"}`,
		"py/pyproject.toml": "[project]\n",
	})
	goOnlyTar := buildTestTarGz(t, "acme-recreated-commit-recreated", map[string]string{
		"go.mod": "module example.com/recreated\n",
	})

	var (
		mu              sync.Mutex
		tarballTokens   = make(map[string][]string)
		tarballFetched  []string
		launchedPayload = make(map[string][]runJobRequest)
	)

	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			var req struct {
				Variables map[string]string `json:"variables"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			orgData := map[string]any{}
			for k, name := range req.Variables {
				if k == "org" {
					continue
				}
				switch name {
				case "unchanged-repo":
					orgData[k] = map[string]any{
						"name": "unchanged-repo", "databaseId": 101, "createdAt": "2024-01-01T00:00:00Z",
						"defaultBranchRef": map[string]any{"name": "main", "target": map[string]any{"oid": "commit-unchanged"}},
					}
				case "changed-repo":
					orgData[k] = map[string]any{
						"name": "changed-repo", "databaseId": 102, "createdAt": "2024-01-01T00:00:00Z",
						"defaultBranchRef": map[string]any{"name": "main", "target": map[string]any{"oid": "commit-changed"}},
					}
				case "recreated-repo":
					orgData[k] = map[string]any{
						"name": "recreated-repo", "databaseId": 202, "createdAt": "2026-01-01T00:00:00Z",
						"defaultBranchRef": map[string]any{"name": "main", "target": map[string]any{"oid": "commit-recreated"}},
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"organization": orgData}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/acme/"):
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/repos/acme/"), "/")
			repo := parts[0]
			mu.Lock()
			tarballFetched = append(tarballFetched, repo)
			mu.Unlock()
			switch repo {
			case "changed-repo":
				_, _ = w.Write(goTsTar)
			case "recreated-repo":
				_, _ = w.Write(goOnlyTar)
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ghServer.Close()

	runServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body runJobRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		launchedPayload[r.URL.Path] = append(launchedPayload[r.URL.Path], body)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"name":"operations/1"}`)
	}))
	defer runServer.Close()

	gh := newGitHubSCIPClient(ghServer.URL, ghServer.Client(), func(_ context.Context, _ string, repos []string) (githubTokenGrant, error) {
		if len(repos) == 1 {
			mu.Lock()
			tarballTokens[repos[0]] = slices.Clone(repos)
			mu.Unlock()
		}
		return githubTokenGrant{Token: "tok-" + strings.Join(repos, ","), ExpiresAt: now.Add(time.Hour)}, nil
	})
	_, signer := testRSASigner(t)
	launcher := &httpCloudRunLauncher{hc: runServer.Client(), baseURL: runServer.URL}

	cfg := scipDispatchConfig{
		stagingBucket: "scip-staging",
		githubOrg:     "acme",
		repos:         []string{"unchanged-repo", "changed-repo", "recreated-repo"},
		signerEmail:   "indexer@proj.iam.gserviceaccount.com",
		gcpProject:    "proj",
		gcpRegion:     "asia-northeast1",
		buildJobs: map[string]string{
			"go":         "zoekt-scip-build-go",
			"typescript": "zoekt-scip-build-typescript",
		},
		maxConcurrency: 2,
		urlTTL:         30 * time.Minute,
		owner:          "exec-1",
		now:            func() time.Time { return now },
	}

	if err := runSCIPDispatch(context.Background(), cfg, gcs, gh, signer, launcher); err != nil {
		t.Fatalf("runSCIPDispatch: %v", err)
	}

	if _, exists := fakeStore.objects[scipDispatchLockObject]; exists {
		t.Fatalf("expected %s to be released", scipDispatchLockObject)
	}

	slices.Sort(tarballFetched)
	if !slices.Equal(tarballFetched, []string{"changed-repo", "recreated-repo"}) {
		t.Fatalf("tarballFetched = %v, want [changed-repo recreated-repo]", tarballFetched)
	}
	if !slices.Equal(tarballTokens["changed-repo"], []string{"changed-repo"}) {
		t.Fatalf("expected 1-repo token for changed-repo, got %v", tarballTokens["changed-repo"])
	}
	if !slices.Equal(tarballTokens["recreated-repo"], []string{"recreated-repo"}) {
		t.Fatalf("expected 1-repo token for recreated-repo, got %v", tarballTokens["recreated-repo"])
	}

	if _, ok := fakeStore.objects["src/acme/changed-repo/commit-changed.tar.gz"]; !ok {
		t.Fatalf("missing uploaded tarball for changed-repo")
	}
	srcRaw, ok := fakeStore.objects["src/acme/changed-repo/source.json"]
	if !ok {
		t.Fatalf("missing source.json for changed-repo")
	}
	var src sourceManifest
	if err := json.Unmarshal(srcRaw.data, &src); err != nil {
		t.Fatalf("unmarshal source.json: %v", err)
	}
	if src.Repo != "github.com/acme/changed-repo" || src.GitHubRepoID != 102 || src.Commit != "commit-changed" || !slices.Equal(src.Languages, []string{"go", "typescript"}) {
		t.Fatalf("unexpected source.json: %+v", src)
	}

	goRuns := launchedPayload["/v2/projects/proj/locations/asia-northeast1/jobs/zoekt-scip-build-go:run"]
	tsRuns := launchedPayload["/v2/projects/proj/locations/asia-northeast1/jobs/zoekt-scip-build-typescript:run"]
	if len(goRuns) != 2 {
		t.Fatalf("expected 2 go job launches (changed + recreated), got %d", len(goRuns))
	}
	if len(tsRuns) != 1 {
		t.Fatalf("expected 1 typescript job launch (changed), got %d", len(tsRuns))
	}
	envMap := make(map[string]string)
	for _, ev := range tsRuns[0].Overrides.ContainerOverrides[0].Env {
		envMap[ev.Name] = ev.Value
	}
	if envMap["SCIP_REPO"] != "github.com/acme/changed-repo" || envMap["SCIP_COMMIT"] != "commit-changed" || envMap["SCIP_LANGUAGE"] != "typescript" {
		t.Fatalf("unexpected core env vars: %+v", envMap)
	}
	if !strings.Contains(envMap["SCIP_SRC_URL"], "/scip-staging/src/acme/changed-repo/commit-changed.tar.gz?") || !strings.Contains(envMap["SCIP_SRC_URL"], "X-Goog-Signature=") {
		t.Fatalf("unexpected SCIP_SRC_URL: %s", envMap["SCIP_SRC_URL"])
	}
	if !strings.Contains(envMap["SCIP_OUT_URL"], "/scip-staging/raw/acme/changed-repo/commit-changed-typescript.scip.zst?") {
		t.Fatalf("unexpected SCIP_OUT_URL: %s", envMap["SCIP_OUT_URL"])
	}
	if !strings.Contains(envMap["SCIP_HASHES_URL"], "/scip-staging/raw/acme/changed-repo/commit-changed-typescript.hashes.json.zst?") {
		t.Fatalf("unexpected SCIP_HASHES_URL: %s", envMap["SCIP_HASHES_URL"])
	}
}

func TestRunSCIPDispatch_LockContentionSkipsCleanly(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	fakeStore, gcs := newFakeGCS(t, "scip-staging", func() time.Time { return now })

	activeLock, _ := json.Marshal(leaseLock{
		Owner:      "other-exec",
		AcquiredAt: now.Add(-time.Minute),
		ExpiresAt:  now.Add(4 * time.Minute),
	})
	fakeStore.objects[scipDispatchLockObject] = &fakeGCSObject{
		data:        activeLock,
		generation:  1,
		timeCreated: now.Add(-time.Minute),
	}

	ghCalled := false
	gh := &stubSCIPGitHub{
		onBatch: func() { ghCalled = true },
	}
	launcher := &stubCloudRunLauncher{}

	cfg := scipDispatchConfig{
		stagingBucket: "scip-staging",
		githubOrg:     "acme",
		repos:         []string{"repo-a"},
		signerEmail:   "indexer@proj.iam.gserviceaccount.com",
		gcpProject:    "proj",
		gcpRegion:     "asia-northeast1",
		buildJobs:     map[string]string{"go": "job-go"},
		owner:         "exec-2",
		now:           func() time.Time { return now },
	}
	if err := runSCIPDispatch(context.Background(), cfg, gcs, gh, nil, launcher); err != nil {
		t.Fatalf("expected clean skip on lock contention, got: %v", err)
	}
	if ghCalled || launcher.calls != 0 {
		t.Fatalf("expected zero GitHub/launcher calls when lock held, got ghCalled=%v launcherCalls=%d", ghCalled, launcher.calls)
	}
}

type stubSCIPGitHub struct {
	onBatch func()
}

func (s *stubSCIPGitHub) batchRepoHeads(_ context.Context, _ string, _ []string) ([]repoHead, error) {
	if s.onBatch != nil {
		s.onBatch()
	}
	return nil, nil
}

func (s *stubSCIPGitHub) downloadTarball(_ context.Context, _, _, _ string, _ io.Writer) (int64, error) {
	return 0, nil
}

type stubCloudRunLauncher struct {
	calls int
}

func (s *stubCloudRunLauncher) launchJob(_ context.Context, _, _, _ string, _ map[string]string) error {
	s.calls++
	return nil
}

func TestRunMain_UsageIncludesSCIPDispatch(t *testing.T) {
	err := runMain(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "scip-dispatch") {
		t.Fatalf("expected usage to mention scip-dispatch, got: %v", err)
	}
}

func TestShouldSkipRepo_SourceManifestAndRawOutputCheck(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	fakeStore, gcs := newFakeGCS(t, "scip-staging", func() time.Time { return now })
	head := repoHead{Name: "demo", DatabaseID: 55, CommitSHA: "abc123"}

	srcBytes, _ := json.Marshal(sourceManifest{
		Repo:         "github.com/acme/demo",
		GitHubRepoID: 55,
		Commit:       "abc123",
		Languages:    []string{"go"},
		FetchedAt:    now.Add(-10 * time.Minute),
	})
	fakeStore.objects["src/acme/demo/source.json"] = &fakeGCSObject{data: srcBytes, generation: 1}

	skip, err := shouldSkipRepo(context.Background(), gcs, "acme", head)
	if err != nil {
		t.Fatalf("shouldSkipRepo (missing raw): %v", err)
	}
	if skip {
		t.Fatalf("expected skip=false when raw .scip.zst is missing")
	}

	fakeStore.objects["raw/acme/demo/abc123-go.scip.zst"] = &fakeGCSObject{data: []byte("zst"), generation: 2}
	skip, err = shouldSkipRepo(context.Background(), gcs, "acme", head)
	if err != nil {
		t.Fatalf("shouldSkipRepo (present raw): %v", err)
	}
	if !skip {
		t.Fatalf("expected skip=true when source.json matches and all raw .scip.zst exist")
	}
}
