package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	historyRepoPrefix    = "repos/"
	historyRetiredPrefix = "retired/"
	historyRefsMarker    = "refs/"
)

type historyManifest struct {
	SchemaVersion int             `json:"schemaVersion"`
	ID            string          `json:"id"`
	Repos         []historyRecord `json:"repos"`
}

type historyRecord struct {
	Name          string           `json:"name"`
	GitHubRepoID  int64            `json:"githubRepoID"`
	IndexedAt     time.Time        `json:"indexedAt"`
	DefaultBranch string           `json:"defaultBranch"`
	Commit        string           `json:"commit"`
	SnapshotID    string           `json:"snapshotID"`
	PackOID       string           `json:"packOID"`
	RefsDigest    string           `json:"refsDigest"`
	Files         map[string]int64 `json:"files"`
}

func (r historyRecord) prefix() string {
	return historyRepoPrefix + strconv.FormatInt(r.GitHubRepoID, 10) + "/" + r.SnapshotID + ".git/"
}

func parseHistoryManifest(data []byte) (historyManifest, error) {
	var m historyManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return m, err
	}
	if m.SchemaVersion != 1 || !validHistoryID(m.ID) || m.Repos == nil || len(m.Repos) > 500 {
		return m, errors.New("invalid git history manifest")
	}
	names, ids := make(map[string]bool), make(map[int64]bool)
	for _, r := range m.Repos {
		org, repo, ok := strings.Cut(strings.TrimPrefix(r.Name, "github.com/"), "/")
		if !strings.HasPrefix(r.Name, "github.com/") || !ok || !historyOrg.MatchString(org) ||
			!repoNamePattern.MatchString(repo) || repo == "." || repo == ".." || len(r.Name) > 255 ||
			!validHistoryID(r.SnapshotID) || !historyOID.MatchString(r.PackOID) ||
			!historyOID.MatchString(r.Commit) || !sha256HexPattern.MatchString(r.RefsDigest) ||
			!validHistoryRef("refs/heads/"+r.DefaultBranch) || r.IndexedAt.IsZero() || r.GitHubRepoID <= 0 ||
			names[r.Name] || ids[r.GitHubRepoID] {
			return m, errors.New("invalid git history repository record")
		}
		pack := "objects/pack/pack-" + r.PackOID
		expected := []string{"HEAD", "config", "packed-refs", "objects/info/commit-graph", pack + ".pack", pack + ".idx"}
		if len(r.Files) != len(expected) {
			return m, errors.New("invalid git history file list")
		}
		var total int64
		for _, name := range expected {
			size := r.Files[name]
			if size <= 0 || size > maxHistorySnapshot {
				return m, errors.New("invalid git history file size")
			}
			total += size
		}
		if total > maxHistorySnapshot || r.Files["config"] != int64(len(historyBareConfig)) ||
			r.Files["HEAD"] != int64(len("ref: refs/heads/"+r.DefaultBranch+"\n")) {
			return m, errors.New("invalid git history snapshot size")
		}
		names[r.Name], ids[r.GitHubRepoID] = true, true
	}
	return m, nil
}

func validHistoryID(id string) bool {
	if len(id) == 0 || len(id) > 80 || !manifestIDPattern.MatchString(id) || strings.Contains(id, ".") {
		return false
	}
	return id[0] != '_' && id[0] != '-'
}

type historySource interface {
	inspect(context.Context, string, string) (historyRefs, error)
	fetch(context.Context, string, string, string, historyRefs) error
}

type historyPublisher struct {
	gcs      *gcsClient
	source   historySource
	metadata func(context.Context, string, []string) ([]repoHead, error)
	workDir  string
}

type historyRun struct {
	publisher *historyPublisher
	cfg       indexConfig
	before    map[string]repoHead
	prev      historyManifest
	prevGen   int64
	byName    map[string]historyRecord
	repos     []historyRecord
}

func (p *historyPublisher) begin(ctx context.Context, cfg indexConfig) (*historyRun, error) {
	r := &historyRun{publisher: p, cfg: cfg, byName: map[string]historyRecord{}, repos: []historyRecord{}}
	before, err := p.identities(ctx, cfg)
	if err != nil {
		return nil, err
	}
	r.before = before
	data, meta, err := p.gcs.get(ctx, currentObject, "")
	if errors.Is(err, errNotFound) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	r.prev, err = parseHistoryManifest(data)
	if err != nil {
		return nil, err
	}
	r.prevGen = meta.Generation
	for _, rec := range r.prev.Repos {
		r.byName[rec.Name] = rec
	}
	return r, nil
}

