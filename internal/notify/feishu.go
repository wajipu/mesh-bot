package notify

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"

	"mesh-bot/internal/protocol"
)

// FeishuConfig configures Feishu group notifications & interactive callbacks for multi-person coordination.
// Supports both Enterprise Self-Built App Bot (AppID + AppSecret + ChatID, with WebSocket button callbacks)
// and simple Custom Group Webhook (WebhookURL + optional Secret).
// Single-person review reminders stay in the local status bar and are NOT sent to Feishu.
type FeishuConfig struct {
	Enabled             bool              `json:"enabled"`
	UseLarkCLI          bool              `json:"use_lark_cli,omitempty"` // Prefer local personal lark-cli agent so each dev's Bot speaks & listens with their own identity
	AppID               string            `json:"app_id,omitempty"`
	AppSecret           string            `json:"app_secret,omitempty"`
	ChatID              string            `json:"chat_id,omitempty"`
	StageChatMap        map[string]string `json:"stage_chat_map,omitempty"`      // Project stage code (e.g. "[汇付]") -> Feishu group chat_id
	IssueThreads        map[string]string `json:"issue_threads,omitempty"`       // Persisted serialNumber (e.g. UVUN-1901) -> Feishu topic root message_id (om_xxx)
	AutoFixOnMention    bool              `json:"auto_fix_on_mention,omitempty"` // Automatically trigger coding Agent fix loop when @mentioned in project Feishu group
	WebhookURL          string            `json:"webhook_url,omitempty"`
	Secret              string            `json:"secret,omitempty"` // Optional custom webhook signature secret
	NotifyConflicts     bool              `json:"notify_conflicts"`
	NotifyNeedsDecision bool              `json:"notify_needs_decision"`
}

// ChatIDForStage returns the Feishu group chat_id mapped to the given project stage code,
// falling back to the default ChatID if no stage-specific mapping exists.
func (c FeishuConfig) ChatIDForStage(stage string) string {
	stage = strings.TrimSpace(stage)
	if stage != "" && len(c.StageChatMap) > 0 {
		if cid := strings.TrimSpace(c.StageChatMap[stage]); cid != "" {
			return cid
		}
	}
	return strings.TrimSpace(c.ChatID)
}

// HasLarkCLI reports whether the developer's personal lark-cli binary is installed on this machine.
func HasLarkCLI() bool {
	return resolveLarkCLIBin() != ""
}

// IsPersonalLarkCLIMode reports whether this FeishuClient would send via the host's personal lark-cli.
func (c *FeishuClient) IsPersonalLarkCLIMode() bool {
	return c != nil && c.cfg.UseLarkCLI && resolveLarkCLIBin() != ""
}

// DefaultFeishuConfig returns default Feishu routing settings.
func DefaultFeishuConfig() FeishuConfig {
	return FeishuConfig{
		Enabled:             false,
		NotifyConflicts:     true,
		NotifyNeedsDecision: true,
	}
}

// BotCallbacks bridges Feishu interactive card buttons & @mentions back to the MeshBot Hub.
type BotCallbacks struct {
	GetStatusText   func() string
	TriggerRecheck  func() int
	ResolveConflict func(reportID, operator string)
	ResolveDecision func(reportID, decision, operator string)
	OnGroupMessage  func(msg protocol.ThreadMessage)
}

// FeishuClient sends interactive cards and optionally runs a WebSocket long-connection listener.
type FeishuClient struct {
	cfg           FeishuConfig
	httpClient    *http.Client
	sdkClient     *lark.Client
	mu            sync.RWMutex
	memberNames   map[string]string    // open_id -> display name
	memberFetched map[string]time.Time // chat_id -> last fetch time
}

// NewFeishuClient constructs a FeishuClient. Returns nil if disabled or no transport (lark-cli / App / Webhook) is configured.
func NewFeishuClient(cfg FeishuConfig) *FeishuClient {
	if !cfg.Enabled {
		return nil
	}
	hasLarkCLI := strings.TrimSpace(cfg.ChatID) != "" && resolveLarkCLIBin() != ""
	hasApp := strings.TrimSpace(cfg.AppID) != "" && strings.TrimSpace(cfg.AppSecret) != ""
	hasWebhook := strings.TrimSpace(cfg.WebhookURL) != ""
	if !hasLarkCLI && !hasApp && !hasWebhook {
		return nil
	}
	var sdk *lark.Client
	if hasApp {
		sdk = lark.NewClient(strings.TrimSpace(cfg.AppID), strings.TrimSpace(cfg.AppSecret))
	}
	return &FeishuClient{
		cfg:           cfg,
		httpClient:    &http.Client{Timeout: 12 * time.Second},
		sdkClient:     sdk,
		memberNames:   make(map[string]string),
		memberFetched: make(map[string]time.Time),
	}
}

// IsAppMode reports whether Enterprise App Bot mode (with interactive buttons & WS callbacks) is active.
func (c *FeishuClient) IsAppMode() bool {
	return c != nil && c.sdkClient != nil && strings.TrimSpace(c.cfg.ChatID) != ""
}

