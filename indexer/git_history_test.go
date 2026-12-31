package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type localHistorySource struct {
	remote  string
	fetches int
}

func (s *localHistorySource) inspect(ctx context.Context, _, _ string) (historyRefs, error) {
	out, err := gitOutput(ctx, nil, "", "ls-remote", "--symref", "--", s.remote, "HEAD", "refs/heads/*", "refs/tags/*")
	if err != nil {
		return historyRefs{}, err
	}
	return parseHistoryRefs(out, true)
}

func (s *localHistorySource) fetch(ctx context.Context, _, _, dir string, refs historyRefs) error {
	s.fetches++
	return fetchHistoryBare(ctx, nil, s.remote, dir, refs)
}

func historyFixture(t *testing.T) (func(...string) string, *localHistorySource, string) {
	t.Helper()
	remote := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = remote
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	git("config", "user.name", "Fixture Author")
	git("config", "user.email", "fixture@example.org")
	if err := os.WriteFile(filepath.Join(remote, "README.md"), []byte("fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "README.md")
	git("commit", "-qm", "initial")
	return git, &localHistorySource{remote: remote}, git("rev-parse", "HEAD")
}

func historyConfig(t *testing.T, now func() time.Time, idxGCS, historyGCS *gcsClient, source *localHistorySource, metadata func() []repoHead) (indexConfig, *fakeRepoIndexer) {
	t.Helper()
	heads := metadata()
	return indexConfig{
		bucket: idxGCS.bucket, githubOrg: "example-org", repos: []string{"alpha"},
		indexerImage: "fixture", owner: "exec", lockLease: time.Minute, lockRenew: time.Second,
		gcGracePeriod: 24 * time.Hour, now: now,
		gitHistory: &historyPublisher{
			gcs: historyGCS, source: source, workDir: t.TempDir(),
			metadata: func(context.Context, string, []string) ([]repoHead, error) { return metadata(), nil },
		},
	}, &fakeRepoIndexer{repos: map[string]fakeRepoState{
		"alpha": {branch: "main", commit: heads[0].CommitSHA, shards: map[string][]byte{"alpha.zoekt": []byte("fixture")}},
	}}
}

func currentHistory(t *testing.T, gcs *gcsClient) (historyManifest, int64) {
	t.Helper()
	data, meta, err := gcs.get(t.Context(), currentObject, "")
	if err != nil {
		t.Fatal(err)
	}
	m, err := parseHistoryManifest(data)
	if err != nil {
		t.Fatal(err)
	}
	return m, meta.Generation
}

func TestGitHistoryPublicationAndRetirement(t *testing.T) {
	t.Parallel()
	git, source, head := historyFixture(t)
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	indexObjects, indexGCS := newFakeGCS(t, "index", clock)
	objects, historyGCS := newFakeGCS(t, "git-history", clock)
	transport := historyGCS.hc.Transport
	historyGCS.hc.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && req.URL.Query().Get("name") == currentObject &&
			!indexObjects.hasObject(currentObject) {
			t.Error("Zoekt CURRENT is missing when Git history publishes its catalog")
		}
		return transport.RoundTrip(req)
	})
	created := now.Add(-time.Hour)
	cfg, idx := historyConfig(t, clock, indexGCS, historyGCS, source, func() []repoHead {
		return []repoHead{{Name: "alpha", DatabaseID: 42, CreatedAt: created, DefaultBranch: "main", CommitSHA: head}}
	})
	run := func() {
		t.Helper()
		if err := runIndex(t.Context(), cfg, indexGCS, idx); err != nil {
			t.Fatal(err)
		}
	}
	run()
	first, firstGen := currentHistory(t, historyGCS)
	if len(first.Repos) != 1 || first.Repos[0].Commit != head || source.fetches != 1 || idx.indexedCalls["alpha"] != 1 {
		t.Fatalf("first publication: %+v; fetches %d; index calls %v", first, source.fetches, idx.indexedCalls)
	}
	old := first.Repos[0]
	roundTripHistory(t, historyGCS, old, head)
	now = now.Add(7 * 24 * time.Hour)
	run()
	_, gen := currentHistory(t, historyGCS)
	if gen != firstGen || source.fetches != 1 || idx.indexedCalls["alpha"] != 1 {
		t.Fatalf("unchanged catalog republished: generation %d, %d fetches, index calls %v", gen, source.fetches, idx.indexedCalls)
	}

	git("tag", "-am", "version one", "v1")
	run()
	second, _ := currentHistory(t, historyGCS)
	next := second.Repos[0]
	if second.ID == first.ID || next.Commit != old.Commit || next.SnapshotID == old.SnapshotID ||
		source.fetches != 2 || idx.indexedCalls["alpha"] != 1 {
		t.Fatalf("tag-only update: %+v; fetches %d; index calls %v", second, source.fetches, idx.indexedCalls)
	}
	if !objects.hasObject(old.prefix()+"HEAD") || !objects.hasObject(historyRetiredPrefix+first.ID) {
		t.Fatal("previous generation did not receive a retirement grace period")
	}

	git("tag", "-d", "v1")
	now = now.Add(25 * time.Hour)
	run()
	third, _ := currentHistory(t, historyGCS)
	if third.ID == second.ID || source.fetches != 3 || objects.hasObject(old.prefix()+"HEAD") ||
		objects.hasObject(manifestObjectName(first.ID)) || !objects.hasObject(next.prefix()+"HEAD") {
		t.Fatalf("tag removal and retired-generation GC: %+v; fetches %d", third, source.fetches)
	}
}

