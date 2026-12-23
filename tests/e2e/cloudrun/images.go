package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	buildHashBytes  = 8
	tagDigestLength = 16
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
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
	}

	err = json.Unmarshal([]byte(out), &image)
	if err != nil {
		return fmt.Errorf("decode the image configuration: %w", err)
	}

	if image.OS != "linux" || image.Architecture != "amd64" {
		return fmt.Errorf("%w: image configuration specifies %s/%s", errUnexpectedResponse, image.OS, image.Architecture)
	}

	return nil
}

func buildID(indexer, zoektSource string) (string, error) {
	sum := sha256.New()
	sum.Write([]byte(zoektSource))

	for _, name := range []string{"Dockerfile", "go.mod", "go.sum", "github-token.go", "kms.go"} {
		body, err := os.ReadFile(filepath.Join(indexer, name))
		if err != nil {
			return "", err
		}

		sum.Write(body)
	}

	return hex.EncodeToString(sum.Sum(nil)[:buildHashBytes]), nil
}

type imageResult struct {
	ref string
	err error
}

func buildZoekt(ctx context.Context, indexer, registry, build, source string) imageResult {
	repo := registry + "/zoekt"
	tag := repo + ":" + build

	err := stream(ctx, "docker", "buildx", "build", "--platform=linux/amd64", "--push",
		"--build-arg", "ZOEKT_IMAGE="+source, "--tag", tag, indexer)
	if err != nil {
		return imageResult{err: err}
	}

	digest, err := imageDigest(ctx, tag)

	return imageResult{repo + "@" + digest, err}
}

func registryImages(ctx context.Context, dir string, cfg config, registry string) (imagePair, error) {
	src := imagePair{cfg.ZoektSource, cfg.MCPSource}
	if !digestRef.MatchString(src.Zoekt) || !digestRef.MatchString(src.MCP) {
		return imagePair{}, fmt.Errorf("%w: set digest-pinned source images", errBadConfig)
	}

	indexer := filepath.Join(deployment, "indexer")

	build, err := buildID(indexer, src.Zoekt)
	if err != nil {
		return imagePair{}, err
	}

	cachePath := filepath.Join(dir, "images.json")

	prior, err := readJSON[imageCache](cachePath)
	if err == nil && prior.Registry == registry && prior.Sources == src && prior.Build == build {
		return prior.Images, nil
	}

	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return imagePair{}, err
	}

	zoekt, mcp := make(chan imageResult, 1), make(chan imageResult, 1)

	go func() { zoekt <- buildZoekt(ctx, indexer, registry, build, src.Zoekt) }()
	go func() {
		ref, err := copyMCP(ctx, src.MCP, registry+"/mcp")
		mcp <- imageResult{ref, err}
	}()

	zoektResult, mcpResult := <-zoekt, <-mcp

	err = errors.Join(zoektResult.err, mcpResult.err)
	if err != nil {
		return imagePair{}, err
	}

	cached := imageCache{registry, build, src, imagePair{zoektResult.ref, mcpResult.ref}}

	return cached.Images, writeJSON(cachePath, cached)
}

func imageDigest(ctx context.Context, ref string) (string, error) {
	digest, err := capture(ctx, "crane", "digest", "--platform=linux/amd64", ref)
	if err != nil {
		return "", err
	}

	if !digestOnly.MatchString(digest) {
		return "", fmt.Errorf("%w: expected an AMD64 digest for %s", errUnexpectedResponse, ref)
	}

	return digest, nil
}

func copyMCP(ctx context.Context, source, repo string) (string, error) {
	digest, err := imageDigest(ctx, source)
	if err != nil {
		return "", err
	}

	base, _, _ := strings.Cut(source, "@")

	tag := repo + ":" + strings.TrimPrefix(digest, "sha256:")[:tagDigestLength]

	err = stream(ctx, "crane", "copy", base+"@"+digest, tag)
	if err != nil {
		return "", err
	}

	got, err := imageDigest(ctx, tag)
	if err != nil {
		return "", err
	}

	if got != digest {
		return "", fmt.Errorf("%w: the MCP image digest changed during the copy", errCheckFailed)
	}

	return repo + "@" + digest, nil
}
