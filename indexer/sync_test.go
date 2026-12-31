package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeGCSObject struct {
	data        []byte
	generation  int64
	etag        string
	timeCreated time.Time
}

type fakeGCS struct {
	mu      sync.Mutex
	bucket  string
	nextGen int64
	objects map[string]*fakeGCSObject
	now     func() time.Time

	corruptObject string
	failGetOnce   string
}

func newFakeGCS(t *testing.T, bucket string, now func() time.Time) (*fakeGCS, *gcsClient) {
	t.Helper()
	if now == nil {
		now = time.Now
	}
	f := &fakeGCS{
		bucket:  bucket,
		objects: make(map[string]*fakeGCSObject),
		now:     now,
	}
	client := &gcsClient{
		hc: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			if req.Body != nil {
				defer req.Body.Close()
			}
			rec := httptest.NewRecorder()
			f.handle(rec, req)
			return rec.Result(), nil
		})},
		baseURL: "https://storage.example.invalid",
		bucket:  bucket,
	}
	return f, client
}

func (f *fakeGCS) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	uploadPrefix := "/upload/storage/v1/b/" + f.bucket + "/o"
	storagePrefix := "/storage/v1/b/" + f.bucket + "/o"

	if r.Method == http.MethodPost && r.URL.Path == uploadPrefix {
		name := r.URL.Query().Get("name")
		if name == "" {
			http.Error(w, "missing name", http.StatusBadRequest)
			return
		}
		if match := r.URL.Query().Get("ifGenerationMatch"); match != "" {
			want, err := strconv.ParseInt(match, 10, 64)
			if err != nil {
				http.Error(w, "bad ifGenerationMatch", http.StatusBadRequest)
				return
			}
			var cur int64
			if obj, ok := f.objects[name]; ok {
				cur = obj.generation
			}
			if cur != want {
				http.Error(w, "precondition failed", http.StatusPreconditionFailed)
				return
			}
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		f.nextGen++
		gen := f.nextGen
		obj := &fakeGCSObject{
			data:        body,
			generation:  gen,
			etag:        fmt.Sprintf(`"gen-%d"`, gen),
			timeCreated: f.now().UTC(),
		}
		f.objects[name] = obj
		_ = json.NewEncoder(w).Encode(gcsObjectJSON{
			Name:        name,
			Generation:  strconv.FormatInt(obj.generation, 10),
			ETag:        obj.etag,
			TimeCreated: obj.timeCreated,
			Size:        strconv.Itoa(len(obj.data)),
		})
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == storagePrefix {
		prefix := r.URL.Query().Get("prefix")
		var names []string
		for name := range f.objects {
			if strings.HasPrefix(name, prefix) {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		items := make([]gcsObjectJSON, 0, len(names))
		for _, name := range names {
			obj := f.objects[name]
			items = append(items, gcsObjectJSON{
				Name:        name,
				Generation:  strconv.FormatInt(obj.generation, 10),
				ETag:        obj.etag,
				TimeCreated: obj.timeCreated,
				Size:        strconv.Itoa(len(obj.data)),
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		return
	}

	objPrefix := storagePrefix + "/"
	if !strings.HasPrefix(r.URL.EscapedPath(), objPrefix) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	rawName := strings.TrimPrefix(r.URL.EscapedPath(), objPrefix)
	name, err := url.PathUnescape(rawName)
	if err != nil {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}

	switch r.Method {
	case http.MethodGet:
		if f.failGetOnce == name {
			f.failGetOnce = ""
			http.Error(w, "transient error", http.StatusInternalServerError)
			return
		}
		obj, ok := f.objects[name]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("alt") == "media" {
			if inm := r.Header.Get("If-None-Match"); inm != "" && inm == obj.etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("X-Goog-Generation", strconv.FormatInt(obj.generation, 10))
			w.Header().Set("ETag", obj.etag)
			data := obj.data
			if f.corruptObject == name {
				data = bytes.Repeat([]byte("X"), len(data))
			}
			_, _ = w.Write(data)
			return
		}
		_ = json.NewEncoder(w).Encode(gcsObjectJSON{
			Name:        name,
			Generation:  strconv.FormatInt(obj.generation, 10),
			ETag:        obj.etag,
			TimeCreated: obj.timeCreated,
			Size:        strconv.Itoa(len(obj.data)),
		})
	case http.MethodDelete:
		obj, ok := f.objects[name]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if match := r.URL.Query().Get("ifGenerationMatch"); match != "" {
			want, err := strconv.ParseInt(match, 10, 64)
			if err != nil || obj.generation != want {
				http.Error(w, "precondition failed", http.StatusPreconditionFailed)
				return
			}
		}
		delete(f.objects, name)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (f *fakeGCS) setTimeCreated(name string, ts time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if obj, ok := f.objects[name]; ok {
		obj.timeCreated = ts.UTC()
	}
}

func (f *fakeGCS) hasObject(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.objects[name]
	return ok
}

type fakeRepoState struct {
	advertisedCommit string
	branch           string
	commit           string
	shards           map[string][]byte
	err              error
}

type fakeRepoIndexer struct {
	mu           sync.Mutex
	repos        map[string]fakeRepoState
	indexedCalls map[string]int
	beforeIndex  func(repo string)
}

func (f *fakeRepoIndexer) head(_ context.Context, _, repo string) (string, string, error) {
	f.mu.Lock()
	state, ok := f.repos[repo]
	f.mu.Unlock()
	if !ok {
		return "", "", fmt.Errorf("unknown repo %s", repo)
	}
	if state.err != nil {
		return "", "", state.err
	}
	if state.advertisedCommit != "" {
		return state.branch, state.advertisedCommit, nil
	}
	return state.branch, state.commit, nil
}

func (f *fakeRepoIndexer) indexRepo(_ context.Context, _, repo, _, workDir, _ string) (localRepoIndex, error) {
	f.mu.Lock()
	hook := f.beforeIndex
	state := f.repos[repo]
	if f.indexedCalls == nil {
		f.indexedCalls = make(map[string]int)
	}
	f.indexedCalls[repo]++
	f.mu.Unlock()

	if hook != nil {
		hook(repo)
	}
	if state.err != nil {
		return localRepoIndex{}, state.err
	}
	var out []localShard
	for filename, content := range state.shards {
		p := filepath.Join(workDir, filename)
		if err := os.WriteFile(p, content, 0o600); err != nil {
			return localRepoIndex{}, err
		}
		sum := sha256.Sum256(content)
		out = append(out, localShard{
			filename: filename,
			path:     p,
			sha256:   hex.EncodeToString(sum[:]),
			size:     int64(len(content)),
		})
	}
	return localRepoIndex{commit: state.commit, shards: out}, nil
}

func TestManifestValidation(t *testing.T) {
	validHash := strings.Repeat("a", 64)
	base := manifest{
		SchemaVersion: 1,
		ID:            "20261229T000000Z-1234abcd",
		CreatedAt:     time.Now().UTC(),
		GitHubOrg:     "example-org",
		Repos: []repoManifest{{
			Name:          "github.com/example-org/a",
			DefaultBranch: "main",
			Commit:        strings.Repeat("1", 40),
			Shards: []shardManifest{{
				Filename: "github.com%2Fexample-org%2Fa_v16.00000.zoekt",
				Object:   shardObjectName(validHash),
				SHA256:   validHash,
				Size:     128,
			}},
		}},
	}
	if err := base.validate(); err != nil {
		t.Fatalf("expected valid manifest: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*manifest)
	}{
		{"bad schema", func(m *manifest) { m.SchemaVersion = 2 }},
		{"path traversal filename", func(m *manifest) { m.Repos[0].Shards[0].Filename = "../evil.zoekt" }},
		{"bad suffix", func(m *manifest) { m.Repos[0].Shards[0].Filename = "evil.txt" }},
		{"bad object prefix", func(m *manifest) { m.Repos[0].Shards[0].Object = "other/" + validHash + ".zoekt" }},
		{"bad sha256", func(m *manifest) { m.Repos[0].Shards[0].SHA256 = "not-a-hash" }},
		{"zero size", func(m *manifest) { m.Repos[0].Shards[0].Size = 0 }},
		{"duplicate filename", func(m *manifest) { m.Repos[0].Shards = append(m.Repos[0].Shards, m.Repos[0].Shards[0]) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := base
			m.Repos = slices.Clone(base.Repos)
			m.Repos[0].Shards = slices.Clone(base.Repos[0].Shards)
			tc.mutate(&m)
			if err := m.validate(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestParseLSRemoteHEAD(t *testing.T) {
	raw := []byte("ref: refs/heads/main\tHEAD\n0123456789abcdef0123456789abcdef01234567\tHEAD\n")
	branch, commit, err := parseLSRemoteHEAD(raw)
	if err != nil {
		t.Fatal(err)
	}
	if branch != "main" || commit != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("unexpected result: branch=%q commit=%q", branch, commit)
	}
	if _, _, err := parseLSRemoteHEAD([]byte("garbage")); err == nil {
		t.Fatal("expected error for malformed ls-remote output")
	}
}

func TestLockContentionAndStaleTakeover(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	_, gcs := newFakeGCS(t, "test-bucket", clock)

	lock1 := newIndexLock(gcs, "run-1", 5*time.Minute, time.Minute, clock)
	ok, holder, err := lock1.acquire(t.Context())
	if err != nil || !ok || holder != "" {
		t.Fatalf("lock1 acquire failed: ok=%v holder=%q err=%v", ok, holder, err)
	}

	// Active lock blocks a second runner.
	lock2 := newIndexLock(gcs, "run-2", 5*time.Minute, time.Minute, clock)
	ok, holder, err = lock2.acquire(t.Context())
	if err != nil || ok || holder != "run-1" {
		t.Fatalf("expected lock2 to see run-1: ok=%v holder=%q err=%v", ok, holder, err)
	}

	// Advance past lease expiry without releasing lock1 (simulates crash).
	now = now.Add(6 * time.Minute)
	ok, holder, err = lock2.acquire(t.Context())
	if err != nil || !ok || holder != "" {
		t.Fatalf("expected stale lock takeover to succeed: ok=%v holder=%q err=%v", ok, holder, err)
	}

	// lock1's stale release must not delete lock2's lock (ifGenerationMatch mismatch).
	lock1.release()
	if _, err := gcs.stat(t.Context(), lockObject); err != nil {
		t.Fatalf("lock1 deleted lock2's active lock: %v", err)
	}

	lock2.release()
	if _, err := gcs.stat(t.Context(), lockObject); !errors.Is(err, errNotFound) {
		t.Fatalf("expected lock2 release to remove lock, got %v", err)
	}
}

func TestLockRenewalCancelsOnLoss(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	_, gcs := newFakeGCS(t, "test-bucket", clock)

	lock := newIndexLock(gcs, "run-1", 5*time.Minute, 20*time.Millisecond, clock)
	ok, _, err := lock.acquire(t.Context())
	if err != nil || !ok {
		t.Fatalf("acquire failed: %v", err)
	}
	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stop := lock.startRenewal(runCtx, cancel)
	defer stop()

	// Overwrite lock out-of-band to simulate lease loss.
	if _, err := gcs.put(t.Context(), lockObject, "application/json", strings.NewReader(`{"owner":"other"}`), 17, nil); err != nil {
		t.Fatal(err)
	}

	select {
	case <-runCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("expected lost lock renewal to cancel run context")
	}
}

func TestRunIndexPublishesFetchedRevision(t *testing.T) {
	t.Parallel()
	_, gcs := newFakeGCS(t, "index", nil)
	cfg := indexConfig{
		bucket: "index", githubOrg: "example-org", repos: []string{"alpha"},
		owner: "exec", lockLease: time.Minute, lockRenew: time.Second,
		gcGracePeriod: time.Hour, now: time.Now,
	}
	fetched := strings.Repeat("b", 40)
	idx := &fakeRepoIndexer{repos: map[string]fakeRepoState{
		"alpha": {
			branch: "main", advertisedCommit: strings.Repeat("a", 40), commit: fetched,
			shards: map[string][]byte{"alpha.zoekt": []byte("new tree")},
		},
	}}
	if err := runIndex(t.Context(), cfg, gcs, idx); err != nil {
		t.Fatal(err)
	}
	data, _, err := gcs.get(t.Context(), currentObject, "")
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseManifest(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.Repos[0].Commit != fetched {
		t.Fatalf("published commit %s, want the fetched commit %s", got.Repos[0].Commit, fetched)
	}
}

func TestRunIndexIncrementalCASAndGC(t *testing.T) {
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	fake, gcs := newFakeGCS(t, "test-bucket", clock)

	idx := &fakeRepoIndexer{
		repos: map[string]fakeRepoState{
			"alpha": {
				branch: "main",
				commit: strings.Repeat("a", 40),
				shards: map[string][]byte{"alpha_v16.00000.zoekt": []byte("alpha-v1")},
			},
			"beta": {
				branch: "main",
				commit: strings.Repeat("b", 40),
				shards: map[string][]byte{"beta_v16.00000.zoekt": []byte("beta-v1")},
			},
		},
	}

	cfg := indexConfig{
		bucket:        "test-bucket",
		githubOrg:     "example-org",
		repos:         []string{"alpha", "beta"},
		indexerImage:  "example.invalid/zoekt@sha256:" + strings.Repeat("1", 64),
		owner:         "exec-1",
		lockLease:     5 * time.Minute,
		lockRenew:     time.Minute,
		gcGracePeriod: 24 * time.Hour,
		now:           clock,
	}

	// Run 1: initial publish.
	if err := runIndex(t.Context(), cfg, gcs, idx); err != nil {
		t.Fatalf("run 1 failed: %v", err)
	}
	if idx.indexedCalls["alpha"] != 1 || idx.indexedCalls["beta"] != 1 {
		t.Fatalf("expected both repos indexed on run 1: %+v", idx.indexedCalls)
	}
	cur1Data, cur1Meta, err := gcs.get(t.Context(), currentObject, "")
	if err != nil {
		t.Fatal(err)
	}
	m1, err := parseManifest(cur1Data)
	if err != nil {
		t.Fatal(err)
	}
	alphaV1Obj := m1.Repos[0].Shards[0].Object

	// Run 2: nothing changed -> 0 re-indexes, CURRENT.json generation unchanged.
	now = now.Add(time.Hour)
	if err := runIndex(t.Context(), cfg, gcs, idx); err != nil {
		t.Fatalf("run 2 failed: %v", err)
	}
	if idx.indexedCalls["alpha"] != 1 || idx.indexedCalls["beta"] != 1 {
		t.Fatalf("expected unchanged repos to be skipped: %+v", idx.indexedCalls)
	}
	_, cur2Meta, err := gcs.get(t.Context(), currentObject, "")
	if err != nil {
		t.Fatal(err)
	}
	if cur2Meta.Generation != cur1Meta.Generation {
		t.Fatalf("expected CURRENT.json unchanged: got gen %d, want %d", cur2Meta.Generation, cur1Meta.Generation)
	}

	// Run 3: only alpha changes -> beta reused, alpha re-indexed.
	now = now.Add(time.Hour)
	idx.repos["alpha"] = fakeRepoState{
		branch: "main",
		commit: strings.Repeat("c", 40),
		shards: map[string][]byte{"alpha_v16.00000.zoekt": []byte("alpha-v2")},
	}
	if err := runIndex(t.Context(), cfg, gcs, idx); err != nil {
		t.Fatalf("run 3 failed: %v", err)
	}
	if idx.indexedCalls["alpha"] != 2 || idx.indexedCalls["beta"] != 1 {
		t.Fatalf("expected only alpha re-indexed: %+v", idx.indexedCalls)
	}

	// Run 4: partial failure leaves CURRENT.json untouched.
	_, beforeFailMeta, err := gcs.get(t.Context(), currentObject, "")
	if err != nil {
		t.Fatal(err)
	}
	idx.repos["beta"] = fakeRepoState{err: errors.New("boom")}
	if err := runIndex(t.Context(), cfg, gcs, idx); err == nil {
		t.Fatal("expected error when beta fails")
	}
	_, afterFailMeta, err := gcs.get(t.Context(), currentObject, "")
	if err != nil {
		t.Fatal(err)
	}
	if afterFailMeta.Generation != beforeFailMeta.Generation {
		t.Fatal("failed run mutated CURRENT.json")
	}

	// Run 5 (after >24h) + orphan shard tests GC.
	orphanOld := shardObjectName(strings.Repeat("f", 64))
	orphanNew := shardObjectName(strings.Repeat("e", 64))
	if _, err := gcs.put(t.Context(), orphanOld, "application/octet-stream", strings.NewReader("old"), 3, nil); err != nil {
		t.Fatal(err)
	}
	fake.setTimeCreated(orphanOld, now.Add(-48*time.Hour))

	now = now.Add(30 * time.Hour)
	if _, err := gcs.put(t.Context(), orphanNew, "application/octet-stream", strings.NewReader("new"), 3, nil); err != nil {
		t.Fatal(err)
	}

	// Restore beta and bump alpha again so m1 falls outside retainManifests=2 and gracePeriod=24h.
	idx.repos["beta"] = fakeRepoState{
		branch: "main",
		commit: strings.Repeat("b", 40),
		shards: map[string][]byte{"beta_v16.00000.zoekt": []byte("beta-v1")},
	}
	idx.repos["alpha"] = fakeRepoState{
		branch: "main",
		commit: strings.Repeat("d", 40),
		shards: map[string][]byte{"alpha_v16.00000.zoekt": []byte("alpha-v3")},
	}
	if err := runIndex(t.Context(), cfg, gcs, idx); err != nil {
		t.Fatalf("run 5 failed: %v", err)
	}

	if fake.hasObject(orphanOld) {
		t.Fatal("expected old orphan shard to be garbage collected")
	}
	if !fake.hasObject(orphanNew) {
		t.Fatal("expected young orphan shard within grace period to be preserved")
	}
	if fake.hasObject(alphaV1Obj) {
		t.Fatal("expected unreferenced alpha-v1 shard older than grace period to be garbage collected")
	}
	if fake.hasObject(manifestObjectName(m1.ID)) {
		t.Fatal("expected expired history manifest m1 to be deleted")
	}
}

func TestRunIndexCASConflictAborts(t *testing.T) {
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	_, gcs := newFakeGCS(t, "test-bucket", func() time.Time { return now })

	idx := &fakeRepoIndexer{
		repos: map[string]fakeRepoState{
			"alpha": {
				branch: "main",
				commit: strings.Repeat("a", 40),
				shards: map[string][]byte{"alpha_v16.00000.zoekt": []byte("alpha-v1")},
			},
		},
		beforeIndex: func(string) {
			// Concurrent writer updates CURRENT.json while this run is indexing.
			_, _ = gcs.put(t.Context(), currentObject, "application/json", strings.NewReader(`{"concurrent":true}`), 19, nil)
		},
	}

	cfg := indexConfig{
		bucket:        "test-bucket",
		githubOrg:     "example-org",
		repos:         []string{"alpha"},
		owner:         "exec-1",
		lockLease:     5 * time.Minute,
		lockRenew:     time.Minute,
		gcGracePeriod: 24 * time.Hour,
		now:           func() time.Time { return now },
	}

	err := runIndex(t.Context(), cfg, gcs, idx)
	if !errors.Is(err, errPreconditionFailed) {
		t.Fatalf("expected CAS precondition failure, got %v", err)
	}
}

func TestIndexSyncerLiveReloadShrinkAndCorruptionSafety(t *testing.T) {
	fake, gcs := newFakeGCS(t, "test-bucket", nil)
	baseDir := t.TempDir()
	syncer, err := newIndexSyncer(gcs, baseDir)
	if err != nil {
		t.Fatal(err)
	}

	putShard := func(content []byte) shardManifest {
		sum := sha256.Sum256(content)
		hexSum := hex.EncodeToString(sum[:])
		obj := shardObjectName(hexSum)
		if _, err := gcs.put(t.Context(), obj, "application/octet-stream", bytes.NewReader(content), int64(len(content)), nil); err != nil {
			t.Fatal(err)
		}
		return shardManifest{Object: obj, SHA256: hexSum, Size: int64(len(content))}
	}

	publish := func(id string, repos []repoManifest) {
		m := manifest{
			SchemaVersion: 1,
			ID:            id,
			CreatedAt:     time.Now().UTC(),
			GitHubOrg:     "example-org",
			Repos:         repos,
		}
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := gcs.put(t.Context(), currentObject, "application/json", bytes.NewReader(raw), int64(len(raw)), nil); err != nil {
			t.Fatal(err)
		}
	}

	a0 := putShard([]byte("alpha-shard-0-v1"))
	a0.Filename = "alpha_v16.00000.zoekt"
	a1 := putShard([]byte("alpha-shard-1-v1"))
	a1.Filename = "alpha_v16.00001.zoekt"
	b0 := putShard([]byte("beta-shard-0-v1"))
	b0.Filename = "beta_v16.00000.zoekt"

	publish("m1", []repoManifest{
		{Name: "github.com/example-org/alpha", DefaultBranch: "main", Commit: strings.Repeat("1", 40), Shards: []shardManifest{a0, a1}},
		{Name: "github.com/example-org/beta", DefaultBranch: "main", Commit: strings.Repeat("2", 40), Shards: []shardManifest{b0}},
	})

	changed, err := syncer.syncOnce(t.Context())
	if err != nil || !changed {
		t.Fatalf("initial sync failed: changed=%v err=%v", changed, err)
	}

	// Unchanged poll returns changed=false via 304 Not Modified.
	changed, err = syncer.syncOnce(t.Context())
	if err != nil || changed {
		t.Fatalf("expected 304 no-op: changed=%v err=%v", changed, err)
	}

	// Next manifest: alpha shrinks to 1 updated shard, beta is removed.
	a0v2 := putShard([]byte("alpha-shard-0-v2"))
	a0v2.Filename = "alpha_v16.00000.zoekt"
	publish("m2", []repoManifest{
		{Name: "github.com/example-org/alpha", DefaultBranch: "main", Commit: strings.Repeat("3", 40), Shards: []shardManifest{a0v2}},
	})

	// Simulate corrupted download: must fail without deleting existing shards or advancing ETag.
	fake.corruptObject = a0v2.Object
	if _, err := syncer.syncOnce(t.Context()); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(syncer.activeDir, b0.Filename)); err != nil {
		t.Fatalf("failed sync deleted existing shard %s: %v", b0.Filename, err)
	}

	// Clear corruption -> next sync succeeds, replaces a0, removes a1 and b0.
	fake.corruptObject = ""
	oldInfo, err := os.Stat(filepath.Join(syncer.activeDir, a0.Filename))
	if err != nil {
		t.Fatal(err)
	}
	changed, err = syncer.syncOnce(t.Context())
	if err != nil || !changed {
		t.Fatalf("recovery sync failed: changed=%v err=%v", changed, err)
	}
	gotData, err := os.ReadFile(filepath.Join(syncer.activeDir, a0.Filename))
	if err != nil || string(gotData) != "alpha-shard-0-v2" {
		t.Fatalf("unexpected replaced shard contents: %q (%v)", string(gotData), err)
	}
	newInfo, err := os.Stat(filepath.Join(syncer.activeDir, a0.Filename))
	if err != nil || !newInfo.ModTime().After(oldInfo.ModTime()) {
		t.Fatalf("expected mtime to advance on replacement: old=%v new=%v", oldInfo.ModTime(), newInfo.ModTime())
	}
	for _, removed := range []string{a1.Filename, b0.Filename} {
		if _, err := os.Stat(filepath.Join(syncer.activeDir, removed)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to be removed, got %v", removed, err)
		}
	}
}

func TestRunServeWaitsForInitialManifestAndStopsCleanly(t *testing.T) {
	_, gcs := newFakeGCS(t, "test-bucket", nil)

	binDir := t.TempDir()
	fakeServer := filepath.Join(binDir, "fake-zoekt")
	marker := filepath.Join(binDir, "started")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s' \"$*\" > %q\ntrap 'exit 0' TERM INT\nwhile true; do sleep 1; done\n", marker)
	if err := os.WriteFile(fakeServer, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	// Publish CURRENT.json slightly after runServe starts to verify initial retry loop.
	go func() {
		time.Sleep(40 * time.Millisecond)
		content := []byte("shard-data")
		sum := sha256.Sum256(content)
		hexSum := hex.EncodeToString(sum[:])
		obj := shardObjectName(hexSum)
		_, _ = gcs.put(context.Background(), obj, "application/octet-stream", bytes.NewReader(content), int64(len(content)), nil)
		m := manifest{
			SchemaVersion: 1,
			ID:            "m-initial",
			CreatedAt:     time.Now().UTC(),
			GitHubOrg:     "example-org",
			Repos: []repoManifest{{
				Name:          "github.com/example-org/a",
				DefaultBranch: "main",
				Commit:        strings.Repeat("1", 40),
				Shards: []shardManifest{{
					Filename: "a_v16.00000.zoekt",
					Object:   obj,
					SHA256:   hexSum,
					Size:     int64(len(content)),
				}},
			}},
		}
		raw, _ := json.Marshal(m)
		_, _ = gcs.put(context.Background(), currentObject, "application/json", bytes.NewReader(raw), int64(len(raw)), nil)
	}()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- runServe(ctx, serveConfig{
			bucket:               "test-bucket",
			listenAddr:           "127.0.0.1:6070",
			indexDir:             t.TempDir(),
			pollInterval:         50 * time.Millisecond,
			initialRetryInterval: 15 * time.Millisecond,
			webserverBin:         fakeServer,
		}, gcs)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(marker); err == nil && strings.Contains(string(data), "-listen 127.0.0.1:6070") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("fake zoekt-webserver did not start: %v", err)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runServe returned error on shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("runServe did not exit after cancellation")
	}
}
