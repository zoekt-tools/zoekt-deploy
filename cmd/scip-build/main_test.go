package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

type tarEntry struct {
	name     string
	body     string
	typeflag byte
	linkname string
}

func makeTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		tf := e.typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     0o644,
			Size:     int64(len(e.body)),
			Typeflag: tf,
			Linkname: e.linkname,
		}
		if tf == tar.TypeDir {
			hdr.Mode = 0o755
			hdr.Size = 0
		}
		if tf == tar.TypeSymlink || tf == tar.TypeLink {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %s: %v", e.name, err)
		}
		if tf == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("write tar body %s: %v", e.name, err)
			}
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

func TestExtractTarGz_SecurityAndLimits(t *testing.T) {
	t.Run("rejects zip-slip path traversal", func(t *testing.T) {
		archive := makeTarGz(t, []tarEntry{
			{name: "org-repo-abc/../../evil.txt", body: "pwned"},
		})
		err := extractTarGz(bytes.NewReader(archive), t.TempDir(), 100, 1024)
		if err == nil || !strings.Contains(err.Error(), "path traversal") {
			t.Fatalf("expected path traversal error, got: %v", err)
		}
	})

	t.Run("rejects absolute path", func(t *testing.T) {
		archive := makeTarGz(t, []tarEntry{
			{name: "/etc/passwd", body: "nope"},
		})
		err := extractTarGz(bytes.NewReader(archive), t.TempDir(), 100, 1024)
		if err == nil || !strings.Contains(err.Error(), "absolute") {
			t.Fatalf("expected absolute path error, got: %v", err)
		}
	})

	t.Run("rejects symlink escaping root", func(t *testing.T) {
		archive := makeTarGz(t, []tarEntry{
			{name: "org-repo-abc/sub/escape", typeflag: tar.TypeSymlink, linkname: "../../outside"},
		})
		err := extractTarGz(bytes.NewReader(archive), t.TempDir(), 100, 1024)
		if err == nil || !strings.Contains(err.Error(), "escapes extraction root") {
			t.Fatalf("expected symlink escape error, got: %v", err)
		}
	})

	t.Run("rejects writing through an internal symlink directory", func(t *testing.T) {
		archive := makeTarGz(t, []tarEntry{
			{name: "org-repo-abc/dir", typeflag: tar.TypeDir},
			{name: "org-repo-abc/link", typeflag: tar.TypeSymlink, linkname: "dir"},
			{name: "org-repo-abc/link/file.txt", body: "via-symlink"},
		})
		err := extractTarGz(bytes.NewReader(archive), t.TempDir(), 100, 1024)
		if err == nil || !strings.Contains(err.Error(), "traverses symlink") {
			t.Fatalf("expected symlink traversal error, got: %v", err)
		}
	})

	t.Run("enforces file count cap", func(t *testing.T) {
		archive := makeTarGz(t, []tarEntry{
			{name: "org-repo-abc/a.txt", body: "1"},
			{name: "org-repo-abc/b.txt", body: "2"},
			{name: "org-repo-abc/c.txt", body: "3"},
		})
		err := extractTarGz(bytes.NewReader(archive), t.TempDir(), 2, 1024)
		if err == nil || !strings.Contains(err.Error(), "maximum file count") {
			t.Fatalf("expected file count error, got: %v", err)
		}
	})

	t.Run("enforces decompressed byte cap", func(t *testing.T) {
		archive := makeTarGz(t, []tarEntry{
			{name: "org-repo-abc/big.txt", body: strings.Repeat("a", 500)},
		})
		err := extractTarGz(bytes.NewReader(archive), t.TempDir(), 100, 256)
		if err == nil || !strings.Contains(err.Error(), "maximum decompressed size") {
			t.Fatalf("expected byte cap error, got: %v", err)
		}
	})
}

