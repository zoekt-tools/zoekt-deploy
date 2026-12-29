package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	digestRef  = regexp.MustCompile(`^[^[:space:]@]+@sha256:[0-9a-f]{64}$`)
	digestOnly = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

type imagePair struct {
	Zoekt string `json:"zoekt"`
	MCP   string `json:"mcp"`
}

type imageCache struct {
	Registry string    `json:"registry"`
	Build    string    `json:"build"`
	Sources  imagePair `json:"sources"`
	Images   imagePair `json:"images"`
}

func checkSourceImage(ctx context.Context, ref string) error {
	out, err := capture(ctx, "crane", "config", "--platform=linux/amd64", ref)
	if err != nil {
		return err
	}
	var image struct {
		OS           string
		Architecture string
	}
	if err := json.Unmarshal([]byte(out), &image); err != nil {
		return err
	}
	if image.OS != "linux" || image.Architecture != "amd64" {
		return fmt.Errorf("image configuration specifies %s/%s", image.OS, image.Architecture)
	}
	return nil
}

func registryImages(ctx context.Context, dir string, cfg config, registry string) (imagePair, error) {
	src := imagePair{cfg.ZoektSource, cfg.MCPSource}
	if !digestRef.MatchString(src.Zoekt) || !digestRef.MatchString(src.MCP) {
		return imagePair{}, errors.New("set digest-pinned source images")
	}
	indexer := "indexer"
	sum := sha256.New()
	fmt.Fprint(sum, src.Zoekt)
	entries, err := os.ReadDir(indexer)
	if err != nil {
		return imagePair{}, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if name != "Dockerfile" && name != "go.mod" && name != "go.sum" && !strings.HasSuffix(name, ".go") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(indexer, name))
		if err != nil {
			return imagePair{}, err
		}
		fmt.Fprint(sum, name)
		sum.Write(body)
	}
	build := fmt.Sprintf("%x", sum.Sum(nil)[:8])
	cachePath := filepath.Join(dir, "images.json")
	prior, err := readJSON[imageCache](cachePath)
	if err == nil && prior.Registry == registry && prior.Sources == src && prior.Build == build {
		return prior.Images, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return imagePair{}, err
	}
	type result struct {
		ref string
		err error
	}
	zoekt, mcp := make(chan result, 1), make(chan result, 1)
	go func() {
		repo := registry + "/zoekt"
		tag := repo + ":" + build
		err := stream(ctx, "docker", "buildx", "build", "--platform=linux/amd64", "--push", "--build-arg", "ZOEKT_IMAGE="+src.Zoekt, "--tag", tag, indexer)
		if err != nil {
			zoekt <- result{err: err}
			return
		}
		digest, err := imageDigest(ctx, tag)
		zoekt <- result{repo + "@" + digest, err}
	}()
	go func() {
		ref, err := copyMCP(ctx, src.MCP, registry+"/mcp")
		mcp <- result{ref, err}
	}()
	z, m := <-zoekt, <-mcp
	if err := errors.Join(z.err, m.err); err != nil {
		return imagePair{}, err
	}
	cached := imageCache{registry, build, src, imagePair{z.ref, m.ref}}
	return cached.Images, writeJSON(cachePath, cached)
}

func imageDigest(ctx context.Context, ref string) (string, error) {
	digest, err := capture(ctx, "crane", "digest", "--platform=linux/amd64", ref)
	if err != nil {
		return "", err
	}
	if !digestOnly.MatchString(digest) {
		return "", fmt.Errorf("expected an AMD64 digest for %s", ref)
	}
	return digest, nil
}

func copyMCP(ctx context.Context, source, repo string) (string, error) {
	digest, err := imageDigest(ctx, source)
	if err != nil {
		return "", err
	}
	base, _, _ := strings.Cut(source, "@")
	tag := repo + ":" + strings.TrimPrefix(digest, "sha256:")[:16]
	if err := stream(ctx, "crane", "copy", base+"@"+digest, tag); err != nil {
		return "", err
	}
	got, err := imageDigest(ctx, tag)
	if err != nil {
		return "", err
	}
	if got != digest {
		return "", errors.New("the MCP image digest changed during the copy")
	}
	return repo + "@" + digest, nil
}
