package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSaveRegistrationKeepsPEMSeparate(t *testing.T) {
	dir := t.TempDir()
	credentials, key := filepath.Join(dir, "app.json"), filepath.Join(dir, "app.pem")
	if err := saveRegistration(credentials, key, registration{ID: 1, PEM: "sample pem"}); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(credentials)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]any
	if err := json.Unmarshal(body, &saved); err != nil {
		t.Fatal(err)
	}
	if _, ok := saved["pem"]; ok {
		t.Fatal("App JSON contains the PEM")
	}
	for _, name := range []string{credentials, key} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("unexpected mode for %s: %v", name, info.Mode())
		}
	}
	second := filepath.Join(dir, "second.pem")
	if err := saveRegistration(credentials, second, registration{PEM: "second key"}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected existing file error, got %v", err)
	}
	if _, err := os.Stat(second); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed registration left its PEM file")
	}
}
