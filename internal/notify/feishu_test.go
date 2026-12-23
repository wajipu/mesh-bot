package notify_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"mesh-bot/internal/notify"
	"mesh-bot/internal/protocol"
)

func TestFeishuRoutingAndSignedCard(t *testing.T) {
	var received map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&received)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}))
	defer srv.Close()

	client := notify.NewFeishuClient(notify.FeishuConfig{
		Enabled:             true,
		WebhookURL:          srv.URL,
		Secret:              "test-secret",
		NotifyConflicts:     true,
		NotifyNeedsDecision: true,
	})
	if client == nil {
		t.Fatal("expected non-nil FeishuClient")
	}

	// Single-person reviews (pass/warn/issues) must NOT go to Feishu group
	for _, st := range []protocol.ReviewStatus{protocol.ReviewPass, protocol.ReviewWarn, protocol.ReviewIssues} {
		if client.ShouldNotifyReview(protocol.ReviewReport{Status: st}) {
			t.Fatalf("single-person review status %s should NOT notify Feishu group", st)
		}
	}
	// Team alignment (needs_decision) SHOULD go to Feishu group
	if !client.ShouldNotifyReview(protocol.ReviewReport{Status: protocol.ReviewNeedsDecision}) {
		t.Fatal("needs_decision should notify Feishu group")
	}

	// Clean conflict should NOT notify; text/semantic/both SHOULD notify
	if client.ShouldNotifyConflict(protocol.ConflictReport{Status: protocol.ConflictClean}) {
		t.Fatal("clean conflict should not notify Feishu")
	}
	rep := protocol.ConflictReport{
		SourceName:   "Alice",
		SourceBranch: "feat/pay",
		TargetName:   "Bob",
		TargetBranch: "feat/order",
		RepoName:     "demo",
		Status:       protocol.ConflictText,
		Summary:      "检测到 1 处文本合并冲突（service.go）",
		TextConflicts: []protocol.TextConflict{
			{File: "service.go", Reason: "第 4 行附近重叠"},
		},
	}
	if !client.ShouldNotifyConflict(rep) {
		t.Fatal("text_conflict should notify Feishu")
	}
	if _, err := client.SendConflictCard(context.Background(), rep, ""); err != nil {
		t.Fatalf("SendConflictCard failed: %v", err)
	}
	if received["msg_type"] != "interactive" {
		t.Fatalf("expected interactive card, got %v", received["msg_type"])
	}
	if received["sign"] == "" || received["timestamp"] == "" {
		t.Fatalf("expected Feishu signature fields when secret is set")
	}
}
