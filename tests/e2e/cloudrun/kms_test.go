package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fakeKMSTerraform = `#!/bin/sh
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
  show)
    printf '{"resource_changes":[{"address":"google_kms_crypto_key.app[\\"mcp\\"]",'
    printf '"mode":"managed","change":{"actions":["delete"]}}]}'
    ;;
  apply) ;;
  *) exit 1 ;;
esac
`

const fakeKMSGcloud = `#!/bin/sh
set -eu
case "$3" in
  list) printf 'projects/project/locations/global/keyRings/ring/cryptoKeys/mcp\n' ;;
  versions)
    printf 'verify keys\n' >> "$LOG"
    printf '[{"name":"projects/project/locations/global/keyRings/ring/cryptoKeys/mcp/cryptoKeyVersions/1",'
    printf '"state":"DESTROYED"}]'
    ;;
  *) exit 1 ;;
esac
`

func TestDestroyKeysResumesBeforeRestoringAPI(t *testing.T) {
	dir := t.TempDir()
	root := newRoot(dir, dir, "kms", map[string]string{"PATH": dir, "LOG": filepath.Join(dir, "calls")})

	for name, script := range map[string]string{"terraform": fakeKMSTerraform, "gcloud": fakeKMSGcloud} {
		err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700)
		if err != nil {
			t.Fatal(err)
		}
	}

	err := os.WriteFile(root.state, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("LOG", root.env["LOG"])

	cfg := config{Project: "project"}
	base := baseline{KeyRing: "ring", Cloud: fields{"existing_apis": []string{}}}

	err = destroyKeys(t.Context(), dir, cfg, root, base)
	if err == nil || !strings.Contains(err.Error(), "exit status 2") {
		t.Fatalf("first cleanup returned %v, want API restore error", err)
	}

	err = destroyKeys(t.Context(), dir, cfg, root, base)
	if err != nil {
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
