package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadOAuthClientsWithIAPCreationExport(t *testing.T) {
	dir := t.TempDir()
	const origin = "https://run.example"
	mcp := `{"web":{"client_id":"mcp-id","client_secret":"mcp-secret","redirect_uris":["https://run.example/link/callback/oidc","http://127.0.0.1:8766/callback"]}}`
	iap := `{"web":{"client_id":"iap-id","client_secret":"iap-secret","redirect_uris":["https://iap.googleapis.com/v1/oauth/clientIds/:handleRedirect"]}}`
	for name, contents := range map[string]string{mcpOAuthFile: mcp, iapOAuthFile: iap} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := readOAuthClients(dir, origin); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readOAuthClients(dir, "https://other.example"); err == nil || !strings.Contains(err.Error(), "https://other.example/link/callback/oidc") {
		t.Fatalf("expected the exact missing redirect URI, got %v", err)
	}
}