func (p *historyPublisher) identities(ctx context.Context, cfg indexConfig) (map[string]repoHead, error) {
	heads, err := p.metadata(ctx, cfg.githubOrg, cfg.repos)
	if err != nil {
		return nil, err
	}
	res := make(map[string]repoHead, len(heads))
	for _, head := range heads {
		if head.DatabaseID <= 0 || head.CreatedAt.IsZero() {
			return nil, errors.New("GitHub repository identity is incomplete")
		}
		res[strings.ToLower(head.Name)] = head
	}
	return res, nil
}

type preparedHistory struct {
	branch  string
	commit  string
	bareDir string
}

func (p preparedHistory) close() {
	if p.bareDir != "" {
		_ = os.RemoveAll(filepath.Dir(p.bareDir))
	}
}

func (r *historyRun) prepare(ctx context.Context, repo, fullName string) (preparedHistory, error) {
	p := r.publisher
	id, ok := r.before[strings.ToLower(repo)]
	if !ok || id.DefaultBranch == "" {
		return preparedHistory{}, nil
	}
	refs, err := p.source.inspect(ctx, r.cfg.githubOrg, repo)
	if err != nil {
		return preparedHistory{}, err
	}
	result := preparedHistory{branch: refs.branch, commit: refs.commit}
	prev, keep := r.byName[fullName]
	if keep && prev.GitHubRepoID == id.DatabaseID && !prev.IndexedAt.Before(id.CreatedAt) &&
		prev.RefsDigest == refs.digest && prev.DefaultBranch == refs.branch && prev.Commit == refs.commit &&
		historyRepoExists(ctx, p.gcs, prev) {
		r.repos = append(r.repos, prev)
		return result, nil
	}
	scratch, err := os.MkdirTemp(p.workDir, "zoekt-git-history-*")
	if err != nil {
		return result, err
	}
	result.bareDir = filepath.Join(scratch, "repo.git")
	if err := p.source.fetch(ctx, r.cfg.githubOrg, repo, result.bareDir, refs); err != nil {
		result.close()
		return preparedHistory{}, err
	}
	indexedAt := r.cfg.now().UTC()
	pack, files, err := compactHistory(ctx, result.bareDir, refs.branch)
	if errors.Is(err, errHistoryTooLarge) {
		fmt.Fprintf(os.Stderr, "git history skipped for %s: %v\n", fullName, err)
		return result, nil
	}
	if err != nil {
		result.close()
		return preparedHistory{}, err
	}
	rec := historyRecord{
		Name: fullName, GitHubRepoID: id.DatabaseID, IndexedAt: indexedAt,
		DefaultBranch: refs.branch, Commit: refs.commit, RefsDigest: refs.digest,
		SnapshotID: historyGeneration(indexedAt), PackOID: pack, Files: map[string]int64{},
	}
	for _, f := range files {
		if err := putHistoryFile(ctx, p.gcs, rec.prefix(), f); err != nil {
			return result, err
		}
		if f.name != historyRefsMarker {
			rec.Files[f.name] = f.size
		}
	}
	r.repos = append(r.repos, rec)
	return result, nil
}

func historyRepoExists(ctx context.Context, gcs *gcsClient, r historyRecord) bool {
	for name, size := range r.Files {
		meta, err := gcs.stat(ctx, r.prefix()+name)
		if err != nil || meta.Size != size {
			return false
		}
	}
	meta, err := gcs.stat(ctx, r.prefix()+historyRefsMarker)
	return err == nil && meta.Size == 0
}

func putHistoryFile(ctx context.Context, gcs *gcsClient, prefix string, file historyFile) error {
	body, err := file.open()
	if err != nil {
		return err
	}
	defer body.Close()
	zero := int64(0)
	_, err = gcs.put(ctx, prefix+file.name, "application/octet-stream", body, file.size, &zero)
	if err != nil {
		return fmt.Errorf("upload git history %s: %w", file.name, err)
	}
	return nil
}

func historyGeneration(now time.Time) string {
	return now.UTC().Format("20060102T150405Z") + "-" + randomHex(8)
}

