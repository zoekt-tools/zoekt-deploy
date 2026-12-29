package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	currentObject         = "CURRENT.json"
	lockObject            = "locks/indexer.lock"
	manifestPrefix        = "manifests/"
	shardPrefix           = "shards/"
	manifestSchemaVersion = 1
)

var (
	shardFilenamePattern = regexp.MustCompile(`^[a-zA-Z0-9._%-]+\.zoekt$`)
	sha256HexPattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	manifestIDPattern    = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
	repoNamePattern      = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)
)

type manifest struct {
	SchemaVersion int            `json:"schemaVersion"`
	ID            string         `json:"id"`
	CreatedAt     time.Time      `json:"createdAt"`
	GitHubOrg     string         `json:"githubOrg"`
	IndexerImage  string         `json:"indexerImage,omitempty"`
	Repos         []repoManifest `json:"repos"`
}

type repoManifest struct {
	Name          string          `json:"name"`
	DefaultBranch string          `json:"defaultBranch"`
	Commit        string          `json:"commit"`
	Shards        []shardManifest `json:"shards"`
}

type shardManifest struct {
	Filename string `json:"filename"`
	Object   string `json:"object"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
}

func shardObjectName(sha256Hex string) string {
	return shardPrefix + sha256Hex + ".zoekt"
}

func manifestObjectName(id string) string {
	return manifestPrefix + id + ".json"
}

func parseManifest(data []byte) (manifest, error) {
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return manifest{}, fmt.Errorf("decode manifest: %w", err)
	}
	if err := m.validate(); err != nil {
		return manifest{}, err
	}
	return m, nil
}

func (m manifest) validate() error {
	if m.SchemaVersion != manifestSchemaVersion {
		return fmt.Errorf("unsupported manifest schemaVersion %d", m.SchemaVersion)
	}
	if !manifestIDPattern.MatchString(m.ID) {
		return fmt.Errorf("invalid manifest id %q", m.ID)
	}
	if m.GitHubOrg == "" {
		return errors.New("manifest missing githubOrg")
	}
	if len(m.Repos) == 0 {
		return errors.New("manifest contains no repositories")
	}
	seenFiles := make(map[string]struct{})
	seenRepos := make(map[string]struct{})
	for _, repo := range m.Repos {
		if repo.Name == "" || repo.DefaultBranch == "" || repo.Commit == "" {
			return fmt.Errorf("manifest repository entry is incomplete: %+v", repo)
		}
		if _, dup := seenRepos[repo.Name]; dup {
			return fmt.Errorf("manifest contains duplicate repository %q", repo.Name)
		}
		seenRepos[repo.Name] = struct{}{}
		if len(repo.Shards) == 0 {
			return fmt.Errorf("manifest repository %q has no shards", repo.Name)
		}
		for _, shard := range repo.Shards {
			if err := validateShard(shard); err != nil {
				return fmt.Errorf("manifest repository %q: %w", repo.Name, err)
			}
			if _, dup := seenFiles[shard.Filename]; dup {
				return fmt.Errorf("manifest contains duplicate shard filename %q", shard.Filename)
			}
			seenFiles[shard.Filename] = struct{}{}
		}
	}
	return nil
}

func validateShard(s shardManifest) error {
	if !shardFilenamePattern.MatchString(s.Filename) || strings.Contains(s.Filename, "..") {
		return fmt.Errorf("invalid shard filename %q", s.Filename)
	}
	if !sha256HexPattern.MatchString(s.SHA256) {
		return fmt.Errorf("invalid shard sha256 %q", s.SHA256)
	}
	if s.Object != shardObjectName(s.SHA256) {
		return fmt.Errorf("shard object %q does not match sha256 %q", s.Object, s.SHA256)
	}
	if s.Size <= 0 {
		return fmt.Errorf("invalid shard size %d for %s", s.Size, s.Filename)
	}
	return nil
}

func reposEqual(a, b []repoManifest) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name ||
			a[i].DefaultBranch != b[i].DefaultBranch ||
			a[i].Commit != b[i].Commit ||
			!slices.Equal(a[i].Shards, b[i].Shards) {
			return false
		}
	}
	return true
}
