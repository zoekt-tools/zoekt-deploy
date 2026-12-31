package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	maxHistorySnapshot = 256 << 20
	maxGitOutput       = 4 << 20
	historyBareConfig  = "[core]\n\trepositoryformatversion = 0\n\tbare = true\n"
)

var (
	errHistoryTooLarge = errors.New("git history snapshot exceeds 256 MiB")
	historyOID         = regexp.MustCompile(`^[a-f0-9]{40}$`)
	historyOrg         = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*$`)
)

type historyRefs struct {
	branch string
	commit string
	digest string
}

func parseHistoryRefs(data []byte, advertised bool) (historyRefs, error) {
	var h historyRefs
	var refs []string
	heads := make(map[string]string)
	seen := make(map[string]bool)
	for line := range strings.SplitSeq(string(data), "\n") {
		if line == "" {
			continue
		}
		value, name, ok := strings.Cut(line, "\t")
		if !ok {
			return historyRefs{}, errors.New("invalid git ref record")
		}
		switch {
		case advertised && name == "HEAD":
			if ref, ok := strings.CutPrefix(value, "ref: refs/heads/"); ok {
				h.branch = ref
			} else if historyOID.MatchString(value) {
				h.commit = value
			} else {
				return historyRefs{}, errors.New("invalid git HEAD record")
			}
		case strings.HasPrefix(name, "refs/tags/") && strings.HasSuffix(name, "^{}"):
			// Ignore the peeled ref. Git derives its target from the tag object.
		case strings.HasPrefix(name, "refs/heads/") || strings.HasPrefix(name, "refs/tags/"):
			if !validHistoryRef(name) || !historyOID.MatchString(value) || seen[name] {
				return historyRefs{}, errors.New("invalid or duplicate git ref")
			}
			seen[name] = true
			refs = append(refs, name+"\x00"+value)
			if strings.HasPrefix(name, "refs/heads/") {
				heads[name] = value
			}
		default:
			return historyRefs{}, errors.New("unexpected git ref namespace")
		}
	}
	if advertised && (h.branch == "" || h.commit == "" || heads["refs/heads/"+h.branch] != h.commit) {
		return historyRefs{}, errors.New("git HEAD could not be matched to a branch")
	}
	slices.Sort(refs)
	sum := sha256.Sum256([]byte(strings.Join(refs, "\n")))
	h.digest = hex.EncodeToString(sum[:])
	return h, nil
}

func validHistoryRef(ref string) bool {
	if len(ref) > 1024 || strings.Contains(ref, "..") || strings.Contains(ref, "@{") ||
		strings.ContainsAny(ref, " ~^:?*[\\") || strings.HasSuffix(ref, ".") {
		return false
	}
	for _, b := range []byte(ref) {
		if b < 32 || b == 127 {
			return false
		}
	}
	for part := range strings.SplitSeq(ref, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

type historyGit struct {
	git *gitRepoIndexer
}

func (g historyGit) inspect(ctx context.Context, org, repo string) (historyRefs, error) {
	env, err := g.git.gitEnv(ctx)
	if err != nil {
		return historyRefs{}, err
	}
	remote := historyRemote(org, repo)
	out, err := gitOutput(ctx, env, "", "ls-remote", "--symref", "--", remote, "HEAD", "refs/heads/*", "refs/tags/*")
	if err != nil {
		return historyRefs{}, err
	}
	return parseHistoryRefs(out, true)
}

func (g historyGit) fetch(ctx context.Context, org, repo, dir string, refs historyRefs) error {
	env, err := g.git.gitEnv(ctx)
	if err != nil {
		return err
	}
	return fetchHistoryBare(ctx, env, historyRemote(org, repo), dir, refs)
}

func historyRemote(org, repo string) string {
	return fmt.Sprintf("https://github.com/%s/%s.git", org, repo)
}

func fetchHistoryBare(ctx context.Context, env []string, remote, dir string, refs historyRefs) error {
	if err := runCmd(ctx, env, "git", "init", "--quiet", "--bare", "--template=", "--object-format=sha1", dir); err != nil {
		return err
	}
	if err := runCmd(ctx, env, "git", "-C", dir, "-c", "fetch.fsckObjects=true", "fetch", "--quiet",
		"--no-tags", "--no-auto-maintenance", "--no-recurse-submodules", "--", remote,
		"+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*"); err != nil {
		return err
	}
	out, err := gitOutput(ctx, env, dir, "for-each-ref", "--format=%(objectname)%09%(refname)", "refs/heads/", "refs/tags/")
	if err != nil {
		return err
	}
	local, err := parseHistoryRefs(out, false)
	if err != nil {
		return err
	}
	if local.digest != refs.digest {
		return errors.New("remote refs changed while fetching git history")
	}
	return runCmd(ctx, env, "git", "-C", dir, "symbolic-ref", "HEAD", "refs/heads/"+refs.branch)
}

func gitOutput(ctx context.Context, env []string, dir string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = env
	cmd.Dir = dir
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	out, readErr := io.ReadAll(io.LimitReader(pipe, maxGitOutput+1))
	if readErr != nil {
		cancel()
		_ = cmd.Wait()
		return nil, fmt.Errorf("read git output: %w", readErr)
	}
	if len(out) > maxGitOutput {
		cancel()
		_ = cmd.Wait()
		return nil, errors.New("git output exceeds the read limit")
	}
	if err := cmd.Wait(); err != nil {
		return nil, fmt.Errorf("git %s: %w", args[0], err)
	}
	return out, nil
}

type historyFile struct {
	name string
	size int64
	path string
	data []byte
}

func (f historyFile) open() (io.ReadCloser, error) {
	if f.path == "" {
		return io.NopCloser(bytes.NewReader(f.data)), nil
	}
	return os.Open(f.path)
}

func compactHistory(ctx context.Context, dir, branch string) (string, []historyFile, error) {
	if err := checkHistoryObjectSize(dir); err != nil {
		return "", nil, err
	}
	for _, args := range [][]string{
		{"-c", "pack.threads=1", "-c", "pack.windowMemory=64m", "gc", "--quiet", "--no-detach", "--no-cruft", "--prune=now"},
		{"pack-refs", "--all"},
		{"commit-graph", "write", "--reachable", "--changed-paths"},
		{"fsck", "--connectivity-only", "--no-dangling", "--no-reflogs"},
	} {
		if err := runCmd(ctx, nil, "git", append([]string{"-C", dir}, args...)...); err != nil {
			return "", nil, err
		}
	}

	objects, err := gitOutput(ctx, nil, dir, "count-objects", "-v")
	if err != nil {
		return "", nil, err
	}
	lines := strings.Split(string(objects), "\n")
	if !slices.Contains(lines, "count: 0") || !slices.Contains(lines, "packs: 1") {
		return "", nil, errors.New("git history contains objects outside the single pack")
	}

	names, err := filepath.Glob(filepath.Join(dir, "objects", "pack", "*.pack"))
	if err != nil || len(names) != 1 {
		return "", nil, errors.New("git history did not produce a single pack")
	}
	packOID := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(names[0]), "pack-"), ".pack")
	if !historyOID.MatchString(packOID) {
		return "", nil, errors.New("invalid git pack name")
	}
	head := "ref: refs/heads/" + branch + "\n"
	files := []historyFile{
		{name: "HEAD", data: []byte(head), size: int64(len(head))},
		{name: "config", data: []byte(historyBareConfig), size: int64(len(historyBareConfig))},
		{name: historyRefsMarker},
	}
	packPath := "objects/pack/pack-" + packOID
	for _, name := range []string{"packed-refs", "objects/info/commit-graph", packPath + ".pack", packPath + ".idx"} {
		local := filepath.Join(dir, filepath.FromSlash(name))
		st, err := os.Lstat(local)
		if err != nil {
			return "", nil, err
		}
		if !st.Mode().IsRegular() || st.Size() == 0 {
			return "", nil, fmt.Errorf("invalid git snapshot file %s", name)
		}
		files = append(files, historyFile{name: name, size: st.Size(), path: local})
	}
	var total int64
	for _, f := range files {
		total += f.size
	}
	if total > maxHistorySnapshot {
		return "", nil, errHistoryTooLarge
	}
	return packOID, files, nil
}

func checkHistoryObjectSize(dir string) error {
	var bytes int64
	return filepath.WalkDir(filepath.Join(dir, "objects"), func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("unexpected git object file type")
		}
		bytes += info.Size()
		if bytes > maxHistorySnapshot {
			return errHistoryTooLarge
		}
		return nil
	})
}