func (r *historyRun) finish(ctx context.Context) error {
	p := r.publisher
	now := r.cfg.now().UTC()
	current := r.prev
	if !slices.EqualFunc(r.prev.Repos, r.repos, func(a, b historyRecord) bool {
		return a.Name == b.Name && a.GitHubRepoID == b.GitHubRepoID && a.SnapshotID == b.SnapshotID
	}) || r.prevGen == 0 {
		after, err := p.identities(ctx, r.cfg)
		if err != nil {
			return err
		}
		for _, rec := range r.repos {
			_, short, _ := strings.Cut(strings.TrimPrefix(rec.Name, "github.com/"), "/")
			head := after[strings.ToLower(short)]
			if head.DatabaseID != rec.GitHubRepoID || rec.IndexedAt.Before(head.CreatedAt) {
				return fmt.Errorf("GitHub repository identity changed before publishing %s", rec.Name)
			}
		}
		current = historyManifest{SchemaVersion: 1, ID: historyGeneration(now), Repos: r.repos}
		data, err := json.Marshal(current)
		if err != nil {
			return err
		}
		if _, err := parseHistoryManifest(data); err != nil {
			return err
		}
		if err := publishHistoryManifest(ctx, p.gcs, current.ID, data, r.prevGen); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "published git history manifest %s (%d repos)\n", current.ID, len(current.Repos))
	}
	if err := collectHistoryGarbage(ctx, p.gcs, current, now, r.cfg.gcGracePeriod); err != nil {
		fmt.Fprintf(os.Stderr, "warning: git history garbage collection incomplete: %v\n", err)
	}
	return nil
}

func publishHistoryManifest(ctx context.Context, gcs *gcsClient, id string, data []byte, prevGen int64) error {
	zero := int64(0)
	put := func(name string, gen *int64) error {
		_, err := gcs.put(ctx, name, "application/json", bytes.NewReader(data), int64(len(data)), gen)
		return err
	}
	if err := put(manifestObjectName(id), &zero); err != nil {
		return err
	}
	return put(currentObject, &prevGen)
}

func collectHistoryGarbage(ctx context.Context, gcs *gcsClient, current historyManifest, now time.Time, grace time.Duration) error {
	protected := map[string]bool{}
	protect := func(m historyManifest) {
		for _, r := range m.Repos {
			protected[r.prefix()] = true
		}
	}
	protect(current)
	markers, err := gcs.list(ctx, historyRetiredPrefix)
	if err != nil {
		return err
	}
	retired := make(map[string]objectMeta, len(markers))
	for _, marker := range markers {
		retired[strings.TrimPrefix(marker.Name, historyRetiredPrefix)] = marker
	}
	manifests, err := gcs.list(ctx, manifestPrefix)
	if err != nil {
		return err
	}
	var expired []objectMeta
	for _, obj := range manifests {
		id := strings.TrimSuffix(strings.TrimPrefix(obj.Name, manifestPrefix), ".json")
		if !validHistoryID(id) || obj.Name != manifestObjectName(id) {
			return errors.New("unexpected git history manifest name")
		}
		if id == current.ID {
			delete(retired, id)
			continue
		}
		marker, ok := retired[id]
		switch {
		case !ok:
			// Start the grace period when GC first finds a manifest that CURRENT.json no longer names.
			// A crash after the CURRENT.json update cannot shorten this period.
			zero := int64(0)
			if _, err := gcs.put(ctx, historyRetiredPrefix+id, "application/octet-stream", bytes.NewReader(nil), 0, &zero); err != nil &&
				!errors.Is(err, errPreconditionFailed) {
				return err
			}
		case !marker.TimeCreated.IsZero() && now.Sub(marker.TimeCreated) >= grace:
			expired = append(expired, obj)
			continue
		}
		delete(retired, id)
		data, _, err := gcs.get(ctx, obj.Name, "")
		if err != nil {
			return err
		}
		m, err := parseHistoryManifest(data)
		if err != nil || m.ID != id {
			return errors.Join(err, errors.New("invalid retained git history manifest"))
		}
		protect(m)
	}
	objects, err := gcs.list(ctx, historyRepoPrefix)
	if err != nil {
		return err
	}
	for _, obj := range objects {
		id, remainder, ok := strings.Cut(strings.TrimPrefix(obj.Name, historyRepoPrefix), "/")
		snapshot, _, found := strings.Cut(remainder, "/")
		retained := protected[historyRepoPrefix+id+"/"+snapshot+"/"]
		if !ok || !found || retained || obj.TimeCreated.IsZero() || now.Sub(obj.TimeCreated) < grace {
			continue
		}
		if err := deleteHistoryObject(ctx, gcs, obj); err != nil {
			return err
		}
	}
	for _, obj := range expired {
		if err := deleteHistoryObject(ctx, gcs, obj); err != nil {
			return err
		}
	}
	for _, marker := range retired {
		if err := deleteHistoryObject(ctx, gcs, marker); err != nil {
			return err
		}
	}
	return nil
}

func deleteHistoryObject(ctx context.Context, gcs *gcsClient, obj objectMeta) error {
	if err := gcs.delete(ctx, obj.Name, &obj.Generation); err != nil &&
		!errors.Is(err, errNotFound) && !errors.Is(err, errPreconditionFailed) {
		return err
	}
	return nil
}
