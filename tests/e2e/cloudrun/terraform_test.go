package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fakeTerraform = `#!/bin/sh
set -eu
shift
case "$1" in
  plan)
    for arg do
      case "$arg" in
        -out=*) printf 'saved plan' > "${arg#-out=}" ;;
      esac
    done
    ;;
  show)
    test -s "$3"
    printf '{"resource_changes":[]}'
    ;;
  apply)
    test -s "$4"
    printf 'apply attempted' > "$APPLY_MARKER"
    exit 7
    ;;
  *) exit 2 ;;
esac
`

func TestApplyRemovesPlanOnFailure(t *testing.T) {
	dir := t.TempDir()
	terraform := filepath.Join(dir, "terraform")

	err := os.WriteFile(terraform, []byte(fakeTerraform), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	//nolint:paralleltest // t.Setenv above forbids parallel subtests.
	for _, tc := range []struct {
		name          string
		allowed       bool
		errorContains string
	}{
		{name: "plan rejected", errorContains: "outside the requested operation"},
		{name: "apply failed", allowed: true, errorContains: "exit status 7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runDir := t.TempDir()
			marker := filepath.Join(runDir, "apply")
			stack := newRoot(dir, runDir, "cloud", map[string]string{
				"PATH": os.Getenv("PATH"), "APPLY_MARKER": marker,
			})

			err := stack.apply(t.Context(), fields{}, false, func([]change) bool { return tc.allowed })
			if err == nil || !strings.Contains(err.Error(), tc.errorContains) {
				t.Fatalf("apply returned %v, want %q", err, tc.errorContains)
			}

			_, err = os.Stat(marker)
			if (err == nil) != tc.allowed {
				t.Fatalf("unexpected apply marker: %v", err)
			}

			_, err = os.Stat(stack.plan)
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("plan still exists or could not be removed: %v", err)
			}
		})
	}
}