// HasAppCredentials reports whether AppID and AppSecret are configured.
func (c *FeishuClient) HasAppCredentials() bool {
	return c != nil && c.sdkClient != nil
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

// StartLongConnection starts the Feishu WebSocket long-connection event & card-action receiver.
// No public IP or domain is required. Runs in background until ctx is canceled.
func (c *FeishuClient) StartLongConnection(ctx context.Context, cb BotCallbacks) {
	if !c.HasAppCredentials() {
		return
	}
	eventHandler := dispatcher.NewEventDispatcher("", "").
		OnP2CardActionTrigger(func(evCtx context.Context, event *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
			return c.handleCardAction(event, cb)
		}).
		OnP2MessageReceiveV1(func(evCtx context.Context, event *larkim.P2MessageReceiveV1) error {
			return c.handleMessage(evCtx, event, cb)
		})

	wsClient := larkws.NewClient(
		strings.TrimSpace(c.cfg.AppID),
		strings.TrimSpace(c.cfg.AppSecret),
		larkws.WithEventHandler(eventHandler),
		larkws.WithLogLevel(larkcore.LogLevelWarn),
	)

	go func() {
		log.Printf("[feishu] starting WebSocket long-connection for app %s", c.cfg.AppID)
		if err := wsClient.Start(ctx); err != nil && ctx.Err() == nil {
			log.Printf("[feishu] WebSocket long-connection stopped: %v", err)
		}
	}()
}

func (c *FeishuClient) handleCardAction(event *callback.CardActionTriggerEvent, cb BotCallbacks) (*callback.CardActionTriggerResponse, error) {
	if event == nil || event.Event == nil || event.Event.Action == nil {
		return &callback.CardActionTriggerResponse{}, nil
	}
	vals := event.Event.Action.Value
	action, _ := vals["action"].(string)
	reportID, _ := vals["report_id"].(string)
	title, _ := vals["title"].(string)
	body, _ := vals["body"].(string)
	operator := "队友"
	if event.Event.Operator != nil && event.Event.Operator.OpenID != "" {
		operator = event.Event.Operator.OpenID
	}

	switch action {
	case "resolve_conflict":
		if cb.ResolveConflict != nil {
			cb.ResolveConflict(reportID, operator)
		}
		updatedCard := buildCardMap(
			"✅ 冲突已对齐处理",
			"green",
			body+"\n\n---\n**处理状态**：已在飞书群确认对齐（不再告警）",
			nil,
		)
		return &callback.CardActionTriggerResponse{
			Toast: &callback.Toast{Type: "success", Content: "已标记该冲突为已对齐"},
			Card:  &callback.Card{Type: "raw", Data: updatedCard},
		}, nil

	case "recheck_all":
		count := 0
		if cb.TriggerRecheck != nil {
			count = cb.TriggerRecheck()
		}
		return &callback.CardActionTriggerResponse{
			Toast: &callback.Toast{Type: "info", Content: fmt.Sprintf("已通知 %d 位在线队友的 MeshBot 重新扫描最新代码", count)},
		}, nil

	case "approve_decision":
		if cb.ResolveDecision != nil {
			cb.ResolveDecision(reportID, "approved", operator)
		}
		updatedCard := buildCardMap(
			"✅ 已拍板通过："+title,
			"green",
			body+"\n\n---\n**拍板结果**：✅ 团队已确认通过",
			nil,
		)
		return &callback.CardActionTriggerResponse{
			Toast: &callback.Toast{Type: "success", Content: "已拍板通过"},
			Card:  &callback.Card{Type: "raw", Data: updatedCard},
		}, nil

	case "reject_decision":
		if cb.ResolveDecision != nil {
			cb.ResolveDecision(reportID, "rejected", operator)
		}
		updatedCard := buildCardMap(
			"🔧 已退回修改："+title,
			"red",
			body+"\n\n---\n**拍板结果**：🔧 需调整方案后再提交",
			nil,
		)
		return &callback.CardActionTriggerResponse{
			Toast: &callback.Toast{Type: "warning", Content: "已标记为退回修改"},
			Card:  &callback.Card{Type: "raw", Data: updatedCard},
		}, nil
	}

	return &callback.CardActionTriggerResponse{
		Toast: &callback.Toast{Type: "info", Content: "已收到操作"},
	}, nil
}

func (c *FeishuClient) handleMessage(ctx context.Context, event *larkim.P2MessageReceiveV1, cb BotCallbacks) error {
	if event == nil || event.Event == nil || event.Event.Message == nil {
		return nil
	}
	msg := event.Event.Message
	if msg.ChatId == nil || msg.Content == nil {
		return nil
	}
	chatID := *msg.ChatId

	msgType := ""
	if msg.MessageType != nil {
		msgType = *msg.MessageType
	}
	rawText := extractIncomingText(msgType, *msg.Content)

	// Extract real @mention names & replace Feishu @_user_N placeholders with @Name
	var mentions []string
	for _, m := range msg.Mentions {
		if m == nil {
			continue
		}
		name := ""
		if m.Name != nil {
			name = strings.TrimSpace(*m.Name)
		}
		if name != "" {
			mentions = append(mentions, name)
			if m.Key != nil && *m.Key != "" {
				rawText = strings.ReplaceAll(rawText, *m.Key, "@"+name)
			}
		}
	}

	// Forward group/thread message to Hub listener so all teammates' Kanban cards & @mention alerts update live
	if cb.OnGroupMessage != nil && rawText != "" {
		tm := protocol.ThreadMessage{
			ChatID:    chatID,
			Mentions:  mentions,
			Text:      rawText,
			CreatedAt: time.Now().UTC(),
		}
		if msg.MessageId != nil {
			tm.MessageID = *msg.MessageId
		}
		if msg.ParentId != nil && *msg.ParentId != "" {
			tm.ParentID = *msg.ParentId
		}
		if msg.RootId != nil && *msg.RootId != "" {
			tm.RootID = *msg.RootId
		} else if tm.ParentID != "" {
			tm.RootID = tm.ParentID
		}
		if event.Event.Sender != nil {
			if event.Event.Sender.SenderType != nil {
				tm.SenderType = *event.Event.Sender.SenderType
			}
			if event.Event.Sender.SenderId != nil && event.Event.Sender.SenderId.OpenId != nil {
				tm.SenderID = *event.Event.Sender.SenderId.OpenId
				tm.SenderName = c.resolveSenderName(ctx, chatID, tm.SenderID)
			}
		}
		cb.OnGroupMessage(tm)
	}

	text := strings.ToLower(rawText)

	switch {
	case strings.Contains(text, "重检") || strings.Contains(text, "检测") || strings.Contains(text, "check"):
		count := 0
		if cb.TriggerRecheck != nil {
			count = cb.TriggerRecheck()
		}
		return c.sendCardToChat(ctx, chatID, "🔄 已触发全员最新代码重检", "blue",
			fmt.Sprintf("Hub 已通知 **%d** 位在线队友的 MeshBot 重新扫描本地仓库（含最新 commit / WIP），如有冲突将自动推送到本群。", count), nil)

	case strings.Contains(text, "状态") || strings.Contains(text, "status") || strings.Contains(text, "冲突") || strings.Contains(text, "在线"):
		summary := "当前暂无在线节点"
		if cb.GetStatusText != nil {
			summary = cb.GetStatusText()
		}
		return c.sendCardToChat(ctx, chatID, "📡 MeshBot 内网协同状态", "blue", summary, nil)
	}
	return nil
}

// IssueStageEvent carries a Yunxiao Bot task stage transition for Feishu group sync.
type IssueStageEvent struct {
	SerialNumber string
	Subject      string
	WebURL       string
	RepoName     string
	Branch       string
	ActorName    string
	Assignee     string
	PrevStage    string
	NewStage     string
	Summary      string
	ThreadRootID string // Optional existing Feishu root message_id (om_xxx); if set, replies inside that thread
}

// SendTaskTopicRoot creates a clean Feishu Topic (post/text root + immediate thread starter)
// so Feishu renders it in the native Topic box style: task title on top, AI & teammate replies underneath.
func (c *FeishuClient) SendTaskTopicRoot(ctx context.Context, ev IssueStageEvent) (string, error) {
	title := fmt.Sprintf("%s %s", ev.SerialNumber, ev.Subject)
	var bodyLines []string
	var meta []string
	if ev.Assignee != "" {
		meta = append(meta, "负责人："+ev.Assignee)
	}
	if ev.RepoName != "" {
		if ev.Branch != "" {
			meta = append(meta, fmt.Sprintf("代码仓：%s @ %s", ev.RepoName, ev.Branch))
		} else {
			meta = append(meta, "代码仓："+ev.RepoName)
		}
	}
	if len(meta) > 0 {
		bodyLines = append(bodyLines, strings.Join(meta, " · "))
	}
	if strings.TrimSpace(ev.WebURL) != "" {
		bodyLines = append(bodyLines, "云效工单："+strings.TrimSpace(ev.WebURL))
	}
	bodyText := strings.Join(bodyLines, "\n")
	mdForCLI := fmt.Sprintf("**%s**", title)
	if bodyText != "" {
		mdForCLI += "\n" + bodyText
	}

	rootID, err := c.sendTopicPostReturningID(ctx, title, bodyText, mdForCLI)
	if err != nil {
		return "", err
	}
	// Immediately post a 1-line thread starter so Feishu renders it as an active Topic Thread right away
	if rootID != "" {
		starter := "话题已开启，AI 审查、阻塞同步、MR 进度及相关人员讨论请直接在此回复。"
		_ = c.ReplyInThread(ctx, rootID, starter)
	}
	return rootID, nil
}

func (c *FeishuClient) sendTopicPostReturningID(ctx context.Context, title, bodyText, mdForCLI string) (string, error) {
	chatID := strings.TrimSpace(c.cfg.ChatID)
	if chatID != "" && (c.cfg.UseLarkCLI || !c.IsAppMode()) && resolveLarkCLIBin() != "" {
		if id, err := c.sendPostViaLarkCLI(ctx, chatID, mdForCLI); err == nil && id != "" {
			return id, nil
		}
	}
	if c.IsAppMode() {
		postContent := map[string]any{
			"zh_cn": map[string]any{
				"title":   title,
				"content": buildFeishuPostParagraphs(bodyText),
			},
		}
		raw, _ := json.Marshal(postContent)
		req := larkim.NewCreateMessageReqBuilder().
			ReceiveIdType("chat_id").
			Body(larkim.NewCreateMessageReqBodyBuilder().
				ReceiveId(chatID).
				MsgType("post").
				Content(string(raw)).
				Build()).
			Build()
		resp, err := c.sdkClient.Im.Message.Create(ctx, req)
		if err != nil {
			return "", fmt.Errorf("feishu app post send failed: %w", err)
		}
		if !resp.Success() {
			return "", fmt.Errorf("feishu app post error code=%d msg=%s", resp.Code, resp.Msg)
		}
		if resp.Data != nil && resp.Data.MessageId != nil {
			return *resp.Data.MessageId, nil
		}
		return "", nil
	}
	return "", c.sendViaWebhook(ctx, "📌 "+title, "indigo", bodyText)
}

func (c *FeishuClient) sendPostViaLarkCLI(ctx context.Context, chatID, markdown string) (string, error) {
	bin := resolveLarkCLIBin()
	if bin == "" {
		return "", fmt.Errorf("未找到 lark-cli")
	}
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, bin,
		"im", "+messages-send",
		"--chat-id", chatID,
		"--as", "bot",
		"--markdown", markdown,
	)
	home, _ := os.UserHomeDir()
	binDir := filepath.Dir(bin)
	cmd.Env = append(os.Environ(),
		"PATH="+binDir+":/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:"+filepath.Join(home, ".local", "bin")+":"+os.Getenv("PATH"),
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("lark-cli post send failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return extractLarkCLIMessageID(stdout.Bytes()), nil
}

// SendIssueStageCard pushes a stage-transition update to the Feishu group.
// If ThreadRootID is set, it replies inside that task's thread; otherwise it creates the task topic root
// first and replies inside it, returning the root message_id so future updates stay in the same thread.
func (c *FeishuClient) SendIssueStageCard(ctx context.Context, ev IssueStageEvent) (string, error) {
	emoji := "🔄"
	switch {
	case strings.Contains(ev.NewStage, "完成") || strings.Contains(ev.NewStage, "解决"):
		emoji = "✅"
	case strings.Contains(ev.NewStage, "阻塞"):
		emoji = "🚧"
	case strings.Contains(ev.NewStage, "取消"):
		emoji = "⏹️"
	case strings.Contains(ev.NewStage, "处理中") || strings.Contains(ev.NewStage, "进行中"):
		emoji = "🚀"
	}

	rootID := strings.TrimSpace(ev.ThreadRootID)
	if rootID == "" && strings.TrimSpace(ev.SerialNumber) != "" {
		if id, err := c.SendTaskTopicRoot(ctx, ev); err == nil && id != "" {
			rootID = id
		}
	}

	var b strings.Builder
	if ev.PrevStage != "" && ev.PrevStage != ev.NewStage {
		fmt.Fprintf(&b, "%s **阶段流转**：%s → **%s**", emoji, ev.PrevStage, ev.NewStage)
	} else {
		fmt.Fprintf(&b, "%s **当前阶段**：**%s**", emoji, ev.NewStage)
	}
	if ev.ActorName != "" {
		fmt.Fprintf(&b, "（%s）", ev.ActorName)
	}
	if ev.RepoName != "" {
		if ev.Branch != "" {
			fmt.Fprintf(&b, "\n**分支**：`%s @ %s`", ev.RepoName, ev.Branch)
		} else {
			fmt.Fprintf(&b, "\n**代码仓**：`%s`", ev.RepoName)
		}
	}
	if strings.TrimSpace(ev.Summary) != "" {
		fmt.Fprintf(&b, "\n**进展说明**：%s", strings.TrimSpace(ev.Summary))
	}

	if rootID != "" {
		if err := c.ReplyInThread(ctx, rootID, b.String()); err == nil {
			return rootID, nil
		}
	}

	// Fallback to standalone card if thread reply is unavailable (e.g. Webhook-only mode)
	template := "blue"
	switch emoji {
	case "✅":
		template = "green"
	case "🚧":
		template = "red"
	case "⏹️":
		template = "grey"
	}
	var actions []any
	if strings.TrimSpace(ev.WebURL) != "" {
		actions = []any{
			map[string]any{
				"tag":  "button",
				"type": "primary",
				"text": map[string]any{"tag": "plain_text", "content": "打开云效工单"},
				"url":  ev.WebURL,
			},
		}
	}
	title := fmt.Sprintf("%s 任务阶段更新 · %s（%s）", emoji, ev.SerialNumber, ev.NewStage)
	id, err := c.sendCardReturningID(ctx, title, template, fmt.Sprintf("**任务**：`%s` %s\n\n%s", ev.SerialNumber, ev.Subject, b.String()), actions)
	return id, err
}

// ReplyInThread posts a concise markdown follow-up inside an existing Feishu topic thread.
func (c *FeishuClient) ReplyInThread(ctx context.Context, rootMessageID, markdown string) error {
	rootMessageID = strings.TrimSpace(rootMessageID)
	if rootMessageID == "" || strings.TrimSpace(markdown) == "" {
		return fmt.Errorf("缺少话题根消息 ID 或回复内容")
	}
	if (c.cfg.UseLarkCLI || !c.IsAppMode()) && resolveLarkCLIBin() != "" {
		if err := c.replyInThreadViaLarkCLI(ctx, rootMessageID, markdown); err == nil {
			return nil
		}
	}
	if c.sdkClient != nil {
		plain := strings.ReplaceAll(strings.ReplaceAll(markdown, "**", ""), "`", "")
		textBody, _ := json.Marshal(map[string]string{"text": plain})
		replyInThread := true
		req := larkim.NewReplyMessageReqBuilder().
			MessageId(rootMessageID).
			Body(larkim.NewReplyMessageReqBodyBuilder().
				MsgType("text").
				Content(string(textBody)).
				ReplyInThread(replyInThread).
				Build()).
			Build()
		resp, err := c.sdkClient.Im.Message.Reply(ctx, req)
		if err != nil {
			return fmt.Errorf("feishu app thread reply failed: %w", err)
		}
		if !resp.Success() {
			return fmt.Errorf("feishu app thread reply code=%d msg=%s", resp.Code, resp.Msg)
		}
		return nil
	}
	return fmt.Errorf("当前通道不支持话题回复（请启用 lark-cli 或飞书企业机器人）")
}

// SendConflictCard pushes a cross-peer conflict as a clean native Feishu Topic.
// If existingThreadID is provided, it replies concisely inside that existing thread instead of creating a new top-level topic.
// Returns the topic root message_id (om_xxx).
func (c *FeishuClient) SendConflictCard(ctx context.Context, rep protocol.ConflictReport, existingThreadID string) (string, error) {
	kindLabel := "文本合并冲突"
	switch rep.Status {
	case protocol.ConflictSemantic:
		kindLabel = "AI 语义/接口冲突"
	case protocol.ConflictBoth:
		kindLabel = "文本 + 语义双重冲突"
	}

	title := fmt.Sprintf("⚠️ 跨人代码冲突：%s ↔ %s（%s）", rep.SourceName, rep.TargetName, rep.RepoName)
	mentionsLine := c.resolveMentionLine(ctx, rep.SourceName, rep.TargetName)
	rootBody := fmt.Sprintf("涉及分支：%s ↔ %s\n冲突类型：%s\n结论：%s",
		rep.SourceBranch, rep.TargetBranch, kindLabel, rep.Summary)
	if mentionsLine != "" {
		rootBody = "提醒：" + mentionsLine + "\n" + rootBody
	}
	mdForCLI := fmt.Sprintf("**%s**\n%s", title, rootBody)

	var detail strings.Builder
	if len(rep.TextConflicts) > 0 {
		fmt.Fprintf(&detail, "L1 文本冲突文件（共 %d 个）：\n", len(rep.TextConflicts))
		limit := 6
		if len(rep.TextConflicts) < limit {
			limit = len(rep.TextConflicts)
		}
		for _, tc := range rep.TextConflicts[:limit] {
			fmt.Fprintf(&detail, "- %s\n", tc.File)
		}
		if len(rep.TextConflicts) > limit {
			fmt.Fprintf(&detail, "- … 另有 %d 个冲突文件\n", len(rep.TextConflicts)-limit)
		}
	}
	if len(rep.SemanticConflicts) > 0 {
		fmt.Fprintf(&detail, "L2 语义/接口影响（共 %d 项）：\n", len(rep.SemanticConflicts))
		limit := 4
		if len(rep.SemanticConflicts) < limit {
			limit = len(rep.SemanticConflicts)
		}
		for _, sc := range rep.SemanticConflicts[:limit] {
			fmt.Fprintf(&detail, "- [%s] %s：%s\n", sc.Severity, sc.Title, truncateRunes(sc.Detail, 90))
		}
		if len(rep.SemanticConflicts) > limit {
			fmt.Fprintf(&detail, "- … 另有 %d 项语义影响\n", len(rep.SemanticConflicts)-limit)
		}
	}
	if rep.FixPrompt != "" {
		fmt.Fprintf(&detail, "建议协同方向：%s\n", truncateRunes(rep.FixPrompt, 200))
	}
	detailText := strings.TrimSpace(detail.String())
	if detailText == "" {
		detailText = "请两位队友直接在本话题内对齐处理。"
	}

	if tid := strings.TrimSpace(existingThreadID); tid != "" {
		upd := fmt.Sprintf("🔄 冲突复检更新（%s）：%s\n%s", kindLabel, rep.Summary, detailText)
		if err := c.ReplyInThread(ctx, tid, upd); err == nil {
			return tid, nil
		}
	}

	rootID, err := c.sendTopicPostReturningID(ctx, title, rootBody, mdForCLI)
	if err != nil {
		return "", err
	}
	if rootID != "" {
		_ = c.ReplyInThread(ctx, rootID, detailText)
	}
	return rootID, nil
}

// SendNeedsDecisionCard pushes a team-alignment topic when a commit needs architectural/contract decision.
func (c *FeishuClient) SendNeedsDecisionCard(ctx context.Context, rep protocol.ReviewReport) error {
	title := fmt.Sprintf("🤔 接口/口径需拍板：%s（%s）", rep.RepoName, rep.DisplayName)
	mentionsLine := c.resolveMentionLine(ctx, rep.DisplayName)
	rootBody := fmt.Sprintf("分支：%s\n摘要：%s", rep.Branch, rep.Summary)
	if mentionsLine != "" {
		rootBody = "提醒：" + mentionsLine + "\n" + rootBody
	}
	mdForCLI := fmt.Sprintf("**%s**\n%s", title, rootBody)

	var detail strings.Builder
	if len(rep.Findings) > 0 {
		detail.WriteString("待确认事项：\n")
		for _, f := range rep.Findings {
			fmt.Fprintf(&detail, "- [%s] %s：%s\n", f.Severity, f.Title, truncateRunes(f.Detail, 100))
		}
	} else {
		detail.WriteString("请相关同学直接在本话题内确认拍板。")
	}

	rootID, err := c.sendTopicPostReturningID(ctx, title, rootBody, mdForCLI)
	if err != nil {
		return err
	}
	if rootID != "" {
		_ = c.ReplyInThread(ctx, rootID, strings.TrimSpace(detail.String()))
	}
	return nil
}

// SendTestCard sends a connectivity verification card to the Feishu group.
func (c *FeishuClient) SendTestCard(ctx context.Context, sender string) error {
	mode := "群自定义 Webhook（单向推送）"
	var actions []any
	if c.IsAppMode() {
		mode = "飞书企业应用机器人（支持卡片按钮回调 + @指令长连接）"
		actions = []any{
			map[string]any{
				"tag":  "button",
				"type": "primary",
				"text": map[string]any{"tag": "plain_text", "content": "🔄 测试按钮回调（触发重检）"},
				"value": map[string]any{
					"action": "recheck_all",
				},
			},
		}
	}
	md := fmt.Sprintf("发送节点：**%s**\n接入模式：**%s**\n\n- 单人代码自检：仅在本机状态栏提醒，不打扰群聊\n- 多人跨分支冲突 / 需拍板事项：自动推送到本群协同", sender, mode)
	return c.sendCard(ctx, "✅ MeshBot 飞书机器人已连通", "green", md, actions)
}

func (c *FeishuClient) sendCard(ctx context.Context, title, template, markdown string, actions []any) error {
	_, err := c.sendCardReturningID(ctx, title, template, markdown, actions)
	return err
}

func (c *FeishuClient) sendCardReturningID(ctx context.Context, title, template, markdown string, actions []any) (string, error) {
	chatID := strings.TrimSpace(c.cfg.ChatID)
	// Prefer local developer's own lark-cli agent when enabled (or when no shared App credentials exist)
	// so every teammate's Bot speaks in the group with their own recognizable CLI Agent identity!
	if chatID != "" && (c.cfg.UseLarkCLI || !c.IsAppMode()) && resolveLarkCLIBin() != "" {
		if id, err := c.sendCardViaLarkCLI(ctx, chatID, title, template, markdown, actions); err == nil {
			return id, nil
		}
	}
	if c.IsAppMode() {
		return c.sendCardToChatReturningID(ctx, chatID, title, template, markdown, actions)
	}
	return "", c.sendViaWebhook(ctx, title, template, markdown)
}

func resolveLarkCLIBin() string {
	if p, err := exec.LookPath("lark-cli"); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	candidates := []string{
		"/opt/homebrew/bin/lark-cli",
		"/usr/local/bin/lark-cli",
		filepath.Join(home, ".local", "bin", "lark-cli"),
		filepath.Join(home, ".volta", "bin", "lark-cli"),
		filepath.Join(home, ".npm-global", "bin", "lark-cli"),
	}
	if matches, err := filepath.Glob(filepath.Join(home, ".nvm", "versions", "node", "*", "bin", "lark-cli")); err == nil {
		for i := len(matches) - 1; i >= 0; i-- {
			candidates = append(candidates, matches[i])
		}
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

func (c *FeishuClient) sendCardViaLarkCLI(ctx context.Context, chatID, title, template, markdown string, actions []any) (string, error) {
	bin := resolveLarkCLIBin()
	if bin == "" {
		return "", fmt.Errorf("未找到 lark-cli")
	}
	var urlActions []any
	for _, a := range actions {
		if m, ok := a.(map[string]any); ok {
			if _, hasURL := m["url"]; hasURL {
				urlActions = append(urlActions, a)
			}
		}
	}
	cardBytes, err := json.Marshal(buildCardMap(title, template, markdown, urlActions))
	if err != nil {
		return "", err
	}
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, bin,
		"im", "+messages-send",
		"--chat-id", chatID,
		"--as", "bot",
		"--msg-type", "interactive",
		"--content", string(cardBytes),
	)
	home, _ := os.UserHomeDir()
	binDir := filepath.Dir(bin)
	cmd.Env = append(os.Environ(),
		"PATH="+binDir+":/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:"+filepath.Join(home, ".local", "bin")+":"+os.Getenv("PATH"),
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("lark-cli send failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return extractLarkCLIMessageID(stdout.Bytes()), nil
}

func (c *FeishuClient) replyInThreadViaLarkCLI(ctx context.Context, rootMessageID, markdown string) error {
	bin := resolveLarkCLIBin()
	if bin == "" {
		return fmt.Errorf("未找到 lark-cli")
	}
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, bin,
		"im", "+messages-reply",
		"--message-id", rootMessageID,
		"--reply-in-thread",
		"--as", "bot",
		"--markdown", markdown,
	)
	home, _ := os.UserHomeDir()
	binDir := filepath.Dir(bin)
	cmd.Env = append(os.Environ(),
		"PATH="+binDir+":/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:"+filepath.Join(home, ".local", "bin")+":"+os.Getenv("PATH"),
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("lark-cli thread reply failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func extractLarkCLIMessageID(raw []byte) string {
	var parsed struct {
		MessageID string `json:"message_id"`
		Data      struct {
			MessageID string `json:"message_id"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &parsed) == nil {
		if parsed.MessageID != "" {
			return parsed.MessageID
		}
		if parsed.Data.MessageID != "" {
			return parsed.Data.MessageID
		}
	}
	return ""
}

func (c *FeishuClient) sendCardToChat(ctx context.Context, chatID, title, template, markdown string, actions []any) error {
	_, err := c.sendCardToChatReturningID(ctx, chatID, title, template, markdown, actions)
	return err
}

func (c *FeishuClient) sendCardToChatReturningID(ctx context.Context, chatID, title, template, markdown string, actions []any) (string, error) {
	cardBytes, err := json.Marshal(buildCardMap(title, template, markdown, actions))
	if err != nil {
		return "", err
	}
	req := larkim.NewCreateMessageReqBuilder().
		ReceiveIdType("chat_id").
		Body(larkim.NewCreateMessageReqBodyBuilder().
			ReceiveId(chatID).
			MsgType("interactive").
			Content(string(cardBytes)).
			Build()).
		Build()

	resp, err := c.sdkClient.Im.Message.Create(ctx, req)
	if err != nil {
		return "", fmt.Errorf("feishu app send failed: %w", err)
	}
	if !resp.Success() {
		return "", fmt.Errorf("feishu app error code=%d msg=%s", resp.Code, resp.Msg)
	}
	if resp.Data != nil && resp.Data.MessageId != nil {
		return *resp.Data.MessageId, nil
	}
	return "", nil
}

func (c *FeishuClient) sendViaWebhook(ctx context.Context, title, template, markdown string) error {
	payload := map[string]any{
		"msg_type": "interactive",
		"card":     buildCardMap(title, template, markdown, nil),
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

func buildCardMap(title, template, markdown string, actions []any) map[string]any {
	elements := []any{
		map[string]any{
			"tag": "div",
			"text": map[string]any{
				"tag":     "lark_md",
				"content": markdown,
			},
		},
	}
	if len(actions) > 0 {
		elements = append(elements, map[string]any{
			"tag":     "action",
			"actions": actions,
		})
	}
	elements = append(elements, map[string]any{
		"tag": "note",
		"elements": []any{
			map[string]any{
				"tag":     "plain_text",
				"content": "MeshBot 内网多人协同雷达 · " + time.Now().Format("15:04:05"),
			},
		},
	})
	return map[string]any{
		"config": map[string]any{
			"wide_screen_mode": true,
		},
		"header": map[string]any{
			"title": map[string]any{
				"tag":     "plain_text",
				"content": title,
			},
			"template": template,
		},
		"elements": elements,
	}
}

// GenFeishuSign computes Feishu custom bot HMAC-SHA256 signature.
func GenFeishuSign(secret, timestamp string) string {
	stringToSign := timestamp + "\n" + secret
	mac := hmac.New(sha256.New, []byte(stringToSign))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func truncateRunes(s string, max int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// extractIncomingText parses both plain "text" and rich-text "post" Feishu message payloads.
func extractIncomingText(msgType, content string) string {
	content = strings.TrimSpace(content)
	if content == "" {
		return ""
	}
	if msgType == "post" {
		var postObj struct {
			Title   string `json:"title"`
			Content [][]struct {
				Tag      string `json:"tag"`
				Text     string `json:"text"`
				UserName string `json:"user_name"`
				Href     string `json:"href"`
			} `json:"content"`
		}
		if err := json.Unmarshal([]byte(content), &postObj); err == nil {
			var lines []string
			if t := strings.TrimSpace(postObj.Title); t != "" {
				lines = append(lines, t)
			}
			for _, para := range postObj.Content {
				var segs []string
				for _, el := range para {
					switch el.Tag {
					case "text":
						if el.Text != "" {
							segs = append(segs, el.Text)
						}
					case "at":
						if el.UserName != "" {
							segs = append(segs, "@"+el.UserName)
						} else if el.Text != "" {
							segs = append(segs, el.Text)
						}
					case "a":
						if el.Text != "" {
							segs = append(segs, el.Text)
						} else if el.Href != "" {
							segs = append(segs, el.Href)
						}
					}
				}
				if line := strings.TrimSpace(strings.Join(segs, "")); line != "" {
					lines = append(lines, line)
				}
			}
			if len(lines) > 0 {
				return strings.Join(lines, "\n")
			}
		}
	}
	var textObj struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(content), &textObj); err == nil && strings.TrimSpace(textObj.Text) != "" {
		return strings.TrimSpace(textObj.Text)
	}
	return ""
}

// resolveSenderName resolves a Feishu open_id to a human display name using a cached chat-members lookup.
func (c *FeishuClient) resolveSenderName(ctx context.Context, chatID, openID string) string {
	openID = strings.TrimSpace(openID)
	if openID == "" {
		return ""
	}
	c.mu.RLock()
	if name, ok := c.memberNames[openID]; ok && name != "" {
		c.mu.RUnlock()
		return name
	}
	lastFetch := c.memberFetched[chatID]
	c.mu.RUnlock()

	if c.sdkClient == nil || chatID == "" || time.Since(lastFetch) < 10*time.Minute {
		return ""
	}

	c.mu.Lock()
	c.memberFetched[chatID] = time.Now()
	c.mu.Unlock()

	fetchCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req := larkim.NewGetChatMembersReqBuilder().
		ChatId(chatID).
		MemberIdType("open_id").
		PageSize(100).
		Build()
	resp, err := c.sdkClient.Im.ChatMembers.Get(fetchCtx, req)
	if err != nil || !resp.Success() || resp.Data == nil {
		return ""
	}
	c.mu.Lock()
	for _, item := range resp.Data.Items {
		if item == nil || item.MemberId == nil || item.Name == nil {
			continue
		}
		if id, name := strings.TrimSpace(*item.MemberId), strings.TrimSpace(*item.Name); id != "" && name != "" {
			c.memberNames[id] = name
		}
	}
	name := c.memberNames[openID]
	c.mu.Unlock()
	return name
}

// StartLarkCLIListener streams real-time Feishu group messages using the developer's own personal `lark-cli`
// (`lark-cli event consume im.message.receive_v1 --as bot`), requiring zero shared AppID/AppSecret.
// Per lark-event contract, stdin is kept open and closed gracefully on ctx.Done() (never kill -9).
func StartLarkCLIListener(
	ctx context.Context,
	allowedChats func() map[string]bool,
	onMsg func(protocol.ThreadMessage),
	onLog func(string),
) error {
	bin := resolveLarkCLIBin()
	if bin == "" {
		return fmt.Errorf("未检测到本机 lark-cli")
	}

	cmd := exec.Command(bin, "event", "consume", "im.message.receive_v1", "--as", "bot")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}

	// Graceful shutdown: closing stdin triggers clean lark-cli exit (reason: signal)
	go func() {
		<-ctx.Done()
		_ = stdin.Close()
	}()

	// Drain stderr and log ready / error signals
	go func() {
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 16*1024), 512*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			if strings.Contains(line, "[event] ready") && onLog != nil {
				onLog("👂 个人 lark-cli 飞书群监听已就绪 (im.message.receive_v1)")
			} else if strings.HasPrefix(line, "{") && strings.Contains(line, `"ok":false`) && onLog != nil {
				onLog("⚠️ 个人 lark-cli 监听提示: " + truncateRunes(line, 120))
			}
		}
	}()

	// Cache chat member names via lark-cli im +chat-members-list on demand
	var (
		nameMu    sync.RWMutex
		nameCache = make(map[string]string)
		chatFetch = make(map[string]time.Time)
	)
	resolveNameViaCLI := func(chatID, openID string) string {
		if openID == "" || chatID == "" {
			return ""
		}
		nameMu.RLock()
		if n := nameCache[openID]; n != "" {
			nameMu.RUnlock()
			return n
		}
		last := chatFetch[chatID]
		nameMu.RUnlock()
		if time.Since(last) < 10*time.Minute {
			return ""
		}
		nameMu.Lock()
		chatFetch[chatID] = time.Now()
		nameMu.Unlock()

		qCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		out, err := exec.CommandContext(qCtx, bin, "im", "+chat-members-list", "--chat-id", chatID, "--as", "user").Output()
		if err != nil {
			return ""
		}
		rawJSON := extractFirstJSONObject(string(out))
		if rawJSON == "" {
			return ""
		}
		var parsed struct {
			Data struct {
				Users []struct {
					MemberID string `json:"member_id"`
					OpenID   string `json:"open_id"`
					Name     string `json:"name"`
				} `json:"users"`
				Bots []struct {
					MemberID string `json:"member_id"`
					OpenID   string `json:"open_id"`
					Name     string `json:"name"`
				} `json:"bots"`
			} `json:"data"`
		}
		if json.Unmarshal([]byte(rawJSON), &parsed) == nil {
			nameMu.Lock()
			for _, it := range append(parsed.Data.Users, parsed.Data.Bots...) {
				id := strings.TrimSpace(it.MemberID)
				if id == "" {
					id = strings.TrimSpace(it.OpenID)
				}
				if id != "" && strings.TrimSpace(it.Name) != "" {
					nameCache[id] = strings.TrimSpace(it.Name)
				}
			}
			res := nameCache[openID]
			nameMu.Unlock()
			return res
		}
		return ""
	}

	// Background poller (--as user) every 15s: Feishu platform does NOT deliver im.message.receive_v1
	// for messages sent by OTHER bots (e.g. 杨建的飞书 CLI / 常钢的飞书 CLI). Polling +chat-messages-list
	// as the logged-in user captures both human and teammate-bot messages + backfills recent context on start.
	go func() {
		pollOnce := func() {
			if allowedChats == nil || onMsg == nil {
				return
			}
			chats := allowedChats()
			for chatID := range chats {
				if ctx.Err() != nil {
					return
				}
				qCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
				out, err := exec.CommandContext(qCtx, bin, "im", "+chat-messages-list", "--chat-id", chatID, "--page-size", "10", "--as", "user").Output()
				cancel()
				if err != nil {
					continue
				}
				rawJSON := extractFirstJSONObject(string(out))
				if rawJSON == "" {
					continue
				}
				var resp struct {
					Data struct {
						Messages []struct {
							MessageID  string `json:"message_id"`
							ChatID     string `json:"chat_id"`
							RootID     string `json:"root_id"`
							ParentID   string `json:"parent_id"`
							ReplyTo    string `json:"reply_to"`
							Content    string `json:"content"`
							CreateTime string `json:"create_time"`
							Deleted    bool   `json:"deleted"`
							Sender     struct {
								ID         string `json:"id"`
								Name       string `json:"name"`
								SenderType string `json:"sender_type"`
							} `json:"sender"`
							Mentions []struct {
								ID   string `json:"id"`
								Key  string `json:"key"`
								Name string `json:"name"`
							} `json:"mentions"`
						} `json:"messages"`
					} `json:"data"`
				}
				if err := json.Unmarshal([]byte(rawJSON), &resp); err != nil {
					continue
				}
				// Iterate oldest -> newest so root_id inheritance works cleanly
				for i := len(resp.Data.Messages) - 1; i >= 0; i-- {
					m := resp.Data.Messages[i]
					if m.Deleted || m.MessageID == "" {
						continue
					}
					text := cleanLarkRichContent(m.Content)
					if text == "" {
						continue
					}
					var mentions []string
					for _, mn := range m.Mentions {
						name := strings.TrimSpace(mn.Name)
						if name == "" && mn.ID != "" {
							name = resolveNameViaCLI(chatID, mn.ID)
						}
						if name != "" {
							mentions = append(mentions, name)
							if mn.Key != "" {
								text = strings.ReplaceAll(text, mn.Key, "@"+name)
							}
						}
					}
					senderName := strings.TrimSpace(m.Sender.Name)
					if senderName == "" && m.Sender.ID != "" {
						senderName = resolveNameViaCLI(chatID, m.Sender.ID)
					}
					parentID := m.ParentID
					if parentID == "" {
						parentID = m.ReplyTo
					}
					rootID := m.RootID
					if rootID == "" {
						rootID = parentID
					}
					createdAt := time.Now().UTC()
					if t, err := time.ParseInLocation("2006-01-02 15:04", strings.TrimSpace(m.CreateTime), time.Local); err == nil {
						createdAt = t.UTC()
					}
					onMsg(protocol.ThreadMessage{
						MessageID:  m.MessageID,
						ChatID:     chatID,
						RootID:     rootID,
						ParentID:   parentID,
						SenderID:   m.Sender.ID,
						SenderName: senderName,
						SenderType: m.Sender.SenderType,
						Mentions:   mentions,
						Text:       text,
						CreatedAt:  createdAt,
					})
				}
			}
		}

		// Initial backfill shortly after start, then poll every 15s
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
		pollOnce()
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pollOnce()
			}
		}
	}()

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var ev struct {
			ChatID     string `json:"chat_id"`
			ChatType   string `json:"chat_type"`
			Content    string `json:"content"`
			MessageID  string `json:"message_id"`
			ID         string `json:"id"`
			RootID     string `json:"root_id"`
			ReplyTo    string `json:"reply_to"`
			SenderID   string `json:"sender_id"`
			SenderType string `json:"sender_type"`
			Mentions   []struct {
				ID   string `json:"id"`
				Key  string `json:"key"`
				Name string `json:"name"`
			} `json:"mentions"`
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if allowedChats != nil {
			allowed := allowedChats()
			if len(allowed) > 0 && !allowed[ev.ChatID] {
				continue
			}
		}
		rawText := strings.TrimSpace(ev.Content)
		if rawText == "" {
			continue
		}
		var mentions []string
		for _, m := range ev.Mentions {
			name := strings.TrimSpace(m.Name)
			if name != "" {
				mentions = append(mentions, name)
				if m.Key != "" {
					rawText = strings.ReplaceAll(rawText, m.Key, "@"+name)
				}
				if m.ID != "" {
					nameMu.Lock()
					nameCache[m.ID] = name
					nameMu.Unlock()
				}
			}
		}
		msgID := ev.MessageID
		if msgID == "" {
			msgID = ev.ID
		}
		rootID := ev.RootID
		if rootID == "" {
			rootID = ev.ReplyTo
		}
		tm := protocol.ThreadMessage{
			MessageID:  msgID,
			ChatID:     ev.ChatID,
			RootID:     rootID,
			ParentID:   ev.ReplyTo,
			SenderID:   ev.SenderID,
			SenderName: resolveNameViaCLI(ev.ChatID, ev.SenderID),
			SenderType: ev.SenderType,
			Mentions:   mentions,
			Text:       rawText,
			CreatedAt:  time.Now().UTC(),
		}
		if onMsg != nil {
			onMsg(tm)
		}
	}

	return cmd.Wait()
}

func extractFirstJSONObject(s string) string {
	idx := strings.Index(s, "{")
	if idx < 0 {
		return ""
	}
	return strings.TrimSpace(s[idx:])
}

// cleanLarkRichContent converts `<at user_id="...">Name</at>` tags into `@Name` and strips empty at tags.
func cleanLarkRichContent(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	for {
		start := strings.Index(s, "<at ")
		if start < 0 {
			break
		}
		endTag := strings.Index(s[start:], "</at>")
		if endTag < 0 {
			break
		}
		gt := strings.Index(s[start:start+endTag], ">")
		if gt < 0 {
			break
		}
		inner := strings.TrimSpace(s[start+gt+1 : start+endTag])
		repl := ""
		if inner != "" {
			repl = "@" + inner
		}
		s = s[:start] + repl + s[start+endTag+5:]
	}
	return strings.TrimSpace(s)
}

// resolveMentionLine resolves teammate handles (e.g. wajipu, yangjian, changhao) against the Feishu group
// member list and returns real `<at user_id="ou_xxx">姓名</at>` tags so Feishu actually pings the involved peers.
func (c *FeishuClient) resolveMentionLine(ctx context.Context, names ...string) string {
	chatID := strings.TrimSpace(c.cfg.ChatID)
	if chatID == "" || len(names) == 0 {
		return ""
	}
	c.ensureMembersLoaded(ctx, chatID)

	c.mu.RLock()
	members := make(map[string]string, len(c.memberNames))
	for k, v := range c.memberNames {
		members[k] = v
	}
	c.mu.RUnlock()
	if len(members) == 0 {
		return ""
	}

	// Common ASCII handle -> Chinese surname/name hints for fast fuzzy matching
	aliases := map[string][]string{
		"wajipu":      {"瓦吉普", "阿卜杜"},
		"yangjian":    {"杨建"},
		"changhao":    {"常钢", "常浩"},
		"changgang":   {"常钢"},
		"anhao":       {"安浩"},
		"xuxiaoqiang": {"徐肖强"},
		"zhangsiyuan": {"张思远"},
		"zhaojinhui":  {"赵金慧"},
	}

	seen := make(map[string]bool)
	var tags []string
	for _, raw := range names {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		lower := strings.ToLower(raw)
		var hints []string
		hints = append(hints, lower)
		for k, vs := range aliases {
			if strings.Contains(lower, k) || strings.Contains(k, lower) {
				hints = append(hints, vs...)
			}
		}

		matchedID, matchedName := "", ""
		for openID, displayName := range members {
			// Skip bot accounts when pinging human teammates
			if strings.Contains(displayName, "飞书 CLI") || strings.Contains(displayName, "露娜") || strings.Contains(displayName, "小吉吉") {
				continue
			}
			dnLower := strings.ToLower(displayName)
			for _, h := range hints {
				if h != "" && (strings.Contains(dnLower, strings.ToLower(h)) || strings.Contains(strings.ToLower(h), dnLower)) {
					matchedID = openID
					matchedName = displayName
					break
				}
			}
			if matchedID != "" {
				break
			}
		}
		if matchedID != "" && !seen[matchedID] {
			seen[matchedID] = true
			tags = append(tags, fmt.Sprintf(`<at user_id="%s">%s</at>`, matchedID, matchedName))
		}
	}
	return strings.Join(tags, " ")
}

func (c *FeishuClient) ensureMembersLoaded(ctx context.Context, chatID string) {
	c.mu.RLock()
	last := c.memberFetched[chatID]
	hasAny := len(c.memberNames) > 0
	c.mu.RUnlock()
	if hasAny && time.Since(last) < 10*time.Minute {
		return
	}
	// Try Enterprise SDK first
	if c.sdkClient != nil {
		_ = c.resolveSenderName(ctx, chatID, "prefetch")
		c.mu.RLock()
		ok := len(c.memberNames) > 0
		c.mu.RUnlock()
		if ok {
			return
		}
	}
	// Fallback to personal lark-cli im +chat-members-list --as user
	bin := resolveLarkCLIBin()
	if bin == "" {
		return
	}
	c.mu.Lock()
	c.memberFetched[chatID] = time.Now()
	c.mu.Unlock()

	qCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	out, err := exec.CommandContext(qCtx, bin, "im", "+chat-members-list", "--chat-id", chatID, "--as", "user").Output()
	if err != nil {
		return
	}
	rawJSON := extractFirstJSONObject(string(out))
	if rawJSON == "" {
		return
	}
	var parsed struct {
		Data struct {
			Users []struct {
				MemberID string `json:"member_id"`
				OpenID   string `json:"open_id"`
				Name     string `json:"name"`
			} `json:"users"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(rawJSON), &parsed) == nil {
		c.mu.Lock()
		for _, u := range parsed.Data.Users {
			id := strings.TrimSpace(u.MemberID)
			if id == "" {
				id = strings.TrimSpace(u.OpenID)
			}
			if id != "" && strings.TrimSpace(u.Name) != "" {
				c.memberNames[id] = strings.TrimSpace(u.Name)
			}
		}
		c.mu.Unlock()
	}
}

// buildFeishuPostParagraphs converts text containing `<at user_id="ou_xxx">Name</at>` tags
// into native Feishu `post` rich-text paragraph elements so Enterprise App posts also render real @mentions.
func buildFeishuPostParagraphs(bodyText string) [][]map[string]any {
	lines := strings.Split(bodyText, "\n")
	paras := make([][]map[string]any, 0, len(lines))
	for _, line := range lines {
		var elems []map[string]any
		rest := line
		for {
			start := strings.Index(rest, `<at user_id="`)
			if start < 0 {
				if rest != "" {
					elems = append(elems, map[string]any{"tag": "text", "text": rest})
				}
				break
			}
			if start > 0 {
				elems = append(elems, map[string]any{"tag": "text", "text": rest[:start]})
			}
			afterPrefix := rest[start+len(`<at user_id="`):]
			quoteEnd := strings.Index(afterPrefix, `">`)
			closeTag := strings.Index(afterPrefix, `</at>`)
			if quoteEnd < 0 || closeTag < 0 || closeTag < quoteEnd+2 {
				elems = append(elems, map[string]any{"tag": "text", "text": rest[start:]})
				break
			}
			uid := afterPrefix[:quoteEnd]
			uname := afterPrefix[quoteEnd+2 : closeTag]
			elems = append(elems, map[string]any{"tag": "at", "user_id": uid, "user_name": uname})
			rest = afterPrefix[closeTag+len(`</at>`):]
		}
		if len(elems) == 0 {
			elems = append(elems, map[string]any{"tag": "text", "text": ""})
		}
		paras = append(paras, elems)
	}
	return paras
}
