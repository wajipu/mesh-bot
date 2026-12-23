package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mesh-bot/internal/mcp"
)

func TestMCPStdioToolsAndAsyncReview(t *testing.T) {
	var gotSession string
	mockDaemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/trigger/commit":
			var req map[string]string
			_ = json.NewDecoder(r.Body).Decode(&req)
			gotSession = req["agent_session"]
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"async":true,"triggered":1}`))
		case "/api/v1/state":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"connected":true,"peers":[],"reviews":[],"conflicts":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockDaemon.Close()

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"mesh_review_local","arguments":{"repo_path":"/tmp/demo","agent_session":"agy:sess-123"}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	srv := mcp.NewServer(mockDaemon.URL, "")
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 JSON-RPC responses, got %d:\n%s", len(lines), out.String())
	}
	if !strings.Contains(lines[1], "mesh_review_local") || !strings.Contains(lines[1], "mesh_trigger_autofix") {
		t.Fatalf("tools/list missing expected tools: %s", lines[1])
	}
	if !strings.Contains(lines[2], `\"async\": true`) {
		t.Fatalf("expected async:true response, got: %s", lines[2])
	}
	if gotSession != "agy:sess-123" {
		t.Fatalf("expected agent_session agy:sess-123 to be forwarded, got %q", gotSession)
	}
}