func roundTripHistory(t *testing.T, gcs *gcsClient, record historyRecord, commit string) {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "refs"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, size := range record.Files {
		var data bytes.Buffer
		_, err := gcs.getStream(t.Context(), record.prefix()+name, &data)
		if err != nil || int64(data.Len()) != size {
			t.Fatalf("fetch %s: %v, size %d", name, err, data.Len())
		}
		local := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(local), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(local, data.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), "git", "-C", root, "cat-file", "blob", commit+":README.md")
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "fixture\n" {
		t.Fatalf("git read from published files: %v %q", err, out)
	}
}

func TestGitHistoryFailureDoesNotBlockZoektPublication(t *testing.T) {
	t.Parallel()
	_, source, head := historyFixture(t)
	_, indexGCS := newFakeGCS(t, "index", nil)
	objects, historyGCS := newFakeGCS(t, "git-history", nil)
	transport := historyGCS.hc.Transport
	historyGCS.hc.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Query().Get("name"), ".idx") {
			_ = req.Body.Close()
			return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return transport.RoundTrip(req)
	})
	cfg, idx := historyConfig(t, time.Now, indexGCS, historyGCS, source, func() []repoHead {
		return []repoHead{{Name: "alpha", DatabaseID: 42, CreatedAt: time.Now().Add(-time.Hour), DefaultBranch: "main", CommitSHA: head}}
	})
	err := runIndex(t.Context(), cfg, indexGCS, idx)
	if err == nil || !strings.Contains(err.Error(), "git history publication failed") {
		t.Fatalf("runIndex = %v", err)
	}
	if _, _, err := indexGCS.get(t.Context(), currentObject, ""); err != nil {
		t.Fatalf("Zoekt catalog not published: %v", err)
	}
	if objects.hasObject(currentObject) {
		t.Fatal("incomplete history snapshot was published")
	}
}

func TestGitHistoryCatalogCAS(t *testing.T) {
	t.Parallel()
	_, gcs := newFakeGCS(t, "git-history", nil)
	data := []byte(`{"schemaVersion":1,"id":"winner","repos":[]}`)
	if err := publishHistoryManifest(t.Context(), gcs, "winner", data, 0); err != nil {
		t.Fatal(err)
	}
	err := publishHistoryManifest(t.Context(), gcs, "loser", []byte(`{"schemaVersion":1,"id":"loser","repos":[]}`), 0)
	if !errors.Is(err, errPreconditionFailed) {
		t.Fatalf("conflicting publisher: %v", err)
	}
	m, _ := currentHistory(t, gcs)
	if m.ID != "winner" {
		t.Fatalf("CURRENT changed to %q", m.ID)
	}
}
