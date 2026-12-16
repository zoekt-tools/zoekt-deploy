package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDestroyKeysResumesBeforeRestoringAPI(t *testing.T) {
	dir := t.TempDir()
	root := newRoot(dir, dir, "kms", map[string]string{"PATH": dir, "LOG": filepath.Join(dir, "calls")})
	commands := map[string]string{
		"terraform": `#!/bin/sh
set -eu
shift
case "$1" in
  init) ;;
  state) printf 'google_kms_key_ring.apps\ngoogle_kms_crypto_key.app["mcp"]\n' ;;
  plan)
    for arg do
      if [ "$arg" = -destroy ]; then
        printf 'restore API\n' >> "$LOG"
        [ -f "$LOG.retry" ] && exit 0
        : > "$LOG.retry"
        exit 2
      fi
    done
    printf 'destroy keys\n' >> "$LOG"
    ;;
  show) printf '{"resource_changes":[{"address":"google_kms_crypto_key.app[\\"mcp\\"]","mode":"managed","change":{"actions":["delete"]}}]}' ;;
  apply) ;;
  *) exit 1 ;;
esac
`,
		"gcloud": `#!/bin/sh
set -eu
case "$3" in
  list) printf 'projects/project/locations/global/keyRings/ring/cryptoKeys/mcp\n' ;;
  versions)
    printf 'verify keys\n' >> "$LOG"
    printf '[{"name":"projects/project/locations/global/keyRings/ring/cryptoKeys/mcp/cryptoKeyVersions/1","state":"DESTROYED"}]'
    ;;
  *) exit 1 ;;
esac
`,
	}
	for name, script := range commands {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(root.state, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("LOG", root.env["LOG"])
	cfg := config{target: target{Project: "project"}}
	base := baseline{KeyRing: "ring", Cloud: fields{"existing_apis": []string{}}}

	if err := destroyKeys(t.Context(), dir, cfg, root, base); err == nil || !strings.Contains(err.Error(), "exit status 2") {
		t.Fatalf("first cleanup returned %v, want API restore error", err)
	}
	if err := destroyKeys(t.Context(), dir, cfg, root, base); err != nil {
		t.Fatalf("second cleanup returned %v", err)
	}
	log, err := os.ReadFile(root.env["LOG"])
	if err != nil {
		t.Fatal(err)
	}
	const want = "destroy keys\nverify keys\nrestore API\nrestore API\n"
	if string(log) != want {
		t.Fatalf("cleanup order:\ngot %q\nwant %q", log, want)
	}
}