func TestHashReaderLFNormalized_CRLFEqualsLF(t *testing.T) {
	lf := "package main\n\nfunc main() {\n\tprintln(\"hi\")\n}\n"
	crlf := strings.ReplaceAll(lf, "\n", "\r\n")

	hLF, err := hashReaderLFNormalized(strings.NewReader(lf))
	if err != nil {
		t.Fatalf("hash LF: %v", err)
	}
	hCRLF, err := hashReaderLFNormalized(strings.NewReader(crlf))
	if err != nil {
		t.Fatalf("hash CRLF: %v", err)
	}
	if hLF != hCRLF {
		t.Fatalf("CRLF hash %q != LF hash %q", hCRLF, hLF)
	}
	if len(hLF) != 16 {
		t.Fatalf("expected 16 hex chars (64-bit), got %d (%q)", len(hLF), hLF)
	}

	wantSum := sha256.Sum256([]byte(lf))
	want := hex.EncodeToString(wantSum[:8])
	if hLF != want {
		t.Fatalf("got %q, want %q", hLF, want)
	}

	longLF := strings.Repeat("a", 32*1024-1) + "\nnext\n"
	longCRLF := strings.Repeat("a", 32*1024-1) + "\r\nnext\r\n"
	hLongLF, err := hashReaderLFNormalized(strings.NewReader(longLF))
	if err != nil {
		t.Fatalf("hash long LF: %v", err)
	}
	hLongCRLF, err := hashReaderLFNormalized(strings.NewReader(longCRLF))
	if err != nil {
		t.Fatalf("hash long CRLF: %v", err)
	}
	if hLongLF != hLongCRLF {
		t.Fatalf("boundary-split CRLF hash %q != LF hash %q", hLongCRLF, hLongLF)
	}
}

func TestRunBuild_EndToEnd(t *testing.T) {
	mainGoLF := "package main\n\nfunc main() {}\n"
	mainGoCRLF := strings.ReplaceAll(mainGoLF, "\n", "\r\n")
	archive := makeTarGz(t, []tarEntry{
		{name: "acme-demo-abc123/", typeflag: tar.TypeDir},
		{name: "acme-demo-abc123/go.mod", body: "module example.com/demo\n"},
		{name: "acme-demo-abc123/cmd/main.go", body: mainGoCRLF},
	})

	var (
		gotOutCT    string
		gotOutBody  []byte
		gotHashCT   string
		gotHashBody []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/src.tar.gz":
			_, _ = w.Write(archive)
		case r.Method == http.MethodPut && r.URL.Path == "/out.scip.zst":
			gotOutCT = r.Header.Get("Content-Type")
			gotOutBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/out.hashes.json.zst":
			gotHashCT = r.Header.Get("Content-Type")
			gotHashBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	scriptDir := t.TempDir()
	fakeIndexer := filepath.Join(scriptDir, "fake-scip.sh")
	script := "#!/bin/sh\nset -eu\ntest -f go.mod\ntest -f cmd/main.go\nprintf 'FAKE-SCIP-PAYLOAD' > \"$SCIP_OUT_FILE\"\n"
	if err := os.WriteFile(fakeIndexer, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake indexer: %v", err)
	}

	cfg := buildConfig{
		Repo:       "github.com/acme/demo",
		Commit:     "abc123",
		Language:   "go",
		SrcURL:     srv.URL + "/src.tar.gz",
		OutURL:     srv.URL + "/out.scip.zst",
		HashesURL:  srv.URL + "/out.hashes.json.zst",
		IndexerCmd: fakeIndexer,
	}
	if err := runBuild(context.Background(), cfg, srv.Client()); err != nil {
		t.Fatalf("runBuild: %v", err)
	}

	if gotOutCT != "application/zstd" || gotHashCT != "application/zstd" {
		t.Fatalf("unexpected Content-Types: out=%q hashes=%q", gotOutCT, gotHashCT)
	}

	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatalf("new zstd decoder: %v", err)
	}
	defer dec.Close()

	scipBytes, err := dec.DecodeAll(gotOutBody, nil)
	if err != nil {
		t.Fatalf("decompress scip output: %v", err)
	}
	if string(scipBytes) != "FAKE-SCIP-PAYLOAD" {
		t.Fatalf("scip output = %q, want FAKE-SCIP-PAYLOAD", string(scipBytes))
	}

	hashesBytes, err := dec.DecodeAll(gotHashBody, nil)
	if err != nil {
		t.Fatalf("decompress hashes output: %v", err)
	}
	var payload hashesPayload
	if err := json.Unmarshal(hashesBytes, &payload); err != nil {
		t.Fatalf("unmarshal hashes.json: %v", err)
	}
	wantMainSum := sha256.Sum256([]byte(mainGoLF))
	wantMainHash := hex.EncodeToString(wantMainSum[:8])
	if payload.Files["cmd/main.go"] != wantMainHash {
		t.Fatalf("cmd/main.go hash = %q, want %q", payload.Files["cmd/main.go"], wantMainHash)
	}
	if len(payload.Files) != 2 {
		t.Fatalf("expected 2 hashed files, got %v", payload.Files)
	}
}
