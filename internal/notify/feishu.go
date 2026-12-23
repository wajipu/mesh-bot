package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"mesh-bot/internal/protocol"
)

// FeishuConfig configures the Feishu group custom webhook bot for multi-person coordination.
// Single-person review reminders stay in the local status bar and are NOT sent to Feishu.
type FeishuConfig struct {
	Enabled             bool   `json:"enabled"`
	WebhookURL          string `json:"webhook_url"`
	Secret              string `json:"secret,omitempty"` // Optional Feishu webhook signature secret
	NotifyConflicts     bool   `json:"notify_conflicts"`
	NotifyNeedsDecision bool   `json:"notify_needs_decision"`
}

// DefaultFeishuConfig returns default Feishu routing settings (disabled until webhook_url is configured).
func DefaultFeishuConfig() FeishuConfig {
	return FeishuConfig{
		Enabled:             false,
		NotifyConflicts:     true,
		NotifyNeedsDecision: true,
	}
}

// FeishuClient sends interactive cards to a Feishu group webhook.
type FeishuClient struct {
	cfg        FeishuConfig
	httpClient *http.Client
}

// NewFeishuClient constructs a FeishuClient. Returns nil if disabled or missing URL.
func NewFeishuClient(cfg FeishuConfig) *FeishuClient {
	if !cfg.Enabled || strings.TrimSpace(cfg.WebhookURL) == "" {
		return nil
	}
	return &FeishuClient{
		cfg:        cfg,
		httpClient: &http.Client{Timeout: 10 * time.Second},
	}
}

// Config returns the active FeishuConfig.
func (c *FeishuClient) Config() FeishuConfig {
	return c.cfg
}

// ShouldNotifyConflict returns true when a conflict report requires multi-person Feishu coordination.
func (c *FeishuClient) ShouldNotifyConflict(rep protocol.ConflictReport) bool {
	if c == nil || !c.cfg.NotifyConflicts {
		return false
	}
	switch rep.Status {
	case protocol.ConflictText, protocol.ConflictSemantic, protocol.ConflictBoth:
		return true
	default:
		return false
	}
}

// ShouldNotifyReview returns true ONLY for NEEDS_DECISION (team alignment);
// single-person pass/warn/issues stay in the local status bar.
func (c *FeishuClient) ShouldNotifyReview(rep protocol.ReviewReport) bool {
	if c == nil || !c.cfg.NotifyNeedsDecision {
		return false
	}
	return rep.Status == protocol.ReviewNeedsDecision
}

// SendConflictCard pushes a structured interactive card for a cross-peer conflict.
func (c *FeishuClient) SendConflictCard(ctx context.Context, rep protocol.ConflictReport) error {
	template := "red"
	kindLabel := "文本合并冲突"
	switch rep.Status {
	case protocol.ConflictSemantic:
		template = "orange"
		kindLabel = "AI 语义/接口冲突"
	case protocol.ConflictBoth:
		template = "red"
		kindLabel = "文本 + 语义双重冲突"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "**仓库**：`%s`\n", rep.RepoName)
	fmt.Fprintf(&b, "**涉及队友**：**%s** (`%s`) ↔ **%s** (`%s`)\n", rep.SourceName, rep.SourceBranch, rep.TargetName, rep.TargetBranch)
	fmt.Fprintf(&b, "**冲突类型**：%s\n", kindLabel)
	fmt.Fprintf(&b, "**结论**：%s\n", rep.Summary)

	if len(rep.TextConflicts) > 0 {
		b.WriteString("\n**L1 文本冲突文件：**\n")
		for _, tc := range rep.TextConflicts {
			fmt.Fprintf(&b, "- `%s`：%s\n", tc.File, tc.Reason)
		}
	}
	if len(rep.SemanticConflicts) > 0 {
		b.WriteString("\n**L2 语义/接口影响：**\n")
		for _, sc := range rep.SemanticConflicts {
			fmt.Fprintf(&b, "- **[%s] %s**：%s\n", sc.Severity, sc.Title, sc.Detail)
		}
	}
	if rep.FixPrompt != "" {
		fmt.Fprintf(&b, "\n**建议协同/修复方向：**\n> %s\n", rep.FixPrompt)
	}

	title := fmt.Sprintf("⚠️ 跨人代码冲突：%s ↔ %s", rep.SourceName, rep.TargetName)
	return c.sendCard(ctx, title, template, b.String())
}

// SendNeedsDecisionCard pushes a team-alignment card when a commit needs architectural/contract decision.
func (c *FeishuClient) SendNeedsDecisionCard(ctx context.Context, rep protocol.ReviewReport) error {
	var b strings.Builder
	fmt.Fprintf(&b, "**仓库**：`%s` (`%s`)\n", rep.RepoName, rep.Branch)
	fmt.Fprintf(&b, "**提交人**：**%s**\n", rep.DisplayName)
	fmt.Fprintf(&b, "**摘要**：%s\n", rep.Summary)
	if len(rep.Findings) > 0 {
		b.WriteString("\n**待确认事项：**\n")
		for _, f := range rep.Findings {
			fmt.Fprintf(&b, "- **[%s] %s**：%s\n", f.Severity, f.Title, f.Detail)
		}
	}
	title := fmt.Sprintf("🤔 接口/口径需拍板：%s (%s)", rep.RepoName, rep.DisplayName)
	return c.sendCard(ctx, title, "purple", b.String())
}

// SendTestCard sends a connectivity verification card to the Feishu group.
func (c *FeishuClient) SendTestCard(ctx context.Context, sender string) error {
	md := fmt.Sprintf("发送节点：**%s**\n\n- 单人代码自检：仅在本机状态栏提醒，不打扰群聊\n- 多人跨分支冲突 / 需拍板事项：自动推送到本群协同", sender)
	return c.sendCard(ctx, "✅ MeshBot 飞书群 Webhook 已连通", "green", md)
}

func (c *FeishuClient) sendCard(ctx context.Context, title, template, markdown string) error {
	payload := map[string]any{
		"msg_type": "interactive",
		"card": map[string]any{
			"header": map[string]any{
				"title": map[string]any{
					"tag":     "plain_text",
					"content": title,
				},
				"template": template,
			},
			"elements": []any{
				map[string]any{
					"tag": "div",
					"text": map[string]any{
						"tag":     "lark_md",
						"content": markdown,
					},
				},
				map[string]any{
					"tag": "note",
					"elements": []any{
						map[string]any{
							"tag":     "plain_text",
							"content": "MeshBot 内网多人协同雷达 · " + time.Now().Format("15:04:05"),
						},
					},
				},
			},
		},
	}

	if secret := strings.TrimSpace(c.cfg.Secret); secret != "" {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		payload["timestamp"] = ts
		payload["sign"] = GenFeishuSign(secret, ts)
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.WebhookURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("feishu webhook HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var feishuResp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(raw, &feishuResp); err == nil && feishuResp.Code != 0 {
		return fmt.Errorf("feishu webhook error code=%d msg=%s", feishuResp.Code, feishuResp.Msg)
	}
	return nil
}

// GenFeishuSign computes Feishu custom bot HMAC-SHA256 signature per Feishu docs:
// stringToSign = timestamp + "\n" + secret; hmac(key=stringToSign, msg="").
func GenFeishuSign(secret, timestamp string) string {
	stringToSign := timestamp + "\n" + secret
	mac := hmac.New(sha256.New, []byte(stringToSign))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}
