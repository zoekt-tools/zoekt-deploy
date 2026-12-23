package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mcpTestHandler(t *testing.T) http.HandlerFunc {
	t.Helper()

	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer mcp" || r.Header.Get("Proxy-Authorization") != "Bearer iap" {
			t.Error("MCP and IAP credentials must use their respective headers")
		}

		var req struct {
			Method string `json:"method"`
			ID     int    `json:"id"`
		}

		err := json.NewDecoder(r.Body).Decode(&req)
		if err != nil {
			t.Error(err)

			return
		}

		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "test-session")
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: {\"id\":0}\n\ndata: {\"id\":%d,\n"+
				"data: \"result\":{\"protocolVersion\":\"2025-06-18\"}}\n\n", req.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if r.Header.Get("Mcp-Session-Id") != "test-session" || r.Header.Get("Mcp-Protocol-Version") != "2025-06-18" {
				t.Error("the client lost the negotiated session")
			}

			_, _ = fmt.Fprintf(w, `{"id":%d,"result":{"tools":[{"name":"keyword_search"},{"name":"list_repos"},`+
				`{"name":"read_file"},{"name":"list_files"}]}}`, req.ID)
		default:
			t.Errorf("unexpected method %s", req.Method)
		}
	}
}

func TestMCPReplyAndSession(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(mcpTestHandler(t))
	defer server.Close()

	err := newMCP(server.URL, "iap", "mcp").connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
}

type leakingClient struct{}

func (leakingClient) call(_ context.Context, _ string, args fields) (toolAnswer, error) {
	if args["repo"] == "hidden" {
		return toolAnswer{"fixture.go", false}, nil
	}

	return toolAnswer{"No file in " + fmt.Sprint(args["repo"]), true}, nil
}

func TestHiddenFileLeakFailsCheck(t *testing.T) {
	t.Parallel()

	err := checkHidden(t.Context(), leakingClient{}, "hidden", "missing", "private")
	if err == nil || !strings.Contains(err.Error(), "revealed") {
		t.Fatalf("expected a leak error, got %v", err)
	}
}

func TestDeployGuard(t *testing.T) {
	t.Parallel()

	var plan struct {
		Changes []change `json:"changes"`
	}

	err := json.Unmarshal([]byte(`{"changes":[
		{"address":"google_secret_manager_secret_version.runtime[\"server-config\"]",
		 "change":{"actions":["create","delete"]}},
		{"address":"google_secret_manager_secret.runtime[\"index-app-key\"]","change":{"actions":["delete"]}},
		{"address":"google_cloud_run_v2_service.server[0]","change":{"actions":["update"]}}
	]}`), &plan)
	if err != nil {
		t.Fatal(err)
	}

	if !deployChanges(plan.Changes) {
		t.Fatal("expected to allow the KMS migration")
	}

	plan.Changes[1].Address = `google_secret_manager_secret.runtime["github-app-secret"]`
	if deployChanges(plan.Changes) {
		t.Fatal("migration guard allowed deletion of a live secret")
	}

	plan.Changes[0].Address = "google_cloud_run_v2_job.index[0]"
	if deployChanges(plan.Changes[:1]) {
		t.Fatal("migration guard allowed replacement of the index job")
	}
}

func TestVerifyClearsPreviousResultOnFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	result := filepath.Join(dir, "verified-owner.json")

	err := os.WriteFile(result, []byte(`{"passed":true}`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = verify(t.Context(), dir, config{}, outputs{}, nil, "owner")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected an error for the missing login token, got %v", err)
	}

	_, err = os.Stat(result)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("previous result still exists or could not be removed: %v", err)
	}
}

func TestRetryCancelsTheActiveCheck(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	attempts := 0

	err := retry(ctx, func(checkCtx context.Context) error {
		attempts++

		if _, ok := checkCtx.Deadline(); !ok {
			t.Error("the active check has no deadline")
		}

		cancel()

		if !errors.Is(checkCtx.Err(), context.Canceled) {
			t.Error("cancellation did not reach the active check")
		}

		return checkCtx.Err()
	})
	if !errors.Is(err, context.Canceled) || attempts != 1 {
		t.Fatalf("retry made %d attempts and returned %v after cancellation", attempts, err)
	}
}
